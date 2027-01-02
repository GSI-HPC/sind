// SPDX-License-Identifier: LGPL-3.0-or-later

// Package doctor provides host prerequisite checks for sind.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/GSI-HPC/sind/pkg/cmdexec"
	"github.com/GSI-HPC/sind/pkg/docker"
	"github.com/spf13/afero"
)

// MinDockerMajor is the minimum required Docker Engine major version.
const MinDockerMajor = 28

// dockerInstallRemediation is shown when there is no docker CLI.
var dockerInstallRemediation = fmt.Sprintf("Install Docker Engine %d or later: https://docs.docker.com/engine/install/", MinDockerMajor)

// The remediations for the common reasons the docker CLI cannot reach the
// daemon.
const (
	dockerPermissionRemediation = "Add your user to the docker group, then log in again (or run newgrp docker):\n" +
		"\n" +
		"sudo usermod -aG docker $USER"

	dockerStartRemediation = "Start the Docker daemon:\n" +
		"\n" +
		"sudo systemctl start docker"
)

// DockerUnreachable describes why the docker CLI could not reach the
// daemon: the detail "not reachable: " followed by the first line of the
// error, and the commands that fix it when the cause is a missing docker
// CLI, a user outside the docker group or a daemon that is not running.
func DockerUnreachable(err error) (detail, remediation string) {
	if errors.Is(err, exec.ErrNotFound) {
		return "not reachable: docker CLI not found in PATH", dockerInstallRemediation
	}
	msg := ErrorLine(err)
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "permission denied"):
		remediation = dockerPermissionRemediation
	// Docker 29 says "failed to connect to the docker API at …; check if
	// the path is correct and if the daemon is running" when the socket
	// does not exist, and keeps "Cannot connect to the Docker daemon at …"
	// for a refused connection, which Docker 28 says for both.
	case strings.Contains(lower, "cannot connect to the docker daemon"),
		strings.Contains(lower, "if the daemon is running"):
		remediation = dockerStartRemediation
	}
	return "not reachable: " + msg, remediation
}

// ErrorLine returns the first line of what a failed command wrote to
// stderr, or else of the reason of a *docker.UnreachableError (as from
// docker info's ServerErrors), or else of err's message: the line that
// says what went wrong, for the detail of a check.
func ErrorLine(err error) string {
	msg := err.Error()
	if exitErr, ok := errors.AsType[*cmdexec.ExitError](err); ok && strings.TrimSpace(exitErr.Stderr) != "" {
		msg = exitErr.Stderr
	} else if unreachable, ok := errors.AsType[*docker.UnreachableError](err); ok {
		msg = unreachable.Reason
	}
	msg, _, _ = strings.Cut(strings.TrimSpace(msg), "\n")
	return strings.TrimSpace(msg)
}

// ParseVersion extracts the major and minor version numbers from a Docker
// version string such as "28.0.0" or "29.3.1-beta.1".
func ParseVersion(s string) (major, minor int, err error) {
	if _, err := fmt.Sscanf(s, "%d.%d", &major, &minor); err != nil {
		return 0, 0, fmt.Errorf("invalid version: %s", s)
	}
	return major, minor, nil
}

// CheckDockerVersion returns an error if the Docker version string is below
// MinDockerMajor or cannot be parsed.
func CheckDockerVersion(version string) error {
	major, _, err := ParseVersion(version)
	if err != nil {
		return fmt.Errorf("%s (unable to parse version)", version)
	}
	if major < MinDockerMajor {
		return fmt.Errorf("%s (requires >= %d.0)", version, MinDockerMajor)
	}
	return nil
}

// safeCopyVersion is the first Docker Engine release in which docker cp is
// safe from a program in the container that changes the paths during the
// copy, and so can have the daemon overwrite files of the host
// (CVE-2026-42306). sind copies files into nodes with docker cp.
var safeCopyVersion = [3]int{29, 5, 1}

// safeCopyRemediation is shown for an Engine older than safeCopyVersion.
const safeCopyRemediation = "Update Docker Engine to 29.5.1 or later, unless the package of your distribution has the fix: https://docs.docker.com/engine/install/"

// olderThanSafeCopy reports whether the Engine version, which ParseVersion
// takes, is older than safeCopyVersion.
func olderThanSafeCopy(version string) bool {
	var v [3]int
	_, _ = fmt.Sscanf(version, "%d.%d.%d", &v[0], &v[1], &v[2])
	return slices.Compare(v[:], safeCopyVersion[:]) < 0
}

// dockerCLIRemediation is shown for a docker CLI older than MinDockerMajor.
const dockerCLIRemediation = "Install the docker CLI of the Engine's release (the docker-ce-cli package): https://docs.docker.com/engine/install/"

// checkCLIVersion returns an error if the version of the docker CLI is
// below MinDockerMajor: the CLI parses the gw-priority of sind's network
// endpoints itself, and an older one refuses every node at docker create
// even when the Engine is new enough. That is Engine 28.x: Engine 29
// refuses the API versions of a CLI before 25.0 by default. A CLI before
// 24.0, whose docker info has no version (docker.OldClientVersion),
// fails too. A version that does not parse, or a docker info without
// ClientInfo, passes.
func checkCLIVersion(version string) error {
	if CLITooOld(version) {
		return fmt.Errorf("docker CLI %s (requires >= %d.0)", version, MinDockerMajor)
	}
	return nil
}

// CLITooOld reports whether the version of the docker CLI, as
// docker.DaemonInfo's ClientVersion has it, is below MinDockerMajor (see
// checkCLIVersion).
func CLITooOld(version string) bool {
	if version == docker.OldClientVersion {
		return true
	}
	major, _, err := ParseVersion(version)
	return err == nil && major < MinDockerMajor
}

// MinInotifyInstances is the fs.inotify.max_user_instances that 10 or
// more nodes on the host need, in one cluster or in several. The systemd
// and journald of every node take inotify instances of the host's root
// user, and the kernel's default of 128 runs out first.
const MinInotifyInstances = 1024

// InotifyNodes is the number of nodes on the host from which the kernel's
// default of fs.inotify.max_user_instances can run out.
const InotifyNodes = 10

// inotifyInstancesPath is where the kernel exposes
// fs.inotify.max_user_instances.
const inotifyInstancesPath = "/proc/sys/fs/inotify/max_user_instances"

// InotifyInstances reads fs.inotify.max_user_instances from fs. ok is false
// when it cannot be read or parsed.
func InotifyInstances(fs afero.Fs) (n int, ok bool) {
	data, err := afero.ReadFile(fs, inotifyInstancesPath)
	if err != nil {
		return 0, false
	}
	n, err = strconv.Atoi(strings.TrimSpace(string(data)))
	return n, err == nil
}

// CgroupRoot is where the unified cgroup2 hierarchy that sind needs is
// mounted. A systemd host in hybrid mode mounts cgroup2 elsewhere
// (/sys/fs/cgroup/unified) and runs containers on cgroup v1.
const CgroupRoot = "/sys/fs/cgroup"

// CgroupInfo reads /proc/mounts from fs. hasV2 reports whether cgroup2 is
// mounted at CgroupRoot, the unified hierarchy, and hasNsdelegate whether
// that mount has the nsdelegate option. mountPath is CgroupRoot then, or
// where else cgroup2 is mounted (a hybrid host), or empty.
func CgroupInfo(fs afero.Fs) (mountPath string, hasV2, hasNsdelegate bool) {
	data, err := afero.ReadFile(fs, "/proc/mounts")
	if err != nil {
		return "", false, false
	}
	return parseCgroupInfo(string(data))
}

// parseCgroupInfo extracts cgroup2 info from mount table content.
func parseCgroupInfo(mounts string) (mountPath string, hasV2, hasNsdelegate bool) {
	for _, line := range strings.Split(mounts, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[2] != "cgroup2" {
			continue
		}
		if fields[1] == CgroupRoot {
			return CgroupRoot, true, slices.Contains(strings.Split(fields[3], ","), "nsdelegate")
		}
		if mountPath == "" {
			mountPath = fields[1]
		}
	}
	return mountPath, false, false
}

// ProbeCgroupInfo is CgroupInfo for the kernel the Docker daemon runs on,
// wherever that is: it reads the mount table in a throwaway container of
// image, without a network and with cat as the entrypoint, as a custom
// node image may set one. On a cgroup v2 daemon a container has cgroup2
// mounted at CgroupRoot, and the kernel shows nsdelegate, an option of the
// whole cgroup2 hierarchy, in every cgroup2 mount, in a container's cgroup
// namespace too. docker run pulls image if the daemon does not have it.
//
// Docker mounts a cgroup filesystem in every container, so a mount table
// without one is output docker run lost, as it can for a container that
// exits at once on a busy daemon, and not a verdict: the probe runs again,
// up to probeAttempts times, and then fails.
func ProbeCgroupInfo(ctx context.Context, client *docker.Client, image string) (mountPath string, hasV2, hasNsdelegate bool, err error) {
	for range probeAttempts {
		mounts, err := client.RunEphemeralWith(ctx, []string{"--network", "none", "--entrypoint", "cat"}, image, "/proc/self/mounts")
		if err != nil {
			return "", false, false, fmt.Errorf("reading the mount table in a container of %s: %w", image, err)
		}
		if hasCgroupMount(mounts) {
			mountPath, hasV2, hasNsdelegate = parseCgroupInfo(mounts)
			return mountPath, hasV2, hasNsdelegate, nil
		}
	}
	return "", false, false, fmt.Errorf("reading the mount table in a container of %s: docker run showed no cgroup mount in %d attempts", image, probeAttempts)
}

// probeAttempts is how often ProbeCgroupInfo runs its container for a
// mount table with a cgroup filesystem in it.
const probeAttempts = 3

// hasCgroupMount reports whether the mount table mounts lists a cgroup or
// cgroup2 filesystem.
func hasCgroupMount(mounts string) bool {
	for line := range strings.Lines(mounts) {
		if fields := strings.Fields(line); len(fields) >= 3 && (fields[2] == "cgroup" || fields[2] == "cgroup2") {
			return true
		}
	}
	return false
}

// NsdelegateRemediation returns the commands that remount cgroup2 at
// mountPath with nsdelegate on the Docker host, and keep the option across
// reboots there.
func NsdelegateRemediation(mountPath string) string {
	return "Enable nsdelegate on the Docker host temporarily:\n" +
		"\n" +
		"sudo mount -o remount,nsdelegate " + mountPath + "\n" +
		"\n" +
		"Enable nsdelegate on boot (systemd):\n" +
		"\n" +
		"sudo mkdir -p /etc/systemd/system/sys-fs-cgroup.mount.d\n" +
		`echo -e '[Mount]\nOptions=nsdelegate' \` + "\n" +
		"  | sudo tee /etc/systemd/system/sys-fs-cgroup.mount.d/nsdelegate.conf\n" +
		"sudo systemctl daemon-reload"
}
