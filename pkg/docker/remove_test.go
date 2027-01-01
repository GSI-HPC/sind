// SPDX-License-Identifier: LGPL-3.0-or-later

package docker

import (
	"context"
	"os/exec"
	"testing"
	"testing/synctest"

	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// removalInProgress is what docker writes to stderr, with exit code 1, when
// another docker rm of the container still runs.
const removalInProgress = "Error response from daemon: removal of container sind-dev-worker-0 is already in progress\n"

// TestRemoveContainer_WaitsForARunningRemoval checks that a container that
// the daemon already removes counts as removed once it is gone, and that a
// removal which the daemon gave up is done again.
func TestRemoveContainer_WaitsForARunningRemoval(t *testing.T) {
	for name, last := range map[string]mock.Result{
		"gone":    {Stderr: "Error response from daemon: No such container: sind-dev-worker-0\n", Err: &exec.ExitError{ProcessState: exitCode1(t)}},
		"removed": {},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var m mock.Executor
				for range 2 {
					m.AddResult("", removalInProgress, &exec.ExitError{ProcessState: exitCode1(t)})
				}
				m.AddResult(last.Stdout, last.Stderr, last.Err)

				require.NoError(t, NewClient(&m).RemoveContainer(t.Context(), "sind-dev-worker-0"))
				assert.Len(t, m.Calls, 3)
			})
		})
	}
}

// TestRemoveContainer_GivesUp checks that the wait ends after
// removalTimeout, with docker's error, and with the context.
func TestRemoveContainer_GivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := mock.Executor{OnCall: func([]string, string) mock.Result {
			return mock.Result{Stderr: removalInProgress, Err: &exec.ExitError{ProcessState: exitCode1(t)}}
		}}
		require.ErrorContains(t, NewClient(&m).RemoveContainer(t.Context(), "sind-dev-worker-0"), "is already in progress")

		ctx, cancel := context.WithTimeout(t.Context(), removalInterval/2)
		defer cancel()
		require.ErrorIs(t, NewClient(&m).RemoveContainer(ctx, "sind-dev-worker-0"), context.DeadlineExceeded)
	})
}

// TestRemoveContainer_Missing checks that a container that was never there
// is still an error that satisfies IsNotFound.
func TestRemoveContainer_Missing(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "Error response from daemon: No such container: x\n", &exec.ExitError{ProcessState: exitCode1(t)})
	assert.True(t, IsNotFound(NewClient(&m).RemoveContainer(t.Context(), "x")))
}
