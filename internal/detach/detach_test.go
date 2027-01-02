// SPDX-License-Identifier: LGPL-3.0-or-later

package detach

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContextIgnoresCancelAndDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	cancel()

	before := time.Now()
	wctx, wcancel := Context(ctx)
	defer wcancel()

	require.NoError(t, wctx.Err())
	got, ok := wctx.Deadline()
	require.True(t, ok, "Timeout bounds the write")
	assert.WithinRange(t, got, before.Add(Timeout), time.Now().Add(Timeout), "the caller's deadline does not")
}

func TestContextKeepsTheRollbackDeadline(t *testing.T) {
	rctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	want, _ := rctx.Deadline()
	rctx = Rollback(rctx)

	// A step of the rollback with a shorter deadline of its own, then
	// Ctrl+C: the write still ends at the rollback's deadline only.
	step, stepCancel := context.WithTimeout(rctx, time.Minute)
	stepCancel()

	wctx, wcancel := Context(step)
	require.NoError(t, wctx.Err())
	got, ok := wctx.Deadline()
	require.True(t, ok)
	assert.Equal(t, want, got)

	wcancel()
	assert.ErrorIs(t, wctx.Err(), context.Canceled)
}

func TestContextEndsWithAnExpiredRollback(t *testing.T) {
	rctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	wctx, wcancel := Context(Rollback(rctx))
	defer wcancel()

	assert.ErrorIs(t, wctx.Err(), context.DeadlineExceeded)
}

func TestRollbackWithoutDeadline(t *testing.T) {
	ctx := context.Background()
	assert.Equal(t, ctx, Rollback(ctx))

	wctx, wcancel := Context(Rollback(ctx))
	defer wcancel()
	got, ok := wctx.Deadline()
	require.True(t, ok)
	assert.WithinDuration(t, time.Now().Add(Timeout), got, time.Minute, "Timeout bounds the write")
}

func TestLinger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		lctx, done := Linger(ctx)
		defer done()
		cancel()

		time.Sleep(LingerTime - time.Nanosecond)
		synctest.Wait()
		require.NoError(t, lctx.Err(), "a command gets LingerTime to finish")
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.ErrorIs(t, lctx.Err(), context.Canceled)
	})
}

func TestLinger_Done(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		lctx, done := Linger(ctx)
		cancel()
		synctest.Wait()
		done()
		require.ErrorIs(t, lctx.Err(), context.Canceled, "done ends it, and the wait for LingerTime")
	})
}
