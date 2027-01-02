// SPDX-License-Identifier: LGPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/GSI-HPC/go-clikit/cobratree"
	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/pkg/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateWorker_Flags(t *testing.T) {
	cmd := NewRootCommand()
	c, _, err := cmd.Find([]string{"create", "worker"})
	require.NoError(t, err)

	flags := []string{"count", "image", "cpus", "memory", "tmp-size", "unmanaged", "wait"}
	for _, f := range flags {
		assert.NotNil(t, c.Flags().Lookup(f), "missing flag: %s", f)
	}
}

func TestCreateWorker_InvalidFlags(t *testing.T) {
	// Flag values create worker cannot act on are usage errors, reported
	// before it takes the realm lock or calls docker.
	tests := []struct {
		args    []string
		wantErr string
	}{
		{[]string{"--count", "0"}, "--count must be at least 1, got 0"},
		{[]string{"--count", "-3"}, "--count must be at least 1, got -3"},
		{[]string{"--cpus", "-1"}, "--cpus must not be negative, got -1"},
		{[]string{"--pull"}, "--pull needs --image"},
		{[]string{"--cap-add", "BOGUS"}, `unknown capability "BOGUS" in --cap-add`},
		{[]string{"--cap-drop", "net_raw"}, `unknown capability "net_raw" in --cap-drop`},
		{[]string{"--device", "relative/dev"}, `device "relative/dev" in --device: host path must be absolute`},
		{[]string{"--security-opt", "privileged"}, `unknown security option "privileged" in --security-opt`},
		{[]string{"--memory", "bogus"}, `invalid --memory "bogus"`},
		{[]string{"--tmp-size", "1x"}, `invalid --tmp-size "1x"`},
		// An unset variable in --image "$IMAGE" is not the default.
		{[]string{"--image", ""}, "--image must not be empty: leave it out for the default"},
		{[]string{"--memory="}, "--memory must not be empty: leave it out for the default"},
		{[]string{"--tmp-size", ""}, "--tmp-size must not be empty: leave it out for the default"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			var m mock.Executor

			_, _, err := executeWithMock(&m, append([]string{"create", "worker"}, tt.args...)...)

			require.ErrorContains(t, err, tt.wantErr)
			assert.True(t, cobratree.IsUsage(err), "exits 2")
			assert.Empty(t, m.Calls, "no docker call")
		})
	}
}

func TestListFlag(t *testing.T) {
	// A list flag that is not given inherits the newest worker's list
	// (nil); one given only empty asks for none (an empty list).
	tests := []struct {
		args []string
		want []string
	}{
		{nil, nil},
		{[]string{"--device="}, []string{}},
		{[]string{"--device", ""}, []string{}},
		{[]string{"--device=/dev/fuse,/dev/kvm"}, []string{"/dev/fuse", "/dev/kvm"}},
		{[]string{"--device=/dev/fuse", "--device="}, []string{"/dev/fuse"}},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			c, _, err := NewRootCommand().Find([]string{"create", "worker"})
			require.NoError(t, err)
			require.NoError(t, c.Flags().Parse(tt.args))

			got := listFlag(c, "device")
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want == nil, got == nil, "nil only when the flag is not given")
		})
	}
}

func TestCreateWorkerOptions_Lists(t *testing.T) {
	// The list flags reach WorkerAdd as nil when not given, so the new
	// workers inherit the newest worker's lists, and as an empty list when
	// given empty, which asks for none.
	parse := func(t *testing.T, args ...string) cluster.WorkerAddOptions {
		t.Helper()
		c, _, err := NewRootCommand().Find([]string{"create", "worker"})
		require.NoError(t, err)
		require.NoError(t, c.Flags().Parse(args))
		opts, err := createWorkerOptions(c, "dev")
		require.NoError(t, err)
		return opts
	}

	opts := parse(t, "--count", "2")
	assert.Equal(t, "dev", opts.ClusterName)
	assert.Equal(t, 2, opts.Count)
	assert.Nil(t, opts.CapAdd)
	assert.Nil(t, opts.CapDrop)
	assert.Nil(t, opts.Devices)
	assert.Nil(t, opts.SecurityOpt)

	opts = parse(t, "--cap-add=", "--cap-drop=MKNOD", "--device", "", "--security-opt=")
	assert.Equal(t, []string{}, opts.CapAdd)
	assert.NotNil(t, opts.CapAdd)
	assert.Equal(t, []string{"MKNOD"}, opts.CapDrop)
	assert.Equal(t, []string{}, opts.Devices)
	assert.NotNil(t, opts.Devices)
	assert.Equal(t, []string{}, opts.SecurityOpt)
	assert.NotNil(t, opts.SecurityOpt)
}

func TestCreateWorkerOptions_PullFromEnv(t *testing.T) {
	// SIND_PULL pulls the --image; without one there is nothing to pull,
	// so a SIND_PULL set for create cluster neither pulls nor fails.
	tests := []struct {
		env     string
		args    []string
		want    bool
		wantErr string
	}{
		{"true", []string{"--image", "sind-node:25.11"}, true, ""},
		{"true", nil, false, ""},
		{"yes", nil, false, ""},
		{"false", []string{"--image", "sind-node:25.11", "--pull"}, true, ""},
		{"yes", []string{"--image", "sind-node:25.11"}, false, `invalid SIND_PULL value "yes": want true or false`},
	}
	for _, tt := range tests {
		t.Run(tt.env+" "+strings.Join(tt.args, " "), func(t *testing.T) {
			t.Setenv("SIND_PULL", tt.env)
			c, _, err := NewRootCommand().Find([]string{"create", "worker"})
			require.NoError(t, err)
			require.NoError(t, c.Flags().Parse(tt.args))

			opts, err := createWorkerOptions(c, "dev")

			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, opts.Pull)
		})
	}
}

func TestCreateWorker_FlagHelpNamesDefaults(t *testing.T) {
	cmd := NewRootCommand()
	c, _, err := cmd.Find([]string{"create", "worker"})
	require.NoError(t, err)

	assert.Equal(t, "CPU limit per node (default: the newest worker's, else 1)", c.Flags().Lookup("cpus").Usage)
	assert.Equal(t, "memory limit per node (default: the newest worker's, else 512m)", c.Flags().Lookup("memory").Usage)
	assert.Equal(t, "/tmp tmpfs size (default: the newest worker's, else 256m)", c.Flags().Lookup("tmp-size").Usage)
	assert.Contains(t, c.Flags().Lookup("image").Usage, "the newest worker's, else the controller's")
}

// TestWithUnmanagedHint checks that the error of a cluster without
// sind-nodes.conf names the flag that adds workers without it, and that
// other errors stay as they are.
func TestWithUnmanagedHint(t *testing.T) {
	err := withUnmanagedHint(fmt.Errorf("adding workers: %w", cluster.ErrNodesConfMissing))
	require.ErrorIs(t, err, cluster.ErrNodesConfMissing)
	assert.EqualError(t, err, "adding workers: sind-nodes.conf not found on controller: managed workers require sind-generated Slurm configuration; use --unmanaged to add nodes without modifying Slurm config")

	other := errors.New("boom")
	assert.Same(t, other, withUnmanagedHint(other))
}

// The note comes before sind touches docker, and only for what the flags
// give the new workers.
func TestCreateWorker_NotesHostAccess(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for flag, want := range map[string]string{
		"--device=/dev/fuse": "Note: new workers: root in the node can reach more of the host than by default, with devices=[/dev/fuse]\n",
		"--device=":          "",
	} {
		m := &mock.Executor{OnCall: func([]string, string) mock.Result { return mock.Result{Err: assert.AnError} }}

		_, stderr, err := executeWithMock(m, "create", "worker", "dev", flag)

		require.Error(t, err)
		if want == "" {
			assert.NotContains(t, stderr, "Note:")
		} else {
			assert.Contains(t, stderr, want)
		}
	}
}
