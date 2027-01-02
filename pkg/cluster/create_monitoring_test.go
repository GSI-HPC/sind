// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/internal/observability"
	"github.com/GSI-HPC/sind/internal/testutil"
	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/GSI-HPC/sind/pkg/docker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createMonitored runs Create for a monitored cfg against happyOnCall with
// the stack calls answered by f, and the override before both.
func createMonitored(t *testing.T, f *stackFake, cfg *config.Cluster, override func([]string, string) (mock.Result, bool)) (*mock.Executor, error) {
	t.Helper()
	cfg.Monitoring = true
	return runCreate(t.Context(), t, cfg, false, func(args []string, stdin string) (mock.Result, bool) {
		if override != nil {
			if r, ok := override(args, stdin); ok {
				return r, true
			}
		}
		return f.handle(args, stdin)
	})
}

// callsWith returns the calls whose joined arguments contain s.
func callsWith(m *mock.Executor, s string) [][]string {
	var calls [][]string
	for _, c := range m.Calls {
		if strings.Contains(strings.Join(c.Args, " "), s) {
			calls = append(calls, c.Args)
		}
	}
	return calls
}

func TestCreate_Monitoring(t *testing.T) {
	f := newStackFake(t)
	m, err := createMonitored(t, f, createCfg(), nil)
	require.NoError(t, err)
	assert.Equal(t, "26.05.7", createdNodes(m)["sind-dev-controller"][LabelSlurmVersion])

	for _, s := range observability.Services {
		c := f.containers[string(observability.ContainerName("sind", s))]
		require.NotNil(t, c, s)
		assert.Equal(t, docker.StateRunning, c.state)
	}
	assert.True(t, f.volumes["sind-journal"])
	assert.True(t, f.called("run --rm --name sind-dev-journal-helper"))
	helper := callsWith(m, "sind-dev-journal-helper")[0]
	assert.Equal(t, []string{"dev", "controller", "worker-0"}, helper[len(helper)-3:])

	// Every node mounts its journal directory.
	for _, c := range m.Calls {
		if c.Args[0] != "create" || !slices.Contains(c.Args, "sind.role=worker") && !slices.Contains(c.Args, "sind.role=controller") {
			continue
		}
		name, _ := testutil.ArgValue(c.Args, "--name")
		short := strings.TrimPrefix(name, "sind-dev-")
		assert.Contains(t, c.Args, "type=volume,source=sind-journal,target=/var/log/journal,volume-subpath=dev/"+short, name)
		assert.Contains(t, c.Args, "sind.monitoring=true")
	}
	// slurmctld serves the metrics; the stack's names are in the mesh DNS.
	assert.True(t, slices.ContainsFunc(callsWith(m, "6817"), func(a []string) bool { return a[len(a)-1] == "/metrics/nodes" }))
	assert.True(t, slices.ContainsFunc(m.Calls, func(c mock.Call) bool {
		return strings.Join(c.Args, " ") == "cp - sind-dns:/" && strings.Contains(c.Stdin, "grafana.sind.sind")
	}))
	// The stack's images are pulled with the nodes'.
	pulled := false
	for _, c := range m.Calls {
		if isImageExists(c.Args) && c.Args[4] == observability.Images()[0] {
			pulled = true
		}
	}
	assert.True(t, pulled)
}

func TestCreate_NotMonitored(t *testing.T) {
	// A cluster without monitoring makes no call of the stack.
	f := newStackFake(t)
	m, err := runCreate(t.Context(), t, createCfg(), false, nil)
	require.NoError(t, err)
	for _, c := range m.Calls {
		r, mine := f.handle(c.Args, c.Stdin)
		assert.False(t, mine, "%v %v", c.Args, r)
		assert.NotContains(t, c.Args, "sind.monitoring=true")
	}
}

func TestCreate_MonitoringBackupController(t *testing.T) {
	f := newStackFake(t)
	cfg := createCfg()
	cfg.Nodes[0].BackupController = true
	m, err := createMonitored(t, f, cfg, func(args []string, _ string) (mock.Result, bool) {
		if args[0] == "exec" && len(args) > 2 && args[2] == "scontrol" {
			return mock.Result{Stdout: "Slurmctld(primary) at controller is UP\nSlurmctld(backup) at controller-backup is UP\n"}, true
		}
		return mock.Result{}, false
	})
	require.NoError(t, err)
	var paths []string
	for _, a := range callsWith(m, "6817") {
		if a[1] == "sind-dev-controller-backup" {
			paths = append(paths, a[len(a)-1])
		}
	}
	assert.Equal(t, []string{"/livez"}, paths)
}

func TestCreate_MonitoringUnsupportedImage(t *testing.T) {
	f := newStackFake(t)
	f.version = "25.11.2"
	_, err := createMonitored(t, f, createCfg(), nil)
	require.ErrorIs(t, err, ErrImageUnsupported)
	assert.Empty(t, f.containers)
}

func TestCreate_MonitoringPullFails(t *testing.T) {
	f := newStackFake(t)
	cfg := createCfg()
	cfg.Pull = true
	cfg.Monitoring = true
	pullFails := pullOnCall(mock.Result{Err: fmt.Errorf("manifest unknown")})
	m := createExecutor(t, func(args []string, stdin string) (mock.Result, bool) {
		if r, ok := pullFails(args, stdin); ok {
			return r, true
		}
		return f.handle(args, stdin)
	})
	// The pull fails once the journal volume is being created, so that the
	// helper waits for the pull, and its failure.
	m.IgnoreContext = true
	m.Before = holdUntil(func(args []string) bool { return args[0] == "pull" }, func(args []string) bool {
		return args[0] == "volume" && slices.Contains(args, "sind-journal")
	})
	err := runCreateOn(t.Context(), t, m, cfg, false)
	require.ErrorContains(t, err, "manifest unknown")
	assert.False(t, f.called("run --rm --name sind-dev-journal-helper"))
}

func TestCreate_MonitoringResourcesFail(t *testing.T) {
	for prefix, want := range map[string]string{
		"volume create": "creating journal volume: exit status 1",
		"run --rm --name sind-dev-journal-helper": "making journal directories: exit status 1",
	} {
		t.Run(prefix, func(t *testing.T) {
			f := newStackFake(t)
			f.fail[prefix] = mock.Result{Err: testutil.ExitCode1(t)}
			_, err := createMonitored(t, f, createCfg(), nil)
			require.ErrorContains(t, err, want)
			assert.Empty(t, f.containers)
		})
	}
}

func TestCreate_MonitoringRollback(t *testing.T) {
	tests := []struct {
		name      string
		other     bool
		wantStack bool
	}{
		{"removes the stack it created", false, false},
		{"keeps the stack of another monitored cluster", true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newStackFake(t)
			if tt.other {
				f.nodes = []docker.ContainerListEntry{monitoredNode("prod", "controller", "controller")}
			}
			f.fail["inspect sind-grafana sind-prometheus sind-loki"] = mock.Result{Err: testutil.ExitCode1(t)}
			_, err := createMonitored(t, f, createCfg(), func(args []string, _ string) (mock.Result, bool) {
				// The mesh is in use by the other cluster, so it stays.
				if tt.other && args[0] == "ps" && slices.Contains(args, "label=sind.realm=sind") && !slices.Contains(args, "label=sind.role") &&
					!slices.Contains(args, "label=sind.cluster=dev") {
					return mock.Result{Stdout: testutil.NDJSON(map[string]string{"Names": "sind-prod-controller", "Labels": "sind.cluster=prod"})}, true
				}
				return mock.Result{}, false
			})
			require.ErrorContains(t, err, "inspecting the monitoring stack")
			assert.Equal(t, tt.wantStack, len(f.containers) == len(observability.Services), "%v", f.containers)
			if !tt.wantStack {
				assert.Empty(t, f.containers)
				assert.Empty(t, f.volumes)
			}
		})
	}
}

// TestCreate_MonitoringRollbackWithMesh covers a failed create that made
// the realm's mesh and stack: the stack's volumes go before the mesh, so
// that a rollback cut short leaves no volume of the stack without a mesh.
func TestCreate_MonitoringRollbackWithMesh(t *testing.T) {
	f := newStackFake(t)
	f.fail["inspect sind-grafana sind-prometheus sind-loki"] = mock.Result{Err: testutil.ExitCode1(t)}
	cfg := createCfg()
	cfg.Monitoring = true
	// The calls of EnsureMeshNetwork, before Create, make the mesh.
	ensured := false
	m, err := runCreate(t.Context(), t, cfg, true, func(args []string, stdin string) (mock.Result, bool) {
		if ensured = ensured || args[0] != "network"; !ensured {
			return mock.Result{}, false
		}
		return f.handle(args, stdin)
	})

	require.ErrorContains(t, err, "inspecting the monitoring stack")
	assert.Empty(t, f.volumes)
	journal := slices.IndexFunc(m.Calls, func(c mock.Call) bool { return strings.Join(c.Args, " ") == "volume rm sind-journal" })
	mesh := slices.IndexFunc(m.Calls, func(c mock.Call) bool { return isMeshRm(c.Args) })
	require.Positive(t, journal)
	require.Positive(t, mesh)
	assert.Less(t, journal, mesh)
}

// TestCreate_MonitoringRollbackKeepsMesh covers a failed create that made
// the realm's mesh and stack, whose rollback cannot remove a volume of the
// stack: the mesh stays with it, as the cleanup of a realm keeps it.
func TestCreate_MonitoringRollbackKeepsMesh(t *testing.T) {
	f := newStackFake(t)
	f.fail["inspect sind-grafana sind-prometheus sind-loki"] = mock.Result{Err: testutil.ExitCode1(t)}
	f.fail["volume rm sind-journal"] = mock.Result{Stderr: "rm failed\n", Err: testutil.ExitCode1(t)}
	cfg := createCfg()
	cfg.Monitoring = true
	// The calls of EnsureMeshNetwork, before Create, make the mesh.
	ensured := false
	m, err := runCreate(t.Context(), t, cfg, true, func(args []string, stdin string) (mock.Result, bool) {
		if ensured = ensured || args[0] != "network"; !ensured {
			return mock.Result{}, false
		}
		return f.handle(args, stdin)
	})

	require.ErrorContains(t, err, "rolling back: removing the monitoring stack's volumes: ")
	assert.False(t, slices.ContainsFunc(m.Calls, func(c mock.Call) bool { return isMeshRm(c.Args) }), "the mesh stays")
}

func TestCreate_MonitoringRollbackErrors(t *testing.T) {
	f := newStackFake(t)
	f.fail["inspect sind-grafana sind-prometheus sind-loki"] = mock.Result{Err: testutil.ExitCode1(t)}
	f.fail["ps -a --no-trunc --format json --filter label=com.docker.compose.project=sind-mesh"] = mock.Result{Stderr: "ps failed\n", Err: testutil.ExitCode1(t)}
	f.fail["volume ls --format json --filter label=com.docker.compose.project=sind-mesh"] = mock.Result{Stderr: "ls failed\n", Err: testutil.ExitCode1(t)}
	_, err := createMonitored(t, f, createCfg(), nil)
	require.ErrorContains(t, err, "rolling back: removing the monitoring stack: ")
	require.ErrorContains(t, err, "rolling back: removing the monitoring stack's volumes: ")
}

func TestRollbackKeepsStack(t *testing.T) {
	f := newStackFake(t)
	client, _ := f.client()
	assert.False(t, rollbackKeepsStack(t.Context(), client, "sind", "dev"))
	f.nodes = []docker.ContainerListEntry{monitoredNode("prod", "controller", "controller")}
	assert.True(t, rollbackKeepsStack(t.Context(), client, "sind", "dev"))
	f.fail["ps"] = mock.Result{Err: testutil.ExitCode1(t)}
	assert.True(t, rollbackKeepsStack(t.Context(), client, "sind", "dev"))
}
