// SPDX-License-Identifier: LGPL-3.0-or-later

// Package detach gives a write that must not be cut short, such as of the
// mesh DNS or of sind-nodes.conf, a context that ignores the cancellation
// and the deadline of the caller's, as Ctrl+C or the --wait limit would
// kill the docker CLI halfway. Under a rollback it keeps the rollback's
// deadline, and otherwise it ends after Timeout, so that a hung Docker
// daemon cannot hold the write without bound.
package detach

import (
	"context"
	"time"
)

// Timeout bounds a write outside a rollback: it is as long as
// cluster.RollbackTimeout, by which the write may outlive the caller's
// context.
const Timeout = 5 * time.Minute

// rollbackKey is the key of the deadline that Rollback stores in a
// context.
type rollbackKey struct{}

// Rollback returns ctx, the context of a rollback, with its deadline as
// the bound of the contexts that Context derives from it. Without a
// deadline, ctx is returned as it is.
func Rollback(ctx context.Context) context.Context {
	deadline, ok := ctx.Deadline()
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, rollbackKey{}, deadline)
}

// Context returns the context for a write that must not be cut short. It
// ignores the cancellation and the deadline of ctx, but ends at the
// deadline of the rollback that ctx runs under (Rollback), or else after
// Timeout. Call cancel when the write is done.
func Context(ctx context.Context) (_ context.Context, cancel context.CancelFunc) {
	wctx := context.WithoutCancel(ctx)
	if deadline, ok := ctx.Value(rollbackKey{}).(time.Time); ok {
		return context.WithDeadline(wctx, deadline)
	}
	return context.WithTimeout(wctx, Timeout)
}

// LingerTime is how long Linger lets a command outlive the caller's
// context.
const LingerTime = 5 * time.Second

// Linger returns the context for a short command that creates something on
// the daemon, such as docker create: it ends LingerTime after ctx does. A
// command that is killed halfway leaves the daemon to finish alone, maybe
// only after a rollback has looked for what there is to remove. Call cancel
// when the command is done.
func Linger(ctx context.Context) (_ context.Context, cancel context.CancelFunc) {
	lctx, end := context.WithCancelCause(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		t := time.NewTimer(LingerTime)
		defer t.Stop()
		select {
		case <-t.C:
			end(context.Cause(ctx))
		case <-lctx.Done():
		}
	})
	return lctx, func() {
		stop()
		end(nil)
	}
}
