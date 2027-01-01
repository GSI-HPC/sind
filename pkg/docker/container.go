// SPDX-License-Identifier: LGPL-3.0-or-later

package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GSI-HPC/sind/pkg/cmdexec"
)

// ContainerExists returns true if the given container exists (running or stopped).
func (c *Client) ContainerExists(ctx context.Context, name ContainerName) (bool, error) {
	return c.exists(ctx, "container", "inspect", string(name))
}

// CreateContainer creates a container without starting it (docker create).
// Use StartContainer to start it afterwards. Returns the container ID. An
// interrupt lets it finish (see outputToEnd).
func (c *Client) CreateContainer(ctx context.Context, args ...string) (ContainerID, error) {
	createArgs := append([]string{"create"}, args...)
	stdout, err := c.outputToEnd(ctx, createArgs...)
	return ContainerID(strings.TrimSpace(stdout)), err
}

// RunContainer creates and starts a container in detached mode (docker run -d).
// The args are passed directly and should include the image name as the last
// element. Returns the container ID.
func (c *Client) RunContainer(ctx context.Context, args ...string) (ContainerID, error) {
	runArgs := append([]string{"run", "-d"}, args...)
	stdout, err := c.outputToEnd(ctx, runArgs...)
	return ContainerID(strings.TrimSpace(stdout)), err
}

// StartContainer starts a stopped container.
func (c *Client) StartContainer(ctx context.Context, name ContainerName) error {
	return c.do(ctx, "start", string(name))
}

// StopContainer gracefully stops a running container.
func (c *Client) StopContainer(ctx context.Context, name ContainerName) error {
	return c.do(ctx, "stop", string(name))
}

// RemoveContainer force-removes a container and its anonymous volumes. If the
// container is running it is killed first. This is equivalent to
// docker rm -f -v: the sind-node image declares /etc/slurm, /etc/munge and
// /data as volumes, so a container that mounts no named volume there, such
// as a config helper or the SSH relay, gets anonymous ones. Named volumes
// are left alone.
//
// While another removal of the container runs, as one that a killed sind
// started, Docker refuses a second one. RemoveContainer then tries again
// until the container is gone, which is success, or removalTimeout is over.
func (c *Client) RemoveContainer(ctx context.Context, name ContainerName) error {
	deadline := time.Now().Add(removalTimeout)
	for waited := false; ; waited = true {
		err := c.do(ctx, "rm", "-f", "-v", string(name))
		if waited && IsNotFound(err) {
			return nil
		}
		if !isRemovalInProgress(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(removalInterval):
		}
	}
}

// removalTimeout and removalInterval are how long RemoveContainer waits for
// a removal that already runs, and how often it looks.
const (
	removalTimeout  = 30 * time.Second
	removalInterval = 200 * time.Millisecond
)

// isRemovalInProgress reports whether err says that the daemon is already
// removing the container.
func isRemovalInProgress(err error) bool {
	return err != nil && strings.Contains(err.Error(), "is already in progress")
}

// KillContainer sends SIGKILL to a running container (docker kill).
func (c *Client) KillContainer(ctx context.Context, name ContainerName) error {
	return c.do(ctx, "kill", string(name))
}

// SignalContainer sends a signal to a running container (docker kill -s).
func (c *Client) SignalContainer(ctx context.Context, name ContainerName, signal string) error {
	return c.do(ctx, "kill", "-s", signal, string(name))
}

// PauseContainer suspends all processes in a container (docker pause).
func (c *Client) PauseContainer(ctx context.Context, name ContainerName) error {
	return c.do(ctx, "pause", string(name))
}

// UnpauseContainer resumes a paused container (docker unpause).
func (c *Client) UnpauseContainer(ctx context.Context, name ContainerName) error {
	return c.do(ctx, "unpause", string(name))
}

// Logs returns the last n lines of a container's log output: what it
// wrote to its standard output and to its standard error, in the order it
// wrote them. docker logs writes the two to its own standard output and
// standard error, each line after the time it was logged (--timestamps),
// by which Logs merges them; it returns the lines without the times.
func (c *Client) Logs(ctx context.Context, name ContainerName, n int) (string, error) {
	stdout, stderr, err := c.run(ctx, "logs", "--timestamps", "--tail", strconv.Itoa(n), string(name))
	if err != nil {
		return "", err
	}
	return mergeLogs(logLines(stdout), logLines(stderr)), nil
}

// logLine is a line of docker logs --timestamps: the time it was logged,
// zero when the line has none, and the line without it.
type logLine struct {
	at   time.Time
	text string
}

// logLines splits the output of docker logs --timestamps into its lines,
// each ending with a newline.
func logLines(out string) []logLine {
	var lines []logLine
	for line := range strings.Lines(out) {
		if !strings.HasSuffix(line, "\n") {
			line += "\n"
		}
		l := logLine{text: line}
		if ts, text, ok := strings.Cut(line, " "); ok {
			if at, err := time.Parse(time.RFC3339Nano, ts); err == nil {
				l = logLine{at: at, text: text}
			}
		}
		lines = append(lines, l)
	}
	return lines
}

// mergeLogs joins the lines of a container's standard output and standard
// error in the order of their times, keeping the order of each stream. A
// line without a time comes before any line of the other stream with one;
// of two lines logged at the same time, or both without one, the one of
// standard output comes first.
func mergeLogs(stdout, stderr []logLine) string {
	var b strings.Builder
	for len(stdout) > 0 || len(stderr) > 0 {
		if len(stderr) == 0 || len(stdout) > 0 && !stderr[0].at.Before(stdout[0].at) {
			b.WriteString(stdout[0].text)
			stdout = stdout[1:]
			continue
		}
		b.WriteString(stderr[0].text)
		stderr = stderr[1:]
	}
	return b.String()
}

// ContainerState represents the state of a Docker container.
type ContainerState string

// Known container states returned by Docker.
const (
	StateRunning ContainerState = "running"
	StatePaused  ContainerState = "paused"
	StateExited  ContainerState = "exited"
	StateDead    ContainerState = "dead"
	StateCreated ContainerState = "created"
)

// ContainerInfo holds inspected container details.
type ContainerInfo struct {
	ID        ContainerID
	Name      ContainerName
	ImageRef  string // image reference the container was created from
	Status    ContainerState
	ExitCode  int
	OOMKilled bool
	// Error is what Docker says went wrong when it last started the
	// container, empty for nothing.
	Error string
	// StartedAt and FinishedAt are when the container last started and
	// stopped; zero for never, which Docker writes as 0001-01-01T00:00:00Z.
	StartedAt, FinishedAt time.Time
	Labels                Labels
	IPs                   map[NetworkName]string
	Mounts                []Mount  // bind mounts and volumes; tmpfs mounts are not listed
	DNS                   []string // DNS servers set with --dns
	// Image is the ID of the image the container runs (sha256:...), which
	// stays valid when the reference it was created from moves.
	Image      string
	HostConfig HostConfig
}

// MountType is the kind of a container mount.
type MountType string

// Mount types docker inspect reports.
const (
	MountBind   MountType = "bind"
	MountVolume MountType = "volume"
)

// Mount is a bind mount or volume of a container, as docker inspect
// reports it.
type Mount struct {
	Type        MountType  `json:"Type"`
	Name        VolumeName `json:"Name"`        // the volume, for MountVolume
	Source      string     `json:"Source"`      // the host path
	Destination string     `json:"Destination"` // the mount point in the container
}

// HostConfig is the part of a container's host configuration that sind
// reads back: its resource limits and privileges.
type HostConfig struct {
	NanoCPUs    int64             `json:"NanoCpus"` // --cpus, in billionths of a CPU
	Memory      int64             `json:"Memory"`   // --memory, in bytes
	Tmpfs       map[string]string `json:"Tmpfs"`    // mount point → --tmpfs options
	CapAdd      []string          `json:"CapAdd"`   // as the docker CLI normalizes them, e.g. CAP_SYS_ADMIN
	CapDrop     []string          `json:"CapDrop"`
	Devices     []DeviceMapping   `json:"Devices"`
	SecurityOpt []string          `json:"SecurityOpt"`
	DNS         []string          `json:"Dns"`    // --dns
	Mounts      []HostMount       `json:"Mounts"` // --mount, as given; docker inspect's top-level Mounts hide a volume's subpath
	// MaskedPaths and ReadonlyPaths are the paths of /proc and /sys that
	// the container masks or mounts read-only; nil when docker reports
	// none (null).
	MaskedPaths   []string `json:"MaskedPaths"`
	ReadonlyPaths []string `json:"ReadonlyPaths"`
}

// SystemPathsUnconfined reports whether the container was created with
// --security-opt systempaths=unconfined. The docker CLI does not pass
// that option on to the daemon, which does not record it in SecurityOpt:
// the CLI sets MaskedPaths and ReadonlyPaths to empty lists instead, which
// docker inspect reports as [], unlike null.
func (h HostConfig) SystemPathsUnconfined() bool {
	return h.MaskedPaths != nil && len(h.MaskedPaths) == 0 && h.ReadonlyPaths != nil && len(h.ReadonlyPaths) == 0
}

// HostMount is a mount given with --mount, as the container's host
// configuration records it.
type HostMount struct {
	Type          MountType     `json:"Type"`
	Source        string        `json:"Source"` // the volume name, or the host path of a bind mount
	Target        string        `json:"Target"`
	ReadOnly      bool          `json:"ReadOnly"`
	VolumeOptions VolumeOptions `json:"VolumeOptions"`
}

// VolumeOptions are the options of a volume mount given with --mount.
type VolumeOptions struct {
	NoCopy  bool   `json:"NoCopy"`
	Subpath string `json:"Subpath"` // volume-subpath: the directory of the volume that is mounted
}

// DeviceMapping is a host device exposed to a container (--device).
type DeviceMapping struct {
	PathOnHost        string `json:"PathOnHost"`
	PathInContainer   string `json:"PathInContainer"`
	CgroupPermissions string `json:"CgroupPermissions"`
}

// inspectResult maps the subset of docker inspect JSON we care about.
type inspectResult struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	Image string `json:"Image"`
	State struct {
		Status     string    `json:"Status"`
		ExitCode   int       `json:"ExitCode"`
		OOMKilled  bool      `json:"OOMKilled"`
		Error      string    `json:"Error"`
		StartedAt  time.Time `json:"StartedAt"`
		FinishedAt time.Time `json:"FinishedAt"`
	} `json:"State"`
	Config struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	Mounts          []Mount    `json:"Mounts"`
	HostConfig      HostConfig `json:"HostConfig"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress string `json:"IPAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

// InspectContainer returns detailed information about a container.
func (c *Client) InspectContainer(ctx context.Context, name ContainerName) (*ContainerInfo, error) {
	infos, err := c.InspectContainers(ctx, name)
	if err != nil {
		return nil, err
	}
	if len(infos) == 0 {
		return nil, fmt.Errorf("inspect returned no results for %q", name)
	}
	return infos[0], nil
}

// InspectContainers returns details for the given containers in a single
// docker inspect invocation. The returned slice preserves argument order.
// Returns nil when names is empty. The inspect is limited to containers
// (--type container): docker inspect would otherwise return a volume or a
// network of the name, such as the monitoring stack's <realm>-<service>
// volume when its container is missing. The flag follows the names, as
// the docker CLI allows.
//
// When some of the containers cannot be inspected, e.g. one was removed
// after it was listed, docker exits non-zero but still prints the others.
// InspectContainers then returns those, in argument order, together with
// the error (IsNotFound for a missing one), so callers that can do without
// the missing ones may use them.
func (c *Client) InspectContainers(ctx context.Context, names ...ContainerName) ([]*ContainerInfo, error) {
	if len(names) == 0 {
		return nil, nil
	}
	args := make([]string, 0, 3+len(names))
	args = append(args, "inspect")
	for _, n := range names {
		args = append(args, string(n))
	}
	args = append(args, "--type", "container")
	stdout, _, runErr := c.run(ctx, args...)
	var results []inspectResult
	if err := json.Unmarshal([]byte(stdout), &results); err != nil {
		if runErr != nil {
			return nil, runErr
		}
		return nil, fmt.Errorf("parsing inspect output: %w", err)
	}
	infos := make([]*ContainerInfo, 0, len(results))
	for _, r := range results {
		ips := make(map[NetworkName]string, len(r.NetworkSettings.Networks))
		for net, info := range r.NetworkSettings.Networks {
			ips[NetworkName(net)] = info.IPAddress
		}
		infos = append(infos, &ContainerInfo{
			ID:         ContainerID(r.ID),
			Name:       ContainerName(strings.TrimPrefix(r.Name, "/")),
			Status:     ContainerState(r.State.Status),
			ExitCode:   r.State.ExitCode,
			OOMKilled:  r.State.OOMKilled,
			Error:      r.State.Error,
			StartedAt:  r.State.StartedAt,
			FinishedAt: r.State.FinishedAt,
			Labels:     r.Config.Labels,
			IPs:        ips,
			Image:      r.Image,
			ImageRef:   r.Config.Image,
			HostConfig: r.HostConfig,
			Mounts:     r.Mounts,
			DNS:        r.HostConfig.DNS,
		})
	}
	return infos, runErr
}

// ContainerListEntry holds summary information from docker ps. Networks are
// the networks the container is connected to, also while it is stopped.
type ContainerListEntry struct {
	ID    ContainerID
	Name  ContainerName
	State ContainerState
	// Status is what docker ps says of the state, for people: "Up 2
	// hours", "Exited (0) 3 days ago".
	Status   string
	Image    string
	Labels   Labels
	Networks []NetworkName
}

// psEntry maps the docker ps --format json output.
type psEntry struct {
	ID       string `json:"ID"`
	Names    string `json:"Names"`
	State    string `json:"State"`
	Status   string `json:"Status"`
	Image    string `json:"Image"`
	Labels   string `json:"Labels"`
	Networks string `json:"Networks"`
}

// ListContainers returns containers matching the given filters, running or
// not. Each filter is passed as a --filter flag to docker ps (e.g.
// "label=sind.cluster"); docker ps keeps a container that matches every
// filter key. A container must match every label= filter
// ("label=sind.realm=x", "label=sind.cluster=y"), while the repeated values
// of another key, such as network= or name=, are alternatives
// ("network=a", "network=b").
func (c *Client) ListContainers(ctx context.Context, filters ...string) ([]ContainerListEntry, error) {
	ps, err := listJSON[psEntry](ctx, c, "ps", filters, "ps", "-a", "--no-trunc")
	if err != nil {
		return nil, err
	}
	var entries []ContainerListEntry
	for _, p := range ps {
		entry := ContainerListEntry{
			ID:     ContainerID(p.ID),
			Name:   ContainerName(p.Names),
			State:  ContainerState(p.State),
			Status: p.Status,
			Image:  p.Image,
			Labels: parseLabels(p.Labels),
		}
		// docker joins the network names with commas; sind's own names
		// have none.
		if p.Networks != "" {
			for n := range strings.SplitSeq(p.Networks, ",") {
				entry.Networks = append(entry.Networks, NetworkName(n))
			}
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// parseLabels parses the comma-separated key=value label string from the
// JSON output of docker ps, docker network ls and docker volume ls.
//
// docker joins the labels with commas and escapes nothing, in no fixed
// order, so a label value that contains a comma cannot be recovered: what
// follows the comma reads as a label of its own, which may even replace
// another label. Read labels whose values are free-form, such as paths,
// from InspectContainer(s), which returns them as a JSON map.
func parseLabels(s string) Labels {
	if s == "" {
		return nil
	}
	labels := make(Labels)
	for _, pair := range strings.Split(s, ",") {
		k, v, _ := strings.Cut(pair, "=")
		labels[k] = v
	}
	return labels
}

// Exec runs a command inside a container and returns its stdout. When the
// runtime could not start the command, the error holds the daemon's
// message (see execNotStarted).
func (c *Client) Exec(ctx context.Context, container ContainerName, command ...string) (string, error) {
	args := append([]string{"exec", string(container)}, command...)
	stdout, stderr, err := c.run(ctx, args...)
	if err != nil {
		return "", execError(err, stdout, stderr)
	}
	return stdout, nil
}

// execError returns the error of a docker exec that failed, given its
// stdout and stderr: with the daemon's message in Stderr when the runtime
// could not start the command (see execNotStarted), and err otherwise.
func execError(err error, stdout, stderr string) error {
	exitErr, ok := errors.AsType[*cmdexec.ExitError](err)
	if !ok {
		return err
	}
	if msg, ok := execNotStarted(exitErr.ExitCode(), stdout, stderr); ok {
		return &cmdexec.ExitError{Code: exitErr.Code, Stderr: msg, Err: exitErr.Err}
	}
	return err
}

// ExecAllowNonZero is like Exec but returns stdout even when the inner
// command exits non-zero. The returned error is non-nil iff the exec itself
// failed (daemon unreachable, container missing, stopped or paused, the
// command could not start, or the docker CLI was killed, as when ctx
// ended); command-level non-zero exits are surfaced via the stdout return.
// Intended for commands whose stdout is meaningful on failure (e.g.
// systemctl is-active, which exits non-zero whenever any listed unit is
// inactive but still prints the unit states).
func (c *Client) ExecAllowNonZero(ctx context.Context, container ContainerName, command ...string) (string, error) {
	args := append([]string{"exec", string(container)}, command...)
	stdout, stderr, err := c.run(ctx, args...)
	// A docker CLI killed by a signal has no exit status of the command.
	exitErr, ok := errors.AsType[*cmdexec.ExitError](err)
	if !ok || exitErr.ExitCode() < 0 || ctx.Err() != nil || errors.Is(err, ErrUnreachable) || execFailed(stderr) {
		return stdout, err
	}
	if _, ok := execNotStarted(exitErr.ExitCode(), stdout, stderr); ok {
		return "", execError(err, stdout, stderr)
	}
	return stdout, nil
}

// execFailed reports whether a non-zero exit of docker exec, given its
// stderr, is docker's own failure rather than the inner command's: the
// docker CLI exits 1 too when the daemon refuses the exec (the container is
// missing, stopped or paused), and says so on stderr, where the inner
// command has written nothing by then. A daemon that cannot be reached is
// ErrUnreachable already (ClassifyUnreachable).
func execFailed(stderr string) bool {
	return strings.HasPrefix(strings.TrimSpace(stderr), "Error response from daemon:")
}

// execNotStarted returns the message with which the daemon reports that
// the runtime could not start the command of an exec (it is missing in the
// container, or a cgroup refuses it), given the docker CLI's exit code,
// stdout and stderr, and whether there is one. The docker CLI exits 126
// or 127. The daemons released so far write that message to the exec's
// standard output, with nothing on stderr; later ones write it to stderr.
func execNotStarted(code int, stdout, stderr string) (string, bool) {
	if code != 126 && code != 127 {
		return "", false
	}
	for _, out := range []string{stdout, stderr} {
		if out = strings.TrimSpace(out); strings.HasPrefix(out, "OCI runtime exec failed:") {
			return out, true
		}
	}
	return "", false
}

// ExecWithStdin runs a command inside a container, piping stdin to it.
// When the runtime could not start the command, the error holds the
// daemon's message, as Exec's does.
func (c *Client) ExecWithStdin(ctx context.Context, container ContainerName, stdin io.Reader, command ...string) error {
	args := append([]string{"exec", "-i", string(container)}, command...)
	stdout, stderr, err := c.runWithStdin(ctx, stdin, args...)
	if err != nil {
		return execError(err, stdout, stderr)
	}
	return nil
}

// ReadFile reads a file from a running container via docker exec.
func (c *Client) ReadFile(ctx context.Context, container ContainerName, path string) (string, error) {
	return c.Exec(ctx, container, "cat", path)
}

// WriteFile overwrites a file in a running container via docker exec. The
// shell gets path as an argument, so that it takes a path with spaces or
// shell syntax as it is.
func (c *Client) WriteFile(ctx context.Context, container ContainerName, path, content string) error {
	return c.ExecWithStdin(ctx, container, strings.NewReader(content),
		"sh", "-c", `cat > "$1"`, "sh", path)
}

// ReplaceFile replaces a file in a running container via docker exec in
// one step, unlike WriteFile, whose `cat >` truncates it first: the
// content goes to a temporary file next to path, which takes path's place
// (rename(2)) only once it holds all of content. A reader sees the old or
// the new content, never a part of it, even when the docker CLI dies
// mid-write and the shell in the container reads an early end of input.
// The file is a new one, owned by the exec user, with mode 0644: a dockerd
// that runs its own containerd gives docker exec a umask of 0.
func (c *Client) ReplaceFile(ctx context.Context, container ContainerName, path, content string) error {
	return c.ExecWithStdin(ctx, container, strings.NewReader(content),
		"sh", "-c", replaceFileScript, "sh", path, strconv.Itoa(len(content)))
}

// replaceFileScript writes its input to a temporary file next to $1, named
// after the shell's PID, and moves it over $1 if it holds $2 bytes, or
// removes it and fails.
const replaceFileScript = `umask 022; tmp="$1.tmp.$$"; cat > "$tmp" && [ $(wc -c < "$tmp") -eq "$2" ] && mv -f "$tmp" "$1" || { rm -f "$tmp"; exit 1; }`

// FileContents maps file paths to their raw content for copying into containers.
type FileContents map[string][]byte

// File represents a file to copy into a container with explicit permissions.
type File struct {
	Content []byte
	Mode    fs.FileMode // permission bits, e.g. 0644, 0600
}

// CopyFilesToContainer writes files into a container directory via docker cp.
// Each file carries its own content and permissions. The container may be
// running or stopped. Keys are sorted for deterministic tar output.
func (c *Client) CopyFilesToContainer(ctx context.Context, container ContainerName, destDir string, files map[string]File) error {
	var buf bytes.Buffer
	// buildFilesTar cannot fail when writing to bytes.Buffer.
	_ = buildFilesTar(&buf, files)
	_, _, err := c.runWithStdin(ctx, &buf, "cp", "-", string(container)+":"+destDir)
	return err
}

// buildFilesTar writes files into a tar archive on the given writer.
// Keys are sorted for deterministic output. Directory entries are
// automatically created for files in subdirectories.
func buildFilesTar(w io.Writer, files map[string]File) error {
	tw := tar.NewWriter(w)

	dirs := make(map[string]bool)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if dir := path.Dir(name); dir != "." && !dirs[dir] {
			dirs[dir] = true
			if err := tw.WriteHeader(&tar.Header{Name: dir + "/", Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
				return fmt.Errorf("writing tar header for %s/: %w", dir, err)
			}
		}
		f := files[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(f.Content)), Mode: int64(f.Mode.Perm())}); err != nil {
			return fmt.Errorf("writing tar header for %s: %w", name, err)
		}
		if _, err := tw.Write(f.Content); err != nil {
			return fmt.Errorf("writing tar content for %s: %w", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("closing tar writer: %w", err)
	}
	return nil
}

// CopyToContainer writes files into a container directory via docker cp.
// All files are written with mode 0644. Use CopyFilesToContainer for
// explicit per-file permissions.
func (c *Client) CopyToContainer(ctx context.Context, container ContainerName, destDir string, files FileContents) error {
	typed := make(map[string]File, len(files))
	for name, content := range files {
		typed[name] = File{Content: content, Mode: 0644}
	}
	return c.CopyFilesToContainer(ctx, container, destDir, typed)
}

// CopyFromContainer reads a single file from a container via docker cp.
// The container may be running or stopped.
func (c *Client) CopyFromContainer(ctx context.Context, container ContainerName, srcPath string) ([]byte, error) {
	stdout, _, err := c.run(ctx, "cp", string(container)+":"+srcPath, "-")
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(strings.NewReader(stdout))
	_, err = tr.Next()
	if err == io.EOF {
		return nil, fmt.Errorf("file not found in tar output for %s:%s", container, srcPath)
	}
	if err != nil {
		return nil, fmt.Errorf("reading tar output: %w", err)
	}
	data, err := io.ReadAll(tr)
	if err != nil {
		return nil, fmt.Errorf("reading file content: %w", err)
	}
	return data, nil
}

// tiedExecScript runs its arguments, and kills them once the exec's
// standard input ends: when the docker CLI that runs it ends or closes its
// own standard input, as the daemon then closes the exec's. Their output
// and status are the exec's. The shell gives an asynchronous list
// /dev/null as its standard input, so the one that waits for the end reads
// the exec's from fd 3.
const tiedExecScript = `exec 3<&0; "$@" </dev/null 3<&- & p=$!; (cat <&3 >/dev/null; kill "$p") >/dev/null 2>&1 & wait "$p"`

// TiedExecArgs returns the docker CLI arguments that run argv in container
// for as long as the docker CLI runs: docker exec -i, with a shell that
// kills argv once the exec's standard input ends. Docker has no other way
// to stop a process that docker exec started: killing the CLI leaves it
// running, and a follow of a log or bus would run until the container
// stops. The CLI's standard input must stay open, without data, while the
// command runs, as cmdexec.Start keeps it.
func TiedExecArgs(container ContainerName, argv ...string) []string {
	return append([]string{"exec", "-i", string(container), "sh", "-c", tiedExecScript, "sh"}, argv...)
}
