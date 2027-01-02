// SPDX-License-Identifier: LGPL-3.0-or-later

package mock

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/GSI-HPC/go-clikit/progress"
	"github.com/GSI-HPC/sind/internal/execopt"
	"github.com/GSI-HPC/sind/pkg/cmdexec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecutor_FIFO(t *testing.T) {
	var m Executor
	m.AddResult("out1", "err1", nil)
	m.AddResult("out2", "", fmt.Errorf("fail"))

	stdout, stderr, err := m.Run(t.Context(), "docker", "ps")
	assert.Equal(t, "out1", stdout)
	assert.Equal(t, "err1", stderr)
	require.NoError(t, err)

	stdout, stderr, err = m.Run(t.Context(), "docker", "inspect", "c1")
	assert.Equal(t, "out2", stdout)
	assert.Equal(t, "", stderr)
	require.Error(t, err)

	require.Len(t, m.Calls, 2)
	assert.Equal(t, []string{"ps"}, m.Calls[0].Args)
	assert.Equal(t, []string{"inspect", "c1"}, m.Calls[1].Args)
}

func TestExecutor_OnCall(t *testing.T) {
	m := Executor{
		OnCall: func(args []string, _ string) Result {
			if args[0] == "version" {
				return Result{Stdout: "28.0"}
			}
			return Result{Err: fmt.Errorf("unknown")}
		},
	}

	stdout, _, err := m.Run(t.Context(), "docker", "version")
	assert.Equal(t, "28.0", stdout)
	require.NoError(t, err)

	_, _, err = m.Run(t.Context(), "docker", "other")
	require.Error(t, err)
}

func TestExecutor_Exhausted(t *testing.T) {
	var m Executor
	m.AddResult("ok", "", nil)
	_, _, _ = m.Run(t.Context(), "docker", "ps")

	_, _, err := m.Run(t.Context(), "docker", "inspect")
	require.ErrorContains(t, err, "unexpected call")
}

func TestExecutor_RunWithStdin(t *testing.T) {
	var m Executor
	m.AddResult("ok", "", nil)

	stdout, _, err := m.RunWithStdin(t.Context(), strings.NewReader("hello"), "docker", "cp", "-")
	require.NoError(t, err)
	assert.Equal(t, "ok", stdout)
	assert.Equal(t, "hello", m.Calls[0].Stdin)
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestExecutor_RunWithStdin_ReadError(t *testing.T) {
	var m Executor
	m.AddResult("ok", "", nil)

	_, _, err := m.RunWithStdin(t.Context(), errReader{}, "docker", "cp")
	require.ErrorContains(t, err, "reading stdin")
}

func TestRecorder_Unit(t *testing.T) {
	rec := NewRecorder()

	assert.False(t, rec.IsIntegration())

	rec.AddResult("v1", "", nil)
	stdout, _, err := rec.Run(t.Context(), "docker", "version")
	require.NoError(t, err)
	assert.Equal(t, "v1", stdout)

	calls := rec.Calls()
	require.Len(t, calls, 1)
	assert.Equal(t, "docker", calls[0].Name)
}

func TestRecorder_Integration(t *testing.T) {
	rec := NewIntegrationRecorder()

	assert.True(t, rec.IsIntegration())

	// AddResult and SetOnCall are no-ops in integration mode.
	rec.AddResult("ignored", "", nil)
	rec.SetOnCall(func([]string, string) Result { return Result{} })
}

func TestRecorder_SetOnCall(t *testing.T) {
	rec := NewRecorder()
	rec.SetOnCall(func(args []string, _ string) Result {
		return Result{Stdout: args[0]}
	})

	stdout, _, err := rec.Run(t.Context(), "docker", "ps")
	require.NoError(t, err)
	assert.Equal(t, "ps", stdout)
}

func TestRecordingExecutor_Dump(t *testing.T) {
	rec := NewRecorder()
	rec.AddResult("out\n", "err\n", nil)
	rec.AddResult("", "", fmt.Errorf("boom"))

	_, _, _ = rec.Run(t.Context(), "docker", "ps")
	_, _, _ = rec.Run(t.Context(), "docker", "fail")

	dump := rec.Dump()
	assert.Contains(t, dump, "[0] docker ps")
	assert.Contains(t, dump, "stdout: out")
	assert.Contains(t, dump, "stderr: err")
	assert.Contains(t, dump, "[1] docker fail")
	assert.Contains(t, dump, "err: boom")
}

func TestRecordingExecutor_Dump_NoTrailingNewline(t *testing.T) {
	rec := NewRecorder()
	rec.AddResult("out", "err", nil)

	_, _, _ = rec.Run(t.Context(), "cmd", "a")

	dump := rec.Dump()
	assert.Contains(t, dump, "stdout: out\n")
	assert.Contains(t, dump, "stderr: err\n")
}

func TestRecordingExecutor_RunWithStdin(t *testing.T) {
	rec := NewRecorder()
	rec.AddResult("ok", "", nil)

	_, _, err := rec.RunWithStdin(t.Context(), strings.NewReader("data"), "docker", "cp")
	require.NoError(t, err)

	calls := rec.Calls()
	require.Len(t, calls, 1)
	assert.Equal(t, "ok", calls[0].Stdout)
}

func TestExecutor_Start_OnStart(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()

	m := Executor{
		OnStart: func(args []string) StreamResult {
			if args[0] == "events" {
				return StreamResult{Reader: pr}
			}
			return StreamResult{Err: fmt.Errorf("unknown")}
		},
	}

	proc, err := m.Start(t.Context(), "docker", "events")
	require.NoError(t, err)
	assert.NotNil(t, proc)
	_ = proc.Close()

	_, err = m.Start(t.Context(), "docker", "other")
	require.Error(t, err)
}

func TestExecutor_Start_NoOnStart(t *testing.T) {
	var m Executor
	_, err := m.Start(t.Context(), "docker", "events")
	require.ErrorContains(t, err, "unexpected Start call")
}

func TestPipes(t *testing.T) {
	var p Pipes
	m := Executor{OnStart: p.OnStart}

	proc, err := m.Start(t.Context(), "docker", "events")
	require.NoError(t, err)

	// io.Pipe is unbuffered — write must happen concurrently with read.
	go p.Write(0, "hello\n")

	buf := make([]byte, 6)
	_, err = io.ReadFull(proc.Stdout, buf)
	require.NoError(t, err)
	assert.Equal(t, "hello\n", string(buf))

	assert.Equal(t, 1, p.Len())

	p.CloseAll()
	_ = proc.Close()
}

func TestPipes_CloseWithError(t *testing.T) {
	var p Pipes
	m := Executor{OnStart: p.OnStart}

	proc, err := m.Start(t.Context(), "docker", "events")
	require.NoError(t, err)

	p.CloseWithError(0, fmt.Errorf("connection reset"))

	buf := make([]byte, 1)
	_, err = proc.Stdout.Read(buf)
	require.ErrorContains(t, err, "connection reset")
	_ = proc.Close()
}

func TestRecordingExecutor_Start(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()

	rec := NewRecorder()
	rec.mock.OnStart = func(_ []string) StreamResult {
		return StreamResult{Reader: pr}
	}

	proc, err := rec.Start(t.Context(), "docker", "events")
	require.NoError(t, err)
	assert.NotNil(t, proc)
	_ = proc.Close()
}

// TestExecutor_ExitErrorShape checks that a queued *exec.ExitError comes back
// the way the real executor returns it: as a *cmdexec.ExitError carrying the
// result's stderr, in both dispatch modes.
func TestExecutor_ExitErrorShape(t *testing.T) {
	runErr := exec.Command("sh", "-c", "exit 1").Run()
	var exitErr *exec.ExitError
	require.ErrorAs(t, runErr, &exitErr)
	const stderr = "Error response from daemon: No such container: x\n"

	var fifo Executor
	fifo.AddResult("", stderr, exitErr)
	var onCall Executor
	onCall.OnCall = func([]string, string) Result { return Result{Stderr: stderr, Err: exitErr} }

	for name, m := range map[string]*Executor{"fifo": &fifo, "OnCall": &onCall} {
		t.Run(name, func(t *testing.T) {
			_, _, err := m.Run(t.Context(), "docker", "inspect", "x")
			var got *cmdexec.ExitError
			require.ErrorAs(t, err, &got)
			assert.Equal(t, stderr, got.Stderr)
			assert.Equal(t, 1, got.ExitCode())
		})
	}
}

// A command run under a line parser (execopt.WithLineParser) has the lines
// of its result parsed, as the real executor does while it runs: those of
// standard output, unless that is data, then those of standard error, each
// without its line break; a last line that has none is left out. Without a
// parser nothing is parsed, and the result is as it was.
func TestExecutor_ParsesLines(t *testing.T) {
	type line struct {
		stream progress.Stream
		text   string
	}
	result := Result{Stdout: "a\r\nb\nc", Stderr: "d\n"}
	for _, tc := range []struct {
		name   string
		ctx    func(context.Context) context.Context
		want   []line
		stdout string
	}{
		{"both", func(ctx context.Context) context.Context { return ctx },
			[]line{{progress.StreamStdout, "a"}, {progress.StreamStdout, "b"}, {progress.StreamStderr, "d"}}, result.Stdout},
		{"stdout is data", execopt.WithStdoutAsData, []line{{progress.StreamStderr, "d"}}, result.Stdout},
		{"terminal", execopt.WithTerminal,
			[]line{{progress.StreamStdout, "a"}, {progress.StreamStdout, "b"}, {progress.StreamStdout, "c"}, {progress.StreamStderr, "d"}}, "a\nb\nc\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []line
			ctx := execopt.WithLineParser(tc.ctx(t.Context()), func(st progress.Stream, text string) { got = append(got, line{st, text}) })
			m := Executor{OnCall: func([]string, string) Result { return result }}

			stdout, stderr, err := m.Run(ctx, "docker", "pull", "img")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.stdout, stdout)
			assert.Equal(t, result.Stderr, stderr)

			got = nil
			_, _, err = m.RunWithStdin(ctx, strings.NewReader("in"), "docker", "pull", "img")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	_, _, err := (&Executor{OnCall: func([]string, string) Result { return result }}).Run(t.Context(), "docker", "ps")
	require.NoError(t, err)
}

// The mock calls the function of execopt.WithTerminalOpened as OSExecutor
// does once it opened the terminal: for each command run WithTerminal whose
// standard output is no data.
func TestExecutorTerminalOpened(t *testing.T) {
	opened := 0
	ctx := execopt.WithTerminalOpened(t.Context(), func() { opened++ })
	m := Executor{OnCall: func([]string, string) Result { return Result{} }}

	_, _, err := m.Run(ctx, "docker", "pull", "img")
	require.NoError(t, err)
	_, _, err = m.Run(execopt.WithStdoutAsData(execopt.WithTerminal(ctx)), "docker", "pull", "img")
	require.NoError(t, err)
	assert.Zero(t, opened)

	_, _, err = m.Run(execopt.WithTerminal(ctx), "docker", "pull", "img")
	require.NoError(t, err)
	assert.Equal(t, 1, opened)

	// Where it opens no terminal, the command writes to a pipe.
	m = Executor{NoTerminal: true, OnCall: func([]string, string) Result { return Result{Stdout: "a\rb"} }}
	stdout, _, err := m.Run(execopt.WithTerminal(ctx), "docker", "pull", "img")
	require.NoError(t, err)
	assert.Equal(t, "a\rb", stdout)
	assert.Equal(t, 1, opened)
}

// TestExecutor_ConcurrentSetup checks that results can be queued, an OnCall
// set and the calls read while other goroutines run commands.
func TestExecutor_ConcurrentSetup(t *testing.T) {
	var m Executor
	rec := NewRecorder()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			_, _, _ = m.Run(t.Context(), "docker", "ps")
			_, _, _ = rec.Run(t.Context(), "docker", "ps")
		})
		wg.Go(func() {
			m.AddResult("", "", nil)
			rec.SetOnCall(func([]string, string) Result { return Result{} })
			_ = m.CallsSnapshot()
		})
	}
	wg.Wait()
	assert.Len(t, m.CallsSnapshot(), 4)
}

func TestExecutor_CallsSnapshot(t *testing.T) {
	var m Executor
	m.AddResult("", "", nil)
	_, _, _ = m.Run(t.Context(), "docker", "ps")

	calls := m.CallsSnapshot()
	calls[0].Name = "changed"

	assert.Equal(t, []Call{{Name: "docker", Args: []string{"ps"}}}, m.CallsSnapshot())
}

// errorsT records what AssertDone reports.
type errorsT struct {
	testing.TB
	errors []string
}

func (e *errorsT) Helper() {}

func (e *errorsT) Errorf(format string, args ...any) {
	e.errors = append(e.errors, fmt.Sprintf(format, args...))
}

func TestExecutor_AssertDone(t *testing.T) {
	var done Executor
	done.AddResult("", "", nil)
	_, _, _ = done.Run(t.Context(), "docker", "ps")
	var et errorsT
	done.AssertDone(&et)
	assert.Empty(t, et.errors)

	var unused Executor
	unused.AddResult("", "", nil)
	unused.AddResult("", "", nil)
	_, _, _ = unused.Run(t.Context(), "docker", "ps")
	et = errorsT{}
	unused.AssertDone(&et)
	assert.Equal(t, []string{"mock: 1 of 2 queued results were not used"}, et.errors)

	var extra Executor
	extra.AddResult("", "", nil)
	_, _, _ = extra.Run(t.Context(), "docker", "ps")
	_, _, _ = extra.Run(t.Context(), "docker", "rm", "-f", "c1")
	et = errorsT{}
	extra.AssertDone(&et)
	assert.Equal(t, []string{"mock: unexpected call: docker rm -f c1"}, et.errors)
}

// TestExecutor_EndedContext checks that a call whose context is done fails
// with its error and is not recorded, as OSExecutor starts no command
// then, and that IgnoreContext answers it.
func TestExecutor_EndedContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	var m Executor
	m.AddResult("ok", "", nil)
	_, _, err := m.Run(ctx, "docker", "ps")
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = m.RunWithStdin(ctx, strings.NewReader("x"), "docker", "cp")
	require.ErrorIs(t, err, context.Canceled)
	_, err = m.Start(ctx, "docker", "events")
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, m.CallsSnapshot())

	stdout, _, err := m.Run(t.Context(), "docker", "ps")
	require.NoError(t, err)
	assert.Equal(t, "ok", stdout, "the queued result is left for the next call")

	ignoring := Executor{IgnoreContext: true}
	ignoring.AddResult("ok", "", nil)
	stdout, _, err = ignoring.Run(ctx, "docker", "ps")
	require.NoError(t, err)
	assert.Equal(t, "ok", stdout)
	assert.Len(t, ignoring.Calls, 1)
}

// TestExecutor_Before checks that Before holds back one call while another
// one goes on.
func TestExecutor_Before(t *testing.T) {
	waiting, release := make(chan struct{}), make(chan struct{})
	m := Executor{
		OnCall: func(args []string, _ string) Result { return Result{Stdout: args[0]} },
		Before: func(args []string) {
			if args[0] == "first" {
				close(waiting)
				<-release
			}
		},
	}
	held := make(chan string)
	go func() {
		out, _, _ := m.Run(context.Background(), "docker", "first")
		held <- out
	}()
	<-waiting
	out, _, err := m.Run(t.Context(), "docker", "second")
	close(release)
	require.NoError(t, err)
	assert.Equal(t, "second", out)
	assert.Equal(t, "first", <-held)
	assert.Equal(t, "second", m.Calls[0].Args[0])
}
