// SPDX-License-Identifier: LGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/GSI-HPC/go-clikit/cobratree"
	"github.com/GSI-HPC/go-clikit/termtext"
	"github.com/GSI-HPC/sind/internal/ui/store"
	"github.com/GSI-HPC/sind/pkg/docker"
	sindlog "github.com/GSI-HPC/sind/pkg/log"
)

func main() {
	ctx, stop := interruptContext(uiChild())
	code := run(ctx, os.Args[1:], os.Stderr)
	stop()
	os.Exit(code)
}

// interruptContext returns a context that the first of interruptSignals
// cancels, so that the work in progress stops and deferred cleanup (e.g.
// Create rollback) runs; `timeout` and `docker stop` send SIGTERM.
//
// The handler is removed repeatedSignalTime after the first signal, so a
// later one gets the default action and ends the process at once, even
// while a hung rollback does not watch the context. Until then a signal is
// ignored: `timeout` signals sind and then its whole process group, which
// gives sind the same signal twice within microseconds, and the second must
// not end the rollback.
//
// With keep, the handler stays and ignores the later signals: a command
// that sind ui runs gets one SIGINT from Stop or from sind ui's shutdown,
// and the kernel sends it SIGINT again when sind ui dies (Pdeathsig), at
// times more than once in a millisecond as the dying threads hand it on.
// A second signal must not end its rollback; sind ui kills its process
// group after the grace instead.
func interruptContext(keep bool) (context.Context, context.CancelFunc) {
	sigCtx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	ctx, cancel := context.WithCancelCause(context.Background())
	context.AfterFunc(sigCtx, func() {
		cancel(context.Cause(sigCtx))
		if !keep {
			time.AfterFunc(repeatedSignalTime, stop)
		}
	})
	return ctx, func() {
		stop()
		cancel(nil)
	}
}

// repeatedSignalTime is how long after the first signal another one counts
// as the same interrupt.
const repeatedSignalTime = time.Second

// uiChild reports whether sind ui started this process: run.childEnv
// marks its commands with the tracestate store.UITraceState.
func uiChild() bool { return store.IsUITraceState(os.Getenv("TRACESTATE")) }

// interruptSignals are the signals that interrupt a command: SIGINT,
// SIGTERM, and SIGHUP, which a terminal or an SSH session that goes away
// sends, unless sind started with SIGHUP ignored, as nohup starts it: a
// handler would end the ignoring.
func interruptSignals() []os.Signal {
	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	return sigs
}

// run executes the command tree with args and returns the process exit
// status. A command that fails after ctx was cancelled was interrupted,
// whatever its error says: a docker call killed by the cancellation reports
// only "signal: killed".
//
// A program that ssh, exec, enter or logs ran on the user's terminal and
// that exited non-zero gives its own status and adds no error line: it has
// written its own diagnostics.
//
// Docker that cannot be reached (docker.UnreachableError) is reported by
// its own message alone, the same for every command, unless the command was
// interrupted: the error may then hold that of the rollback too.
//
// cobratree.FlagError words the error of a flag value that pflag cannot
// parse, also for a flag of a parent that cobra traverses
// (TraverseChildren), whose errors cobra returns without the root's
// FlagErrorFunc.
//
// The error is written to stderr escaped: it can quote what docker or a
// container wrote, and the logger quotes attribute values but not the
// message, so a control sequence in it would otherwise reach the terminal.
//
// A command that showed its progress has taken the display off the
// terminal, and written its summary, by the time cmd.Execute returns
// (withProgress), so the error line comes last and is not drawn over.
func run(ctx context.Context, args []string, stderr io.Writer) int {
	cmd := NewRootCommand()
	cmd.SetArgs(args)
	cmd.SetErr(stderr)

	// Seed context with an error-level logger so errors are visible even
	// when PersistentPreRunE doesn't run (e.g., unknown flag, help).
	// PersistentPreRunE upgrades this based on the -v flag count.
	cmd.SetContext(sindlog.With(ctx, newLogger(stderr, 0)))

	err := cmd.Execute()
	if err == nil {
		return exitOK
	}
	err = cobratree.FlagError(cmd, err)
	if child, ok := errors.AsType[*childExitError](err); ok {
		if ctx.Err() != nil {
			return exitInterrupted
		}
		return child.code
	}
	shown := err
	if unreachable, ok := errors.AsType[*docker.UnreachableError](err); ok && ctx.Err() == nil {
		shown = unreachable
	}
	msg := termtext.EscapeLines(shown.Error())
	log := sindlog.From(cmd.Context())
	if ctx.Err() != nil {
		log.ErrorContext(cmd.Context(), "interrupted: "+msg)
		return exitInterrupted
	}
	log.ErrorContext(cmd.Context(), msg)
	if cobratree.IsUsage(err) {
		return exitUsage
	}
	return exitFailure
}
