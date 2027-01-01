// SPDX-License-Identifier: LGPL-3.0-or-later

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GSI-HPC/sind/internal/envvar"
	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/internal/testutil"
	"github.com/GSI-HPC/sind/pkg/docker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

// childEnv makes the test binary act as the process under test: "main" runs
// sind with the arguments it was given, and "wait" only waits for
// interrupts, which is how a rollback that ignores the context behaves.
// Started under the name "docker", the test binary is a fake docker instead:
// it records that it started, with its PID, in the file fakeDockerEnv names
// and then hangs, like a docker call still running when the user presses Ctrl-C, or
// fails at once when fakeDockerEnv is empty. fakeDockerExitEnv makes it end
// at once instead, with the exit status it names or killed by the signal
// it names (fakeDockerSignals), like a docker exec whose command failed.
// fakeDockerTermEnv names a file that the fake docker that hangs writes
// when it gets SIGTERM, and then exits 0, as docker exec -t restores the
// terminal. fakeDockerArgsEnv names a file the fake docker writes its arguments to,
// one per line, before anything else. fakeDockerPSEnv makes it answer
// `docker ps` at once, with the output it holds, and fakeDockerNoNetworksEnv
// `docker network inspect` at once, with a network not found.
// fakeDockerStdoutEnv makes it write as many bytes as it names to stdout
// and exit 0, after `docker ps`: the letter x, or NUL with
// fakeDockerBinaryEnv.
//
// Adapted from GSI-HPC/clusterctl cmd/clusterctl/signal_test.go.
const (
	childEnv          = "SIND_TEST_PROCESS"
	fakeDockerEnv     = "SIND_TEST_DOCKER_STARTED"
	fakeDockerExitEnv = "SIND_TEST_DOCKER_EXIT"
	fakeDockerArgsEnv = "SIND_TEST_DOCKER_ARGS"
	fakeDockerPSEnv   = "SIND_TEST_DOCKER_PS"

	fakeDockerTermEnv       = "SIND_TEST_DOCKER_TERM"
	fakeDockerNoNetworksEnv = "SIND_TEST_DOCKER_NO_NETWORKS"
	fakeDockerStdoutEnv     = "SIND_TEST_DOCKER_STDOUT_BYTES"
	fakeDockerBinaryEnv     = "SIND_TEST_DOCKER_STDOUT_BINARY"
)

// fakeDockerSignals are the signals fakeDockerExitEnv can name.
var fakeDockerSignals = map[string]syscall.Signal{
	"SIGHUP":  syscall.SIGHUP,
	"SIGINT":  syscall.SIGINT,
	"SIGKILL": syscall.SIGKILL,
	"SIGTERM": syscall.SIGTERM,
}

// TestMain runs the tests without the caller's sind settings, none of the
// variables of envvar.All among them: an exported SIND_REALM, as
// sind-action sets it in CI, would move every command into another realm
// than the one the tests expect, XDG_STATE_HOME would point the state
// directory at the developer's own (they get one of their own), and
// SIND_PROGRESS=plain would add progress lines to stderr. A test that needs
// one of them sets it with t.Setenv.
//
// Adapted from GSI-HPC/clusterctl internal/cli/main_test.go.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "docker" {
		fakeDocker()
	}
	switch os.Getenv(childEnv) {
	case "main":
		main()
	case "wait":
		ctx, _ := interruptContext(uiChild())
		fmt.Println("ready")
		<-ctx.Done()
		fmt.Println("cancelled:", ctx.Err())
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	for _, name := range envvar.All {
		_ = os.Unsetenv(name)
	}
	// The children that the tests start, sind and the fake docker, are
	// this race-built binary, which sleeps a second as it exits.
	_ = os.Setenv("GORACE", withoutExitSleep(os.Getenv("GORACE")))
	// The state directory is one of the tests' own: the commands that report
	// progress write the default activity log there, never in the
	// developer's home.
	state, err := os.MkdirTemp("", "sind-test-state-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "creating the state directory of the tests:", err)
		os.Exit(1)
	}
	_ = os.Setenv("XDG_STATE_HOME", state)
	code := m.Run()
	_ = os.RemoveAll(state)
	// As goleak.VerifyTestMain: no test leaves a goroutine that still runs.
	if code == 0 {
		if err := leftGoroutines(); err != nil {
			fmt.Fprintln(os.Stderr, "goleak: Errors on successful test run:", err)
			code = 1
		}
	}
	os.Exit(code)
}

// leftGoroutines returns an error that lists the goroutines that the tests
// left, or nil.
//
// The HTTP client of the tests keeps its connections to the MCP streams
// that they ran, with two goroutines each. And `sind mcp stream` returns as
// soon as its server accepts no more requests: the shutdown of the server,
// which closes the connections, can still run then. It ends when the
// client has closed its connections, so the check gives it the time.
func leftGoroutines() error {
	http.DefaultClient.CloseIdleConnections()
	var err error
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if err = goleak.Find(); err == nil {
			return nil
		}
	}
	return err
}

// withoutExitSleep returns the GORACE options gorace with the race
// runtime's sleep at exit set to 0, unless gorace sets it already.
func withoutExitSleep(gorace string) string {
	if strings.Contains(gorace, "atexit_sleep_ms=") {
		return gorace
	}
	return strings.TrimSpace(gorace + " atexit_sleep_ms=0")
}

func fakeDocker() {
	if file := os.Getenv(fakeDockerArgsEnv); file != "" {
		_ = os.WriteFile(file, []byte(strings.Join(os.Args[1:], "\n")), 0o600)
	}
	if ps := os.Getenv(fakeDockerPSEnv); ps != "" && len(os.Args) > 1 && os.Args[1] == "ps" {
		fmt.Print(ps)
		os.Exit(0)
	}
	if n, err := strconv.Atoi(os.Getenv(fakeDockerStdoutEnv)); err == nil {
		char := "x"
		if os.Getenv(fakeDockerBinaryEnv) != "" {
			char = "\x00"
		}
		fmt.Print(strings.Repeat(char, n))
		os.Exit(0)
	}
	if os.Getenv(fakeDockerNoNetworksEnv) != "" && len(os.Args) > 2 && os.Args[1] == "network" && os.Args[2] == "inspect" {
		fmt.Fprintln(os.Stderr, "Error response from daemon: network "+os.Args[len(os.Args)-1]+" not found")
		os.Exit(1)
	}
	if exit := os.Getenv(fakeDockerExitEnv); exit != "" {
		if sig, ok := fakeDockerSignals[exit]; ok {
			_ = syscall.Kill(os.Getpid(), sig)
			time.Sleep(time.Minute)
		}
		code, _ := strconv.Atoi(exit)
		fmt.Fprintf(os.Stderr, "fake docker exits %d\n", code)
		os.Exit(code)
	}
	started := os.Getenv(fakeDockerEnv)
	if started == "" {
		fmt.Fprintln(os.Stderr, "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?")
		os.Exit(1)
	}
	term := make(chan os.Signal, 1)
	if file := os.Getenv(fakeDockerTermEnv); file != "" {
		signal.Notify(term, syscall.SIGTERM)
	}
	_ = os.WriteFile(started, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)
	select {
	case <-term:
		_ = os.WriteFile(os.Getenv(fakeDockerTermEnv), nil, 0o600)
	case <-time.After(time.Minute):
	}
	os.Exit(0)
}

// child starts the test binary as the process under test, with the fake
// docker first on PATH.
func child(t *testing.T, mode string, args ...string) (*exec.Cmd, string) {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	require.NoError(t, err)
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.Mkdir(bin, 0o700))
	require.NoError(t, os.Symlink(self, filepath.Join(bin, "docker")))
	started := filepath.Join(dir, "docker-started")

	cmd := exec.Command(self, args...)
	cmd.Env = append(os.Environ(),
		childEnv+"="+mode,
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+dir,
		"XDG_STATE_HOME="+filepath.Join(dir, "state"),
		fakeDockerEnv+"="+started,
	)
	return cmd, started
}

// TestChildrenExitWithoutTheRaceSleep checks that the children of the
// tests exit without the second that the race runtime sleeps at exit:
// cmd/sind starts about twenty of them, one after another.
func TestChildrenExitWithoutTheRaceSleep(t *testing.T) {
	cmd, _ := child(t, "main", "version")
	i := slices.IndexFunc(cmd.Env, func(kv string) bool { return strings.HasPrefix(kv, "GORACE=") })
	require.GreaterOrEqual(t, i, 0, "the children get no GORACE")
	assert.Contains(t, cmd.Env[i], "atexit_sleep_ms=")
	for gorace, want := range map[string]string{
		"":                   "atexit_sleep_ms=0",
		"halt_on_error=1":    "halt_on_error=1 atexit_sleep_ms=0",
		"atexit_sleep_ms=50": "atexit_sleep_ms=50",
	} {
		assert.Equal(t, want, withoutExitSleep(gorace), gorace)
	}
}

// waitFor waits for a process to end, killing it and failing the test if it
// is still running after d.
func waitFor(t *testing.T, cmd *exec.Cmd, d time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		_ = cmd.Process.Kill()
		t.Fatalf("the process was still running %v after it was interrupted, then %v", d, <-done)
		return nil
	}
}

// waitForFile waits until a file exists.
func waitForFile(t *testing.T, path string, cmd *exec.Cmd, stderr *bytes.Buffer) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	t.Fatalf("docker was never started; stderr:\n%s", stderr)
}

// TestSecondInterruptEndsTheProcess checks that the first interrupt cancels
// the context and a later one ends the process. The handler used to stay
// installed, so every later signal was swallowed and a hung rollback could
// not be interrupted at all.
func TestSecondInterruptEndsTheProcess(t *testing.T) {
	t.Parallel()
	cmd, _ := child(t, "wait")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	lines := bufio.NewScanner(stdout)
	expect := func(want string) {
		t.Helper()
		if !lines.Scan() || lines.Text() != want {
			_ = cmd.Process.Kill()
			t.Fatalf("the process said %q, want %q", lines.Text(), want)
		}
	}

	expect("ready")
	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	expect("cancelled: context canceled")
	// The same interrupt again, as timeout sends it to the process and to
	// its process group, does not end it.
	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	time.Sleep(repeatedSignalTime / 2)
	require.NoError(t, cmd.Process.Signal(syscall.Signal(0)), "the process runs")
	assert.True(t, processRunning(cmd.Process.Pid), "a repeated signal ended the process")
	time.Sleep(repeatedSignalTime)
	require.NoError(t, cmd.Process.Signal(os.Interrupt))

	err = waitFor(t, cmd, 5*time.Second)
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "the process has to be killed by the signal")
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	assert.True(t, status.Signaled(), "the process ended with %v, want it killed by SIGINT", exitErr)
	assert.Equal(t, syscall.SIGINT, status.Signal())
}

// TestSecondInterruptSparesAChildOfUI checks that a command that sind ui
// started ignores the interrupts after the first: the kernel sends it
// SIGINT again when sind ui dies, and a second one must not end its
// rollback.
func TestSecondInterruptSparesAChildOfUI(t *testing.T) {
	t.Parallel()
	cmd, _ := child(t, "wait")
	cmd.Env = append(cmd.Env, "TRACESTATE=sind=ui")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	lines := bufio.NewScanner(stdout)
	expect := func(want string) {
		t.Helper()
		if !lines.Scan() || lines.Text() != want {
			_ = cmd.Process.Kill()
			t.Fatalf("the process said %q, want %q", lines.Text(), want)
		}
	}

	expect("ready")
	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	expect("cancelled: context canceled")
	for range 3 {
		require.NoError(t, cmd.Process.Signal(os.Interrupt))
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		t.Fatalf("a later SIGINT ended the child of sind ui: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	require.NoError(t, cmd.Process.Kill())
	require.Error(t, <-done, "the child ends by the kill")
}

// TestInterruptExits130 checks that SIGINT, SIGTERM and SIGHUP stop a
// command whose docker call is still running, and that it exits 130.
// SIGTERM and SIGHUP were not caught, so `timeout`, `docker stop` or a
// terminal that went away killed sind without cleanup, and an interrupt
// exited 1 with "signal: killed".
func TestInterruptExits130(t *testing.T) {
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			cmd, started := child(t, "main", "get", "clusters")
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			require.NoError(t, cmd.Start())
			waitForFile(t, started, cmd, &stderr)
			require.NoError(t, cmd.Process.Signal(sig))

			err := waitFor(t, cmd, 15*time.Second)
			assert.Equal(t, exitInterrupted, cmd.ProcessState.ExitCode(), "%v; stderr:\n%s", err, &stderr)
			assert.Contains(t, stderr.String(), "interrupted: ")
		})
	}
}

// TestNohupKeepsRunningOnSIGHUP checks that sind run by nohup, which
// starts it with SIGHUP ignored, keeps ignoring it.
func TestNohupKeepsRunningOnSIGHUP(t *testing.T) {
	t.Parallel()
	nohup, err := exec.LookPath("nohup")
	if err != nil {
		t.Skip("no nohup")
	}
	cmd, started := child(t, "main", "get", "clusters")
	cmd.Args = append([]string{nohup}, cmd.Args...)
	cmd.Path = nohup
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Start())
	waitForFile(t, started, cmd, &stderr)

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	require.NoError(t, cmd.Process.Signal(syscall.SIGHUP))
	select {
	case err := <-done:
		t.Fatalf("sind ended on SIGHUP: %v; stderr:\n%s", err, &stderr)
	case <-time.After(300 * time.Millisecond):
	}

	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	select {
	case err := <-done:
		assert.Equal(t, exitInterrupted, cmd.ProcessState.ExitCode(), "%v; stderr:\n%s", err, &stderr)
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("sind did not end on SIGINT")
	}
}

// TestFailureExits1 checks that a command that fails on its own, without an
// interrupt, still exits 1.
func TestFailureExits1(t *testing.T) {
	t.Parallel()
	cmd, _ := child(t, "main", "get", "clusters")
	cmd.Env = append(cmd.Env, fakeDockerEnv+"=")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	err := waitFor(t, func() *exec.Cmd { require.NoError(t, cmd.Start()); return cmd }(), 15*time.Second)
	var exitErr *exec.ExitError
	require.True(t, errors.As(err, &exitErr), "%v", err)
	assert.Equal(t, 1, exitErr.ExitCode())
	assert.NotContains(t, stderr.String(), "interrupted")
	assert.True(t, strings.Contains(stderr.String(), "Cannot connect to the Docker daemon"), stderr.String())
}

// failingDocker returns a context whose docker client fails its first call
// with exit code 1 and stderr.
func failingDocker(ctx context.Context, t *testing.T, stderr string) context.Context {
	t.Helper()
	var m mock.Executor
	m.AddResult("", stderr, testutil.ExitCode1(t))
	return withClient(ctx, docker.NewClient(&m))
}

func TestRun_Success(t *testing.T) {
	var stderr bytes.Buffer
	assert.Equal(t, 0, run(t.Context(), []string{"version", "--json"}, &stderr))
	assert.Empty(t, stderr.String())
}

// TestRun_EscapesTheError checks that control characters docker or a
// container wrote into an error do not reach the terminal: the logger
// quotes attribute values but not the message.
func TestRun_EscapesTheError(t *testing.T) {
	ctx := failingDocker(t.Context(), t, "Error response from daemon: \x1b]52;c;ZXZpbA==\x07\r\x1b[1Aforged\n")
	var stderr bytes.Buffer

	code := run(ctx, []string{"get", "clusters"}, &stderr)

	assert.Equal(t, 1, code)
	assert.NotContains(t, stderr.String(), "\x1b")
	assert.NotContains(t, stderr.String(), "\x07")
	assert.NotContains(t, stderr.String(), "\r")
	assert.Contains(t, stderr.String(), `Error response from daemon: \x1b]52;c;ZXZpbA==\x07\r\x1b[1Aforged`)
}

// TestRun_DockerUnreachable checks that every command reports a daemon it
// cannot reach with the same message, which points to sind doctor and
// leaves out the steps and the exit status.
func TestRun_DockerUnreachable(t *testing.T) {
	const want = "Docker is not reachable: Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?; run `sind doctor` for the fix"
	for _, args := range [][]string{
		{"get", "clusters"},
		{"get", "node", "worker-0.dev"},
		{"delete", "cluster", "dev"},
		{"create", "cluster"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			ctx := failingDocker(t.Context(), t, "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?\n")
			var stderr bytes.Buffer

			code := run(ctx, args, &stderr)

			assert.Equal(t, exitFailure, code)
			assert.Contains(t, stderr.String(), want)
			assert.NotContains(t, stderr.String(), "exit status")
		})
	}
}

func TestRun_Interrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ctx = failingDocker(ctx, t, "")
	var stderr bytes.Buffer

	code := run(ctx, []string{"get", "clusters"}, &stderr)

	assert.Equal(t, exitInterrupted, code)
	assert.Contains(t, stderr.String(), "interrupted: ")
}
