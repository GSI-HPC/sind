// SPDX-License-Identifier: LGPL-3.0-or-later

// Package docker provides a thin abstraction over the Docker CLI.
package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"github.com/GSI-HPC/go-clikit/progress"
	"github.com/GSI-HPC/sind/internal/detach"
	"github.com/GSI-HPC/sind/internal/execopt"
	"github.com/GSI-HPC/sind/pkg/cmdexec"
	sindlog "github.com/GSI-HPC/sind/pkg/log"
)

// ContainerID is a Docker container identifier (64 hex characters).
type ContainerID string

// ContainerName is a human-readable Docker container name.
type ContainerName string

// NetworkID is a Docker network identifier.
type NetworkID string

// NetworkName is a human-readable Docker network name.
type NetworkName string

// VolumeName is a human-readable Docker volume name.
type VolumeName string

// Labels is a set of key-value metadata pairs applied to Docker resources.
type Labels map[string]string

// MaxConcurrentCalls is the number of docker commands a Client from
// NewClient runs at once; further calls wait for one to finish. Creating a
// cluster probes every node in its own goroutine, so without a bound a
// large cluster forks hundreds of docker processes that compete with the
// booting nodes for the daemon. Long-lived streams (Executor.Start, such as
// docker events) do not count. No call waits for another while it runs, so
// the bound cannot deadlock.
const MaxConcurrentCalls = 16

// Client provides operations against the Docker CLI. Make one with
// NewClient. A Client literal with only Executor set runs "docker", without
// the bound of MaxConcurrentCalls.
type Client struct {
	Executor cmdexec.Executor

	// command is the docker executable (WithCommand); empty is "docker".
	command string
	// slots bounds the docker commands that run at once (see
	// MaxConcurrentCalls). A Client not made by NewClient has none and
	// runs them unbounded.
	slots chan struct{}
}

// ClientOption sets an option of a Client that NewClient makes.
type ClientOption func(*Client)

// WithCommand makes the Client run the docker CLI at path, or found by
// that name in PATH, instead of "docker", for its commands and its streams
// (Start).
func WithCommand(path string) ClientOption {
	return func(c *Client) { c.command = path }
}

// NewClient returns a Client that runs docker commands through the given
// executor, at most MaxConcurrentCalls at once.
func NewClient(executor cmdexec.Executor, opts ...ClientOption) *Client {
	c := &Client{Executor: executor, slots: make(chan struct{}, MaxConcurrentCalls)}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Command returns the docker executable the Client runs.
func (c *Client) Command() string {
	if c.command == "" {
		return "docker"
	}
	return c.command
}

// Start starts the long-lived docker command args, such as docker events,
// through the Client's executor (cmdexec.Executor.Start). Streams do not
// count towards MaxConcurrentCalls. A docker CLI that is missing is an
// *UnreachableError; a daemon that cannot be reached shows only in the
// error of the process's Close, which the caller classifies
// (ClassifyUnreachable).
func (c *Client) Start(ctx context.Context, args ...string) (*cmdexec.Process, error) {
	proc, err := c.Executor.Start(ctx, c.Command(), args...)
	if err != nil {
		return nil, ClassifyUnreachable(err)
	}
	return proc, nil
}

// acquire takes a slot for a docker command and returns the function that
// gives it back. It waits while all slots are taken, until one is free or
// ctx ends. A free slot is taken even when ctx has ended, so that a
// command run with an ended context fails as the executor reports it.
func (c *Client) acquire(ctx context.Context) (release func(), err error) {
	if c.slots == nil {
		return func() {}, nil
	}
	release = func() { <-c.slots }
	select {
	case c.slots <- struct{}{}:
		return release, nil
	default:
	}
	select {
	case c.slots <- struct{}{}:
		return release, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Client) run(ctx context.Context, args ...string) (string, string, error) {
	return c.call(ctx, args, func(ctx context.Context) (string, string, error) {
		return c.Executor.Run(ctx, c.Command(), args...)
	})
}

// outputToEnd is output for a command that creates something: once it runs,
// the end of ctx kills it only after detach.LingerTime, so that a rollback
// finds what it created. A command that still waits for a slot ends with ctx.
func (c *Client) outputToEnd(ctx context.Context, args ...string) (string, error) {
	stdout, _, err := c.call(ctx, args, func(ctx context.Context) (string, string, error) {
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		ctx, cancel := detach.Linger(ctx)
		defer cancel()
		return c.Executor.Run(ctx, c.Command(), args...)
	})
	if err != nil {
		return "", err
	}
	return stdout, nil
}

// do runs a docker command for its effect alone.
func (c *Client) do(ctx context.Context, args ...string) error {
	_, _, err := c.run(ctx, args...)
	return err
}

func (c *Client) runWithStdin(ctx context.Context, stdin io.Reader, args ...string) (string, string, error) {
	return c.call(ctx, args, func(ctx context.Context) (string, string, error) {
		return c.Executor.RunWithStdin(ctx, stdin, c.Command(), args...)
	})
}

// call runs the docker command args with exec once it has a slot, and
// reports it as a hidden progress call named after it (see callName),
// which a display draws only when it takes a second or longer: queued
// while it waits for the slot, running from when it has one, and ended
// with the command's exit code when docker exited with an error. Lines of
// the command's output reach the display through the executor (see
// cmdexec.OSExecutor), as the context passed to exec carries the call:
// those of its standard error, and of its standard output only for docker
// pull, which writes its status there. Every other command writes data
// there, a container's ID, a name or the JSON of inspect, which is no line
// for a row that shows what a pull does (execopt.WithStdoutAsData).
//
// Every docker command, with stdin or without, is logged at LevelTrace
// before it runs.
func (c *Client) call(ctx context.Context, args []string, exec func(context.Context) (string, string, error)) (string, string, error) {
	sindlog.From(ctx).Log(ctx, sindlog.LevelTrace, "docker", "cmd", strings.Join(args, " "))
	name := callName(args)
	ctx, span := progress.Start(ctx, progress.KindCall, name, progress.Queued(), progress.Flagged(progress.FlagHidden))
	release, err := c.acquire(ctx)
	if err != nil {
		span.End(err)
		return "", "", err
	}
	defer release()
	span.Run()
	runCtx := ctx
	if name != "docker pull" && name != "docker image pull" {
		runCtx = execopt.WithStdoutAsData(ctx)
	}
	stdout, stderr, err := exec(runCtx)
	// A docker that the end of ctx killed can say that it could not reach
	// the daemon ("error during connect: ... context canceled").
	if ctx.Err() == nil {
		err = ClassifyUnreachable(err)
	}
	var end []progress.Option
	if exitErr, ok := errors.AsType[*cmdexec.ExitError](err); ok {
		end = append(end, progress.Exit(exitErr.ExitCode()))
	}
	span.End(err, end...)
	return stdout, stderr, err
}

// callName names the progress call of the docker command args by what it
// does, never by what it does it to: docker and the subcommand, with the
// verb of a management command, as "docker network create"; no container
// name, path or script.
func callName(args []string) string {
	if len(args) == 0 {
		return "docker"
	}
	name := "docker " + args[0]
	if managementCommands[args[0]] && len(args) > 1 && !strings.HasPrefix(args[1], "-") {
		name += " " + args[1]
	}
	return name
}

// managementCommands are the docker subcommands whose next word is the
// verb, as in docker network create.
var managementCommands = map[string]bool{
	"container": true,
	"context":   true,
	"image":     true,
	"network":   true,
	"plugin":    true,
	"system":    true,
	"volume":    true,
}

// SortedLabelFlags returns --label k=v flag pairs in sorted key order.
// Returns nil when labels is nil or empty.
func SortedLabelFlags(labels Labels) []string {
	if len(labels) == 0 {
		return nil
	}
	args := make([]string, 0, len(labels)*2)
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		args = append(args, "--label", k+"="+labels[k])
	}
	return args
}

// labels runs an inspect command that prints a resource's labels as JSON
// and reports them, and whether the resource exists.
func (c *Client) labels(ctx context.Context, args ...string) (Labels, bool, error) {
	stdout, _, err := c.run(ctx, args...)
	if err != nil {
		if IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	var labels Labels
	if out := strings.TrimSpace(stdout); out != "" {
		if err := json.Unmarshal([]byte(out), &labels); err != nil {
			return nil, false, fmt.Errorf("parsing labels: %w", err)
		}
	}
	return labels, true, nil
}

// listJSON runs a docker list command (ps, network ls, volume ls) with
// --format json and the filters as --filter flags, and decodes its output,
// one JSON object per line, to T. what names the command in the error.
func listJSON[T any](ctx context.Context, c *Client, what string, filters []string, args ...string) ([]T, error) {
	args = append(args, "--format", "json")
	for _, f := range filters {
		args = append(args, "--filter", f)
	}
	stdout, _, err := c.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	var entries []T
	for dec := json.NewDecoder(strings.NewReader(stdout)); dec.More(); {
		var e T
		if err := dec.Decode(&e); err != nil {
			return nil, fmt.Errorf("parsing %s output: %w", what, err)
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// lsEntry maps the docker network ls and docker volume ls --format json output.
type lsEntry struct {
	Name   string `json:"Name"`
	Driver string `json:"Driver"`
	Labels string `json:"Labels"`
}

// exists runs an inspect-style command and returns true if the resource exists.
// Docker inspect commands exit with code 1 for missing resources; other errors
// are propagated.
func (c *Client) exists(ctx context.Context, args ...string) (bool, error) {
	_, _, err := c.run(ctx, args...)
	if err != nil {
		if IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// IgnoreNotFound returns err, or nil when IsNotFound reports it: for a
// remove that counts a missing resource as removed.
func IgnoreNotFound(err error) error {
	if IsNotFound(err) {
		return nil
	}
	return err
}

// IfExists returns v and err, or v's zero value and nil when IsNotFound
// reports err: for an inspect that counts a missing resource as none.
func IfExists[T any](v T, err error) (T, error) {
	if IsNotFound(err) {
		var zero T
		return zero, nil
	}
	return v, err
}

// IsNotFound reports whether err is a docker CLI "resource not found" error
// rather than a genuine failure. Callers that want the info from a single
// inspect or rm call can use this to distinguish missing resources without
// issuing a second existence probe.
//
// Docker exits 1 for many failures, so the exit code alone is not enough: a
// volume that is still in use exits 1 too, and so does the CLI when it
// cannot reach the daemon ("... connect: no such file or directory"). The
// error has to be an *cmdexec.ExitError whose stderr names a missing
// resource in one of the forms the docker CLI and daemon use:
// "No such container: x", "No such image: x", "error: no such object: x",
// "get x: no such volume", "No such network: x" or "network x not found".
func IsNotFound(err error) bool {
	exitErr, ok := errors.AsType[*cmdexec.ExitError](err)
	return ok && exitErr.ExitCode() == 1 && notFound.MatchString(strings.ToLower(exitErr.Stderr))
}

// ErrUnreachable is matched (errors.Is) by the error of a docker command
// that could not reach the Docker daemon: the docker CLI is not installed,
// or the daemon is not running or refuses the user. Every Client call
// returns such a failure as an *UnreachableError.
var ErrUnreachable = errors.New("docker is not reachable")

// DoctorHint ends an error whose fix `sind doctor` prints.
const DoctorHint = "; run `sind doctor` for the fix"

// UnreachableError is the error of a docker command that could not reach
// the Docker daemon. Its message is the same whatever the command, says
// why in docker's own words, and points to `sind doctor`, which names the
// fix; it leaves out the exit status. It matches ErrUnreachable and
// unwraps to the command's error, an *exec.Error for a missing CLI or an
// *cmdexec.ExitError, or, from Info, to a plain error with the entry of
// docker info's ServerErrors that says so.
type UnreachableError struct {
	Err    error
	Reason string // why, such as "docker CLI not found in PATH"
}

// Error returns the reason with the pointer to `sind doctor`.
func (e *UnreachableError) Error() string {
	return "Docker is not reachable: " + e.Reason + DoctorHint
}

// Is reports whether target is ErrUnreachable.
func (e *UnreachableError) Is(target error) bool { return target == ErrUnreachable }

// Unwrap returns the command's error.
func (e *UnreachableError) Unwrap() error { return e.Err }

// unreachable matches, lowercased, the lines of docker CLI errors that say
// it could not reach the daemon: one that does not run or listen where the
// CLI looks ("Cannot connect to the Docker daemon at …", or "failed to
// connect to the docker API at …" from Docker 29.0), one that refuses the
// user ("permission denied while trying to connect to the Docker daemon
// socket", or "… the docker API"), and an endpoint the CLI cannot dial
// ("error during connect: …").
var unreachable = regexp.MustCompile(`^(docker: )?(cannot connect to the docker daemon|failed to connect to the docker api|permission denied while trying to connect to the docker|error during connect)`)

// ClassifyUnreachable returns err as an *UnreachableError when it says the
// docker CLI is missing or could not reach the daemon, and unchanged
// otherwise. Every Client call classifies its error with it; the callers
// of Client.Start call it themselves for the error of the stream's
// cmdexec.Process.Close, which reports how docker ended.
func ClassifyUnreachable(err error) error {
	if errors.Is(err, exec.ErrNotFound) {
		return &UnreachableError{Err: err, Reason: "docker CLI not found in PATH"}
	}
	exitErr, ok := errors.AsType[*cmdexec.ExitError](err)
	if !ok {
		return err
	}
	if reason, ok := unreachableReason(exitErr.Stderr); ok {
		return &UnreachableError{Err: err, Reason: reason}
	}
	return err
}

// unreachableReason returns the first line of msg that says the docker CLI
// could not reach the daemon, without docker's "docker: " prefix, and
// whether there is one.
func unreachableReason(msg string) (string, bool) {
	for line := range strings.SplitSeq(msg, "\n") {
		line = strings.TrimSpace(line)
		if unreachable.MatchString(strings.ToLower(line)) {
			return strings.TrimPrefix(line, "docker: "), true
		}
	}
	return "", false
}

// IsAlreadyExists reports whether err is docker's error for a network name
// that another network has: docker network create exits 1 with "network
// with name x already exists". Like IsNotFound, it needs the
// *cmdexec.ExitError and its stderr, so that a daemon that cannot be
// reached does not count.
func IsAlreadyExists(err error) bool {
	exitErr, ok := errors.AsType[*cmdexec.ExitError](err)
	return ok && exitErr.ExitCode() == 1 && strings.Contains(strings.ToLower(exitErr.Stderr), "already exists")
}

// IsFileNotFound reports whether err is docker cp's error for a path that
// a container does not have: "Could not find the file /x in container y"
// from the daemon, or "No such container:path: y:/x" from a docker CLI
// before v25, which IsNotFound counts as a missing container too.
func IsFileNotFound(err error) bool {
	exitErr, ok := errors.AsType[*cmdexec.ExitError](err)
	if !ok || exitErr.ExitCode() != 1 {
		return false
	}
	msg := strings.ToLower(exitErr.Stderr)
	return strings.Contains(msg, "could not find the file") || strings.Contains(msg, "no such container:path")
}

// IsNotRunning reports whether err is the docker CLI's error for a
// command that needs a running container, such as docker kill, on one that
// does not run: "container x is not running". It takes the
// *cmdexec.ExitError and its stderr, as IsNotFound does.
func IsNotRunning(err error) bool {
	exitErr, ok := errors.AsType[*cmdexec.ExitError](err)
	return ok && exitErr.ExitCode() == 1 && notRunning.MatchString(strings.ToLower(exitErr.Stderr))
}

// notRunning matches docker's message for a container that does not run,
// lowercased.
var notRunning = regexp.MustCompile(`\bcontainer \S+ is not running\b`)

// notFound matches docker's messages for a missing resource, lowercased.
var notFound = regexp.MustCompile(`no such (container|image|object|volume|network)|\bnetwork \S+ not found\b`)
