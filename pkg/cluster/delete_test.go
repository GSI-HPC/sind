// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"archive/tar"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/internal/testutil"
	"github.com/GSI-HPC/sind/pkg/docker"
	sindlog "github.com/GSI-HPC/sind/pkg/log"
	"github.com/GSI-HPC/sind/pkg/mesh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- deleteContainers ---

func TestDeleteContainers(t *testing.T) {
	var m mock.Executor
	m.OnCall = func(_ []string, _ string) mock.Result { return mock.Result{} }
	c := docker.NewClient(&m)

	containers := []docker.ContainerListEntry{
		{Name: "sind-dev-controller"},
		{Name: "sind-dev-worker-0"},
	}
	err := deleteContainers(t.Context(), c, containers)

	require.NoError(t, err)
	require.Len(t, m.Calls, 2)
	// Order is nondeterministic (parallel removal).
	names := []string{m.Calls[0].Args[3], m.Calls[1].Args[3]}
	assert.ElementsMatch(t, []string{"sind-dev-controller", "sind-dev-worker-0"}, names)
}

// --- deleteNetwork ---

func TestDeleteNetwork(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", nil) // network rm
	c := docker.NewClient(&m)

	err := deleteNetwork(t.Context(), c, docker.NetworkName("sind-dev-net"))

	require.NoError(t, err)
	require.Len(t, m.Calls, 1)
	assert.Equal(t, []string{"network", "rm", "sind-dev-net"}, m.Calls[0].Args)
}

// --- deleteVolumes ---

func TestDeleteVolumes(t *testing.T) {
	var m mock.Executor
	m.OnCall = func(_ []string, _ string) mock.Result { return mock.Result{} }
	c := docker.NewClient(&m)

	volumes := []docker.VolumeName{"sind-dev-config", "sind-dev-munge", "sind-dev-data"}
	err := deleteVolumes(t.Context(), c, volumes)

	require.NoError(t, err)
	// Order is nondeterministic (parallel removal).
	args := make([][]string, 0, len(m.Calls))
	for _, call := range m.Calls {
		args = append(args, call.Args)
	}
	assert.ElementsMatch(t, [][]string{
		{"volume", "rm", "sind-dev-config"},
		{"volume", "rm", "sind-dev-munge"},
		{"volume", "rm", "sind-dev-data"},
	}, args)
}

// volumeRmOnCall serves docker volume rm with a result per volume name;
// volumes without one are removed.
func volumeRmOnCall(results map[string]mock.Result) func([]string, string) mock.Result {
	return func(args []string, _ string) mock.Result {
		return results[args[2]]
	}
}

// TestRemoveEach checks what deleteContainers, deleteNetwork and
// deleteVolumes share: every removal is tried, also past the docker call
// slots, a resource that is already gone is a success, and the other
// failures are joined in argument order, each naming its kind.
func TestRemoveEach(t *testing.T) {
	var m mock.Executor
	m.OnCall = volumeRmOnCall(map[string]mock.Result{
		"v-1": {Stderr: testutil.NoSuchVolume("v-1"), Err: testutil.ExitCode1(t)},
		"v-2": {Err: fmt.Errorf("permission denied")},
		"v-7": {Err: fmt.Errorf("device busy")},
	})
	var volumes []docker.VolumeName
	for i := range 40 {
		volumes = append(volumes, docker.VolumeName(fmt.Sprintf("v-%d", i)))
	}

	err := deleteVolumes(t.Context(), docker.NewClient(&m), volumes)

	require.EqualError(t, err, "removing volume v-2: permission denied\nremoving volume v-7: device busy")
	assert.Len(t, m.Calls, 40, "every volume is tried")

	var none mock.Executor
	require.NoError(t, deleteVolumes(t.Context(), docker.NewClient(&none), nil))
	assert.Empty(t, none.Calls)

	failing := docker.NewClient(&mock.Executor{OnCall: func([]string, string) mock.Result {
		return mock.Result{Err: fmt.Errorf("daemon gone")}
	}})
	assert.EqualError(t, deleteContainers(t.Context(), failing, []docker.ContainerListEntry{{Name: "sind-dev-controller"}}),
		"removing container sind-dev-controller: daemon gone")
	assert.EqualError(t, deleteNetwork(t.Context(), failing, "sind-dev-net"), "removing network sind-dev-net: daemon gone")
}

// volumeInUse is what docker writes to stderr, with exit code 1, when a
// volume is still mounted by a container.
const volumeInUse = "Error response from daemon: remove sind-dev-munge: volume is in use - [0123456789ab]\n"

// TestDeleteVolumes_StillInUse checks that a volume that stays in use is
// reported, not mistaken for one that is already gone and leaked. docker
// exits 1 for both, so only its stderr tells them apart.
func TestDeleteVolumes_StillInUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var m mock.Executor
		for range 6 {
			m.AddResult("", volumeInUse, testutil.ExitCode1(t))
		}
		c := docker.NewClient(&m)

		err := deleteVolumes(t.Context(), c, []docker.VolumeName{"sind-dev-munge"})
		require.ErrorContains(t, err, "removing volume sind-dev-munge: exit status 1: Error response from daemon: remove sind-dev-munge: volume is in use")
		assert.Len(t, m.Calls, 6)
	})
}

// --- deregisterMesh ---

// TestDeregisterMesh checks that the nodes of the cluster leave the
// Corefile and known_hosts, and those of another cluster stay.
func TestDeregisterMesh(t *testing.T) {
	corefile := strings.Replace(emptyCorefileContent(), "        fallthrough\n",
		"        10.0.1.1 controller.dev.sind.sind\n        10.0.1.2 worker-0.dev.sind.sind\n        10.0.9.1 controller.other.sind.sind\n        fallthrough\n", 1)
	require.Contains(t, corefile, "controller.other.sind.sind")
	base := meshDeregisterOnCall(
		"controller.dev.sind.sind ssh-ed25519 AAAA1\nworker-0.dev.sind.sind ssh-ed25519 AAAA2\ncontroller.other.sind.sind ssh-ed25519 AAAA3\n",
	)
	var m mock.Executor
	m.OnCall = func(args []string, stdin string) mock.Result {
		if args[0] == "cp" && args[1] == "sind-dns:/Corefile" {
			return mock.Result{Stdout: testutil.TarArchive("Corefile", corefile)}
		}
		return base(args, stdin)
	}
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	containers := []docker.ContainerListEntry{
		{Name: "sind-dev-controller"},
		{Name: "sind-dev-worker-0"},
	}
	deregisterMesh(t.Context(), mgr, "dev", containers)

	var corefiles, knownHosts []string
	for _, call := range m.Calls {
		switch {
		case call.Args[0] == "cp" && call.Args[1] == "-" && call.Args[2] == "sind-dns:/":
			tr := tar.NewReader(strings.NewReader(call.Stdin))
			hdr, err := tr.Next()
			require.NoError(t, err)
			assert.Equal(t, "Corefile", hdr.Name)
			data, err := io.ReadAll(tr)
			require.NoError(t, err)
			corefiles = append(corefiles, string(data))
		case call.Args[0] == "exec" && call.Args[1] == "-i" && call.Args[2] == "sind-ssh":
			knownHosts = append(knownHosts, call.Stdin)
		}
	}
	require.Len(t, corefiles, 1)
	assert.Contains(t, corefiles[0], "\n        10.0.9.1 controller.other.sind.sind\n        fallthrough\n")
	assert.NotContains(t, corefiles[0], ".dev.sind.sind")
	assert.Equal(t, []string{"controller.other.sind.sind ssh-ed25519 AAAA3\n"}, knownHosts)
}

func TestDeregisterMesh_Empty(t *testing.T) {
	var m mock.Executor
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	deregisterMesh(t.Context(), mgr, "dev", nil)
	assert.Empty(t, m.Calls)
}

// TestDeregisterMesh_DNSError verifies that a DNS-side failure during
// deregistration is logged and swallowed — the cluster is being torn down,
// stale records are harmless, and aborting would prevent the rest of the
// teardown from running.
func TestDeregisterMesh_DNSError(t *testing.T) {
	var m mock.Executor
	m.OnCall = func(args []string, _ string) mock.Result {
		// CopyFromContainer (read Corefile) fails
		if len(args) > 0 && args[0] == "cp" {
			return mock.Result{Err: fmt.Errorf("DNS container not running")}
		}
		return mock.Result{}
	}
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	containers := []docker.ContainerListEntry{
		{Name: "sind-dev-controller"},
	}
	deregisterMesh(t.Context(), mgr, "dev", containers)
}

func TestDeregisterMesh_KnownHostError(t *testing.T) {
	var m mock.Executor
	m.OnCall = func(args []string, _ string) mock.Result {
		// CopyFromContainer (read Corefile) → return valid Corefile
		if len(args) >= 2 && args[0] == "cp" && strings.Contains(args[1], "sind-dns") {
			return mock.Result{Stdout: testutil.TarArchive("Corefile", emptyCorefileContent())}
		}
		// CopyToContainer (write Corefile) → success
		if len(args) >= 2 && args[0] == "cp" && args[1] == "-" {
			return mock.Result{}
		}
		// InspectContainer (state check) → running
		if len(args) >= 2 && args[0] == "inspect" && strings.Contains(args[1], "sind-dns") {
			return mock.Result{Stdout: dnsRunningInspectJSON}
		}
		// Signal DNS → success
		if len(args) >= 2 && args[0] == "kill" {
			return mock.Result{}
		}
		// Start DNS → success
		if len(args) >= 2 && args[0] == "start" {
			return mock.Result{}
		}
		// ReadFile (known_hosts via exec cat) → fail
		if len(args) >= 2 && args[0] == "exec" {
			return mock.Result{Err: fmt.Errorf("SSH container not running")}
		}
		return mock.Result{}
	}
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	containers := []docker.ContainerListEntry{
		{Name: "sind-dev-controller"},
	}
	deregisterMesh(t.Context(), mgr, "dev", containers)
}

// TestDeregisterMesh_StartsStoppedMesh covers a delete after a host
// reboot: the stopped DNS container and relay start, DNS first, so the
// nodes leave known_hosts, which docker exec reads and writes in the
// relay, as well as the Corefile.
func TestDeregisterMesh_StartsStoppedMesh(t *testing.T) {
	started := map[string]bool{}
	var m mock.Executor
	m.OnCall = func(args []string, _ string) mock.Result {
		switch {
		case args[0] == "inspect" && (args[1] == "sind-dns" || args[1] == "sind-ssh"):
			state := "exited"
			if started[args[1]] {
				state = "running"
			}
			return mock.Result{Stdout: inspectJSON(t, args[1], state, nil)}
		case args[0] == "start":
			if args[1] == "sind-ssh" {
				assert.True(t, started["sind-dns"], "DNS starts before the relay")
			}
			started[args[1]] = true
			return mock.Result{}
		case args[0] == "exec" && !started["sind-ssh"]:
			t.Errorf("docker exec in the stopped relay: %v", args)
			return mock.Result{Stderr: "Error response from daemon: container is not running\n", Err: fmt.Errorf("exit status 1")}
		case args[0] == "exec" && args[1] == "sind-ssh" && args[2] == "cat":
			return mock.Result{Stdout: "controller.dev.sind.sind ssh-ed25519 K1\ncontroller.other.sind.sind ssh-ed25519 K2\n"}
		case args[0] == "exec" && args[1] == "-i" && args[2] == "sind-ssh":
			return mock.Result{}
		case args[0] == "cp" && args[1] == "sind-dns:/Corefile":
			return mock.Result{Stdout: testutil.TarArchive("Corefile", emptyCorefileContent())}
		case args[0] == "cp", args[0] == "kill":
			return mock.Result{}
		}
		t.Errorf("unexpected docker call: %v", args)
		return mock.Result{Err: fmt.Errorf("unexpected call: %v", args)}
	}
	c := docker.NewClient(&m)

	deregisterMesh(t.Context(), mesh.NewManager(c, mesh.DefaultRealm), "dev", []docker.ContainerListEntry{{Name: "sind-dev-controller"}})
	assert.True(t, started["sind-ssh"], "relay started")
	var written []string
	for _, call := range m.Calls {
		if call.Args[0] == "exec" && call.Args[1] == "-i" && call.Args[2] == "sind-ssh" {
			written = append(written, call.Stdin)
		}
	}
	assert.Equal(t, []string{"controller.other.sind.sind ssh-ed25519 K2\n"}, written)
}

// TestDeregisterMesh_StartMeshError covers a mesh that cannot be inspected:
// the failure is a warning, and the removals are still tried.
func TestDeregisterMesh_StartMeshError(t *testing.T) {
	var m mock.Executor
	base := meshDeregisterOnCall("controller.dev.sind.sind ssh-ed25519 K1\n")
	m.OnCall = func(args []string, stdin string) mock.Result {
		if args[0] == "inspect" && args[1] == "sind-ssh" {
			return mock.Result{Err: fmt.Errorf("daemon gone")}
		}
		return base(args, stdin)
	}
	c := docker.NewClient(&m)
	var warned []string
	ctx := sindlog.WithWarn(t.Context(), func(msg string) { warned = append(warned, msg) })

	deregisterMesh(ctx, mesh.NewManager(c, mesh.DefaultRealm), "dev", []docker.ContainerListEntry{{Name: "sind-dev-controller"}})
	assert.Equal(t, []string{"starting the mesh to remove the deleted nodes from it: inspecting SSH container: daemon gone"}, warned)
	assert.Equal(t, 1, countCalls(m.Calls, "exec", "-i", "sind-ssh"), "known_hosts written")
	assert.Equal(t, 1, countCalls(m.Calls, "kill", "-s", "USR1", "sind-dns"), "CoreDNS reloaded")
}

// --- Delete Orchestrator ---

func TestDelete_FullCluster(t *testing.T) {
	var m mock.Executor
	exitErr := testutil.ExitCode1(t)
	m.OnCall = deleteOnCall(t, exitErr, "dev", deleteOnCallOpts{
		containers: []testutil.PsEntry{
			{ID: "a", Names: "sind-dev-controller", State: "running", Image: "img"},
			{ID: "b", Names: "sind-dev-worker-0", State: "running", Image: "img"},
		},
		networkExists: true,
		volumes:       []string{"config", "munge", "data"},
		otherClusters: false,
		knownHosts:    "controller.dev.sind.sind ssh-ed25519 K1\nworker-0.dev.sind.sind ssh-ed25519 K2\n",
	})
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	err := Delete(t.Context(), c, mgr, "dev")

	require.NoError(t, err)
}

func TestDelete_NonExistent(t *testing.T) {
	var m mock.Executor
	exitErr := testutil.ExitCode1(t)
	m.OnCall = deleteOnCall(t, exitErr, "gone", deleteOnCallOpts{
		containers:    nil,
		networkExists: false,
		volumes:       nil,
	})
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	err := Delete(t.Context(), c, mgr, "gone")

	require.NoError(t, err)
}

func TestDelete_Partial(t *testing.T) {
	// Partial cluster: containers gone, but network and some volumes remain
	var m mock.Executor
	exitErr := testutil.ExitCode1(t)
	m.OnCall = deleteOnCall(t, exitErr, "dev", deleteOnCallOpts{
		containers:    nil,
		networkExists: true,
		volumes:       []string{"config", "data"}, // munge already gone
		otherClusters: true,                       // other clusters exist
	})
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	err := Delete(t.Context(), c, mgr, "dev")

	require.NoError(t, err)
}

func TestDelete_PreserveMesh(t *testing.T) {
	// Other clusters exist, mesh should be preserved
	var m mock.Executor
	exitErr := testutil.ExitCode1(t)
	m.OnCall = deleteOnCall(t, exitErr, "dev", deleteOnCallOpts{
		containers: []testutil.PsEntry{
			{ID: "a", Names: "sind-dev-controller", State: "running", Image: "img"},
		},
		networkExists: true,
		volumes:       []string{"config", "munge", "data"},
		otherClusters: true,
		knownHosts:    "controller.dev.sind.sind ssh-ed25519 K1\n",
	})
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	err := Delete(t.Context(), c, mgr, "dev")

	require.NoError(t, err)
}

func TestDelete_ListResourcesError(t *testing.T) {
	var m mock.Executor
	m.OnCall = func(_ []string, _ string) mock.Result {
		return mock.Result{Err: fmt.Errorf("docker ps failed")}
	}
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	err := Delete(t.Context(), c, mgr, "dev")

	require.ErrorContains(t, err, "listing containers")
}

// TestDelete_DeregisterMeshFailureContinues verifies that a failure during
// DNS record removal does not abort the whole delete — the cluster is being
// torn down and the orchestrator should continue removing containers,
// network and volumes.
func TestDelete_DeregisterMeshFailureContinues(t *testing.T) {
	var m mock.Executor
	exitErr := testutil.ExitCode1(t)
	m.OnCall = deleteOnCall(t, exitErr, "dev", deleteOnCallOpts{
		containers: []testutil.PsEntry{
			{ID: "a", Names: "sind-dev-controller", State: "running", Image: "img"},
		},
		networkExists:  true,
		volumes:        []string{"config", "munge", "data"},
		deregisterFail: true,
		otherClusters:  true, // skip CleanupMesh to keep the test focused
	})
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	err := Delete(t.Context(), c, mgr, "dev")
	require.NoError(t, err)

	// Cluster container and network removal must have happened despite the
	// failed DNS update.
	var rmCount, netRm int
	for _, call := range m.Calls {
		switch {
		case len(call.Args) >= 3 && call.Args[0] == "rm" && call.Args[1] == "-f":
			rmCount++
		case len(call.Args) >= 3 && call.Args[0] == "network" && call.Args[1] == "rm":
			netRm++
		}
	}
	assert.Equal(t, 1, rmCount, "container removed")
	assert.Equal(t, 1, netRm, "network removed")
}

func TestDelete_ContainerRemoveError(t *testing.T) {
	var m mock.Executor
	exitErr := testutil.ExitCode1(t)
	m.OnCall = deleteOnCall(t, exitErr, "dev", deleteOnCallOpts{
		containers: []testutil.PsEntry{
			{ID: "a", Names: "sind-dev-controller", State: "running", Image: "img"},
		},
		networkExists:       true,
		volumes:             []string{"config", "munge", "data"},
		containerRemoveFail: true,
		knownHosts:          "controller.dev.sind.sind ssh-ed25519 K1\n",
	})
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	err := Delete(t.Context(), c, mgr, "dev")

	require.ErrorContains(t, err, "removing container")
}

func TestDelete_NetworkRemoveError(t *testing.T) {
	var m mock.Executor
	exitErr := testutil.ExitCode1(t)
	m.OnCall = deleteOnCall(t, exitErr, "dev", deleteOnCallOpts{
		containers:        nil,
		networkExists:     true,
		volumes:           nil,
		networkRemoveFail: true,
	})
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	err := Delete(t.Context(), c, mgr, "dev")

	require.ErrorContains(t, err, "removing network")
}

// TestDelete_DetachesForeignContainers covers the mesh's SSH relay and
// containers outside sind, such as kind nodes, attached to the cluster
// network: they are detached so that the network can go, stopped ones too,
// so that they can start again without it, and they are not removed. The
// relay stays stopped when the mesh could not be started.
func TestDelete_DetachesForeignContainers(t *testing.T) {
	var m mock.Executor
	m.OnCall = deleteOnCall(t, testutil.ExitCode1(t), "dev", deleteOnCallOpts{
		containers: []testutil.PsEntry{
			{ID: "a", Names: "sind-dev-controller", State: "running", Image: "img", Labels: "sind.realm=sind,sind.cluster=dev,sind.role=controller"},
		},
		networkExists: true,
		volumes:       []string{"config"},
		otherClusters: true,
		knownHosts:    "controller.dev.sind.sind ssh-ed25519 K1\n",
		networkContainers: []testutil.PsEntry{
			{Names: "kind-control-plane", State: "running"},
			{Names: "sind-ssh", State: "exited"},
		},
	})
	c := docker.NewClient(&m)

	err := Delete(t.Context(), c, mesh.NewManager(c, mesh.DefaultRealm), "dev")

	require.NoError(t, err)
	var disconnected []string
	for i, call := range m.Calls {
		switch {
		case call.Args[0] == "network" && call.Args[1] == "disconnect":
			disconnected = append(disconnected, call.Args[3])
		case call.Args[0] == "network" && call.Args[1] == "rm":
			assert.Len(t, disconnected, 2, "detached before network rm (call %d)", i)
		case call.Args[0] == "rm":
			assert.NotEqual(t, "kind-control-plane", call.Args[3], "foreign container removed")
		}
	}
	assert.Equal(t, []string{"kind-control-plane", "sind-ssh"}, disconnected)
}

func TestDelete_DetachError(t *testing.T) {
	var m mock.Executor
	m.OnCall = deleteOnCall(t, testutil.ExitCode1(t), "dev", deleteOnCallOpts{
		networkExists:     true,
		otherClusters:     true,
		networkContainers: []testutil.PsEntry{{Names: "kind-control-plane", State: "running"}},
		disconnectFail:    true,
	})
	c := docker.NewClient(&m)

	err := Delete(t.Context(), c, mesh.NewManager(c, mesh.DefaultRealm), "dev")

	require.ErrorContains(t, err, "detaching containers from network sind-dev-net")
}

func TestDelete_HasOtherClustersError(t *testing.T) {
	var m mock.Executor
	exitErr := testutil.ExitCode1(t)
	m.OnCall = deleteOnCall(t, exitErr, "dev", deleteOnCallOpts{
		containers:    nil,
		networkExists: false,
		volumes:       []string{"config"},
	})
	// Override OnCall to make hasOtherClusters fail.
	inner := m.OnCall
	callCount := 0
	m.OnCall = func(args []string, stdin string) mock.Result {
		// The second "ps" call is hasOtherClusters (the first is listClusterResources).
		if args[0] == "ps" {
			callCount++
			if callCount == 2 {
				return mock.Result{Err: fmt.Errorf("docker daemon unreachable")}
			}
		}
		return inner(args, stdin)
	}
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	err := Delete(t.Context(), c, mgr, "dev")

	require.ErrorContains(t, err, "listing containers")
}

func TestDelete_VolumeRemoveError(t *testing.T) {
	var m mock.Executor
	exitErr := testutil.ExitCode1(t)
	m.OnCall = deleteOnCall(t, exitErr, "dev", deleteOnCallOpts{
		containers:       nil,
		networkExists:    false,
		volumes:          []string{"config"},
		volumeRemoveFail: true,
	})
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	err := Delete(t.Context(), c, mgr, "dev")

	require.ErrorContains(t, err, "removing volume")
}

func TestDelete_CleanupMeshError(t *testing.T) {
	// No other clusters → CleanupMesh runs and fails.
	var m mock.Executor
	exitErr := testutil.ExitCode1(t)
	m.OnCall = deleteOnCall(t, exitErr, "dev", deleteOnCallOpts{
		containers:    nil,
		networkExists: false,
		volumes:       []string{"config"},
		otherClusters: false,
	})
	// Override: make CleanupMesh's `rm -f` of the SSH keygen container
	// fail with a real (non-IsNotFound) error.
	inner := m.OnCall
	m.OnCall = func(args []string, stdin string) mock.Result {
		if len(args) >= 4 && args[0] == "rm" && args[3] == "sind-ssh-keygen" {
			return mock.Result{Err: fmt.Errorf("docker daemon unreachable")}
		}
		return inner(args, stdin)
	}
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)

	err := Delete(t.Context(), c, mgr, "dev")

	require.ErrorContains(t, err, "removing SSH keygen container")
}

// TestDelete_LastClusterWarnsDetached covers the last cluster of a realm
// with external containers on the mesh: the mesh goes, so they are detached,
// and a warning names them, as a cluster created later is not connected to
// them.
func TestDelete_LastClusterWarnsDetached(t *testing.T) {
	var m mock.Executor
	m.OnCall = deleteOnCall(t, testutil.ExitCode1(t), "dev", deleteOnCallOpts{
		containers:    []testutil.PsEntry{{ID: "a", Names: "sind-dev-controller", State: "running", Image: "img"}},
		networkExists: true,
		meshContainers: []testutil.PsEntry{
			{Names: "sind-dns", State: "running", Labels: "sind.realm=sind"},
			{Names: "kind-worker", State: "exited"},
			{Names: "kind-control-plane", State: "running"},
		},
	})
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)
	var warned []string
	mgr.OnWarning = func(msg string) { warned = append(warned, msg) }

	err := Delete(t.Context(), c, mgr, "dev")

	require.NoError(t, err)
	assert.Equal(t, []string{"deleting the last cluster of realm sind detached kind-control-plane, kind-worker from its networks: " +
		"a cluster created later is not connected to them; run sind connect container kind-control-plane kind-worker after creating it"}, warned)
	assert.Equal(t, 1, countCalls(m.Calls, "network", "disconnect", "sind-mesh", "kind-worker"), "stopped container detached")
}

// TestDelete_LastClusterFailsAfterDetaching covers a removal of the mesh
// that fails after it detached the external containers: the warning still
// names those it detached, as a retry no longer finds them on the mesh.
// A failure before it detached them names none, and one where sind cannot
// tell names them all.
func TestDelete_LastClusterFailsAfterDetaching(t *testing.T) {
	const both = "deleting the last cluster of realm sind detached kind-control-plane, kind-worker from its networks: "
	for _, tc := range []struct {
		name    string
		fail    func(args []string) bool
		relist  bool // the listing after the failure fails
		match   string
		warning string
	}{
		{name: "network", fail: func(a []string) bool { return a[0] == "network" && a[1] == "rm" && a[2] == "sind-mesh" },
			match: "removing mesh network", warning: both},
		{name: "one detached", fail: func(a []string) bool { return a[0] == "network" && a[1] == "disconnect" && a[3] == "kind-worker" },
			match:   "detaching containers from mesh network",
			warning: "deleting the last cluster of realm sind detached kind-control-plane from its networks: "},
		{name: "before the mesh", fail: func(a []string) bool { return a[0] == "rm" && a[3] == "sind-dns" },
			match: "removing DNS container"},
		{name: "cannot tell", fail: func(a []string) bool { return a[0] == "network" && a[1] == "rm" && a[2] == "sind-mesh" },
			relist: true, match: "removing mesh network", warning: both},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := deleteOnCall(t, testutil.ExitCode1(t), "dev", deleteOnCallOpts{
				containers:    []testutil.PsEntry{{ID: "a", Names: "sind-dev-controller", State: "running", Image: "img"}},
				networkExists: true,
				meshContainers: []testutil.PsEntry{
					{Names: "sind-dns", State: "running", Labels: "sind.realm=sind"},
					{Names: "kind-worker", State: "exited"},
					{Names: "kind-control-plane", State: "running"},
				},
			})
			detached := map[string]bool{}
			failed, listed := false, 0
			var m mock.Executor
			m.OnCall = func(args []string, stdin string) mock.Result {
				switch {
				case tc.fail(args):
					failed = true
					return mock.Result{Err: fmt.Errorf("daemon unreachable")}
				case args[0] == "network" && args[1] == "disconnect" && args[2] == "sind-mesh":
					detached[args[3]] = true
				case args[0] == "ps" && args[len(args)-1] == "network=sind-mesh" && failed:
					if listed++; tc.relist {
						return mock.Result{Err: fmt.Errorf("daemon unreachable")}
					}
					var left []testutil.PsEntry
					for _, n := range []string{"kind-control-plane", "kind-worker"} {
						if !detached[n] {
							left = append(left, testutil.PsEntry{Names: n, State: "running"})
						}
					}
					return mock.Result{Stdout: testutil.NDJSON(left...)}
				}
				return inner(args, stdin)
			}
			c := docker.NewClient(&m)
			mgr := mesh.NewManager(c, mesh.DefaultRealm)
			var warned []string
			mgr.OnWarning = func(msg string) { warned = append(warned, msg) }

			err := Delete(t.Context(), c, mgr, "dev")

			require.ErrorContains(t, err, tc.match)
			assert.Equal(t, 1, listed, "the external containers listed again")
			if tc.warning == "" {
				assert.Empty(t, warned)
				return
			}
			require.Len(t, warned, 1)
			assert.True(t, strings.HasPrefix(warned[0], tc.warning), warned[0])
		})
	}
}

// TestDelete_LastClusterWithoutExternal covers the last cluster of a realm
// with nothing but sind's own containers on the mesh: no warning.
func TestDelete_LastClusterWithoutExternal(t *testing.T) {
	var m mock.Executor
	m.OnCall = deleteOnCall(t, testutil.ExitCode1(t), "dev", deleteOnCallOpts{
		networkExists:  true,
		meshContainers: []testutil.PsEntry{{Names: "sind-dns", State: "running", Labels: "sind.realm=sind"}},
	})
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)
	mgr.OnWarning = func(msg string) { t.Errorf("unexpected warning: %s", msg) }

	require.NoError(t, Delete(t.Context(), c, mgr, "dev"))
}

// TestDelete_ExternalListErrorContinues covers a failure to list the
// external containers before the mesh goes: it is logged, and the delete
// goes on without a warning.
func TestDelete_ExternalListErrorContinues(t *testing.T) {
	var m mock.Executor
	inner := deleteOnCall(t, testutil.ExitCode1(t), "dev", deleteOnCallOpts{
		networkExists:  true,
		meshContainers: []testutil.PsEntry{{Names: "kind-control-plane", State: "running"}},
	})
	failed := false
	m.OnCall = func(args []string, stdin string) mock.Result {
		if !failed && args[0] == "ps" && args[len(args)-1] == "network=sind-mesh" {
			failed = true
			return mock.Result{Err: fmt.Errorf("daemon unreachable")}
		}
		return inner(args, stdin)
	}
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)
	mgr.OnWarning = func(msg string) { t.Errorf("unexpected warning: %s", msg) }
	var logs strings.Builder
	ctx := sindlog.With(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)))

	require.NoError(t, Delete(ctx, c, mgr, "dev"))
	assert.Contains(t, logs.String(), "listing external containers failed, continuing")
	assert.Contains(t, logs.String(), "listing containers on the mesh: daemon unreachable")
}

// meshUpdates returns the recorded calls that update the realm's Corefile
// or known_hosts.
func meshUpdates(m *mock.Executor) []string {
	var out []string
	for _, c := range m.Calls {
		joined := strings.Join(c.Args, " ")
		if strings.HasPrefix(joined, "cp ") || strings.HasPrefix(joined, "exec sind-ssh") || strings.HasPrefix(joined, "exec -i sind-ssh") {
			out = append(out, joined)
		}
	}
	return out
}

// TestDelete_LastClusterSkipsDeregistration covers the last cluster of a
// realm: the mesh goes with it, so its nodes are not deregistered first.
func TestDelete_LastClusterSkipsDeregistration(t *testing.T) {
	var m mock.Executor
	m.OnCall = deleteOnCall(t, testutil.ExitCode1(t), "dev", deleteOnCallOpts{
		containers: []testutil.PsEntry{
			{ID: "a", Names: "sind-dev-controller", State: "running", Image: "img"},
		},
		networkExists: true,
		volumes:       []string{"config"},
		otherClusters: false,
	})
	c := docker.NewClient(&m)

	err := Delete(t.Context(), c, mesh.NewManager(c, mesh.DefaultRealm), "dev")

	require.NoError(t, err)
	assert.Empty(t, meshUpdates(&m))
	var removed []string
	for _, call := range m.Calls {
		if call.Args[0] == "rm" {
			removed = append(removed, call.Args[3])
		}
	}
	assert.Contains(t, removed, "sind-dns", "mesh removed")
}

// TestDelete_OtherClusterDeregisters covers a realm that keeps its mesh: the
// nodes leave the Corefile and known_hosts.
func TestDelete_OtherClusterDeregisters(t *testing.T) {
	var m mock.Executor
	m.OnCall = deleteOnCall(t, testutil.ExitCode1(t), "dev", deleteOnCallOpts{
		containers: []testutil.PsEntry{
			{ID: "a", Names: "sind-dev-controller", State: "running", Image: "img", Labels: "sind.realm=sind,sind.cluster=dev,sind.role=controller"},
		},
		networkExists: true,
		volumes:       []string{"config"},
		otherClusters: true,
		knownHosts:    "controller.dev.sind.sind ssh-ed25519 K1\n",
	})
	c := docker.NewClient(&m)

	err := Delete(t.Context(), c, mesh.NewManager(c, mesh.DefaultRealm), "dev")

	require.NoError(t, err)
	updates := meshUpdates(&m)
	assert.Contains(t, updates, "cp sind-dns:/Corefile -")
	assert.Contains(t, updates, "exec sind-ssh cat /root/.ssh/known_hosts")
	for _, call := range m.Calls {
		if call.Args[0] == "rm" {
			assert.NotEqual(t, "sind-dns", call.Args[3], "mesh kept")
		}
	}
}

// --- DeleteAll ---

// realmFake answers the calls of DeleteAll for a realm whose clusters have
// the given nodes. Clusters in containersOnly have labelled containers but
// unlabelled networks and volumes (sind before v0.9.0). fail answers a call
// first when it returns true.
type realmFake struct {
	t              *testing.T
	clusters       map[string][]string
	containersOnly map[string]bool
	fail           func(args []string) bool
}

func (f *realmFake) onCall(args []string, _ string) mock.Result {
	if f.fail != nil && f.fail(args) {
		return mock.Result{Err: fmt.Errorf("docker daemon unavailable")}
	}
	joined := strings.Join(args, " ")
	notFound := mock.Result{Stderr: "Error: No such object\n", Err: testutil.ExitCode1(f.t)}
	lsEntries := func() string {
		var lines []string
		for name := range f.clusters {
			if !f.containersOnly[name] {
				lines = append(lines, fmt.Sprintf(`{"Name":"sind-%s-net","Labels":"sind.cluster=%s,sind.realm=sind"}`, name, name))
			}
		}
		return strings.Join(lines, "\n")
	}
	switch {
	case strings.HasPrefix(joined, "network ls"), strings.HasPrefix(joined, "volume ls"):
		return mock.Result{Stdout: lsEntries()}
	case args[0] == "ps":
		filter := args[len(args)-1]
		var entries []testutil.PsEntry
		for name, nodes := range f.clusters {
			if filter != "label=sind.cluster" && filter != "label=sind.cluster="+name {
				continue
			}
			for _, n := range nodes {
				entries = append(entries, testutil.PsEntry{ID: n, Names: "sind-" + name + "-" + n, State: "running", Image: "img",
					Labels: "sind.cluster=" + name + ",sind.realm=sind"})
			}
		}
		if len(entries) == 0 {
			return mock.Result{}
		}
		return mock.Result{Stdout: testutil.NDJSON(entries...)}
	case args[0] == "network" && args[1] == "inspect":
		for name := range f.clusters {
			if args[2] == "sind-"+name+"-net" {
				return mock.Result{Stdout: "{}\n"}
			}
		}
		return notFound
	case args[0] == "volume" && args[1] == "inspect":
		for name := range f.clusters {
			if args[2] == "sind-"+name+"-config" {
				return mock.Result{Stdout: "{}\n"}
			}
		}
		return notFound
	case args[0] == "rm", args[0] == "network" && (args[1] == "rm" || args[1] == "disconnect"), args[0] == "volume" && args[1] == "rm":
		return mock.Result{}
	case args[0] == "cp" && args[1] == "sind-dns:/Corefile":
		var entries []string
		for name, nodes := range f.clusters {
			for _, n := range nodes {
				entries = append(entries, "10.0.0.1 "+DNSName(n, name, "sind"))
			}
		}
		slices.Sort(entries)
		return mock.Result{Stdout: testutil.TarArchive("Corefile", corefileWith(entries))}
	case args[0] == "cp", args[0] == "kill":
		return mock.Result{}
	case joined == "inspect sind-dns --type container":
		return mock.Result{Stdout: dnsRunningInspectJSON}
	case joined == "inspect sind-ssh --type container":
		return mock.Result{Stdout: sshRunningInspectJSON}
	case args[0] == "inspect" && isStackContainer(args[1]):
		return notFound
	case args[0] == "exec":
		return mock.Result{}
	}
	f.t.Errorf("unexpected docker call: %s", joined)
	return mock.Result{Err: fmt.Errorf("unexpected call: %s", joined)}
}

// removed returns the containers, networks and volumes m removed.
func removed(m *mock.Executor) []string {
	var out []string
	for _, c := range m.Calls {
		switch {
		case c.Args[0] == "rm":
			out = append(out, c.Args[3])
		case c.Args[0] == "network" && c.Args[1] == "rm", c.Args[0] == "volume" && c.Args[1] == "rm":
			out = append(out, c.Args[2])
		}
	}
	return out
}

func TestDeleteAll(t *testing.T) {
	f := &realmFake{t: t,
		clusters: map[string][]string{
			"dev":    {"controller", "worker-0"},
			"test":   {"controller"},
			"legacy": {"controller"}, // found by its containers only
		},
		containersOnly: map[string]bool{"legacy": true},
	}
	var m mock.Executor
	m.OnCall = f.onCall
	c := docker.NewClient(&m)

	err := DeleteAll(t.Context(), c, mesh.NewManager(c, mesh.DefaultRealm))

	require.NoError(t, err)
	got := removed(&m)
	assert.Subset(t, got, []string{
		"sind-dev-controller", "sind-dev-worker-0", "sind-test-controller", "sind-legacy-controller",
		"sind-dev-net", "sind-test-net", "sind-legacy-net",
		"sind-ssh", "sind-dns", "sind-mesh", "sind-ssh-config",
	})
	assert.Empty(t, meshUpdates(&m), "no deregistration from a mesh that goes")
	n := len(m.Calls)
	assert.Equal(t, "volume rm sind-ssh-config", strings.Join(m.Calls[n-1].Args, " "), "mesh removed last")
	ls := slices.IndexFunc(m.Calls, func(c mock.Call) bool {
		return strings.Join(c.Args, " ") == "volume ls --format json --filter label=com.docker.compose.project=sind-mesh"
	})
	rm := slices.IndexFunc(m.Calls, func(c mock.Call) bool { return strings.Join(c.Args, " ") == "network rm sind-mesh" })
	assert.Positive(t, ls)
	assert.Less(t, ls, rm, "the monitoring volumes before the mesh")
}

// TestDeleteAll_MeshOnly covers a realm left with a mesh and no cluster, as
// after a killed create: the mesh is removed.
func TestDeleteAll_MeshOnly(t *testing.T) {
	f := &realmFake{t: t, clusters: map[string][]string{}}
	var m mock.Executor
	m.OnCall = f.onCall
	c := docker.NewClient(&m)

	err := DeleteAll(t.Context(), c, mesh.NewManager(c, mesh.DefaultRealm))

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"sind-ssh-keygen", "sind-ssh", "sind-dns", "sind-mesh", "sind-ssh-config"}, removed(&m))
}

// TestDeleteAll_ClusterFails covers one cluster that fails to delete: the
// others are deleted and deregistered, the mesh stays, and the error names
// the cluster.
func TestDeleteAll_ClusterFails(t *testing.T) {
	f := &realmFake{t: t,
		clusters: map[string][]string{"dev": {"controller"}, "test": {"controller"}},
		fail: func(args []string) bool {
			return args[0] == "rm" && args[3] == "sind-test-controller"
		},
	}
	var m mock.Executor
	m.OnCall = f.onCall
	c := docker.NewClient(&m)

	err := DeleteAll(t.Context(), c, mesh.NewManager(c, mesh.DefaultRealm))

	require.ErrorContains(t, err, "deleting cluster test")
	got := removed(&m)
	assert.Contains(t, got, "sind-dev-controller")
	assert.NotContains(t, got, "sind-dns", "mesh kept for test")

	// Only dev's node left the mesh.
	var corefile string
	for _, call := range m.Calls {
		if call.Args[0] == "cp" && call.Args[1] == "-" {
			corefile = call.Stdin
		}
	}
	require.NotEmpty(t, corefile, "Corefile rewritten")
	assert.Contains(t, meshUpdates(&m), "exec sind-ssh cat /root/.ssh/known_hosts")
}

// TestDeleteAll_ClusterFailsAfterContainers covers a cluster that fails
// after its containers are gone, at its network: its nodes leave the mesh
// too, as a later delete of it would find no containers to name them by.
// One whose listing failed has no nodes to name.
func TestDeleteAll_ClusterFailsAfterContainers(t *testing.T) {
	f := &realmFake{t: t,
		clusters: map[string][]string{"dev": {"controller"}, "test": {"controller"}, "prod": {"controller"}},
		fail: func(args []string) bool {
			return args[0] == "network" && args[1] == "rm" && args[2] == "sind-test-net" ||
				args[0] == "ps" && args[len(args)-1] == "label=sind.cluster=prod"
		},
	}
	var hosts string
	var m mock.Executor
	m.OnCall = func(args []string, stdin string) mock.Result {
		switch strings.Join(args[:min(3, len(args))], " ") {
		case "exec sind-ssh cat":
			return mock.Result{Stdout: "controller.dev.sind.sind ssh-ed25519 A\ncontroller.test.sind.sind ssh-ed25519 B\n" +
				"controller.prod.sind.sind ssh-ed25519 C\n"}
		case "exec -i sind-ssh":
			hosts = stdin
			return mock.Result{}
		}
		return f.onCall(args, stdin)
	}
	c := docker.NewClient(&m)

	err := DeleteAll(t.Context(), c, mesh.NewManager(c, mesh.DefaultRealm))

	require.ErrorContains(t, err, "deleting cluster test")
	require.ErrorContains(t, err, "deleting cluster prod")
	assert.Contains(t, removed(&m), "sind-test-controller")
	assert.Equal(t, "controller.prod.sind.sind ssh-ed25519 C\n", hosts)
}

func TestDeleteAll_ListError(t *testing.T) {
	f := &realmFake{t: t,
		clusters: map[string][]string{"dev": {"controller"}},
		fail: func(args []string) bool {
			return args[0] == "ps" && args[len(args)-1] == "label=sind.cluster=dev"
		},
	}
	var m mock.Executor
	m.OnCall = f.onCall
	c := docker.NewClient(&m)

	err := DeleteAll(t.Context(), c, mesh.NewManager(c, mesh.DefaultRealm))

	require.ErrorContains(t, err, "deleting cluster dev: listing containers")
}

func TestDeleteAll_DiscoveryErrors(t *testing.T) {
	for _, tt := range []struct {
		name  string
		fail  func(args []string) bool
		match string
	}{
		{"networks", func(a []string) bool { return a[0] == "network" && a[1] == "ls" }, "listing networks"},
		{"containers", func(a []string) bool { return a[0] == "ps" }, "listing containers"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &realmFake{t: t, clusters: map[string][]string{"dev": {"controller"}}, fail: tt.fail}
			var m mock.Executor
			m.OnCall = f.onCall
			c := docker.NewClient(&m)

			err := DeleteAll(t.Context(), c, mesh.NewManager(c, mesh.DefaultRealm))

			require.ErrorContains(t, err, tt.match)
			assert.Empty(t, removed(&m))
		})
	}
}

// --- helpers ---

// dnsRunningInspectJSON is a mock docker inspect result reporting the
// sind-dns container as running. Used by deregisterMesh tests to satisfy the
// container-state check that gates the DNS reload.
const dnsRunningInspectJSON = `[{"Id":"dns123","Name":"/sind-dns","State":{"Status":"running"},"Config":{"Labels":{}},"NetworkSettings":{"Networks":{}}}]`

// sshRunningInspectJSON is a mock docker inspect result reporting the
// sind-ssh relay as running, for the mesh start that precedes
// deregistration.
const sshRunningInspectJSON = `[{"Id":"ssh123","Name":"/sind-ssh","State":{"Status":"running"},"Config":{"Labels":{}},"NetworkSettings":{"Networks":{}}}]`

// meshDeregisterOnCall returns a mock OnCall that handles RemoveDNSRecords
// and RemoveKnownHosts operations for deregisterMesh tests.
func meshDeregisterOnCall(knownHostsContent string) func([]string, string) mock.Result {
	return func(args []string, _ string) mock.Result {
		if len(args) == 0 {
			return mock.Result{}
		}
		switch {
		// CopyFromContainer: docker cp sind-dns:/Corefile -
		case args[0] == "cp" && len(args) >= 2 && strings.Contains(args[1], "sind-dns"):
			return mock.Result{Stdout: testutil.TarArchive("Corefile", emptyCorefileContent())}
		// CopyToContainer: docker cp - sind-dns:/
		case args[0] == "cp" && len(args) >= 2 && args[1] == "-":
			return mock.Result{}
		// InspectContainer: docker inspect sind-dns (state check before reload)
		case args[0] == "inspect" && len(args) >= 2 && strings.Contains(args[1], "sind-dns"):
			return mock.Result{Stdout: dnsRunningInspectJSON}
		// InspectContainer: docker inspect sind-ssh (mesh start)
		case args[0] == "inspect" && len(args) >= 2 && args[1] == "sind-ssh":
			return mock.Result{Stdout: sshRunningInspectJSON}
		// Signal: docker kill -s HUP sind-dns
		case args[0] == "kill":
			return mock.Result{}
		// Start: docker start sind-dns (DNS reload)
		case args[0] == "start":
			return mock.Result{}
		// ReadFile: docker exec sind-ssh cat /root/.ssh/known_hosts
		case args[0] == "exec" && len(args) >= 3 && args[2] == "cat":
			return mock.Result{Stdout: knownHostsContent}
		// ReplaceFile: docker exec -i sind-ssh sh -c SCRIPT sh /root/.ssh/known_hosts N
		case args[0] == "exec" && len(args) >= 2 && args[1] == "-i":
			return mock.Result{}
		}
		return mock.Result{}
	}
}

// deleteOnCallOpts configures the behavior of deleteOnCall.
type deleteOnCallOpts struct {
	containers          []testutil.PsEntry
	networkExists       bool
	volumes             []string // volume type suffixes that exist, e.g. ["config", "munge", "data"]
	otherClusters       bool
	knownHosts          string
	deregisterFail      bool
	containerRemoveFail bool
	networkRemoveFail   bool
	volumeRemoveFail    bool
	corefile            []string           // the host entries of the mesh DNS
	networkContainers   []testutil.PsEntry // containers still attached to the cluster network
	meshContainers      []testutil.PsEntry // containers on the mesh network
	disconnectFail      bool
}

// deleteOnCall returns a mock OnCall handler for the Delete orchestrator tests.
// It dispatches based on docker command arguments to simulate the full delete flow.
func deleteOnCall(t *testing.T, exitErr *exec.ExitError, clusterName string, opts deleteOnCallOpts) func([]string, string) mock.Result {
	t.Helper()
	containerJSON := ""
	if len(opts.containers) > 0 {
		containerJSON = testutil.NDJSON(opts.containers...)
	}
	// Track which phase we're in based on calls.
	listClusterDone := false

	return func(args []string, _ string) mock.Result {
		if len(args) == 0 {
			return mock.Result{}
		}

		switch {
		// docker ps -a --filter network=... (DisconnectAll)
		case args[0] == "ps" && args[len(args)-1] == "network=sind-"+clusterName+"-net":
			return mock.Result{Stdout: testutil.NDJSON(opts.networkContainers...)}

		// docker ps -a --filter network=sind-mesh (ExternalContainers, DisconnectAll)
		case args[0] == "ps" && args[len(args)-1] == "network=sind-mesh":
			return mock.Result{Stdout: testutil.NDJSON(opts.meshContainers...)}

		// docker ps -a ... (ListContainers or hasOtherClusters)
		case args[0] == "ps":
			filterVal := ""
			for i, a := range args {
				if a == "--filter" && i+1 < len(args) {
					filterVal = args[i+1]
				}
			}

			if !listClusterDone && strings.Contains(filterVal, "="+clusterName) {
				// listClusterResources: return cluster containers
				listClusterDone = true
				return mock.Result{Stdout: containerJSON}
			}
			// hasOtherClusters: return other cluster containers
			if opts.otherClusters {
				return mock.Result{Stdout: testutil.NDJSON(
					testutil.PsEntry{ID: "x", Names: "sind-other-controller", State: "running", Image: "img"},
				)}
			}
			return mock.Result{Stdout: ""}

		// docker network disconnect (DisconnectAll)
		case args[0] == "network" && args[1] == "disconnect":
			if opts.disconnectFail {
				return mock.Result{Err: fmt.Errorf("daemon unreachable")}
			}
			return mock.Result{}

		// docker network inspect (NetworkExists check)
		case args[0] == "network" && args[1] == "inspect":
			if opts.networkExists {
				return mock.Result{}
			}
			return mock.Result{Stderr: "Error: No such network\n", Err: exitErr}

		// docker network rm (deleteNetwork)
		case args[0] == "network" && args[1] == "rm":
			if opts.networkRemoveFail {
				return mock.Result{Err: fmt.Errorf("network has active endpoints")}
			}
			return mock.Result{}

		// docker volume ls --filter name=sind-<cluster>- (listClusterResources)
		case args[0] == "volume" && args[1] == "ls":
			var entries []string
			for _, v := range opts.volumes {
				entries = append(entries, `{"Name":"sind-`+clusterName+`-`+v+`","Driver":"local","Labels":""}`)
			}
			return mock.Result{Stdout: strings.Join(entries, "\n")}

		// docker volume rm (deleteVolumes)
		case args[0] == "volume" && args[1] == "rm":
			if opts.volumeRemoveFail {
				return mock.Result{Err: fmt.Errorf("volume in use")}
			}
			return mock.Result{}

		// docker kill (deleteContainers - best effort)
		case args[0] == "kill":
			return mock.Result{}

		// docker rm (deleteContainers or CleanupMesh)
		case args[0] == "rm":
			if opts.containerRemoveFail {
				return mock.Result{Err: fmt.Errorf("removal failed")}
			}
			return mock.Result{}

		// docker cp (DNS Corefile read/write for deregisterMesh)
		case args[0] == "cp":
			if opts.deregisterFail && strings.Contains(args[1], "sind-dns") {
				return mock.Result{Err: fmt.Errorf("DNS container not running")}
			}
			if len(args) >= 2 && strings.Contains(args[1], "sind-dns") {
				return mock.Result{Stdout: testutil.TarArchive("Corefile", corefileWith(opts.corefile))}
			}
			return mock.Result{}

		// docker inspect of a monitoring stack container: the realm has none
		case args[0] == "inspect" && len(args) >= 2 && isStackContainer(args[1]):
			return mock.Result{Stderr: testutil.NoSuchContainer(args[1]), Err: exitErr}

		// docker inspect sind-dns (state check before DNS reload)
		case args[0] == "inspect" && len(args) >= 2 && strings.Contains(args[1], "sind-dns"):
			return mock.Result{Stdout: dnsRunningInspectJSON}

		// docker inspect sind-ssh (mesh start before deregistration)
		case args[0] == "inspect" && len(args) >= 2 && args[1] == "sind-ssh":
			return mock.Result{Stdout: sshRunningInspectJSON}

		// docker kill -s HUP (DNS reload)
		case args[0] == "kill":
			return mock.Result{}

		// docker start sind-dns (DNS reload)
		case args[0] == "start":
			return mock.Result{}

		// docker exec (known_hosts read/write for deregisterMesh or CleanupMesh)
		case args[0] == "exec":
			if len(args) >= 3 && args[2] == "cat" {
				return mock.Result{Stdout: opts.knownHosts}
			}
			return mock.Result{}

		// docker container inspect (ContainerExists for CleanupMesh)
		case args[0] == "container" && args[1] == "inspect":
			if !opts.otherClusters {
				// Mesh containers exist during cleanup
				return mock.Result{}
			}
			return mock.Result{Stderr: testutil.NoSuchContainer(args[2]), Err: exitErr}
		}

		t.Logf("unhandled mock call: %v", args)
		return mock.Result{}
	}
}

// --- A delete after one that did not finish ---

// leftByDelete answers the calls of Delete for a cluster dev whose
// containers, network and volumes an earlier delete removed, in a realm
// with another cluster, whose mesh still has what entries and knownHosts
// say. fail answers a call first when it returns true.
func leftByDelete(t *testing.T, entries []string, knownHosts string, fail func(joined string) bool) *mock.Executor {
	base := deleteOnCall(t, testutil.ExitCode1(t), "dev", deleteOnCallOpts{
		otherClusters: true,
		corefile:      entries,
		knownHosts:    knownHosts,
	})
	return &mock.Executor{OnCall: func(args []string, stdin string) mock.Result {
		if fail != nil && fail(strings.Join(args, " ")) {
			return mock.Result{Stderr: "boom\n", Err: testutil.ExitCode1(t)}
		}
		return base(args, stdin)
	}}
}

// written returns what the last call whose joined arguments start with
// prefix got on its standard input, and whether there was one.
func written(m *mock.Executor, prefix string) (string, bool) {
	var stdin string
	var found bool
	for _, c := range m.Calls {
		if strings.HasPrefix(strings.Join(c.Args, " "), prefix) {
			stdin, found = c.Stdin, true
		}
	}
	return stdin, found
}

// TestDelete_FinishesAnEarlierDelete covers a cluster without containers,
// network and volumes whose nodes the mesh still knows: an earlier delete
// failed to deregister them, or was killed before it did. The delete
// removes them by the cluster's DNS domain, as no container names them.
func TestDelete_FinishesAnEarlierDelete(t *testing.T) {
	entries := []string{
		"10.0.0.2 controller.dev.sind.sind",
		"10.0.0.3 worker-0.dev.sind.sind",
		"10.0.0.4 controller.other.sind.sind",
	}
	const knownHosts = "controller.dev.sind.sind ssh-ed25519 A\ncontroller.other.sind.sind ssh-ed25519 B\nworker-0.dev.sind.sind ssh-ed25519 C\n"
	m := leftByDelete(t, entries, knownHosts, nil)
	c := docker.NewClient(m)
	mgr, warnings := stackMesh(c)

	require.NoError(t, Delete(t.Context(), c, mgr, "dev"))

	assert.Empty(t, *warnings)
	hosts, ok := written(m, "exec -i sind-ssh")
	require.True(t, ok, "known_hosts is written")
	assert.Equal(t, "controller.other.sind.sind ssh-ed25519 B\n", hosts)
	_, ok = written(m, "cp - sind-dns:/")
	require.True(t, ok, "the Corefile is written")
	assert.Zero(t, countCalls(m.Calls, "rm"), "nothing else is left to remove")
}

// TestDelete_NothingLeft covers the delete of a cluster that the realm
// does not know at all: it reads the Corefile and looks for the monitoring
// stack, starts nothing and writes nothing.
func TestDelete_NothingLeft(t *testing.T) {
	m := leftByDelete(t, []string{"10.0.0.4 controller.other.sind.sind"}, "controller.other.sind.sind ssh-ed25519 B\n", nil)
	c := docker.NewClient(m)
	mgr, warnings := stackMesh(c)

	require.NoError(t, Delete(t.Context(), c, mgr, "dev"))

	assert.Empty(t, *warnings)
	assert.Equal(t, []string{"cp sind-dns:/Corefile -"}, meshUpdates(m))
	assert.Zero(t, countCalls(m.Calls, "start"))
	assert.Zero(t, countCalls(m.Calls, "exec"))
}

// TestDelete_FinishesAnEarlierDelete_Failures covers what a delete does
// when it cannot finish the deregistration either: it warns, and keeps the
// DNS records, which tell the next delete that the nodes are still there,
// until the known_hosts entries are gone.
func TestDelete_FinishesAnEarlierDelete_Failures(t *testing.T) {
	entries := []string{"10.0.0.2 controller.dev.sind.sind"}
	const knownHosts = "controller.dev.sind.sind ssh-ed25519 A\n"
	tests := []struct {
		name, fail, warning string
		corefileWritten     bool
	}{
		{"look", "cp sind-dns:/Corefile -", "looking for deleted nodes in the mesh DNS: reading DNS Corefile: ", false},
		{"start", "inspect sind-ssh", "starting the mesh to remove the deleted nodes from it: inspecting SSH container: ", true},
		{"known_hosts", "exec sind-ssh cat", "not removing the deleted nodes from known_hosts and the mesh DNS: reading known_hosts: ", false},
		{"dns", "cp - sind-dns:/", "not removing the deleted nodes from the mesh DNS: writing DNS Corefile: ", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := leftByDelete(t, entries, knownHosts, func(joined string) bool { return strings.HasPrefix(joined, tt.fail) })
			c := docker.NewClient(m)
			mgr, warnings := stackMesh(c)

			require.NoError(t, Delete(t.Context(), c, mgr, "dev"))

			require.Len(t, *warnings, 1)
			assert.Contains(t, (*warnings)[0], tt.warning)
			_, ok := written(m, "cp - sind-dns:/")
			assert.Equal(t, tt.corefileWritten, ok, "the Corefile is written")
		})
	}
}

// TestDelete_FinishesAnEarlierDelete_Monitoring covers a cluster without
// containers whose journal directory the realm's monitoring stack still
// has: an earlier delete removed the containers and did not get to the
// stack. The delete syncs Alloy and removes the directory.
func TestDelete_FinishesAnEarlierDelete_Monitoring(t *testing.T) {
	// executor answers the calls of a delete of dev in a realm with the
	// stack f and another cluster.
	executor := func(t *testing.T, f *stackFake) *mock.Executor {
		return &mock.Executor{OnCall: stackFirst(f, deleteOnCall(t, testutil.ExitCode1(t), "dev", deleteOnCallOpts{otherClusters: true}))}
	}

	t.Run("journals left", func(t *testing.T) {
		f := newStackFake(t).withStack()
		f.journals["/var/log/sind/dev"] = true
		m := executor(t, f)
		c := docker.NewClient(m)
		mgr, warnings := stackMesh(c)

		require.NoError(t, Delete(t.Context(), c, mgr, "dev"))

		assert.Empty(t, *warnings)
		assert.True(t, f.called("cp - sind-alloy:"), "Alloy is synced")
		assert.Empty(t, f.journals, "the journal directory is removed")
	})
	t.Run("containers go between the listings", func(t *testing.T) {
		// The containers of a delete that was killed are still there for
		// the first listing, and gone for that of the monitored ones.
		f := newStackFake(t).withStack()
		f.journals["/var/log/sind/dev"] = true
		m := &mock.Executor{OnCall: stackFirst(f, deleteOnCall(t, testutil.ExitCode1(t), "dev", deleteOnCallOpts{
			containers:    []testutil.PsEntry{{ID: "w", Names: "sind-dev-worker-0", State: "running", Image: "img", Labels: "sind.realm=sind,sind.cluster=dev,sind.role=worker,sind.monitoring=true"}},
			otherClusters: true,
		}))}
		answer := m.OnCall
		m.OnCall = func(args []string, stdin string) mock.Result {
			if args[0] == "ps" && slices.Contains(args, "volume=sind-journal") && slices.Contains(args, "label=sind.cluster=dev") {
				return mock.Result{}
			}
			return answer(args, stdin)
		}
		c := docker.NewClient(m)
		mgr, warnings := stackMesh(c)

		require.NoError(t, Delete(t.Context(), c, mgr, "dev"))

		assert.Empty(t, *warnings)
		assert.True(t, f.called("cp - sind-alloy:"), "Alloy is synced")
		assert.Empty(t, f.journals, "the journal directory is removed")
	})
	t.Run("only a helper left", func(t *testing.T) {
		// A create cut short can leave its config helper, which is no
		// node and mounts no journal volume.
		f := newStackFake(t).withStack()
		f.journals["/var/log/sind/dev"] = true
		m := &mock.Executor{OnCall: stackFirst(f, deleteOnCall(t, testutil.ExitCode1(t), "dev", deleteOnCallOpts{
			containers:    []testutil.PsEntry{{ID: "h", Names: "sind-dev-config-helper", State: "running", Image: "img", Labels: "sind.realm=sind,sind.cluster=dev"}},
			otherClusters: true,
		}))}
		c := docker.NewClient(m)
		mgr, warnings := stackMesh(c)

		require.NoError(t, Delete(t.Context(), c, mgr, "dev"))

		assert.Empty(t, *warnings)
		assert.True(t, f.called("cp - sind-alloy:"), "Alloy is synced")
		assert.Empty(t, f.journals, "the journal directory is removed")
	})
	t.Run("no journals", func(t *testing.T) {
		f := newStackFake(t).withStack()
		f.journals["/var/log/sind/other"] = true
		m := executor(t, f)
		c := docker.NewClient(m)
		mgr, warnings := stackMesh(c)

		require.NoError(t, Delete(t.Context(), c, mgr, "dev"))

		assert.Empty(t, *warnings)
		assert.False(t, f.called("cp - sind-alloy:"), "Alloy is left alone")
		assert.Len(t, f.journals, 1)
	})
	t.Run("stopped stack", func(t *testing.T) {
		// Alloy cannot look while it is stopped: the delete starts the
		// stack and removes what there is.
		f := newStackFake(t).withStack().stopped()
		f.journals["/var/log/sind/dev"] = true
		m := executor(t, f)
		c := docker.NewClient(m)
		mgr, warnings := stackMesh(c)

		require.NoError(t, Delete(t.Context(), c, mgr, "dev"))

		assert.Empty(t, *warnings)
		assert.Empty(t, f.journals)
	})
	t.Run("look fails", func(t *testing.T) {
		f := newStackFake(t).withStack()
		f.journals["/var/log/sind/dev"] = true
		f.fail["exec sind-alloy sh -c"] = mock.Result{Stderr: "boom\n", Err: testutil.ExitCode1(t)}
		m := executor(t, f)
		c := docker.NewClient(m)
		mgr, warnings := stackMesh(c)

		require.NoError(t, Delete(t.Context(), c, mgr, "dev"))

		require.Len(t, *warnings, 1)
		assert.Contains(t, (*warnings)[0], `looking for journals of cluster "dev" in the monitoring stack of realm "sind": checking journal directories: `)
		assert.Len(t, f.journals, 1)
	})
}
