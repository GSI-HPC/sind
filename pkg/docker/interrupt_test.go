// SPDX-License-Identifier: LGPL-3.0-or-later

package docker

import (
	"context"
	"os/exec"
	"testing"

	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// interrupted is an executor that cancels the context of its caller while
// its command runs, and records whether that ended the command's context.
type interrupted struct {
	mock.Executor
	cancel context.CancelFunc
	ended  []bool
}

func (e *interrupted) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	e.cancel()
	e.ended = append(e.ended, ctx.Err() != nil)
	return e.Executor.Run(ctx, name, args...)
}

// TestCreate_OutlivesAnInterrupt checks that an interrupt does not kill a
// command that creates something, which the daemon would then finish after
// the rollback had looked, and that it still kills the others.
func TestCreate_OutlivesAnInterrupt(t *testing.T) {
	for name, tc := range map[string]struct {
		call func(context.Context, *Client) error
		ends bool
	}{
		"network create": {call: func(ctx context.Context, c *Client) error { _, err := c.CreateNetwork(ctx, "n", nil); return err }},
		"volume create":  {call: func(ctx context.Context, c *Client) error { return c.CreateVolume(ctx, "v", nil) }},
		"create":         {call: func(ctx context.Context, c *Client) error { _, err := c.CreateContainer(ctx, "img"); return err }},
		"run -d":         {call: func(ctx context.Context, c *Client) error { _, err := c.RunContainer(ctx, "img"); return err }},
		"run --rm":       {call: func(ctx context.Context, c *Client) error { _, err := c.RunEphemeral(ctx, "img"); return err }},
		"start":          {call: func(ctx context.Context, c *Client) error { return c.StartContainer(ctx, "c") }, ends: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			e := &interrupted{cancel: cancel}
			e.AddResult("id\n", "", nil)

			err := tc.call(ctx, NewClient(e))
			assert.Equal(t, tc.ends, err != nil, "%v", err)
			assert.Equal(t, []bool{tc.ends}, e.ended)

			if !tc.ends {
				require.ErrorIs(t, tc.call(ctx, NewClient(e)), context.Canceled)
				assert.Len(t, e.ended, 1, "no create starts after the interrupt")
			}
		})
	}
}

// TestCall_InterruptedIsNotUnreachable checks that a docker that the
// interrupt ended does not count as a daemon that cannot be reached.
func TestCall_InterruptedIsNotUnreachable(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := mock.Executor{OnCall: func([]string, string) mock.Result {
		cancel()
		return mock.Result{Stderr: "error during connect: Post \"http://docker/start\": context canceled\n", Err: &exec.ExitError{ProcessState: exitCode1(t)}}
	}}
	err := NewClient(&m).StartContainer(ctx, "c")
	require.ErrorContains(t, err, "error during connect")
	assert.NotErrorIs(t, err, ErrUnreachable)
}
