// SPDX-License-Identifier: LGPL-3.0-or-later

package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/pkg/cmdexec"
	sindlog "github.com/GSI-HPC/sind/pkg/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// exitError returns the error the real executor gives for a command that
// exited with code and wrote stderr.
func exitError(t *testing.T, code int, stderr string) error {
	t.Helper()
	err := exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	return cmdexec.WrapExitError(exitErr, stderr)
}

func TestIsNotFound_DockerMessages(t *testing.T) {
	for _, stderr := range []string{
		"Error response from daemon: No such container: sind-dev-controller\n",
		"Error: No such container: sind-dev-controller\n",
		"Error response from daemon: No such image: example:latest\n",
		"error: no such object: sind-dns\n",
		"Error response from daemon: get sind-dev-config: no such volume\n",
		"Error: No such volume: sind-dev-config\n",
		"Error response from daemon: network sind-dev-net not found\n",
		"Error: No such network: sind-dev-net\n",
	} {
		t.Run(stderr, func(t *testing.T) {
			err := exitError(t, 1, stderr)
			assert.True(t, IsNotFound(err))
			assert.True(t, IsNotFound(fmt.Errorf("inspect: %w", err)))
		})
	}
}

func TestIsNotFound_OtherExit1(t *testing.T) {
	// docker exits 1 for failures other than a missing resource; reading
	// them as not found would leak the resource.
	for _, stderr := range []string{
		"Error response from daemon: remove sind-dev-config: volume is in use - [abc123]\n",
		"Error response from daemon: error while removing network: network sind-dev-net has active endpoints\n",
		// The CLI itself, when it cannot reach the daemon.
		"failed to connect to the docker API at unix:///var/run/docker.sock; check if the path is correct and if the daemon is running: dial unix /var/run/docker.sock: connect: no such file or directory\n",
		"context \"nope\": context not found: open /root/.docker/contexts/meta/abc/meta.json: no such file or directory\n",
		"open /nonexistent/ca.pem: no such file or directory\n",
		"",
	} {
		t.Run(stderr, func(t *testing.T) {
			assert.False(t, IsNotFound(exitError(t, 1, stderr)))
		})
	}
}

func TestIsNotRunning(t *testing.T) {
	for _, stderr := range []string{
		"Error response from daemon: Cannot kill container: sind-dev-worker-0: Container abc is not running\n",
		"Error response from daemon: cannot kill container: sind-dev-worker-0: container abc is not running\n",
	} {
		err := exitError(t, 1, stderr)
		assert.True(t, IsNotRunning(err), stderr)
		assert.True(t, IsNotRunning(fmt.Errorf("kill: %w", err)), stderr)
	}
	assert.False(t, IsNotRunning(exitError(t, 1, "failed to connect to the docker API at unix:///var/run/docker.sock; check if the path is correct and if the daemon is running\n")))
	assert.False(t, IsNotRunning(exitError(t, 2, "Error response from daemon: container abc is not running\n")))
	assert.False(t, IsNotRunning(nil))
}

func TestIsNotFound_OtherExitCode(t *testing.T) {
	assert.False(t, IsNotFound(exitError(t, 2, "Error: No such container: x\n")))
}

func TestIsNotFound_BareExitError(t *testing.T) {
	// Without stderr there is nothing to tell a missing resource by.
	assert.False(t, IsNotFound(&exec.ExitError{ProcessState: exitCode1(t)}))
}

func TestIsNotFound_Nil(t *testing.T) {
	assert.False(t, IsNotFound(nil))
}

func TestIsNotFound_OtherError(t *testing.T) {
	assert.False(t, IsNotFound(fmt.Errorf("connection refused")))
}

func TestIgnoreNotFound(t *testing.T) {
	other := errors.New("boom")
	assert.NoError(t, IgnoreNotFound(exitError(t, 1, "Error: No such container: x\n")))
	assert.Equal(t, other, IgnoreNotFound(other))
}

func TestIfExists(t *testing.T) {
	v, err := IfExists(&ContainerInfo{}, exitError(t, 1, "Error: No such container: x\n"))
	assert.NoError(t, err)
	assert.Nil(t, v)
	n, err := IfExists(1, nil)
	assert.NoError(t, err)
	assert.Equal(t, 1, n)
}

func TestIsFileNotFound(t *testing.T) {
	for _, stderr := range []string{
		"Error response from daemon: Could not find the file /Corefile in container sind-dns\n",
		"Error: No such container:path: sind-dns:/Corefile\n",
	} {
		err := exitError(t, 1, stderr)
		assert.True(t, IsFileNotFound(err), stderr)
		assert.True(t, IsFileNotFound(fmt.Errorf("cp: %w", err)), stderr)
	}
	for name, err := range map[string]error{
		"nil":               nil,
		"plain error":       fmt.Errorf("could not find the file"),
		"missing container": exitError(t, 1, "Error response from daemon: No such container: sind-dns\n"),
		"other exit code":   exitError(t, 2, "Error response from daemon: Could not find the file /x in container y\n"),
	} {
		assert.False(t, IsFileNotFound(err), name)
	}
}

func TestIsAlreadyExists(t *testing.T) {
	err := exitError(t, 1, "Error response from daemon: network with name sind-lock already exists\n")
	assert.True(t, IsAlreadyExists(err))
	assert.True(t, IsAlreadyExists(fmt.Errorf("create: %w", err)))
}

func TestIsAlreadyExists_Other(t *testing.T) {
	for name, err := range map[string]error{
		"nil":             nil,
		"plain error":     fmt.Errorf("already exists"),
		"other exit 1":    exitError(t, 1, "Error response from daemon: No such network: sind-lock\n"),
		"other exit code": exitError(t, 2, "network with name sind-lock already exists\n"),
		"no daemon":       exitError(t, 1, "failed to connect to the docker API at unix:///var/run/docker.sock\n"),
	} {
		t.Run(name, func(t *testing.T) {
			assert.False(t, IsAlreadyExists(err))
		})
	}
}

func TestComposeLabels(t *testing.T) {
	labels := ComposeLabels("myproject", "web", 2)

	assert.Equal(t, "myproject", labels[ComposeProjectLabel])
	assert.Equal(t, "web", labels[ComposeServiceLabel])
	assert.Equal(t, "2", labels[ComposeContainerNumberLabel])
	assert.Equal(t, "False", labels[ComposeOneoffLabel])
	assert.Equal(t, "", labels[ComposeConfigHashLabel])
	assert.Equal(t, "", labels[ComposeConfigFilesLabel])
	assert.Len(t, labels, 6)
}

func TestSortedLabelFlags_Nil(t *testing.T) {
	assert.Nil(t, SortedLabelFlags(nil))
}

func TestSortedLabelFlags_Empty(t *testing.T) {
	assert.Nil(t, SortedLabelFlags(Labels{}))
}

func TestSortedLabelFlags_Sorted(t *testing.T) {
	labels := Labels{
		"z.label": "last",
		"a.label": "first",
	}
	result := SortedLabelFlags(labels)
	assert.Equal(t, []string{
		"--label", "a.label=first",
		"--label", "z.label=last",
	}, result)
}

// blockingExecutor runs every command until release is closed and records
// how many ran at once.
type blockingExecutor struct {
	mock.Executor
	release chan struct{}
	started chan struct{}

	mu      sync.Mutex
	running int
	peak    int
}

func newBlockingExecutor() *blockingExecutor {
	return &blockingExecutor{release: make(chan struct{}), started: make(chan struct{}, 4*MaxConcurrentCalls)}
}

func (e *blockingExecutor) block() {
	e.mu.Lock()
	e.running++
	e.peak = max(e.peak, e.running)
	e.mu.Unlock()
	e.started <- struct{}{}
	<-e.release
	e.mu.Lock()
	e.running--
	e.mu.Unlock()
}

func (e *blockingExecutor) Run(context.Context, string, ...string) (string, string, error) {
	e.block()
	return "", "", nil
}

func (e *blockingExecutor) RunWithStdin(context.Context, io.Reader, string, ...string) (string, string, error) {
	e.block()
	return "", "", nil
}

func TestClient_BoundsConcurrentCalls(t *testing.T) {
	e := newBlockingExecutor()
	c := NewClient(e)

	var wg sync.WaitGroup
	for i := range 2 * MaxConcurrentCalls {
		wg.Go(func() {
			if i%2 == 0 {
				_, _, _ = c.run(t.Context(), "version")
			} else {
				_, _, _ = c.runWithStdin(t.Context(), strings.NewReader("x"), "cp", "-", "c:/")
			}
		})
	}
	for range MaxConcurrentCalls {
		<-e.started
	}
	// Give the other calls time to queue for a slot.
	time.Sleep(50 * time.Millisecond)
	select {
	case <-e.started:
		t.Fatal("more than MaxConcurrentCalls docker commands started")
	default:
	}
	close(e.release)
	wg.Wait()
	assert.Equal(t, MaxConcurrentCalls, e.peak)
}

func TestClient_WaitingCallEndsWithContext(t *testing.T) {
	e := newBlockingExecutor()
	c := NewClient(e)
	var wg sync.WaitGroup
	for range MaxConcurrentCalls {
		wg.Go(func() { _, _, _ = c.run(t.Context(), "version") })
	}
	for range MaxConcurrentCalls {
		<-e.started
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := c.run(ctx, "version")
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = c.runWithStdin(ctx, strings.NewReader("x"), "cp", "-", "c:/")
	require.ErrorIs(t, err, context.Canceled)

	close(e.release)
	wg.Wait()
}

func TestClient_EndedContextTakesFreeSlot(t *testing.T) {
	// With a slot free, the command reaches the executor, as it did
	// before the bound; this one answers it although its context ended.
	m := mock.Executor{IgnoreContext: true}
	m.AddResult("27.0.0\n", "", nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	v, _, err := NewClient(&m).run(ctx, "version")
	require.NoError(t, err)
	assert.Equal(t, "27.0.0\n", v)
}

func TestClient_WithoutNewClientIsUnbounded(t *testing.T) {
	e := newBlockingExecutor()
	c := &Client{Executor: e}
	var wg sync.WaitGroup
	for range MaxConcurrentCalls + 1 {
		wg.Go(func() { _, _, _ = c.run(t.Context(), "version") })
	}
	for range MaxConcurrentCalls + 1 {
		<-e.started
	}
	close(e.release)
	wg.Wait()
	assert.Equal(t, MaxConcurrentCalls+1, e.peak)
}

// TestCommands checks the methods that run one docker command for its
// effect: the arguments they pass, and that they return docker's error.
func TestCommands(t *testing.T) {
	const n, net = testContainerName, testNetworkName
	tests := []struct {
		call func(context.Context, *Client) error
		args []string
	}{
		{func(ctx context.Context, c *Client) error { return c.StartContainer(ctx, n) }, []string{"start", string(n)}},
		{func(ctx context.Context, c *Client) error { return c.StopContainer(ctx, n) }, []string{"stop", string(n)}},
		{func(ctx context.Context, c *Client) error { return c.RemoveContainer(ctx, n) }, []string{"rm", "-f", "-v", string(n)}},
		{func(ctx context.Context, c *Client) error { return c.PauseContainer(ctx, n) }, []string{"pause", string(n)}},
		{func(ctx context.Context, c *Client) error { return c.UnpauseContainer(ctx, n) }, []string{"unpause", string(n)}},
		{func(ctx context.Context, c *Client) error { return c.KillContainer(ctx, n) }, []string{"kill", string(n)}},
		{func(ctx context.Context, c *Client) error { return c.SignalContainer(ctx, n, "HUP") }, []string{"kill", "-s", "HUP", string(n)}},
		{func(ctx context.Context, c *Client) error { return c.RemoveNetwork(ctx, net) }, []string{"network", "rm", string(net)}},
		{func(ctx context.Context, c *Client) error { return c.RemoveNetworkByID(ctx, "net-id") }, []string{"network", "rm", "net-id"}},
		{func(ctx context.Context, c *Client) error { return c.ConnectNetwork(ctx, net, n) }, []string{"network", "connect", string(net), string(n)}},
		{func(ctx context.Context, c *Client) error { return c.DisconnectNetwork(ctx, net, n) }, []string{"network", "disconnect", string(net), string(n)}},
		{func(ctx context.Context, c *Client) error { return c.RemoveVolume(ctx, testVolumeName) }, []string{"volume", "rm", string(testVolumeName)}},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			var m mock.Executor
			m.AddResult("", "", nil)
			m.AddResult("", "Error response from daemon: failed\n", errors.New("exit status 1"))
			c := NewClient(&m)
			require.NoError(t, tt.call(t.Context(), c))
			assert.Equal(t, tt.args, m.Calls[0].Args)
			assert.Error(t, tt.call(t.Context(), c))
		})
	}
}

// TestClient_Unreachable checks that a call whose docker CLI is missing or
// cannot reach the daemon fails with an *UnreachableError, whose message
// leaves out the exit status and the command, and which still unwraps to
// the command's error.
func TestClient_Unreachable(t *testing.T) {
	for _, tt := range []struct {
		name, stderr, want string
	}{
		{"daemon down", "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?\n",
			"Docker is not reachable: Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?; run `sind doctor` for the fix"},
		{"docker run prefix", "docker: Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?\n\nRun 'docker run --help' for more information\n",
			"Docker is not reachable: Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?; run `sind doctor` for the fix"},
		{"docker API", "failed to connect to the docker API at unix:///var/run/docker.sock; check if the path is correct and if the daemon is running: dial unix /var/run/docker.sock: connect: no such file or directory\n",
			"Docker is not reachable: failed to connect to the docker API at unix:///var/run/docker.sock; check if the path is correct and if the daemon is running: dial unix /var/run/docker.sock: connect: no such file or directory; run `sind doctor` for the fix"},
		{"permission", "permission denied while trying to connect to the Docker daemon socket at unix:///var/run/docker.sock: dial unix /var/run/docker.sock: connect: permission denied\n",
			"Docker is not reachable: permission denied while trying to connect to the Docker daemon socket at unix:///var/run/docker.sock: dial unix /var/run/docker.sock: connect: permission denied; run `sind doctor` for the fix"},
		{"error during connect", "error during connect: Get \"http://h:2375/v1.47/info\": dial tcp: lookup h: no such host\n",
			"Docker is not reachable: error during connect: Get \"http://h:2375/v1.47/info\": dial tcp: lookup h: no such host; run `sind doctor` for the fix"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var m mock.Executor
			m.AddResult("", tt.stderr, exitError(t, 1, tt.stderr))
			_, err := NewClient(&m).ListContainers(t.Context())
			require.ErrorIs(t, err, ErrUnreachable)
			assert.EqualError(t, err, tt.want)
			_, ok := errors.AsType[*cmdexec.ExitError](err)
			assert.True(t, ok)
			assert.False(t, IsNotFound(err))
		})
	}
}

func TestClient_DockerMissing(t *testing.T) {
	var m mock.Executor
	missing := &exec.Error{Name: "docker", Err: exec.ErrNotFound}
	m.AddResult("", "", missing)
	err := NewClient(&m).do(t.Context(), "info")
	require.ErrorIs(t, err, ErrUnreachable)
	require.ErrorIs(t, err, exec.ErrNotFound)
	assert.EqualError(t, err, "Docker is not reachable: docker CLI not found in PATH; run `sind doctor` for the fix")
}

// TestClient_OtherErrorsReachable checks that failures that do not say the
// daemon is unreachable keep their error, even when a container's output
// mentions the daemon.
func TestClient_OtherErrorsReachable(t *testing.T) {
	for _, stderr := range []string{
		"Error response from daemon: No such container: sind-dev-controller\n",
		"some tool: Cannot connect to the Docker daemon\n",
		"",
	} {
		var m mock.Executor
		m.AddResult("", stderr, exitError(t, 1, stderr))
		err := NewClient(&m).do(t.Context(), "inspect", "x")
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrUnreachable)
	}
	var m mock.Executor
	m.AddResult("", "", context.Canceled)
	assert.NotErrorIs(t, NewClient(&m).do(t.Context(), "info"), ErrUnreachable)
}

func TestClient_TracesEveryCommand(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: sindlog.LevelTrace}))
	ctx := sindlog.With(t.Context(), logger)
	var m mock.Executor
	m.AddResult("", "", nil)
	m.AddResult("", "", nil)
	c := NewClient(&m)

	require.NoError(t, c.StopContainer(ctx, testContainerName))
	require.NoError(t, c.ExecWithStdin(ctx, testContainerName, strings.NewReader("x"), "cat"))

	assert.Equal(t, 1, strings.Count(buf.String(), `cmd="stop `+string(testContainerName)+`"`), buf.String())
	assert.Equal(t, 1, strings.Count(buf.String(), `cmd="exec -i `+string(testContainerName)+` cat"`), buf.String())
}

// TestNewExitErrorRecognised checks that the error of an Executor that runs
// no local process, made with cmdexec.NewExitError, is read as the docker
// CLI's: a missing resource, and a non-zero exit of the command docker exec
// ran.
func TestNewExitErrorRecognised(t *testing.T) {
	stderr := "Error response from daemon: No such container: sind-dev-controller\n"
	var m mock.Executor
	m.AddResult("", stderr, cmdexec.NewExitError(1, stderr))
	m.AddResult("inactive\n", "", cmdexec.NewExitError(3, ""))
	c := NewClient(&m)

	_, err := c.InspectContainer(t.Context(), "sind-dev-controller")
	assert.True(t, IsNotFound(err))

	stdout, err := c.ExecAllowNonZero(t.Context(), testContainerName, "systemctl", "is-active", "munge")
	require.NoError(t, err)
	assert.Equal(t, "inactive\n", stdout)
	m.AssertDone(t)
}

// TestClient_Command checks that a Client runs the docker CLI that
// WithCommand names, for its commands and its streams, and "docker" without
// it, also as a Client literal.
func TestClient_StartMissingCLI(t *testing.T) {
	m := mock.Executor{OnStart: func([]string) mock.StreamResult {
		return mock.StreamResult{Err: &exec.Error{Name: "docker", Err: exec.ErrNotFound}}
	}}
	proc, err := NewClient(&m).Start(t.Context(), "events")
	assert.Nil(t, proc)
	require.ErrorIs(t, err, ErrUnreachable)
	assert.EqualError(t, err, "Docker is not reachable: docker CLI not found in PATH"+DoctorHint)
}

func TestClient_Command(t *testing.T) {
	var m mock.Executor
	m.AddResult("27.0.0\n", "", nil)
	m.AddResult("27.0.0\n", "", nil)
	m.AddResult("27.0.0\n", "", nil)
	m.OnStart = func([]string) mock.StreamResult {
		return mock.StreamResult{Reader: io.NopCloser(strings.NewReader(""))}
	}

	custom := NewClient(&m, WithCommand("/opt/docker/bin/docker"))
	assert.Equal(t, "/opt/docker/bin/docker", custom.Command())
	_, _, err := custom.run(t.Context(), "version")
	require.NoError(t, err)
	proc, err := custom.Start(t.Context(), "events")
	require.NoError(t, err)
	require.NoError(t, proc.Close())

	for _, c := range []*Client{NewClient(&m), {Executor: &m}} {
		assert.Equal(t, "docker", c.Command())
		_, _, err := c.run(t.Context(), "version")
		require.NoError(t, err)
	}
	names := make([]string, 0, len(m.Calls))
	for _, call := range m.Calls {
		names = append(names, call.Name)
	}
	assert.Equal(t, []string{"/opt/docker/bin/docker", "/opt/docker/bin/docker", "docker", "docker"}, names,
		"version and events with WithCommand, then version twice without")
	m.AssertDone(t)
}
