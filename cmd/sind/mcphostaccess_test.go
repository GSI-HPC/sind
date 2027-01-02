// SPDX-License-Identifier: LGPL-3.0-or-later

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/GSI-HPC/sind/internal/envvar"
	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mcp start tells its tool processes whether they may open the host to
// nodes: not unless --host-access or the variable says so.
func TestSetHostAccess(t *testing.T) {
	for name, tc := range map[string]struct {
		env  string
		args []string
		want string
		err  string
	}{
		"default":            {"", nil, "false", ""},
		"flag":               {"", []string{"--host-access"}, "true", ""},
		"variable":           {"1", nil, "true", ""},
		"flag over variable": {"true", []string{"--host-access=false"}, "false", ""},
		"wrong variable":     {"yes", nil, "yes", `invalid SIND_MCP_HOST_ACCESS value "yes": want true or false`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(envvar.MCPHostAccess, tc.env)
			cmd := &cobra.Command{}
			addHostAccessFlag(cmd)
			require.NoError(t, cmd.ParseFlags(tc.args))

			err := setHostAccess(cmd)

			if tc.err != "" {
				require.EqualError(t, err, tc.err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, os.Getenv(envvar.MCPHostAccess))
		})
	}
}

// A tool call that would open the host to nodes fails before sind touches
// docker, unless the server allows it; one that does not goes on to docker.
func TestHostAccess_ToolCalls(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	config := func(name, content string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("kind: Cluster\n"+content), 0o644))
		return path
	}
	const refused = "this MCP server does not open the host to nodes ("
	for name, tc := range map[string]struct {
		data string // SIND_DATA
		args []string
		want string // "" when the call is not refused
	}{
		"volume":    {"", []string{"create", "cluster"}, ""},
		"directory": {"", []string{"create", "cluster", "--data", dir}, refused + "every node mounts " + dir + " read-write)"},
		"root":      {"", []string{"create", "cluster", "--data", "/"}, refused + "every node mounts / read-write)"},
		"SIND_DATA": {dir, []string{"create", "cluster"}, refused + "every node mounts " + dir + " read-write)"},
		"config": {"", []string{"create", "cluster", "--config", config("a.yaml", "storage: {dataStorage: {hostPath: /srv}}\n")},
			refused + "every node mounts /srv read-write)"},
		"capability in a config": {"", []string{"create", "cluster", "--config", config("b.yaml", "defaults: {capAdd: [SYS_ADMIN]}\nnodes: [controller, worker]\n")},
			refused + "controller: root in the node can reach more of the host than by default, with capAdd=[SYS_ADMIN]; worker-0: "},
		"worker":                 {"", []string{"create", "worker", "dev"}, ""},
		"worker without devices": {"", []string{"create", "worker", "dev", "--device="}, ""},
		"worker with a device":   {"", []string{"create", "worker", "dev", "--device=/dev/sda"}, refused + "new workers: "},
		"container":              {"", []string{"connect", "container", "kind"}, refused + "nodes reach kind)"},
		"detach a container":     {"", []string{"disconnect", "container", "kind"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(envvar.Data, tc.data)
			call := func(access string) (int, error) {
				t.Setenv(envvar.MCPHostAccess, access)
				m := &mock.Executor{OnCall: func([]string, string) mock.Result { return mock.Result{Err: assert.AnError} }}
				_, _, err := executeWithMock(m, tc.args...)
				require.Error(t, err)
				return len(m.Calls), err
			}

			calls, err := call("false")
			if tc.want == "" {
				assert.NotContains(t, err.Error(), refused)
				assert.NotZero(t, calls)
			} else {
				assert.ErrorContains(t, err, tc.want)
				assert.Zero(t, calls)
			}
			for _, access := range []string{"true", ""} {
				calls, err = call(access)
				assert.NotContains(t, err.Error(), refused, "SIND_MCP_HOST_ACCESS=%q", access)
				assert.NotZero(t, calls)
			}
		})
	}

	t.Setenv(envvar.MCPHostAccess, "no")
	require.EqualError(t, refuseHostAccess([]string{"x"}), `invalid SIND_MCP_HOST_ACCESS value "no": want true or false`)
}
