// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GSI-HPC/go-clikit/progress/progresstest"

	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/internal/monitor"
	"github.com/GSI-HPC/sind/internal/probe"
	"github.com/GSI-HPC/sind/internal/testutil"
	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/GSI-HPC/sind/pkg/docker"
	sindlog "github.com/GSI-HPC/sind/pkg/log"
	"github.com/GSI-HPC/sind/pkg/mesh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- controllerImage ---

func TestControllerImage(t *testing.T) {
	cfg := &config.Cluster{
		Nodes: []config.Node{
			{Role: config.RoleWorker, Image: "compute:1"},
			{Role: config.RoleController, Image: "ctrl:1"},
		},
	}
	assert.Equal(t, "ctrl:1", controllerImage(cfg))
}

func TestControllerImage_Fallback(t *testing.T) {
	cfg := &config.Cluster{
		Nodes: []config.Node{
			{Role: config.RoleWorker, Image: "compute:1"},
		},
	}
	assert.Equal(t, config.DefaultNodeImage(), controllerImage(cfg))
}

// --- Create (end-to-end) ---

// inspectJSON builds the JSON output that docker inspect returns for a container.
func inspectJSON(t *testing.T, name, status string, networks map[docker.NetworkName]string) string {
	t.Helper()
	return nodeInspectJSON(t, name, nodeInspect{Status: status, Networks: networks})
}

// emptyCorefileContent returns a Corefile with no host entries.
func emptyCorefileContent() string {
	return "sind.sind:53 {\n    hosts {\n        fallthrough\n    }\n    log\n    errors\n}\n\n.:53 {\n    forward . /etc/resolv.conf\n    log\n    errors\n}\n"
}

// emptyCorefileTar returns a tar archive containing an empty Corefile (no host entries).
func emptyCorefileTar() string {
	return testutil.TarArchive("Corefile", emptyCorefileContent())
}

// happyOnCall returns an OnCall function that handles the full Create flow
// for a cluster with controller + 1 managed worker. The optional override
// function can intercept specific calls; returning (result, true) uses the
// override result, returning (_, false) falls through to the default.
func happyOnCall(t *testing.T, override func(args []string, stdin string) (mock.Result, bool)) func([]string, string) mock.Result {
	t.Helper()
	exitErr := testutil.ExitCode1(t)
	return func(args []string, stdin string) mock.Result {
		if override != nil {
			if r, ok := override(args, stdin); ok {
				return r
			}
		}
		joined := strings.Join(args, " ")

		// Cleanup: ListContainers and ListVolumes for deleteClusterResources
		if args[0] == "ps" || (args[0] == "volume" && args[1] == "ls") {
			return mock.Result{Stdout: ""}
		}
		// Cleanup: resource removal (best-effort during rollback)
		if args[0] == "network" && args[1] == "disconnect" {
			return mock.Result{}
		}
		if args[0] == "network" && args[1] == "rm" {
			return mock.Result{}
		}
		if args[0] == "volume" && args[1] == "rm" {
			return mock.Result{}
		}

		// startPull: the daemon has the node images.
		if isImageExists(args) {
			return mock.Result{Stdout: "sha256:local\n"}
		}

		// preflightCheck: exists checks → "not found"
		if len(args) >= 2 && args[1] == "inspect" {
			switch args[0] {
			case "network", "volume", "container":
				return mock.Result{Stderr: "Error: No such object\n", Err: exitErr}
			}
		}

		// resolveInfra
		if args[0] == "inspect" && args[1] == "sind-dns" {
			return mock.Result{Stdout: inspectJSON(t, "sind-dns", "running", map[docker.NetworkName]string{
				"sind-dev-net": "10.0.0.2",
			})}
		}
		if args[0] == "exec" && args[1] == "sind-ssh" && len(args) > 2 && args[2] == "cat" {
			return mock.Result{Stdout: "ssh-ed25519 AAAA-test-key\n"}
		}
		if isNsdelegateProbe(args) {
			return mock.Result{Stdout: probeMounts}
		}
		if args[0] == "run" && args[1] == "--rm" {
			return mock.Result{Stdout: "slurm 25.11.0\n"}
		}

		// createResources
		if args[0] == "network" && args[1] == "create" {
			return mock.Result{Stdout: "net-id\n"}
		}
		if args[0] == "volume" && args[1] == "create" {
			return mock.Result{}
		}
		if args[0] == "create" {
			return mock.Result{Stdout: "cid\n"}
		}
		if args[0] == "run" {
			return mock.Result{Stdout: "cid\n"}
		}
		if args[0] == "cp" {
			if len(args) == 3 && args[2] == "-" && strings.Contains(args[1], ":") {
				return mock.Result{Stdout: emptyCorefileTar()}
			}
			return mock.Result{}
		}
		if args[0] == "rm" {
			return mock.Result{}
		}
		if args[0] == "network" && args[1] == "connect" {
			return mock.Result{}
		}
		if args[0] == "start" {
			return mock.Result{}
		}
		if args[0] == "inspect" {
			return mock.Result{Stdout: inspectJSON(t, args[1], "running", map[docker.NetworkName]string{
				"sind-dev-net": "10.0.1.1",
			})}
		}
		if args[0] == "exec" {
			if args[1] == "-i" {
				return mock.Result{}
			}
			container := args[1]
			if len(args) > 2 {
				switch cmd := args[2]; {
				case cmd == "sh" && strings.Contains(joined, "is-system-running"):
					return mock.Result{Stdout: "running\n"}
				case cmd == "bash" && strings.Contains(joined, "/dev/tcp"):
					return mock.Result{Stdout: "SSH-2.0-OpenSSH_9.0\n"}
				case cmd == "sh" && strings.Contains(joined, "ssh-keyscan"):
					return mock.Result{Stdout: "localhost ssh-ed25519 AAAA-hostkey-" + container + "\n"}
				case cmd == "systemctl" && len(args) > 3 && args[3] == "enable":
					return mock.Result{}
				case cmd == "scontrol":
					return mock.Result{Stdout: "Slurmctld(primary) at controller is UP\n"}
				case cmd == "sinfo":
					return sinfoIdle(args)
				case cmd == "systemctl" && len(args) > 3 && args[3] == "is-active":
					return mock.Result{Stdout: "active\n"}
				}
			}
			return mock.Result{}
		}
		if args[0] == "kill" {
			return mock.Result{}
		}
		assert.Failf(t, "unexpected docker call", "%v", args)
		return mock.Result{Err: fmt.Errorf("unexpected call: %v", args)}
	}
}

// sinfoIdle answers the sinfo of probe.WorkersRegistered, with which
// enableSlurm waits for the workers' registration: each node its --nodes
// names, idle in the partition all.
func sinfoIdle(args []string) mock.Result {
	var out strings.Builder
	for _, arg := range args {
		if nodes, ok := strings.CutPrefix(arg, "--nodes="); ok {
			for node := range strings.SplitSeq(nodes, ",") {
				out.WriteString(node + "|idle|0/2/0/2|2048|all*|none\n")
			}
		}
	}
	return mock.Result{Stdout: out.String()}
}

// isSinfo reports whether args are those of a sinfo on a node.
func isSinfo(args []string) bool {
	return len(args) > 2 && args[0] == "exec" && args[2] == "sinfo"
}

// isImageExists reports whether args are those of docker.Client.ImageExists,
// with which startPull finds the images the daemon does not have.
func isImageExists(args []string) bool {
	return len(args) == 5 && args[0] == "image" && args[1] == "inspect" && args[2] == "--format" && args[3] == "{{.Id}}"
}

// createCfg returns a minimal cluster config with 1 controller + 1 managed worker.
func createCfg() *config.Cluster {
	return &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
			{Role: config.RoleWorker, Count: 1, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
		},
	}
}

// runCreate runs Create of cfg under ctx against happyOnCall with override,
// with docker events, and returns the executor and Create's error. With
// freshMesh the mesh manager creates the mesh network first, as in a realm
// without one.
func runCreate(ctx context.Context, t *testing.T, cfg *config.Cluster, freshMesh bool, override func([]string, string) (mock.Result, bool)) (*mock.Executor, error) {
	t.Helper()
	m := createExecutor(t, override)
	err := runCreateOn(ctx, t, m, cfg, freshMesh)
	return m, err
}

// createdNodes returns the node containers that the calls of m created,
// sorted by name, with the labels of each.
func createdNodes(m *mock.Executor) map[string]map[string]string {
	nodes := map[string]map[string]string{}
	for _, c := range m.CallsSnapshot() {
		if c.Args[0] != "create" || !slices.Contains(c.Args, "--hostname") {
			continue
		}
		name, _ := testutil.ArgValue(c.Args, "--name")
		labels := map[string]string{}
		for _, l := range testutil.ArgValues(c.Args, "--label") {
			k, v, _ := strings.Cut(l, "=")
			labels[k] = v
		}
		nodes[name] = labels
	}
	return nodes
}

// createExecutor returns the executor of runCreate: happyOnCall with
// override, with docker events.
func createExecutor(t *testing.T, override func([]string, string) (mock.Result, bool)) *mock.Executor {
	t.Helper()
	pipes := &mock.Pipes{}
	t.Cleanup(pipes.CloseAll)
	return &mock.Executor{OnCall: happyOnCall(t, override), OnStart: pipes.OnStart}
}

// runCreateOn is runCreate against m.
func runCreateOn(ctx context.Context, t *testing.T, m *mock.Executor, cfg *config.Cluster, freshMesh bool) error {
	t.Helper()
	client := docker.NewClient(m)
	meshMgr := mesh.NewManager(client, mesh.DefaultRealm)
	if freshMesh {
		_ = meshMgr.EnsureMeshNetwork(context.WithoutCancel(ctx))
		require.True(t, meshMgr.Created())
	}
	return Create(ctx, client, meshMgr, cfg, CreateOptions{Interval: time.Millisecond})
}

// isSystemctlEnable reports whether args enable a unit on a node.
func isSystemctlEnable(args []string) bool {
	return args[0] == "exec" && len(args) > 3 && args[2] == "systemctl" && args[3] == "enable"
}

// failEnable is a happyOnCall override under which enabling a unit fails,
// after the nodes are up.
func failEnable(args []string, _ string) (mock.Result, bool) {
	return mock.Result{Err: errors.New("systemctl failed")}, isSystemctlEnable(args)
}

// isMeshRm reports whether args remove a mesh container.
func isMeshRm(args []string) bool {
	return len(args) == 4 && args[0] == "rm" && (args[3] == "sind-ssh" || args[3] == "sind-dns")
}

func TestCreateResources_BackupControllerStateVolume(t *testing.T) {
	cfg := createCfg()
	cfg.Nodes[0].BackupController = true
	assert.Contains(t, createdVolumes(t, cfg), "sind-dev-state")
}

// createdVolumes runs createResources for cfg and returns the volumes it
// created.
func createdVolumes(t *testing.T, cfg *config.Cluster) []string {
	t.Helper()
	m := &mock.Executor{OnCall: happyOnCall(t, nil)}
	client := docker.NewClient(m)
	require.NoError(t, createResources(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), cfg, startPull(t.Context(), t.Context(), nil, client, nil, false)))

	var created []string
	for _, c := range m.Calls {
		if len(c.Args) > 2 && c.Args[0] == "volume" && c.Args[1] == "create" {
			created = append(created, c.Args[len(c.Args)-1])
		}
	}
	return created
}

// TestCreateResources_NetworkExists covers another create, in a realm whose
// names give the same resource names, that made the cluster network after
// the preflight check: the create fails as for an existing cluster before
// it creates a volume, which docker volume create would hand over.
func TestCreateResources_NetworkExists(t *testing.T) {
	m := &mock.Executor{OnCall: happyOnCall(t, func(args []string, _ string) (mock.Result, bool) {
		if len(args) > 1 && args[0] == "network" && args[1] == "create" {
			return mock.Result{Stderr: "Error response from daemon: network with name sind-dev-net already exists\n", Err: testutil.ExitCode1(t)}, true
		}
		return mock.Result{}, false
	})}
	client := docker.NewClient(m)

	err := createResources(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), createCfg(), startPull(t.Context(), t.Context(), nil, client, nil, false))

	require.ErrorIs(t, err, ErrClusterExists)
	assert.EqualError(t, err, "creating cluster network: network sind-dev-net already exists")
	assert.Zero(t, countCalls(m.Calls, "volume", "create"))
}

// TestCreateResources_NetworkError covers another failure of the network:
// no volume is created either.
func TestCreateResources_NetworkError(t *testing.T) {
	m := &mock.Executor{OnCall: happyOnCall(t, func(args []string, _ string) (mock.Result, bool) {
		if len(args) > 1 && args[0] == "network" && args[1] == "create" {
			return mock.Result{Err: errors.New("daemon gone")}, true
		}
		return mock.Result{}, false
	})}
	client := docker.NewClient(m)

	err := createResources(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), createCfg(), startPull(t.Context(), t.Context(), nil, client, nil, false))

	require.EqualError(t, err, "creating cluster network: daemon gone")
	assert.NotErrorIs(t, err, ErrClusterExists)
	assert.Zero(t, countCalls(m.Calls, "volume", "create"))
}

func TestCreateResources_DataVolume(t *testing.T) {
	tests := []struct {
		name       string
		ds         config.DataStorage
		wantVolume bool
	}{
		{"no storage", config.DataStorage{}, true},
		{"volume", config.DataStorage{Type: config.StorageVolume}, true},
		// The nodes mount the volume, so it must exist with its labels
		// rather than be created by docker run without them.
		{"volume ignores hostPath", config.DataStorage{Type: config.StorageVolume, HostPath: "/srv/data"}, true},
		{"hostPath", config.DataStorage{Type: config.StorageHostPath, HostPath: "/srv/data"}, false},
		{"hostPath without type", config.DataStorage{HostPath: "/srv/data"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := createCfg()
			cfg.Storage.DataStorage = tt.ds
			created := createdVolumes(t, cfg)
			if tt.wantVolume {
				assert.Contains(t, created, "sind-dev-data")
			} else {
				assert.NotContains(t, created, "sind-dev-data")
			}
		})
	}
}

func TestCreate_FullCluster(t *testing.T) {
	m, err := runCreate(t.Context(), t, createCfg(), false, nil)

	require.NoError(t, err)
	nodes := createdNodes(m)
	require.Len(t, nodes, 2)
	controller, worker := nodes["sind-dev-controller"], nodes["sind-dev-worker-0"]
	assert.Equal(t, "controller", controller[LabelRole])
	assert.Equal(t, "worker", worker[LabelRole])
	assert.Equal(t, "25.11.0", controller[LabelSlurmVersion])
	assert.Equal(t, "25.11.0", worker[LabelSlurmVersion])
}

func TestCreate_NonPositiveReadinessInterval(t *testing.T) {
	// A zero interval, Go's usual "default", polls every
	// DefaultReadinessInterval instead of panicking in time.NewTicker.
	pipes := &mock.Pipes{}
	defer pipes.CloseAll()

	var m mock.Executor
	m.OnCall = happyOnCall(t, nil)
	m.OnStart = pipes.OnStart

	client := docker.NewClient(&m)
	meshMgr := mesh.NewManager(client, mesh.DefaultRealm)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	err := Create(ctx, client, meshMgr, createCfg(), CreateOptions{})
	require.NoError(t, err)
	assert.Equal(t, probe.DefaultInterval, DefaultReadinessInterval)
}

func TestCreate_InvalidConfig(t *testing.T) {
	// An invalid config fails before Create creates anything.
	var m mock.Executor
	client := docker.NewClient(&m)
	err := Create(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), &config.Cluster{Kind: "Cluster", Name: "dev", Nodes: []config.Node{{Role: config.RoleWorker}}}, CreateOptions{Interval: time.Millisecond})
	require.EqualError(t, err, "invalid cluster config: exactly one controller required, got 0")
	assert.Empty(t, m.Calls)

	// Validate guards the names the node scripts use unquoted.
	cfg := createCfg()
	cfg.Users = []config.User{{Name: "bad name", UID: 1000}}
	err = Create(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), cfg, CreateOptions{Interval: time.Millisecond})
	require.ErrorContains(t, err, "invalid cluster config: ")
	assert.Empty(t, m.Calls)

	// CreateInRealm checks it before it sets up the mesh.
	err = CreateInRealm(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), cfg, CreateOptions{Interval: time.Millisecond})
	require.ErrorContains(t, err, "invalid cluster config: ")
	assert.Empty(t, m.Calls)
}

func TestCreate_RealmMismatch(t *testing.T) {
	var m mock.Executor
	client := docker.NewClient(&m)
	cfg := createCfg()
	cfg.Realm = "ci"
	err := Create(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), cfg, CreateOptions{Interval: time.Millisecond})
	require.EqualError(t, err, `config realm "ci" differs from the mesh manager's realm "sind"`)
	assert.Empty(t, m.Calls)

	err = CreateInRealm(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), cfg, CreateOptions{Interval: time.Millisecond})
	require.EqualError(t, err, `config realm "ci" differs from the mesh manager's realm "sind"`)
	assert.Empty(t, m.Calls)
}

// TestCreate_InvalidRealm checks that Create refuses the realm it creates
// the cluster in when it is no valid realm name, also without a config
// realm, before any docker call.
func TestCreate_InvalidRealm(t *testing.T) {
	var m mock.Executor
	client := docker.NewClient(&m)
	err := Create(t.Context(), client, mesh.NewManager(client, "CI"), createCfg(), CreateOptions{Interval: time.Millisecond})
	require.ErrorContains(t, err, `invalid realm name "CI"`)
	assert.Empty(t, m.Calls)
}

func TestCreate_ConfigRealmMatches(t *testing.T) {
	cfg := createCfg()
	cfg.Realm = mesh.DefaultRealm
	_, err := runCreate(t.Context(), t, cfg, false, nil)
	require.NoError(t, err)
}

// scontrolPing is a happyOnCall override under which scontrol ping prints
// out.
func scontrolPing(out string) func([]string, string) (mock.Result, bool) {
	return func(args []string, _ string) (mock.Result, bool) {
		return mock.Result{Stdout: out}, args[0] == "exec" && len(args) > 2 && args[2] == "scontrol"
	}
}

func TestCreate_BackupController(t *testing.T) {
	cfg := createCfg()
	cfg.Nodes[0].BackupController = true
	m, err := runCreate(t.Context(), t, cfg, false,
		scontrolPing("Slurmctld(primary) at controller is UP\nSlurmctld(backup) at controller-backup is UP\n"))

	require.NoError(t, err)
	nodes := createdNodes(m)
	require.Len(t, nodes, 3)
	assert.Equal(t, "controller", nodes["sind-dev-controller-backup"][LabelRole])

	// slurmctld is enabled on both controllers; each container mounts the
	// shared state volume.
	enabled := map[string]bool{}
	stateMounts := map[string]bool{}
	for _, c := range m.Calls {
		a := c.Args
		if isSystemctlEnable(a) && a[5] == "slurmctld" {
			enabled[a[1]] = true
		}
		if a[0] == "create" && slices.Contains(a, "sind-dev-state:/var/spool/slurmctld:rw") {
			stateMounts[testutil.ArgValues(a, "--name")[0]] = true
		}
	}
	assert.Equal(t, map[string]bool{"sind-dev-controller": true, "sind-dev-controller-backup": true}, enabled)
	assert.Equal(t, map[string]bool{"sind-dev-controller": true, "sind-dev-controller-backup": true}, stateMounts)
}

func TestCreate_BackupControllerNotReady(t *testing.T) {
	// The wait limit counts from the start of the nodes, so the steps
	// before them do not take from it, however slow the test runs.
	cfg := createCfg()
	cfg.Nodes[0].BackupController = true
	cfg.Wait = 500 * time.Millisecond
	_, err := runCreate(t.Context(), t, cfg, false,
		scontrolPing("Slurmctld(primary) at controller is UP\nSlurmctld(backup) at controller-backup is DOWN\n"))

	require.ErrorIs(t, err, ErrNotReady)
	require.ErrorContains(t, err, "controller-backup is DOWN")
}

func TestCreate_CVMFS(t *testing.T) {
	tests := []struct {
		name      string
		plugins   string
		wantMount string
		wantLabel string
		wantProbe bool
	}{
		{"volume plugin", "cvmfs:latest\n", "type=volume,volume-driver=cvmfs,source=cvmfs,target=/cvmfs,readonly", "sind.cvmfs=volume", false},
		{"host bind mount", "", "type=bind,source=/cvmfs,target=/cvmfs,readonly,bind-propagation=rslave", "sind.cvmfs=hostPath", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := createCfg()
			cfg.Storage.CVMFS = true
			m, err := runCreate(t.Context(), t, cfg, false, func(args []string, _ string) (mock.Result, bool) {
				return mock.Result{Stdout: tt.plugins}, args[0] == "plugin"
			})
			require.NoError(t, err)

			var probed bool
			mounted := map[string]bool{}
			for _, c := range m.Calls {
				a := c.Args
				if isCVMFSProbe(a) {
					probed = true
				}
				if a[0] == "create" && slices.Contains(a, "--hostname") {
					assert.Equal(t, []string{tt.wantMount}, mountsBesideData(a))
					assert.Contains(t, testutil.ArgValues(a, "--label"), tt.wantLabel)
					mounted[testutil.ArgValues(a, "--name")[0]] = true
				}
			}
			assert.Equal(t, tt.wantProbe, probed)
			assert.Equal(t, map[string]bool{"sind-dev-controller": true, "sind-dev-worker-0": true}, mounted)
		})
	}
}

// isCVMFSProbe reports whether args are the docker run of detectCVMFS's
// probe of the host's /cvmfs.
func isCVMFSProbe(args []string) bool {
	i := slices.Index(args, "--entrypoint")
	return args[0] == "run" && i >= 0 && args[i+1] == "true"
}

// assertNoNodeCreated fails for a docker create of a node container in m.
func assertNoNodeCreated(t *testing.T, m *mock.Executor) {
	t.Helper()
	for _, c := range m.Calls {
		assert.False(t, c.Args[0] == "create" && slices.Contains(c.Args, "--hostname"), "no node container: %v", c.Args)
	}
}

func TestCreate_CVMFSUnavailable(t *testing.T) {
	// Neither the plugin nor the host's /cvmfs: creation fails and cleans
	// up whatever the other preparation branches created.
	cfg := createCfg()
	cfg.Storage.CVMFS = true
	m, err := runCreate(t.Context(), t, cfg, false, func(args []string, _ string) (mock.Result, bool) {
		if args[0] == "plugin" {
			return mock.Result{}, true
		}
		if isCVMFSProbe(args) {
			return mock.Result{Stderr: "bind source path does not exist: /cvmfs", Err: fmt.Errorf("exit status 125")}, true
		}
		return mock.Result{}, false
	})

	require.ErrorContains(t, err, "storage.cvmfs")
	assertNoNodeCreated(t, m)
}

func TestCreate_NoNsdelegate(t *testing.T) {
	// A Docker host without nsdelegate fails creation before any node
	// container, with the commands that enable it, and the rollback
	// removes what the other preparation branches created.
	m, err := runCreate(t.Context(), t, createCfg(), false, func(args []string, _ string) (mock.Result, bool) {
		return mock.Result{Stdout: "cgroup /sys/fs/cgroup cgroup2 ro,nosuid,nodev,noexec,relatime 0 0\n"}, isNsdelegateProbe(args)
	})

	require.ErrorIs(t, err, ErrNoNsdelegate)
	assert.Contains(t, err.Error(), "sudo mount -o remount,nsdelegate /sys/fs/cgroup\n")
	assertNoNodeCreated(t, m)
	var probes [][]string
	for _, c := range m.Calls {
		if isNsdelegateProbe(c.Args) {
			probes = append(probes, c.Args)
		}
	}
	assert.Equal(t, [][]string{{"run", "--rm", "--network", "none", "--entrypoint", "cat", "img:1", "/proc/self/mounts"}}, probes,
		"one probe, of the controller's image")
}

func TestCreate_NoCVMFS(t *testing.T) {
	// Without storage.cvmfs, sind neither looks for the plugin nor probes
	// the host.
	m, err := runCreate(t.Context(), t, createCfg(), false, nil)
	require.NoError(t, err)
	for _, c := range m.Calls {
		assert.NotEqual(t, "plugin", c.Args[0])
		assert.False(t, isCVMFSProbe(c.Args), "no CVMFS probe: %v", c.Args)
		assert.Empty(t, mountsBesideData(c.Args))
	}
}

// preflightConflict is a happyOnCall override under which the cluster
// network exists, so that the preflight check fails. resolveInfra runs in
// parallel, and gets its happy-path answers.
func preflightConflict(args []string, _ string) (mock.Result, bool) {
	return mock.Result{}, len(args) > 2 && args[0] == "network" && args[1] == "inspect" && args[2] == "sind-dev-net"
}

// dnsInspectFails is a happyOnCall override under which resolveInfra
// cannot inspect the DNS container.
func dnsInspectFails(args []string, _ string) (mock.Result, bool) {
	return mock.Result{Err: fmt.Errorf("container not running")}, args[0] == "inspect" && args[1] == "sind-dns"
}

func TestCreate_Fails(t *testing.T) {
	connects := 0
	for _, tt := range []struct {
		name     string
		override func([]string, string) (mock.Result, bool)
		wantErr  string
	}{
		{"preflight", preflightConflict, "conflicting resources"},
		{"resolveInfra", dnsInspectFails, "inspecting DNS container"},
		{"network create", func(args []string, _ string) (mock.Result, bool) {
			return mock.Result{Err: fmt.Errorf("network quota exceeded")}, args[0] == "network" && args[1] == "create"
		}, "creating cluster network"},
		{"volume create", func(args []string, _ string) (mock.Result, bool) {
			return mock.Result{Err: fmt.Errorf("volume quota exceeded")}, args[0] == "volume" && args[1] == "create"
		}, "volume"},
		// The first network connect is the SSH relay's to the cluster network.
		{"SSH relay connect", func(args []string, _ string) (mock.Result, bool) {
			if args[0] == "network" && args[1] == "connect" {
				connects++
				return mock.Result{Err: fmt.Errorf("network connect denied")}, connects == 1
			}
			return mock.Result{}, false
		}, "connecting SSH relay"},
		// The helper containers succeed, the node containers fail.
		{"node creation", func(args []string, _ string) (mock.Result, bool) {
			joined := strings.Join(args, " ")
			return mock.Result{Err: fmt.Errorf("image not found")},
				args[0] == "create" && !strings.Contains(joined, "helper") && !strings.Contains(joined, "busybox")
		}, "node"},
		// The nodes stay "created", which fails the ContainerRunning probe.
		{"node not running", func(args []string, _ string) (mock.Result, bool) {
			return mock.Result{Stdout: inspectJSON(t, args[1], "created", map[docker.NetworkName]string{"sind-dev-net": "10.0.1.1"})},
				args[0] == "inspect" && strings.HasPrefix(args[1], "sind-dev-")
		}, ": timed out; last probe error: probe container:"},
		// Reading the Corefile fails.
		{"mesh registration", func(args []string, _ string) (mock.Result, bool) {
			return mock.Result{Err: fmt.Errorf("dns container stopped")},
				args[0] == "cp" && len(args) == 3 && args[2] == "-" && strings.Contains(args[1], "sind-dns")
		}, "registering DNS"},
		{"enable slurm", failEnable, "enabling"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()

			_, err := runCreate(ctx, t, createCfg(), false, tt.override)

			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCreate_PreflightFailsWithoutCleanup(t *testing.T) {
	// The preflight check fails before resourcesCreated=true: no cluster
	// cleanup runs, so there are no network or volume rm calls.
	m, err := runCreate(t.Context(), t, createCfg(), false, preflightConflict)

	require.ErrorIs(t, err, ErrClusterExists)
	for _, call := range m.Calls {
		if len(call.Args) >= 2 && call.Args[1] == "rm" &&
			(call.Args[0] == "network" || call.Args[0] == "volume") {
			require.Fail(t, "cleanup should not run when preflight fails")
		}
	}
}

func TestCreate_CleansUpOnFailure(t *testing.T) {
	// When enableSlurm fails (after resources + nodes exist), cleanup runs,
	// and keeps the mesh, which existed before.
	m, err := runCreate(t.Context(), t, createCfg(), false, failEnable)

	require.ErrorContains(t, err, "systemctl failed")
	// Verify cleanup ran: look for "docker ps" calls from diagnostics and
	// deleteClusterResources. Preflight calls ps twice, for conflicts and
	// bridge ports, and createResources once, for the external containers
	// to connect, hence 5 total.
	assert.Equal(t, 5, countCalls(m.Calls, "ps"), "preflight (2) + external containers + diagnostics + deletion each call ListContainers")
	assert.False(t, meshRemoved(m), "mesh cleanup should not run when mesh was pre-existing")
}

// TestCreate_RollbackRemovesTheCluster fails Create at steps after
// createResources has begun, against a realm that keeps what Create makes,
// and checks that the rollback leaves nothing of the cluster: no container,
// network, volume, or SSH relay on its network.
func TestCreate_RollbackRemovesTheCluster(t *testing.T) {
	resources := []string{"network sind-dev-net", "volume sind-dev-config", "volume sind-dev-munge", "volume sind-dev-data"}
	nodes := []string{"container sind-dev-controller", "container sind-dev-worker-0"}
	for _, tt := range []struct {
		name     string
		override func([]string, string) (mock.Result, bool)
		wait     time.Duration // cfg.Wait; a positive one expects ErrNotReady
		wantErr  string
		made     []string
	}{
		{"node creation", func(args []string, _ string) (mock.Result, bool) {
			return mock.Result{Err: errors.New("image not found")}, args[0] == "create" && slices.Contains(args, "--hostname")
		}, 0, "image not found", resources},
		{"node not running", func(args []string, _ string) (mock.Result, bool) {
			return mock.Result{Stdout: inspectJSON(t, args[1], "created", map[docker.NetworkName]string{"sind-dev-net": "10.0.1.1"})},
				args[0] == "inspect" && strings.HasPrefix(args[1], "sind-dev-")
		}, 200 * time.Millisecond, "last probe error: probe container:", append(resources, nodes...)},
		{"mesh registration", func(args []string, _ string) (mock.Result, bool) {
			return mock.Result{Err: errors.New("dns container stopped")},
				args[0] == "cp" && len(args) == 3 && args[2] == "-" && strings.Contains(args[1], "sind-dns")
		}, 0, "dns container stopped", append(resources, nodes...)},
		{"enable slurm", failEnable, 0, "systemctl failed", append(resources, nodes...)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			realm := newRealmState(t)
			cfg := createCfg()
			cfg.Wait = tt.wait

			m, err := runCreate(t.Context(), t, cfg, false, realm.override(tt.override))

			require.ErrorContains(t, err, tt.wantErr)
			if tt.wait > 0 {
				require.ErrorIs(t, err, ErrNotReady)
			}
			assert.NotContains(t, err.Error(), "rolling back")
			assert.Subset(t, realm.made, tt.made, "Create made them before it failed")
			assert.Empty(t, realm.of(mesh.DefaultRealm, "dev"), "left behind by the rollback")
			assert.Equal(t, 1, countCalls(m.Calls, "network", "disconnect", "sind-dev-net", "sind-ssh"), "the SSH relay leaves the cluster network")
		})
	}
}

func TestCreate_CleansUpMeshWhenFreshlyCreated(t *testing.T) {
	// When the mesh was freshly created and Create fails, after the nodes
	// or before the resources, the mesh is cleaned up too.
	for _, tt := range []struct {
		name     string
		override func([]string, string) (mock.Result, bool)
		wantErr  string
	}{
		{"enableSlurm", failEnable, "systemctl failed"},
		{"resolveInfra", dnsInspectFails, "inspecting DNS container: container not running"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, err := runCreate(t.Context(), t, createCfg(), true, tt.override)

			require.ErrorContains(t, err, tt.wantErr)
			assert.True(t, meshRemoved(m), "mesh cleanup should remove mesh containers")
		})
	}
}

// meshRemoved reports whether m removed a mesh container.
func meshRemoved(m *mock.Executor) bool {
	return slices.ContainsFunc(m.Calls, func(c mock.Call) bool { return isMeshRm(c.Args) })
}

// isRealmListing reports whether args list every container of the realm,
// as hasOtherClusters does.
func isRealmListing(args []string) bool {
	return args[0] == "ps" && args[len(args)-1] == "label=sind.realm=sind"
}

// TestCreate_KeepsMeshOfOtherClusters covers a Manager that created the mesh
// for an earlier cluster and then serves a create that fails: the mesh stays
// for the earlier cluster.
func TestCreate_KeepsMeshOfOtherClusters(t *testing.T) {
	m, err := runCreate(t.Context(), t, createCfg(), true, func(args []string, stdin string) (mock.Result, bool) {
		if isRealmListing(args) {
			return mock.Result{Stdout: testutil.NDJSON(testutil.PsEntry{ID: "x", Names: "sind-first-controller",
				State: "running", Image: "img", Labels: "sind.cluster=first,sind.realm=sind"})}, true
		}
		return failEnable(args, stdin)
	})

	require.ErrorContains(t, err, "systemctl failed")
	assert.False(t, meshRemoved(m), "mesh kept for cluster first")
}

// TestCreate_KeepsMeshOnDuplicateName covers a create of a cluster that
// exists: the preflight check fails, and the existing cluster keeps its
// mesh.
func TestCreate_KeepsMeshOnDuplicateName(t *testing.T) {
	m, err := runCreate(t.Context(), t, createCfg(), true, func(args []string, stdin string) (mock.Result, bool) {
		if isRealmListing(args) {
			return mock.Result{Stdout: testutil.NDJSON(testutil.PsEntry{ID: "x", Names: "sind-dev-controller",
				State: "running", Image: "img", Labels: "sind.cluster=dev,sind.realm=sind"})}, true
		}
		return preflightConflict(args, stdin)
	})

	require.ErrorIs(t, err, ErrClusterExists)
	assert.False(t, meshRemoved(m), "mesh kept for the existing cluster dev")
}

// TestCreate_KeepsMeshWhenUsageUnknown covers a rollback that cannot tell
// whether clusters use the mesh: it keeps the mesh.
func TestCreate_KeepsMeshWhenUsageUnknown(t *testing.T) {
	m, err := runCreate(t.Context(), t, createCfg(), true, func(args []string, stdin string) (mock.Result, bool) {
		if isRealmListing(args) {
			return mock.Result{Err: fmt.Errorf("docker daemon unavailable")}, true
		}
		return failEnable(args, stdin)
	})

	require.ErrorContains(t, err, "systemctl failed")
	assert.False(t, meshRemoved(m))
}

// TestCreate_RollbackSkipsDeregistrationOfRemovedMesh covers the rollback
// of a create that made the mesh: the mesh goes, so the nodes are not
// deregistered from it first.
func TestCreate_RollbackSkipsDeregistrationOfRemovedMesh(t *testing.T) {
	failed := false
	m := createExecutor(t, func(args []string, stdin string) (mock.Result, bool) {
		if failed && args[0] == "ps" && args[len(args)-1] == "label=sind.cluster=dev" {
			return mock.Result{Stdout: testutil.NDJSON(testutil.PsEntry{ID: "a", Names: "sind-dev-controller",
				State: "running", Image: "img", Labels: "sind.cluster=dev,sind.realm=sind"})}, true
		}
		r, ok := failEnable(args, stdin)
		failed = failed || ok
		return r, ok
	})
	// The registration's read of known_hosts is answered after the failed
	// enable cancelled it too, so that it reads known_hosts once.
	m.IgnoreContext = true
	err := runCreateOn(t.Context(), t, m, createCfg(), true)

	require.ErrorContains(t, err, "systemctl failed")
	assert.True(t, meshRemoved(m))
	var reads int
	for _, call := range m.Calls {
		if call.Args[0] == "exec" && call.Args[1] == "sind-ssh" && len(call.Args) > 3 && call.Args[3] == "/root/.ssh/known_hosts" {
			reads++
		}
	}
	assert.Equal(t, 1, reads, "known_hosts read once, by the registration, not by the rollback")
}

func TestResolveMeshInfra_NoDNSContainer(t *testing.T) {
	var m mock.Executor
	m.OnCall = func(args []string, _ string) mock.Result {
		if args[0] == "inspect" {
			return mock.Result{Stderr: testutil.NoSuchContainer(args[1]), Err: testutil.ExitCode1(t)}
		}
		return mock.Result{Err: fmt.Errorf("unexpected call: %v", args)}
	}
	client := docker.NewClient(&m)

	_, _, err := resolveMeshInfra(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm))

	require.ErrorContains(t, err, "inspecting DNS container: sind-dns not found")
}

// TestResolveMeshInfra_StartsStoppedMesh covers a create after a host
// reboot: the stopped mesh starts, DNS first, and new nodes get the
// address the DNS container has now.
func TestResolveMeshInfra_StartsStoppedMesh(t *testing.T) {
	started := map[string]bool{}
	var m mock.Executor
	m.OnCall = func(args []string, _ string) mock.Result {
		switch {
		case args[0] == "inspect" && args[1] == "sind-dns":
			state, ips := "exited", map[docker.NetworkName]string(nil)
			if started["sind-dns"] {
				state, ips = "running", map[docker.NetworkName]string{"sind-mesh": "10.0.0.2"}
			}
			return mock.Result{Stdout: inspectJSON(t, "sind-dns", state, ips)}
		case args[0] == "inspect" && args[1] == "sind-ssh":
			return mock.Result{Stdout: inspectJSON(t, "sind-ssh", "exited", nil)}
		case args[0] == "start":
			if args[1] == "sind-ssh" {
				assert.True(t, started["sind-dns"], "DNS starts before the relay")
			}
			started[args[1]] = true
			return mock.Result{}
		case args[0] == "exec" && args[1] == "sind-ssh":
			return mock.Result{Stdout: "ssh-ed25519 AAAA-key\n"}
		case args[0] == "cp" && args[1] == "sind-dns:/Corefile":
			return mock.Result{Stdout: testutil.TarArchive("Corefile", emptyCorefileContent())}
		}
		return mock.Result{Err: fmt.Errorf("unexpected call: %v", args)}
	}
	client := docker.NewClient(&m)

	dnsIP, key, err := resolveMeshInfra(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm))

	require.NoError(t, err)
	assert.Equal(t, "10.0.0.2", dnsIP)
	assert.Equal(t, "ssh-ed25519 AAAA-key\n", key)
	assert.True(t, started["sind-ssh"])
}

func TestCreate_CleanupErrors(t *testing.T) {
	// When Create fails and the cleanup itself fails, the error carries the
	// original failure and the cleanup's, so the caller learns that
	// resources were left behind.
	for _, tt := range []struct {
		name    string
		fresh   bool                     // the create made the mesh
		cleanup func(args []string) bool // the calls of the cleanup that fail
		wantErr string
	}{
		{"resources", false, func(args []string) bool { return args[0] == "ps" },
			"\nrolling back: removing cluster resources (sind delete cluster removes what is left): "},
		// A failure other than IsNotFound, as of a daemon that is gone.
		{"mesh", true, isMeshRm, "\nrolling back: removing the mesh: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inCleanup := false
			_, err := runCreate(t.Context(), t, createCfg(), tt.fresh, func(args []string, stdin string) (mock.Result, bool) {
				if inCleanup && tt.cleanup(args) {
					return mock.Result{Err: fmt.Errorf("docker daemon unavailable")}, true
				}
				r, ok := failEnable(args, stdin)
				inCleanup = inCleanup || ok
				return r, ok
			})

			require.ErrorContains(t, err, "systemctl failed")
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Contains(t, err.Error(), "docker daemon unavailable")
		})
	}
}

// enabledOn is a happyOnCall override that records the containers that a
// unit is enabled on.
func enabledOn(containers *[]string) func([]string, string) (mock.Result, bool) {
	return func(args []string, _ string) (mock.Result, bool) {
		if isSystemctlEnable(args) {
			*containers = append(*containers, args[1])
		}
		return mock.Result{}, false
	}
}

func TestCreate_UnmanagedComputeSkipsSlurm(t *testing.T) {
	cfg := createCfg()
	cfg.Nodes[1].Managed = new(false)
	var slurmCmds []string
	m, err := runCreate(t.Context(), t, cfg, false, enabledOn(&slurmCmds))

	require.NoError(t, err)
	require.Len(t, createdNodes(m), 2)
	// Only controller should get slurm enabled, not unmanaged worker-0.
	assert.Equal(t, []string{"sind-dev-controller"}, slurmCmds)
}

func TestCreate_UnmanagedCluster(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController, Managed: new(false), BackupController: true,
				Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
			{Role: config.RoleSubmitter, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
			{Role: config.RoleWorker, Count: 1, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
		},
	}

	m, err := runCreate(t.Context(), t, cfg, false, nil)

	require.NoError(t, err)

	var volumes, nodes []string
	for _, c := range m.Calls {
		args := c.Args
		joined := strings.Join(args, " ")
		switch {
		case args[0] == "run" && args[1] == "--rm" && !isNsdelegateProbe(args):
			assert.Failf(t, "Slurm version discovered", "%v", args)
		case args[0] == "volume" && args[1] == "create":
			volumes = append(volumes, args[len(args)-1])
		case args[0] == "create" && strings.Contains(joined, "config-helper"):
			assert.Failf(t, "Slurm configuration written", "%v", args)
		case args[0] == "create":
			name, _ := testutil.ArgValue(args, "--name")
			nodes = append(nodes, name)
			labels := testutil.ArgValues(args, "--label")
			assert.Contains(t, labels, LabelManaged+"=false", name)
			assert.Contains(t, labels, LabelSlurmVersion+"=", name)
		case isSystemctlEnable(args), args[0] == "exec" && len(args) > 2 && args[2] == "scontrol":
			assert.Failf(t, "Slurm daemon touched", "%v", args)
		}
	}
	assert.ElementsMatch(t, []string{"sind-dev-config", "sind-dev-munge", "sind-dev-data", "sind-dev-state"}, volumes)
	assert.ElementsMatch(t, []string{"sind-dev-controller", "sind-dev-controller-backup", "sind-dev-submitter", "sind-dev-worker-0"}, nodes)
	assert.True(t, slices.ContainsFunc(m.Calls, func(c mock.Call) bool {
		return c.Args[0] == "run" && slices.Contains(c.Args, "sind-dev-munge-helper")
	}), "munge key written")
}

func TestCreate_SubmitterSkipsSlurm(t *testing.T) {
	cfg := createCfg()
	cfg.Nodes = slices.Insert(cfg.Nodes, 1, config.Node{Role: config.RoleSubmitter, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"})
	var slurmCmds []string
	m, err := runCreate(t.Context(), t, cfg, false, enabledOn(&slurmCmds))

	require.NoError(t, err)
	nodes := createdNodes(m)
	require.Len(t, nodes, 3)
	assert.Equal(t, "submitter", nodes["sind-dev-submitter"][LabelRole])
	// The controller gets slurmctld and the worker slurmd; the submitter
	// is skipped entirely.
	slices.Sort(slurmCmds)
	assert.Equal(t, []string{"sind-dev-controller", "sind-dev-worker-0"}, slurmCmds)
}

// --- Direct tests for unexported helpers ---

func TestResolveInfra_Errors(t *testing.T) {
	for _, tt := range []struct {
		name          string
		key, version  mock.Result
		wantErrSubstr string
	}{
		{"SSH key", mock.Result{Err: fmt.Errorf("ssh container crashed")}, mock.Result{Stdout: "slurm 25.11.0\n"}, "reading SSH public key"},
		{"Slurm version", mock.Result{Stdout: "ssh-ed25519 AAAA-key\n"}, mock.Result{Err: fmt.Errorf("image pull failed")}, "discovering Slurm version"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var m mock.Executor
			m.OnCall = func(args []string, _ string) mock.Result {
				switch {
				case args[0] == "inspect" && (args[1] == "sind-dns" || args[1] == "sind-ssh"):
					return mock.Result{Stdout: inspectJSON(t, "sind-dns", "running", map[docker.NetworkName]string{"sind-dev-net": "10.0.0.2"})}
				case args[0] == "exec" && args[1] == "sind-ssh":
					return tt.key
				case args[0] == "run" && args[1] == "--rm":
					return tt.version
				}
				return mock.Result{}
			}
			client := docker.NewClient(&m)

			_, _, _, err := resolveInfra(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), createCfg(), startPull(t.Context(), t.Context(), nil, client, nil, false))

			require.ErrorContains(t, err, tt.wantErrSubstr)
		})
	}
}

// setupNodesWith runs setupNodes for configs under ctx, polling every
// millisecond, against nodesOnCall with override.
func setupNodesWith(ctx context.Context, t *testing.T, override func([]string) (mock.Result, bool), configs ...nodeRunConfig) (*mock.Executor, []nodeResult, error) {
	t.Helper()
	m := &mock.Executor{OnCall: nodesOnCall(t, override)}
	results, err := setupNodesOn(ctx, m, configs...)
	return m, results, err
}

// setupNodesOn is setupNodesWith against m.
func setupNodesOn(ctx context.Context, m *mock.Executor, configs ...nodeRunConfig) ([]nodeResult, error) {
	client := docker.NewClient(m)
	return setupNodes(ctx, client, mesh.NewManager(client, mesh.DefaultRealm), mesh.DefaultRealm, "dev", "ssh-key", configs, &readiness{interval: time.Millisecond}, nil)
}

// controllerConfig is the run config of the controller of cluster dev.
var controllerConfig = nodeRunConfig{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "controller", Role: config.RoleController}

func TestSetupNodes_InspectError(t *testing.T) {
	// After the probes pass, the inspect for the node's addresses fails.
	inspects := 0
	_, _, err := setupNodesWith(t.Context(), t, func(args []string) (mock.Result, bool) {
		if args[0] == "inspect" {
			inspects++
			return mock.Result{Err: fmt.Errorf("inspect network error")}, inspects > 1
		}
		return mock.Result{}, false
	}, controllerConfig)

	require.ErrorContains(t, err, "inspecting node controller")
}

// A node whose setup fails waits for the inspect that runs alongside the
// setup, so that no docker call outlives setupNodes.
func TestSetupNodes_SetupErrorWaitsForTheInspect(t *testing.T) {
	var inspects atomic.Int32
	var inspected atomic.Bool
	_, _, err := setupNodesWith(t.Context(), t, func(args []string) (mock.Result, bool) {
		switch {
		case args[0] == "inspect" && inspects.Add(1) > 1: // the inspect after the probes
			time.Sleep(50 * time.Millisecond)
			inspected.Store(true)
		case strings.Contains(strings.Join(args, " "), "ssh-keyscan"):
			return failedSetup(t, 1, "", "ssh"), true
		}
		return mock.Result{}, false
	}, controllerConfig)

	require.ErrorContains(t, err, "node controller: setting up SSH")
	assert.True(t, inspected.Load(), "setupNodes returned before the inspect finished")
}

func TestSetupNodes_WaitsForMunge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, _, err := setupNodesWith(ctx, t, func(args []string) (mock.Result, bool) {
			return mock.Result{Stdout: "activating\n", Err: fmt.Errorf("exit status 3")},
				strings.HasSuffix(strings.Join(args, " "), "systemctl is-active munge")
		}, workerConfigs("worker-0")...)

		require.ErrorContains(t, err, "probe munge")
	})
}

func TestSetupNodes_SSHSetupError(t *testing.T) {
	for _, tt := range []struct {
		name   string
		result func(t *testing.T) mock.Result
		want   string
	}{
		{"inject key", func(t *testing.T) mock.Result {
			return failedSetup(t, 1, "mkdir: cannot create directory '/root/.ssh': Permission denied\n", "ssh")
		}, "node controller: setting up SSH: injecting SSH key and scanning host key: exit status 1: mkdir: cannot create directory '/root/.ssh': Permission denied"},
		{"host key", func(*testing.T) mock.Result {
			return mock.Result{Stdout: "# localhost:22 SSH-2.0-OpenSSH_9.0\n"}
		}, "node controller: setting up SSH: no ed25519 host key found"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.result(t)
			_, _, err := setupNodesWith(t.Context(), t, func(args []string) (mock.Result, bool) {
				return r, strings.Contains(strings.Join(args, " "), "ssh-keyscan")
			}, controllerConfig)

			require.ErrorContains(t, err, tt.want)
		})
	}
}

// The DNS records come before the known_hosts entries: without the records,
// registerNodes writes no entry, which a later delete of the cluster
// without containers would not find.
func TestRegisterNodes_DNSError(t *testing.T) {
	var m mock.Executor
	var relay atomic.Int64
	m.OnCall = func(args []string, _ string) mock.Result {
		// CopyFromContainer (read Corefile) fails
		if args[0] == "cp" && len(args) == 3 && args[2] == "-" {
			return mock.Result{Err: fmt.Errorf("dns container not running")}
		}
		// known_hosts is read and written with docker exec in the relay.
		if args[0] == "exec" {
			relay.Add(1)
		}
		return mock.Result{}
	}

	client := docker.NewClient(&m)
	meshMgr := mesh.NewManager(client, mesh.DefaultRealm)
	configs := []nodeRunConfig{{ClusterName: "dev", ShortName: "controller", Role: config.RoleController}}
	results := []nodeResult{{
		info:    &docker.ContainerInfo{ID: "id1", IPs: map[docker.NetworkName]string{"sind-dev-net": "10.0.1.1"}},
		hostKey: "ssh-ed25519 AAAA-key",
	}}

	err := registerNodes(t.Context(), meshMgr, "dev", configs, results)

	require.ErrorContains(t, err, "registering DNS")
	assert.Zero(t, relay.Load(), "calls that read or write known_hosts")
}

func TestRegisterNodes_KnownHostError(t *testing.T) {
	var m mock.Executor
	callIdx := 0
	m.OnCall = func(args []string, _ string) mock.Result {
		// CopyFromContainer (read Corefile)
		if args[0] == "cp" && len(args) == 3 && args[2] == "-" {
			return mock.Result{Stdout: emptyCorefileTar()}
		}
		// CopyToContainer (write Corefile)
		if args[0] == "cp" && args[1] == "-" {
			return mock.Result{}
		}
		// InspectContainer (state check before DNS reload)
		if args[0] == "inspect" && len(args) >= 2 && strings.Contains(args[1], "sind-dns") {
			return mock.Result{Stdout: dnsRunningInspectJSON}
		}
		// SignalContainer / StartContainer
		if args[0] == "kill" || args[0] == "start" {
			return mock.Result{}
		}
		// WriteFile of known_hosts → ExecWithStdin (exec -i)
		if args[0] == "exec" && args[1] == "-i" {
			callIdx++
			if callIdx == 1 {
				return mock.Result{Err: fmt.Errorf("container stopped")}
			}
			return mock.Result{}
		}
		return mock.Result{}
	}

	client := docker.NewClient(&m)
	meshMgr := mesh.NewManager(client, mesh.DefaultRealm)
	configs := []nodeRunConfig{{ClusterName: "dev", ShortName: "controller", Role: config.RoleController}}
	results := []nodeResult{{
		info:    &docker.ContainerInfo{ID: "id1", IPs: map[docker.NetworkName]string{"sind-dev-net": "10.0.1.1"}},
		hostKey: "ssh-ed25519 AAAA-key",
	}}

	err := registerNodes(t.Context(), meshMgr, "dev", configs, results)

	require.ErrorContains(t, err, "registering host key")
}

func TestLogExtraPrivileges(t *testing.T) {
	tests := []struct {
		name string
		cfg  nodeRunConfig
		want string // the notice's config, empty for none
	}{
		{"no privileges", nodeRunConfig{ShortName: "worker-0"}, ""},
		{"data volume and cvmfs volume", nodeRunConfig{ShortName: "worker-0", CVMFS: config.StorageVolume}, ""},
		{"capAdd", nodeRunConfig{ShortName: "worker-0", CapAdd: []string{"SYS_ADMIN", "NET_ADMIN"}}, "capAdd=[SYS_ADMIN,NET_ADMIN]"},
		{"devices", nodeRunConfig{ShortName: "worker-0", Devices: []string{"/dev/fuse"}}, "devices=[/dev/fuse]"},
		{"securityOpt", nodeRunConfig{ShortName: "worker-0", SecurityOpt: []string{"apparmor=unconfined"}}, "securityOpt=[apparmor=unconfined]"},
		{"data host path", nodeRunConfig{ShortName: "worker-0", DataHostPath: "/home/u/proj"}, "hostMounts=[/home/u/proj:/data]"},
		{"task/affinity", nodeRunConfig{ShortName: "worker-0", Role: config.RoleWorker, TaskAffinity: true, CapAdd: []string{"SYS_ADMIN"}}, "capAdd=[SYS_NICE,SYS_ADMIN]"},
		{"task/affinity and SYS_NICE", nodeRunConfig{ShortName: "worker-0", Role: config.RoleWorker, TaskAffinity: true, CapAdd: []string{"SYS_NICE"}}, "capAdd=[SYS_NICE]"},
		{"task/affinity dropped", nodeRunConfig{ShortName: "worker-0", Role: config.RoleWorker, TaskAffinity: true, CapDrop: []string{"ALL"}}, ""},
		{"task/affinity on the controller", nodeRunConfig{ShortName: "controller", Role: config.RoleController, TaskAffinity: true}, ""},
		{"all", nodeRunConfig{
			ShortName:     "worker-0",
			CapAdd:        []string{"SYS_ADMIN"},
			Devices:       []string{"/dev/fuse"},
			SecurityOpt:   []string{"apparmor=unconfined"},
			DataHostPath:  "/",
			DataMountPath: "/host",
			CVMFS:         config.StorageHostPath,
		}, "capAdd=[SYS_ADMIN] devices=[/dev/fuse] securityOpt=[apparmor=unconfined] hostMounts=[/:/host,/cvmfs:/cvmfs:ro]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
			logExtraPrivileges(sindlog.With(t.Context(), logger), []nodeRunConfig{tt.cfg})

			if tt.want == "" {
				assert.Empty(t, buf.String())
				return
			}
			assert.Contains(t, buf.String(), `level=INFO msg="extra privileges" node=worker-0 config="`+tt.want+`"`)
		})
	}
}

func TestEnableSlurm_ProbeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var m mock.Executor
		m.OnCall = func(args []string, _ string) mock.Result {
			if args[0] == "exec" && len(args) > 3 && args[2] == "systemctl" && args[3] == "enable" {
				return mock.Result{}
			}
			// scontrol ping always fails → probe times out
			if args[0] == "exec" && len(args) > 2 && args[2] == "scontrol" {
				return mock.Result{Err: fmt.Errorf("slurmctld not responding")}
			}
			return mock.Result{}
		}

		client := docker.NewClient(&m)
		configs := []nodeRunConfig{{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "controller", Role: config.RoleController, Managed: true}}

		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		err := enableSlurm(ctx, client, mesh.DefaultRealm, "dev", "sind-dev-controller", configs, 10*time.Millisecond, nil)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "node controller: timed out; last probe error: probe slurmctld: ")
	})
}

// TestEnableSlurm_HTTPProbeTimeout checks that a monitored controller whose
// slurmctld serves no HTTP is named in the error of its wait.
func TestEnableSlurm_HTTPProbeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var m mock.Executor
		m.OnCall = func(args []string, _ string) mock.Result {
			if args[0] == "exec" && len(args) > 2 && args[2] == "scontrol" {
				return mock.Result{Stdout: "Slurmctld(primary) at controller is UP\n"}
			}
			if args[0] == "exec" && len(args) > 2 && args[2] == "systemctl" {
				return mock.Result{}
			}
			return mock.Result{Err: fmt.Errorf("connection refused")}
		}

		client := docker.NewClient(&m)
		configs := []nodeRunConfig{{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "controller", Role: config.RoleController, Managed: true, Monitoring: true}}

		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		err := enableSlurm(ctx, client, mesh.DefaultRealm, "dev", "sind-dev-controller", configs, 10*time.Millisecond, nil)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "node controller: timed out; last probe error: probe slurmctld HTTP: ")
	})
}

func TestEnableSlurm_DBFirst(t *testing.T) {
	var m mock.Executor
	m.OnCall = func(args []string, _ string) mock.Result {
		if len(args) > 3 && args[2] == "systemctl" && args[3] == "is-active" {
			return mock.Result{Stdout: "active\n"}
		}
		if isSinfo(args) {
			return sinfoIdle(args)
		}
		return mock.Result{}
	}

	client := docker.NewClient(&m)
	configs := []nodeRunConfig{
		{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "controller", Role: config.RoleController, Managed: true},
		{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "db", Role: config.RoleDB, Managed: true},
		{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "worker-0", Role: config.RoleWorker, Managed: true},
	}

	err := enableSlurm(t.Context(), client, mesh.DefaultRealm, "dev", "sind-dev-controller", configs, 10*time.Millisecond, nil)
	require.NoError(t, err)

	// The db node's four calls (mariadb, SQL, slurmdbd, slurmdbd probe) come
	// first and in order; slurmctld and slurmd follow in either order.
	require.GreaterOrEqual(t, len(m.Calls), 4)
	assert.Equal(t, []string{"exec", "sind-dev-db", "systemctl", "enable", "--now", "mariadb"}, m.Calls[0].Args)
	assert.Equal(t, []string{"exec", "-i", "sind-dev-db", "mysql"}, m.Calls[1].Args)
	assert.Equal(t, []string{"exec", "sind-dev-db", "systemctl", "enable", "--now", "slurmdbd"}, m.Calls[2].Args)
	assert.Equal(t, []string{"exec", "sind-dev-db", "systemctl", "is-active", "slurmdbd"}, m.Calls[3].Args)
	var enabled []string
	for _, call := range m.Calls[4:] {
		assert.NotEqual(t, "sind-dev-db", call.Args[1], "db handled only in the first phase")
		if len(call.Args) > 4 && call.Args[3] == "enable" {
			enabled = append(enabled, call.Args[1]+" "+call.Args[5])
		}
	}
	assert.ElementsMatch(t, []string{"sind-dev-controller slurmctld", "sind-dev-worker-0 slurmd"}, enabled)
}

func TestEnableSlurm_DBFailedIsTerminal(t *testing.T) {
	exitErr := testutil.ExitCode1(t)
	var m mock.Executor
	m.OnCall = func(args []string, _ string) mock.Result {
		if len(args) > 4 && args[2] == "systemctl" && args[3] == "is-active" && args[4] == "slurmdbd" {
			return mock.Result{Stdout: "failed\n", Err: exitErr}
		}
		if len(args) > 2 && args[2] == "journalctl" {
			return mock.Result{Stdout: "slurmdbd: fatal: example\n"}
		}
		return mock.Result{}
	}

	client := docker.NewClient(&m)
	configs := []nodeRunConfig{
		{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "db", Role: config.RoleDB, Managed: true},
		{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "controller", Role: config.RoleController, Managed: true},
	}

	// No deadline: a failed slurmdbd unit must end the wait on its own.
	err := enableSlurm(t.Context(), client, mesh.DefaultRealm, "dev", "sind-dev-controller", configs, 10*time.Millisecond, nil)

	require.ErrorContains(t, err, "slurmdbd failed:\nslurmdbd: fatal: example")
	for _, call := range m.Calls {
		assert.NotEqual(t, "sind-dev-controller", call.Args[1], "controller untouched after the db failed")
	}
}

func TestEnableSlurm_DBEnableError(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", fmt.Errorf("mariadb failed"))
	client := docker.NewClient(&m)
	configs := []nodeRunConfig{
		{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "db", Role: config.RoleDB, Managed: true},
		{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "controller", Role: config.RoleController, Managed: true},
	}

	err := enableSlurm(t.Context(), client, mesh.DefaultRealm, "dev", "sind-dev-controller", configs, 10*time.Millisecond, nil)

	require.ErrorContains(t, err, "enabling mariadb on db")
	require.Len(t, m.Calls, 2, "enable, then the journal; the controller is untouched")
	assert.Equal(t, "journalctl", m.Calls[1].Args[2])
}

func TestEnableSlurm_UnmanagedDBSkipped(t *testing.T) {
	var m mock.Executor
	m.OnCall = func(args []string, _ string) mock.Result {
		if len(args) > 2 && args[2] == "scontrol" {
			return mock.Result{Stdout: "Slurmctld(primary) at controller is UP\n"}
		}
		return mock.Result{}
	}
	client := docker.NewClient(&m)
	configs := []nodeRunConfig{
		{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "controller", Role: config.RoleController, Managed: true},
		{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "db", Role: config.RoleDB},
	}

	err := enableSlurm(t.Context(), client, mesh.DefaultRealm, "dev", "sind-dev-controller", configs, 10*time.Millisecond, nil)

	require.NoError(t, err)
	require.NotEmpty(t, m.Calls)
	assert.Equal(t, []string{"exec", "sind-dev-controller", "systemctl", "enable", "--now", "slurmctld"}, m.Calls[0].Args,
		"slurmctld starts without waiting for the unmanaged db node")
	for _, call := range m.Calls {
		assert.NotEqual(t, "sind-dev-db", call.Args[1], "nothing runs on the unmanaged db node")
	}
}

func TestStartWatcher_Success(t *testing.T) {
	pipes := &mock.Pipes{}
	m := &mock.Executor{OnStart: pipes.OnStart}
	client := docker.NewClient(m)

	w, stop := startWatcher(t.Context(), client, "sind", "dev")
	assert.NotNil(t, w)
	// Close pipe writers to unblock scanner reads before stopping.
	pipes.CloseAll()
	stop()
	require.NotEmpty(t, m.Calls)
	assert.Equal(t, monitor.DockerRealmEventsArgs("sind", "dev"), m.Calls[0].Args, "the stream asks for the realm's cluster only")
}

func TestStartWatcher_Fallback(t *testing.T) {
	// When docker events fails to start, startWatcher returns nil
	// and callers fall back to poll-only mode.
	m := &mock.Executor{
		OnStart: func(_ []string) mock.StreamResult {
			return mock.StreamResult{Err: errors.New("docker not available")}
		},
	}
	client := docker.NewClient(m)

	w, stop := startWatcher(t.Context(), client, "sind", "dev")
	defer stop()
	assert.Nil(t, w)
}

func TestWaitReady_NilWatcher(t *testing.T) {
	// waitReady with nil watcher should fall back to UntilReady.
	containerName := ContainerName(mesh.DefaultRealm, "dev", "controller")
	var m mock.Executor
	m.AddResult(inspectJSON(t, string(containerName), "running", nil), "", nil)
	client := docker.NewClient(&m)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	probes := []probe.Probe{{Name: "container", Check: probe.ContainerRunning}}
	err := waitReady(ctx, client, containerName, probes, time.Millisecond, nil)
	require.NoError(t, err)
}

func TestWaitReady_WithWatcher(t *testing.T) {
	// waitReady with a watcher should use UntilReadyWithEvents.
	containerName := ContainerName(mesh.DefaultRealm, "dev", "controller")

	pipes := &mock.Pipes{}
	m := &mock.Executor{OnStart: pipes.OnStart}
	m.AddResult(inspectJSON(t, string(containerName), "running", nil), "", nil)
	client := docker.NewClient(m)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	w := monitor.NewWatcher(docker.NewClient(m), "sind-dev-", "dev")
	require.NoError(t, w.Start(ctx, nil))

	probes := []probe.Probe{{Name: "container", Check: probe.ContainerRunning}}
	err := waitReady(ctx, client, containerName, probes, time.Millisecond, w)
	require.NoError(t, err)

	cancel()
	pipes.CloseAll()
	w.Wait()
}

func TestSetupNodes_SkipsPassedProbes(t *testing.T) {
	// With the event watcher, the rounds while systemd boots run the
	// systemd probe alone: the container probe passed in the first round,
	// and only the docker events would tell that the container changed.
	// Without it, every round inspects the container again.
	for _, tt := range []struct {
		name     string
		watch    bool
		inspects int
	}{
		{"events", true, 2},
		{"poll only", false, 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pipes := &mock.Pipes{}
			defer pipes.CloseAll()
			booting := 3
			var m mock.Executor
			m.OnStart = pipes.OnStart
			m.OnCall = nodesOnCall(t, func(args []string) (mock.Result, bool) {
				if booting > 0 && strings.Contains(strings.Join(args, " "), "is-system-running") {
					booting--
					return mock.Result{Stdout: "starting\n"}, true
				}
				return mock.Result{}, false
			})
			client := docker.NewClient(&m)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var watcher *monitor.Watcher
			if tt.watch {
				w, stop := startWatcher(ctx, client, "sind", "dev")
				require.NotNil(t, w)
				defer func() {
					cancel()
					pipes.CloseAll()
					stop()
				}()
				watcher = w
			}
			configs := []nodeRunConfig{{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "worker-0", Role: config.RoleWorker}}

			_, err := setupNodes(ctx, client, mesh.NewManager(client, mesh.DefaultRealm), mesh.DefaultRealm, "dev", "ssh-key", configs,
				&readiness{interval: time.Millisecond}, watcher)

			require.NoError(t, err)
			assert.Equal(t, tt.inspects, countCalls(m.Calls, "inspect"), "the probe's inspects and the one for the addresses")
			assert.Equal(t, 4, countCalls(m.Calls, "exec", "sind-dev-worker-0", "sh", "-c", "systemctl is-system-running 2>/dev/null || true"))
		})
	}
}

func TestEnableService(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", nil)
	c := docker.NewClient(&m)

	err := enableService(t.Context(), c, "sind-dev-worker-0", "worker-0", probe.ServiceSlurmd)

	require.NoError(t, err)
	require.Len(t, m.Calls, 1)
	assert.Equal(t, []string{"exec", "sind-dev-worker-0", "systemctl", "enable", "--now", "slurmd"}, m.Calls[0].Args)
}

func TestEnableService_FailureCarriesJournal(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "Job for slurmd.service failed", fmt.Errorf("exit status 1"))
	m.AddResult("slurmd: error: memory cgroup controller is not available.\n", "", nil)
	c := docker.NewClient(&m)

	err := enableService(t.Context(), c, "sind-dev-worker-0", "worker-0", probe.ServiceSlurmd)

	require.ErrorContains(t, err, "enabling slurmd on worker-0: ")
	assert.Contains(t, err.Error(), "\nslurmd journal:\nslurmd: error: memory cgroup controller is not available.")
	require.Len(t, m.Calls, 2)
	assert.Equal(t,
		[]string{"exec", "sind-dev-worker-0", "journalctl", "-u", "slurmd", "-n", "20", "--no-pager", "-o", "cat"},
		m.Calls[1].Args)
}

// TestCreateInRealm checks that CreateInRealm sets up the realm's mesh
// before it creates the cluster.
func TestCreateInRealm(t *testing.T) {
	m := createExecutor(t, func(args []string, _ string) (mock.Result, bool) {
		if strings.Join(args, " ") == "network inspect sind-mesh --format {{json .Labels}}" {
			return mock.Result{Stdout: `{"sind.realm":"sind"}` + "\n"}, true
		}
		return mock.Result{}, false
	})
	client := docker.NewClient(m)
	meshMgr := mesh.NewManager(client, mesh.DefaultRealm)

	require.NoError(t, CreateInRealm(t.Context(), client, meshMgr, createCfg(), CreateOptions{Interval: time.Millisecond}))
	assert.Len(t, createdNodes(m), 2)
	calls := m.CallsSnapshot()
	first := slices.IndexFunc(calls, func(c mock.Call) bool { return c.Args[0] == "create" && slices.Contains(c.Args, "--hostname") })
	require.NotEqual(t, -1, first)
	assert.True(t, slices.ContainsFunc(calls[:first], func(c mock.Call) bool {
		return strings.Join(c.Args, " ") == "network inspect sind-mesh --format {{json .Labels}}"
	}), "the mesh is seen to before the nodes")
}

// TestCreateInRealm_MeshFails checks that CreateInRealm removes a mesh it
// made when its setup fails, as the progress step "rollback", joins a
// failure of that removal to the error, and leaves alone a mesh it did not
// make; it creates no node either way.
func TestCreateInRealm_MeshFails(t *testing.T) {
	const failed = "setting up mesh: inspecting mesh network: exit status 1: Error: No such object"
	for _, tc := range []struct {
		name     string
		override func([]string, string) (mock.Result, bool)
		err      string
		rollback string
	}{
		// happyOnCall finds no mesh network, creates it and then cannot
		// inspect it.
		{"removed", nil, failed, "step rollback: ok\n"},
		{"left", func(args []string, _ string) (mock.Result, bool) {
			return mock.Result{Err: errors.New("daemon gone")}, strings.Join(args, " ") == "network rm sind-mesh"
		}, failed + "\nrolling back: removing the mesh: removing mesh network: daemon gone", "step rollback: failed (target): removing mesh network: daemon gone\n"},
		{"not made", func(args []string, _ string) (mock.Result, bool) {
			return mock.Result{Err: errors.New("daemon gone")}, strings.Join(args, " ") == "network inspect sind-mesh --format {{json .Labels}}"
		}, "setting up mesh: checking mesh network: daemon gone", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, w := progresstest.Watch(t.Context(), t)
			m := createExecutor(t, tc.override)
			client := docker.NewClient(m)
			meshMgr := mesh.NewManager(client, mesh.DefaultRealm)

			err := CreateInRealm(ctx, client, meshMgr, createCfg(), CreateOptions{Interval: time.Millisecond})
			require.EqualError(t, err, tc.err)
			w.Finish()
			tree := testutil.WithoutCalls(w.Events())
			if tc.rollback == "" {
				assert.NotContains(t, tree, "rollback")
			} else {
				assert.True(t, strings.HasSuffix(tree, tc.rollback), tree)
			}
			assertNoNodeCreated(t, m)
		})
	}
}

// TestCreate_AppliesDefaults checks that Create gives a config the
// defaults that it leaves out, rather than nodes without an image or
// limits.
func TestCreate_AppliesDefaults(t *testing.T) {
	cfg := &config.Cluster{Kind: "Cluster", Name: "dev", Nodes: []config.Node{{Role: config.RoleController}, {Role: config.RoleWorker}}}
	m, err := runCreate(t.Context(), t, cfg, false, nil)
	require.NoError(t, err)

	var created int
	for _, c := range m.CallsSnapshot() {
		if c.Args[0] != "create" || !slices.Contains(c.Args, "--hostname") {
			continue
		}
		created++
		memory, _ := testutil.ArgValue(c.Args, "--memory")
		assert.Equal(t, config.DefaultMemory, memory)
		assert.Contains(t, c.Args, config.DefaultNodeImage())
	}
	assert.Equal(t, 2, created)
}
