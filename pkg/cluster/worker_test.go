// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GSI-HPC/sind/internal/detach"
	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/internal/slurm"
	"github.com/GSI-HPC/sind/internal/testutil"
	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/GSI-HPC/sind/pkg/docker"
	sindlog "github.com/GSI-HPC/sind/pkg/log"
	"github.com/GSI-HPC/sind/pkg/mesh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nodesConfMissing is the result of reading a sind-nodes.conf that is not
// there: cat fails inside the running controller.
func nodesConfMissing(t *testing.T) mock.Result {
	t.Helper()
	return mock.Result{Stderr: "cat: /etc/slurm/sind-nodes.conf: No such file or directory\n", Err: testutil.ExitCode1(t)}
}

// nodeInspect describes a node container for nodeInspectJSON.
type nodeInspect struct {
	Status     string // running when empty
	Image      string
	Labels     docker.Labels
	Networks   map[docker.NetworkName]string
	HostConfig docker.HostConfig
	Mounts     []docker.Mount
}

// nodeInspectJSON builds the docker inspect output for a node container,
// with its image ID and host configuration.
func nodeInspectJSON(t *testing.T, name string, n nodeInspect) string {
	t.Helper()
	type netInfo struct {
		IPAddress string `json:"IPAddress"`
	}
	nets := make(map[string]netInfo, len(n.Networks))
	for net, ip := range n.Networks {
		nets[string(net)] = netInfo{IPAddress: ip}
	}
	data, err := json.Marshal([]map[string]any{{
		"Id":              "id-" + name,
		"Name":            "/" + name,
		"Image":           n.Image,
		"State":           map[string]string{"Status": cmp.Or(n.Status, "running")},
		"Config":          map[string]any{"Labels": n.Labels},
		"HostConfig":      n.HostConfig,
		"Mounts":          n.Mounts,
		"NetworkSettings": map[string]any{"Networks": nets},
	}})
	require.NoError(t, err)
	return string(data)
}

// inspectBatch joins the docker inspect outputs of single containers into
// the output of one inspect of them all.
func inspectBatch(outputs ...string) string {
	for i, o := range outputs {
		outputs[i] = strings.Trim(o, "[]")
	}
	return "[" + strings.Join(outputs, ",") + "]"
}

// Image IDs of the controller and worker-0 in workerAddOnCall's cluster.
const (
	testControllerImageID = "sha256:c0ffee"
	testWorkerImageID     = "sha256:f00d"
)

// testControllerLabels are the labels docker inspect reports for the
// controller in workerAddOnCall's cluster.
func testControllerLabels() docker.Labels {
	return docker.Labels{"sind.cluster": "dev", "sind.role": "controller", "sind.slurm.version": "25.11.0"}
}

// testWorkerHostConfig is the host configuration of worker-0 in
// workerAddOnCall's cluster, created with cpus 2, memory 2g and tmpSize 1g.
func testWorkerHostConfig() docker.HostConfig {
	return docker.HostConfig{
		NanoCPUs:    2e9,
		Memory:      2 << 30,
		Tmpfs:       map[string]string{"/tmp": "rw,nosuid,nodev,size=1g", "/run": "exec,mode=755", "/run/lock": ""},
		SecurityOpt: []string{"writable-cgroups=true", "label=disable"},
	}
}

// withController makes the controller's docker inspect report labels.
func withController(t *testing.T, base func([]string, string) mock.Result, labels docker.Labels) func([]string, string) mock.Result {
	t.Helper()
	return func(args []string, stdin string) mock.Result {
		if len(args) > 1 && args[0] == "inspect" && args[1] == "sind-dev-controller" {
			return mock.Result{Stdout: nodeInspectJSON(t, "sind-dev-controller", nodeInspect{
				Image: testControllerImageID, Labels: labels,
				Networks: map[docker.NetworkName]string{"sind-dev-net": "10.0.1.1"},
			})}
		}
		return base(args, stdin)
	}
}

// workerContainers returns a standard set of cluster containers for worker tests.
func workerContainers(computes ...string) string {
	entries := []testutil.PsEntry{
		{ID: "abc", Names: "sind-dev-controller", State: "running", Image: "img:1",
			Labels: "sind.realm=sind,sind.cluster=dev,sind.role=controller"},
	}
	for _, c := range computes {
		entries = append(entries, testutil.PsEntry{
			ID: "c" + c, Names: "sind-dev-" + c, State: "running", Image: "img:1",
			Labels: "sind.realm=sind,sind.cluster=dev,sind.role=worker",
		})
	}
	return testutil.NDJSON(entries...)
}

// addWorkers runs WorkerAdd with opts, within 10 seconds, against a mock
// that onCall answers, with docker events, in the default realm.
func addWorkers(t *testing.T, onCall func([]string, string) mock.Result, opts WorkerAddOptions) (*mock.Executor, []*NodeSummary, error) {
	t.Helper()
	pipes := &mock.Pipes{}
	t.Cleanup(pipes.CloseAll)
	m := &mock.Executor{OnCall: onCall, OnStart: pipes.OnStart}
	client := docker.NewClient(m)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if opts.Interval == 0 {
		opts.Interval = time.Millisecond
	}
	nodes, err := WorkerAdd(ctx, client, mesh.NewManager(client, mesh.DefaultRealm), opts)
	return m, nodes, err
}

// removeWorkers runs WorkerRemove of names from cluster dev against a mock
// that onCall answers, in the default realm.
func removeWorkers(t *testing.T, onCall func([]string, string) mock.Result, names ...string) (*mock.Executor, error) {
	t.Helper()
	m := &mock.Executor{OnCall: onCall}
	client := docker.NewClient(m)
	return m, WorkerRemove(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), "dev", names)
}

// --- WorkerAdd checks ---

// nextIndex returns the next worker index for the containers that docker
// ps reports as ps.
func nextIndex(t *testing.T, ps string) int {
	t.Helper()
	var m mock.Executor
	m.AddResult(ps, "", nil)
	containers, err := docker.NewClient(&m).ListContainers(t.Context())
	require.NoError(t, err)
	return nextWorkerIndexFromContainers(containers, mesh.DefaultRealm, "dev")
}

func TestNextWorkerIndex(t *testing.T) {
	controller := testutil.PsEntry{ID: "abc", Names: "sind-dev-controller", State: "running", Image: "img:1",
		Labels: "sind.cluster=dev,sind.role=controller"}
	submitter := testutil.PsEntry{ID: "def", Names: "sind-dev-submitter", State: "running", Image: "img:1",
		Labels: "sind.cluster=dev,sind.role=submitter"}
	nonNumeric := testutil.PsEntry{ID: "cx", Names: "sind-dev-worker-abc", State: "running", Image: "img:1",
		Labels: "sind.cluster=dev,sind.role=worker"}

	// No worker containers: the next index is 0.
	assert.Equal(t, 0, nextIndex(t, testutil.NDJSON(controller)))
	// Controller and submitter don't affect the worker index.
	assert.Equal(t, 0, nextIndex(t, testutil.NDJSON(controller, submitter)))
	// worker-0 and worker-1: 2.
	assert.Equal(t, 2, nextIndex(t, workerContainers("worker-0", "worker-1")))
	// worker-0 and worker-3: 4, after the highest.
	assert.Equal(t, 4, nextIndex(t, workerContainers("worker-0", "worker-3")))
	// A non-numeric suffix (worker-abc) is ignored.
	worker0 := testutil.PsEntry{ID: "c0", Names: "sind-dev-worker-0", State: "running", Image: "img:1",
		Labels: "sind.cluster=dev,sind.role=worker"}
	assert.Equal(t, 1, nextIndex(t, testutil.NDJSON(controller, worker0, nonNumeric)))
}

func TestReadNodesConf_ControllerNotRunning(t *testing.T) {
	// A stopped controller is not a missing sind-nodes.conf: the remedy is
	// to start it, not --unmanaged.
	var m mock.Executor
	client := docker.NewClient(&m)
	controller := docker.ContainerListEntry{Name: "sind-dev-controller", State: docker.StateExited}

	_, err := readNodesConf(t.Context(), client, controller)

	require.EqualError(t, err, "controller sind-dev-controller is not running (exited): sind updates sind-nodes.conf and reconfigures Slurm through it; start or unfreeze it first")
	assert.Empty(t, m.Calls, "no docker exec")
}

func TestReadNodesConf_ReadError(t *testing.T) {
	// Only a missing file means that the user replaced the configuration.
	var m mock.Executor
	m.OnCall = func([]string, string) mock.Result {
		return mock.Result{Stderr: "Error response from daemon: OCI runtime exec failed\n", Err: testutil.ExitCode1(t)}
	}
	client := docker.NewClient(&m)
	controller := docker.ContainerListEntry{Name: "sind-dev-controller", State: docker.StateRunning}

	_, err := readNodesConf(t.Context(), client, controller)

	require.EqualError(t, err, "reading sind-nodes.conf: exit status 1: Error response from daemon: OCI runtime exec failed")
	assert.NotErrorIs(t, err, ErrNodesConfMissing)
}

func TestWorkerAdd_ClusterNotFound(t *testing.T) {
	// If no controller container exists for the cluster, validation fails.
	onCall := func(args []string, _ string) mock.Result {
		if args[0] == "ps" {
			return mock.Result{Stdout: ""}
		}
		return mock.Result{}
	}

	_, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev",
		Count:       1,
	})

	require.EqualError(t, err, `cluster "dev" not found in realm "sind"`)
	assert.ErrorIs(t, err, ErrClusterNotFound)
}

// TestWorkerAdd_InvalidRealm checks that WorkerAdd refuses a realm that is
// no valid realm name before any docker call.
func TestWorkerAdd_InvalidRealm(t *testing.T) {
	var m mock.Executor
	client := docker.NewClient(&m)
	_, err := WorkerAdd(t.Context(), client, mesh.NewManager(client, "a.b"), WorkerAddOptions{ClusterName: "dev", Count: 1, Interval: time.Millisecond})
	require.ErrorContains(t, err, `invalid realm name "a.b"`)
	assert.Empty(t, m.Calls)
}

// TestWorkerAdd_MeshFull covers workers that do not fit on the realm's
// mesh: WorkerAdd refuses them before it starts the mesh or creates any.
func TestWorkerAdd_MeshFull(t *testing.T) {
	full := testutil.NDJSON(onNetworks("sind-mesh", docker.MaxBridgeEndpoints-1, "sind-dns", "sind-ssh")...)
	base := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "ps" && slices.Contains(args, "network=sind-mesh") {
			return mock.Result{Stdout: full}
		}
		return base(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev",
		Count:       2,
	})

	require.ErrorIs(t, err, ErrNetworkFull)
	assert.Contains(t, err.Error(), "network sind-mesh has 1022 containers and would get 2 more")
	assert.Zero(t, countCalls(m.Calls, "create"))
	assert.Zero(t, countCalls(m.Calls, "inspect"), "the mesh is not started")
}

// unmanagedClusterContainers returns the containers of an unmanaged cluster:
// every node carries sind.managed=false.
func unmanagedClusterContainers(computes ...string) string {
	entries := []testutil.PsEntry{
		{ID: "abc", Names: "sind-dev-controller", State: "running", Image: "img:1",
			Labels: "sind.cluster=dev,sind.role=controller,sind.managed=false"},
	}
	for _, c := range computes {
		entries = append(entries, testutil.PsEntry{
			ID: "c" + c, Names: "sind-dev-" + c, State: "running", Image: "img:1",
			Labels: "sind.cluster=dev,sind.role=worker,sind.managed=false",
		})
	}
	return testutil.NDJSON(entries...)
}

// assertNoSlurmChanges fails when the calls read or wrote sind-nodes.conf,
// ran scontrol or enabled a Slurm daemon.
func assertNoSlurmChanges(t *testing.T, calls []mock.Call) {
	t.Helper()
	for _, call := range calls {
		args := call.Args
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "sind-nodes.conf") && !strings.Contains(joined, "sind-ssh") {
			assert.Failf(t, "sind-nodes.conf touched", "%v", args)
		}
		if args[0] == "exec" && len(args) > 2 && args[2] == "scontrol" {
			assert.Failf(t, "scontrol called", "%v", args)
		}
		if args[0] == "exec" && len(args) > 3 && args[2] == "systemctl" && args[3] == "enable" {
			assert.Failf(t, "Slurm daemon enabled", "%v", args)
		}
	}
}

// --- WorkerAdd (managed) ---

// workerAddOnCall returns a mock OnCall handler for the WorkerAdd managed flow.
// The cluster has 1 controller + 1 existing worker (worker-0).
// The new worker will be worker-1.
func workerAddOnCall(t *testing.T) func([]string, string) mock.Result {
	t.Helper()

	nodesConf := "# Generated by sind\n" +
		"NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"PartitionName=all Nodes=worker-0 Default=YES MaxTime=INFINITE State=UP\n"

	// The workers that docker create made, which ps lists after worker-0.
	created := []string{"worker-0"}
	return func(args []string, _ string) mock.Result {
		if len(args) == 0 {
			return mock.Result{}
		}
		joined := strings.Join(args, " ")

		switch {
		// ListContainers: cluster has controller + worker-0, and the
		// workers created since
		case args[0] == "ps":
			return mock.Result{Stdout: workerContainers(created...)}

		// InspectContainer: sind-dns → return mesh IP
		case args[0] == "inspect" && (args[1] == "sind-dns" || args[1] == "sind-ssh"):
			return mock.Result{Stdout: inspectJSON(t, "sind-dns", "running", map[docker.NetworkName]string{
				"sind-mesh": "10.0.0.2",
			})}

		// InspectContainer: controller → its labels and image ID
		case args[0] == "inspect" && args[1] == "sind-dev-controller":
			return mock.Result{Stdout: nodeInspectJSON(t, "sind-dev-controller", nodeInspect{
				Image: testControllerImageID, Labels: testControllerLabels(),
				Networks: map[docker.NetworkName]string{"sind-dev-net": "10.0.1.1"},
			})}

		// InspectContainer: worker-0, the newest worker → its shape
		case args[0] == "inspect" && args[1] == "sind-dev-worker-0":
			return mock.Result{Stdout: nodeInspectJSON(t, args[1], nodeInspect{
				Image: testWorkerImageID, HostConfig: testWorkerHostConfig(),
				Networks: map[docker.NetworkName]string{"sind-dev-net": "10.0.1.2"},
			})}

		// InspectContainer: new worker node
		case args[0] == "inspect" && strings.HasPrefix(args[1], "sind-dev-worker-"):
			return mock.Result{Stdout: inspectJSON(t, args[1], "running", map[docker.NetworkName]string{
				"sind-dev-net": "10.0.1.3",
			})}

		// ReadFile: SSH pubkey from sind-ssh
		case args[0] == "exec" && args[1] == "sind-ssh" && len(args) > 2 && args[2] == "cat":
			return mock.Result{Stdout: "ssh-ed25519 AAAA-test-key\n"}

		// ReadFile: sind-nodes.conf (for validation and update)
		case args[0] == "exec" && args[1] == "sind-dev-controller" && len(args) > 2 && args[2] == "cat":
			return mock.Result{Stdout: nodesConf}

		// WriteFile: updated sind-nodes.conf
		case args[0] == "exec" && args[1] == "-i" && strings.Contains(joined, "sind-dev-controller"):
			return mock.Result{}

		// scontrol reconfigure
		case args[0] == "exec" && args[1] == "sind-dev-controller" && len(args) > 2 && args[2] == "scontrol":
			return mock.Result{}

		// sinfo: the new workers' registration
		case isSinfo(args) && args[1] == "sind-dev-controller":
			return sinfoIdle(args)

		// CreateContainer
		case args[0] == "create":
			if i := slices.Index(args, "--name"); i >= 0 {
				created = append(created, strings.TrimPrefix(args[i+1], "sind-dev-"))
			}
			return mock.Result{Stdout: "new-cid\n"}

		// CheckNsdelegate's probe
		case isNsdelegateProbe(args):
			return mock.Result{Stdout: probeMounts}

		// The probe of slurmd in an explicit --image
		case args[0] == "run" && args[1] == "--rm":
			return mock.Result{Stdout: "daemon slurmd slurm 25.11.0\n"}

		// ImageLabels: the image is not local
		case args[0] == "image" && args[1] == "inspect":
			return mock.Result{Stderr: "Error: No such image: " + args[2] + "\n", Err: testutil.ExitCode1(t)}

		// ConnectNetwork (mesh)
		case args[0] == "network" && args[1] == "connect":
			return mock.Result{}

		// StartContainer
		case args[0] == "start":
			return mock.Result{}

		// Exec on new worker: probes, SSH inject, host key, systemctl
		case args[0] == "exec":
			container := args[1]
			if container == "-i" {
				// ExecWithStdin (WriteFile)
				return mock.Result{}
			}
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
				case cmd == "systemctl" && len(args) > 3 && args[3] == "is-active":
					return mock.Result{Stdout: "active\n"}
				}
			}
			return mock.Result{}

		// DNS record operations (CopyFromContainer, CopyToContainer, kill)
		case args[0] == "cp":
			if len(args) == 3 && args[2] == "-" && strings.Contains(args[1], "sind-dns") {
				return mock.Result{Stdout: emptyCorefileTar()}
			}
			return mock.Result{}

		case args[0] == "kill":
			return mock.Result{}

		// RemoveContainer (helper cleanup or worker cleanup)
		case args[0] == "rm":
			return mock.Result{}

		// PullImage (--pull)
		case args[0] == "pull":
			return mock.Result{}
		}

		t.Logf("unhandled worker mock call: %v", args)
		return mock.Result{}
	}
}

// createArgs returns the docker create arguments of a node container, and
// whether it was created.
func createArgs(calls []mock.Call, name string) ([]string, bool) {
	for _, c := range calls {
		if c.Args[0] == "create" && slices.Contains(c.Args, name) {
			return c.Args, true
		}
	}
	return nil, false
}

// nodesConfWrites returns what was written to sind-nodes.conf, in order.
func nodesConfWrites(calls []mock.Call) []string {
	var writes []string
	for _, c := range calls {
		if c.Args[0] == "exec" && c.Args[1] == "-i" && c.Args[2] == "sind-dev-controller" &&
			strings.Contains(strings.Join(c.Args, " "), "sind-nodes.conf") {
			writes = append(writes, c.Stdin)
		}
	}
	return writes
}

// countCalls counts the calls whose arguments start with prefix.
func countCalls(calls []mock.Call, prefix ...string) int {
	n := 0
	for _, c := range calls {
		if len(c.Args) >= len(prefix) && slices.Equal(c.Args[:len(prefix)], prefix) {
			n++
		}
	}
	return n
}

func TestWorkerAdd_Managed(t *testing.T) {
	m, nodes, err := addWorkers(t, workerAddOnCall(t), WorkerAddOptions{
		ClusterName: "dev",
		Count:       1,
		CPUs:        4,
		Memory:      "8g",
		TmpSize:     "1g",
	})

	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Equal(t, "worker-1", nodes[0].ShortName())
	assert.Equal(t, "sind-dev-worker-1", nodes[0].Container)
	assert.Equal(t, "dev", nodes[0].Cluster)
	assert.Equal(t, "worker-1.dev.sind.sind", nodes[0].FQDN)
	assert.Equal(t, config.RoleWorker, nodes[0].Role)
	assert.Equal(t, StateRunning, nodes[0].State)

	args, created := createArgs(m.Calls, "sind-dev-worker-1")
	assert.True(t, created, "worker-1 container should be created")
	assert.Contains(t, args, "com.docker.compose.container-number=2", "its index among the workers, from 1")
	assert.Positive(t, countCalls(m.Calls, "exec", "sind-dev-controller", "scontrol"), "scontrol reconfigure should be called")
	assert.Positive(t, countCalls(m.Calls, "exec", "sind-dev-worker-1", "systemctl", "enable"), "slurmd should be enabled on new node")
	writes := nodesConfWrites(m.Calls)
	require.Len(t, writes, 1)
	assert.Contains(t, writes[0], "worker-1", "sind-nodes.conf should include worker-1")
}

func TestWorkerAdd_UsesNewestWorkerImageID(t *testing.T) {
	// Without --image, new workers run the image the newest worker runs,
	// by ID: its tag may have moved since.
	m, nodes, err := addWorkers(t, workerAddOnCall(t), WorkerAddOptions{ClusterName: "dev", Count: 1})

	require.NoError(t, err)
	require.Len(t, nodes, 1)
	args, ok := createArgs(m.Calls, "sind-dev-worker-1")
	require.True(t, ok)
	assert.Contains(t, args, testWorkerImageID)
	assert.NotContains(t, args, "img:1", "not the reference docker ps reports")
	assert.NotContains(t, args, "--pull")
	for _, c := range m.Calls {
		assert.NotContains(t, c.Args, "slurmctld", "no version check for the cluster's own image")
	}
}

func TestWorkerAdd_InheritsShape(t *testing.T) {
	// New workers get the newest worker's resources and privileges, but
	// not the security options sind adds by itself. Its SYS_NICE is the
	// user's: slurm.conf does not enable task/affinity, so sind did not add
	// it.
	hostConfig := testWorkerHostConfig()
	hostConfig.CapAdd = []string{"CAP_SYS_ADMIN", "CAP_SYS_NICE"}
	hostConfig.CapDrop = []string{"CAP_NET_RAW"}
	hostConfig.Devices = []docker.DeviceMapping{
		{PathOnHost: "/dev/fuse", PathInContainer: "/dev/fuse", CgroupPermissions: "rwm"},
		{PathOnHost: "/dev/sda", PathInContainer: "/dev/xvdc", CgroupPermissions: "r"},
	}
	hostConfig.SecurityOpt = append(hostConfig.SecurityOpt, "apparmor=unconfined")
	base := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		switch {
		case args[0] == "ps":
			return mock.Result{Stdout: workerContainers("worker-0", "worker-3")}
		case args[0] == "inspect" && args[1] == "sind-dev-worker-3":
			return mock.Result{Stdout: nodeInspectJSON(t, args[1], nodeInspect{Image: "sha256:beef", HostConfig: hostConfig})}
		case args[0] == "inspect" && args[1] == "sind-dev-worker-0":
			assert.Fail(t, "worker-0 is not the newest worker")
		}
		return base(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1})
	require.NoError(t, err)

	args, ok := createArgs(m.Calls, "sind-dev-worker-4")
	require.True(t, ok)
	assert.Contains(t, args, "sha256:beef")
	assert.Equal(t, []string{"2"}, testutil.ArgValues(args, "--cpus"))
	assert.Equal(t, []string{"2g"}, testutil.ArgValues(args, "--memory"))
	assert.Contains(t, testutil.ArgValues(args, "--tmpfs"), "/tmp:rw,nosuid,nodev,size=1g")
	assert.Equal(t, []string{"SYS_ADMIN", "SYS_NICE"}, testutil.ArgValues(args, "--cap-add"))
	assert.Equal(t, []string{"MKNOD", "NET_RAW"}, testutil.ArgValues(args, "--cap-drop"))
	assert.Equal(t, []string{"/dev/fuse", "/dev/sda:/dev/xvdc:r"}, testutil.ArgValues(args, "--device"))
	assert.Equal(t, []string{"writable-cgroups=true", "label=disable", "apparmor=unconfined"}, testutil.ArgValues(args, "--security-opt"))
	writes := nodesConfWrites(m.Calls)
	require.Len(t, writes, 1)
	assert.Contains(t, writes[0], "NodeName=worker-4 CPUs=2 RealMemory=2048 State=UNKNOWN")
}

func TestWorkerAdd_InheritsShapeWithTaskAffinity(t *testing.T) {
	// With task/affinity in slurm.conf, sind gave the newest worker its
	// SYS_NICE: the new worker gets it from sind, once, and the rest of
	// the newest worker's capabilities.
	hostConfig := testWorkerHostConfig()
	hostConfig.CapAdd = []string{"CAP_SYS_NICE", "CAP_SYS_ADMIN"}
	base := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		switch {
		case args[0] == "inspect" && args[1] == "sind-dev-worker-0":
			return mock.Result{Stdout: nodeInspectJSON(t, args[1], nodeInspect{Image: testWorkerImageID, HostConfig: hostConfig})}
		case slices.Equal(args, []string{"exec", "sind-dev-controller", "cat", "/etc/slurm/slurm.conf"}):
			return mock.Result{Stdout: "ClusterName=dev\nTaskPlugin=task/cgroup,task/affinity\ninclude /etc/slurm/sind-nodes.conf\n"}
		}
		return base(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1})
	require.NoError(t, err)

	args, ok := createArgs(m.Calls, "sind-dev-worker-1")
	require.True(t, ok)
	assert.Equal(t, []string{"SYS_NICE", "SYS_ADMIN"}, testutil.ArgValues(args, "--cap-add"))
}

func TestWorkerAdd_OptionsOverrideShape(t *testing.T) {
	// A flag replaces the inherited setting, a list as a whole.
	hostConfig := testWorkerHostConfig()
	hostConfig.CapAdd = []string{"CAP_SYS_ADMIN"}
	hostConfig.Devices = []docker.DeviceMapping{{PathOnHost: "/dev/fuse", PathInContainer: "/dev/fuse", CgroupPermissions: "rwm"}}
	hostConfig.SecurityOpt = append(hostConfig.SecurityOpt, "apparmor=unconfined")
	base := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "inspect" && args[1] == "sind-dev-worker-0" {
			return mock.Result{Stdout: nodeInspectJSON(t, args[1], nodeInspect{Image: testWorkerImageID, HostConfig: hostConfig})}
		}
		return base(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev", Count: 1, Image: "custom:v1", CPUs: 4, Memory: "8g", TmpSize: "2g",
		CapAdd: []string{"NET_ADMIN"}, CapDrop: []string{"MKNOD"}, Devices: []string{"/dev/kvm"}, SecurityOpt: []string{"no-new-privileges"},
	})
	require.NoError(t, err)

	args, ok := createArgs(m.Calls, "sind-dev-worker-1")
	require.True(t, ok)
	assert.Contains(t, args, "custom:v1")
	assert.NotContains(t, args, testWorkerImageID)
	assert.Equal(t, []string{"4"}, testutil.ArgValues(args, "--cpus"))
	assert.Equal(t, []string{"8g"}, testutil.ArgValues(args, "--memory"))
	assert.Contains(t, testutil.ArgValues(args, "--tmpfs"), "/tmp:rw,nosuid,nodev,size=2g")
	assert.Equal(t, []string{"NET_ADMIN"}, testutil.ArgValues(args, "--cap-add"))
	assert.Equal(t, []string{"NET_RAW", "MKNOD"}, testutil.ArgValues(args, "--cap-drop"))
	assert.Equal(t, []string{"/dev/kvm"}, testutil.ArgValues(args, "--device"))
	assert.Equal(t, []string{"writable-cgroups=true", "label=disable", "no-new-privileges"}, testutil.ArgValues(args, "--security-opt"))
}

func TestWorkerAdd_EmptyListsClearShape(t *testing.T) {
	// An empty list that is not nil replaces the inherited one with none.
	// What sind adds by itself stays: its security options, and SYS_NICE
	// on a managed worker of a cluster with task/affinity.
	hostConfig := testWorkerHostConfig()
	hostConfig.CapAdd = []string{"CAP_SYS_NICE", "CAP_SYS_ADMIN"}
	hostConfig.CapDrop = []string{"CAP_NET_RAW"}
	hostConfig.Devices = []docker.DeviceMapping{{PathOnHost: "/dev/fuse", PathInContainer: "/dev/fuse", CgroupPermissions: "rwm"}}
	hostConfig.SecurityOpt = append(hostConfig.SecurityOpt, "apparmor=unconfined")
	base := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		switch {
		case args[0] == "inspect" && args[1] == "sind-dev-worker-0":
			return mock.Result{Stdout: nodeInspectJSON(t, args[1], nodeInspect{Image: testWorkerImageID, HostConfig: hostConfig})}
		case slices.Equal(args, []string{"exec", "sind-dev-controller", "cat", "/etc/slurm/slurm.conf"}):
			return mock.Result{Stdout: "ClusterName=dev\nTaskPlugin=task/cgroup,task/affinity\ninclude /etc/slurm/sind-nodes.conf\n"}
		}
		return base(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev", Count: 1,
		CapAdd: []string{}, CapDrop: []string{}, Devices: []string{}, SecurityOpt: []string{},
	})
	require.NoError(t, err)

	args, ok := createArgs(m.Calls, "sind-dev-worker-1")
	require.True(t, ok)
	assert.Equal(t, []string{"SYS_NICE"}, testutil.ArgValues(args, "--cap-add"), "sind's SYS_NICE only")
	assert.Equal(t, []string{"MKNOD", "NET_RAW"}, testutil.ArgValues(args, "--cap-drop"), "those of every node only")
	assert.Empty(t, testutil.ArgValues(args, "--device"))
	assert.Equal(t, []string{"writable-cgroups=true", "label=disable"}, testutil.ArgValues(args, "--security-opt"))
}

func TestWorkerAdd_NoWorkerUsesControllerImageAndDefaults(t *testing.T) {
	// The first worker of a cluster without one gets the controller's
	// image, by ID, and the built-in resources.
	base := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "ps" {
			return mock.Result{Stdout: workerContainers()}
		}
		return base(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1})
	require.NoError(t, err)

	args, ok := createArgs(m.Calls, "sind-dev-worker-0")
	require.True(t, ok)
	assert.Contains(t, args, testControllerImageID)
	assert.Equal(t, []string{"1"}, testutil.ArgValues(args, "--cpus"))
	assert.Equal(t, []string{"512m"}, testutil.ArgValues(args, "--memory"))
	assert.Contains(t, testutil.ArgValues(args, "--tmpfs"), "/tmp:rw,nosuid,nodev,size=256m")
	assert.Empty(t, testutil.ArgValues(args, "--cap-add"))
	assert.Empty(t, testutil.ArgValues(args, "--device"))
}

func TestWorkerAdd_WorkerInspectError(t *testing.T) {
	base := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "inspect" && args[1] == "sind-dev-worker-0" {
			return mock.Result{Err: fmt.Errorf("daemon gone")}
		}
		return base(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1})

	require.EqualError(t, err, "inspecting worker sind-dev-worker-0: daemon gone")
	assert.Zero(t, countCalls(m.Calls, "create"))
}

func TestWorkerAdd_InheritsDataMount(t *testing.T) {
	// New workers mount the data where the cluster's nodes do. The paths
	// come from docker inspect: docker ps joins the labels with commas,
	// which cuts a path with a comma short.
	labels := testControllerLabels()
	labels[LabelDataHostPath] = "/srv/run,2024"
	labels[LabelDataMountPath] = "/shared"
	base := withController(t, workerAddOnCall(t), labels)
	onCall := func(args []string, stdin string) mock.Result {
		if len(args) > 0 && args[0] == "ps" {
			return mock.Result{Stdout: testutil.NDJSON(testutil.PsEntry{
				ID: "abc", Names: "sind-dev-controller", State: "running", Image: "img:1",
				Labels: "sind.cluster=dev,sind.data.hostpath=/srv/run,2024,sind.data.mountpath=/shared,sind.role=controller",
			})}
		}
		return base(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1})
	require.NoError(t, err)

	args, ok := createArgs(m.Calls, "sind-dev-worker-0")
	require.True(t, ok)
	assert.Contains(t, testutil.ArgValues(args, "--mount"), `type=bind,"source=/srv/run,2024",target=/shared`)
	assert.Contains(t, testutil.ArgValues(args, "--label"), LabelDataMountPath+"=/shared")
}

func TestWorkerAdd_RelativeDataHostPath(t *testing.T) {
	// A relative host path, such as one an image label slipped in, would
	// name a Docker volume, maybe another cluster's.
	labels := testControllerLabels()
	labels[LabelDataHostPath] = "sind-other-munge"

	m, _, err := addWorkers(t, withController(t, workerAddOnCall(t), labels), WorkerAddOptions{ClusterName: "dev", Count: 1})

	require.EqualError(t, err, `controller label sind.data.hostpath="sind-other-munge" is not an absolute path: refusing to bind-mount it into new workers`)
	assert.Zero(t, countCalls(m.Calls, "create"))
}

// TestWorkerAdd_SettingLabelsOfTheImage checks that new workers get no
// setting from a label of the controller's image: on a node of sind
// before v0.11.0, which left out the labels it had nothing to record, the
// image's label shows through.
func TestWorkerAdd_SettingLabelsOfTheImage(t *testing.T) {
	imageInspect := []string{"image", "inspect", "--format", `{"id":{{json .Id}},"labels":{{json .Config.Labels}}}`, testControllerImageID}
	for _, tt := range []struct {
		name        string
		controller  docker.Labels
		image       mock.Result
		wantErr     string
		wantCreated bool
	}{
		{"shows through", docker.Labels{LabelDataHostPath: "/"},
			mock.Result{Stdout: `{"id":"` + testControllerImageID + `","labels":{"sind.data.hostpath":"/"}}`},
			`controller label sind.data.hostpath="/" can come from its image ` + testControllerImageID + `, not from sind, ` +
				`and the controller's mounts do not match it: refusing to give it to new workers; create the cluster again with this sind`, false},
		{"set by sind", docker.Labels{LabelDataHostPath: "", LabelUsers: "alice:1000:1000"},
			mock.Result{Stdout: `{"id":"` + testControllerImageID + `","labels":{"sind.data.hostpath":"/","sind.users":"root:0:0"}}`},
			"", true},
		{"image of no labels", docker.Labels{LabelDataHostPath: "/srv"},
			mock.Result{Stdout: `{"id":"` + testControllerImageID + `","labels":null}`}, "", true},
		{"inspect error", nil, mock.Result{Err: errors.New("daemon gone")},
			"reading the labels of the controller's image: daemon gone", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			labels := testControllerLabels()
			maps.Copy(labels, tt.controller)
			base := withController(t, workerAddOnCall(t), labels)
			m, _, err := addWorkers(t, func(args []string, stdin string) mock.Result {
				if slices.Equal(args, imageInspect) {
					return tt.image
				}
				return base(args, stdin)
			}, WorkerAddOptions{ClusterName: "dev", Count: 1})

			assert.Equal(t, 1, countCalls(m.Calls, imageInspect...))
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantCreated, countCalls(m.Calls, "create") > 0)
		})
	}
}

// TestWorkerAdd_ImageOfASindNode checks that a cluster whose image was
// made from a sind node with docker commit, and so has sind's own setting
// labels, gets new workers: the controller's mounts agree with them.
func TestWorkerAdd_ImageOfASindNode(t *testing.T) {
	labels := testControllerLabels()
	labels[LabelRealm] = "sind"
	labels[LabelDataMountPath] = DefaultDataMountPath
	labels[LabelIdentity] = string(config.IdentityLocal)
	imageInspect := []string{"image", "inspect", "--format", `{"id":{{json .Id}},"labels":{{json .Config.Labels}}}`, testControllerImageID}
	base := workerAddOnCall(t)
	m, _, err := addWorkers(t, func(args []string, stdin string) mock.Result {
		switch {
		case slices.Equal(args, imageInspect):
			return mock.Result{Stdout: `{"id":"` + testControllerImageID + `","labels":{"sind.data.mountpath":"/data","sind.identity":"local"}}`}
		case len(args) > 1 && args[0] == "inspect" && args[1] == "sind-dev-controller":
			return mock.Result{Stdout: nodeInspectJSON(t, "sind-dev-controller", nodeInspect{
				Image: testControllerImageID, Labels: labels,
				Networks: map[docker.NetworkName]string{"sind-dev-net": "10.0.1.1"},
				Mounts: []docker.Mount{
					{Type: docker.MountVolume, Name: "sind-dev-data", Destination: DefaultDataMountPath},
					{Type: docker.MountVolume, Name: "sind-dev-munge", Destination: "/etc/munge"},
				},
			})}
		}
		return base(args, stdin)
	}, WorkerAddOptions{ClusterName: "dev", Count: 1})

	require.NoError(t, err)
	assert.Equal(t, 1, countCalls(m.Calls, "create"))
}

func TestSettingMounted(t *testing.T) {
	labels := docker.Labels{LabelRealm: "sind", LabelCluster: "dev", LabelDataMountPath: "/work"}
	data := docker.Mount{Type: docker.MountBind, Source: "/srv/dev", Destination: "/work"}
	home := docker.Mount{Type: docker.MountVolume, Name: "sind-dev-home", Destination: "/home"}
	munge := docker.Mount{Type: docker.MountVolume, Name: "sind-dev-munge", Destination: "/etc/munge"}
	cvmfsVol := docker.Mount{Type: docker.MountVolume, Name: "cvmfs", Destination: "/cvmfs"}
	cvmfsHost := docker.Mount{Type: docker.MountBind, Source: "/cvmfs", Destination: "/cvmfs"}
	for _, tt := range []struct {
		key, v string
		mounts []docker.Mount
		want   bool
	}{
		{LabelDataHostPath, "/srv/dev", []docker.Mount{data}, true},
		{LabelDataHostPath, "/", []docker.Mount{data}, false},
		{LabelDataMountPath, "/work", []docker.Mount{data}, true},
		{LabelDataMountPath, "/data", []docker.Mount{data}, false},
		{LabelCVMFS, "volume", []docker.Mount{cvmfsVol}, true},
		{LabelCVMFS, "volume", []docker.Mount{cvmfsHost}, false},
		{LabelCVMFS, "hostPath", []docker.Mount{cvmfsHost}, true},
		{LabelCVMFS, "hostPath", []docker.Mount{cvmfsVol}, false},
		{LabelUsers, "alice:1000:1000", []docker.Mount{home}, true},
		{LabelGroups, "lab:2000", nil, false},
		{LabelDataUser, "lab", nil, false},
		{LabelIdentity, "local", []docker.Mount{munge}, true},
		{LabelIdentity, "nssSlurm", nil, false},
		{LabelIdentity, "clientIds", nil, true},
		{LabelIdentity, "clientIds", []docker.Mount{munge}, false},
	} {
		c := &docker.ContainerInfo{Labels: labels, Mounts: tt.mounts}
		assert.Equal(t, tt.want, settingMounted(c, tt.key, tt.v), "%s=%s", tt.key, tt.v)
	}
}

func TestWorkerAdd_InheritsCVMFS(t *testing.T) {
	// New workers mount CVMFS the way the cluster's nodes do, without
	// detecting the backend again.
	labels := testControllerLabels()
	labels[LabelCVMFS] = "volume"
	base := withController(t, workerAddOnCall(t), labels)
	onCall := func(args []string, stdin string) mock.Result {
		if len(args) > 0 && args[0] == "plugin" {
			assert.Fail(t, "unexpected cvmfs detection", "%v", args)
		}
		return base(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1})
	require.NoError(t, err)

	args, ok := createArgs(m.Calls, "sind-dev-worker-1")
	require.True(t, ok)
	assert.Equal(t, []string{"type=volume,volume-driver=cvmfs,source=cvmfs,target=/cvmfs,readonly"}, mountsBesideData(args))
	assert.Contains(t, testutil.ArgValues(args, "--label"), LabelCVMFS+"=volume")
}

func TestWorkerAdd_ChecksCapabilitiesAndDevices(t *testing.T) {
	tests := []struct {
		name    string
		opts    WorkerAddOptions
		wantErr string
	}{
		{"cap-add", WorkerAddOptions{CapAdd: []string{"SYS_ADMIN", "NOT_A_CAP"}}, `unknown capability "NOT_A_CAP" in WorkerAddOptions.CapAdd`},
		{"cap-drop", WorkerAddOptions{CapDrop: []string{"net_raw"}}, `unknown capability "net_raw" in WorkerAddOptions.CapDrop`},
		{"device", WorkerAddOptions{Devices: []string{"dev/fuse"}}, `device "dev/fuse" in WorkerAddOptions.Devices: host path must be absolute`},
		{"security-opt", WorkerAddOptions{SecurityOpt: []string{"privileged"}}, `unknown security option "privileged" in WorkerAddOptions.SecurityOpt`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.opts.ClusterName = "dev"

			m, _, err := addWorkers(t, nil, tt.opts)

			require.ErrorContains(t, err, tt.wantErr)
			assert.Empty(t, m.Calls, "docker must not be called")
		})
	}
}

func TestWorkerAdd_Managed_ControllerNotFound(t *testing.T) {
	onCall := func(args []string, _ string) mock.Result {
		if args[0] == "ps" {
			return mock.Result{Stdout: testutil.NDJSON(
				testutil.PsEntry{ID: "w1", Names: "sind-dev-worker-0", State: "running", Image: "img:1",
					Labels: "sind.realm=sind,sind.cluster=dev,sind.role=worker"},
			)}
		}
		return mock.Result{}
	}

	_, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev",
		Count:       1,
		CPUs:        2,
		Memory:      "2g",
		TmpSize:     "1g",
	})

	require.EqualError(t, err, `controller not found for cluster "dev"`)
	assert.ErrorIs(t, err, ErrClusterNotFound)
}

// --- WorkerAdd (unmanaged) ---

func TestWorkerAdd_Unmanaged(t *testing.T) {
	m, nodes, err := addWorkers(t, workerAddOnCall(t), WorkerAddOptions{
		ClusterName: "dev",
		Count:       1,
		CPUs:        2,
		Memory:      "2g",
		TmpSize:     "1g",
		Unmanaged:   true,
	})

	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Equal(t, "worker-1", nodes[0].ShortName())
	assert.Equal(t, config.RoleWorker, nodes[0].Role)
	assert.Equal(t, StateRunning, nodes[0].State)

	assertNoSlurmChanges(t, m.Calls)
}

func TestWorkerAdd_UnmanagedCluster(t *testing.T) {
	labels := testControllerLabels()
	labels[LabelManaged] = "false"
	labels[LabelSlurmVersion] = ""
	base := withController(t, workerAddOnCall(t), labels)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "ps" {
			return mock.Result{Stdout: unmanagedClusterContainers("worker-0")}
		}
		return base(args, stdin)
	}

	// No Unmanaged option: the cluster makes the worker unmanaged.
	m, nodes, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1})

	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Equal(t, "worker-1", nodes[0].ShortName())
	assertNoSlurmChanges(t, m.Calls)
	args, ok := createArgs(m.Calls, "sind-dev-worker-1")
	require.True(t, ok)
	assert.Contains(t, testutil.ArgValues(args, "--label"), LabelManaged+"=false")
}

// --- WorkerRemove (managed) ---

// workerRemoveOnCall returns a mock OnCall handler for WorkerRemove tests.
// The cluster has controller + worker-0 + worker-1, removing worker-1. An
// empty nodesConf is a missing sind-nodes.conf.
func workerRemoveOnCall(t *testing.T, nodesConf string) func([]string, string) mock.Result {
	t.Helper()
	base := workerAddOnCall(t)
	return func(args []string, stdin string) mock.Result {
		switch {
		case args[0] == "ps":
			return mock.Result{Stdout: workerContainers("worker-0", "worker-1")}
		case args[0] == "exec" && args[1] == "sind-dev-controller" && len(args) > 2 && args[2] == "cat":
			if nodesConf == "" {
				return nodesConfMissing(t)
			}
			return mock.Result{Stdout: nodesConf}
		case args[0] == "exec" && args[1] == "sind-ssh":
			return mock.Result{Stdout: "worker-1.dev.sind.sind ssh-ed25519 AAAA\n"}
		}
		return base(args, stdin)
	}
}

func TestWorkerRemove_Managed(t *testing.T) {
	nodesConf := "# Generated by sind\n" +
		"NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"NodeName=worker-1 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"PartitionName=all Nodes=worker-0,worker-1 Default=YES MaxTime=INFINITE State=UP\n"

	m, err := removeWorkers(t, workerRemoveOnCall(t, nodesConf), "worker-1")

	require.NoError(t, err)

	assert.Positive(t, countCalls(m.Calls, "exec", "sind-dev-controller", "scontrol"), "scontrol reconfigure should be called")
	assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"), "container should be removed")
	assert.Equal(t, 1, countCalls(m.Calls, "kill", "-s", "USR1", "sind-dns"), "CoreDNS reloaded")
	writes := nodesConfWrites(m.Calls)
	require.Len(t, writes, 1)
	assert.Contains(t, writes[0], "worker-0", "updated conf should still have worker-0")
	assert.NotContains(t, writes[0], "worker-1", "updated conf should not have worker-1")
}

func TestWorkerRemove_NodeNotFound(t *testing.T) {
	onCall := func(args []string, _ string) mock.Result {
		if args[0] == "ps" {
			return mock.Result{Stdout: workerContainers("worker-0")}
		}
		return mock.Result{}
	}

	_, err := removeWorkers(t, onCall, "worker-99")

	require.ErrorIs(t, err, ErrNodeNotFound)
	assert.Contains(t, err.Error(), "not found")
}

// TestWorkerRemove_NodeWithoutContainer covers a worker that
// sind-nodes.conf defines but no container backs, as a WorkerAdd rollback
// that could not restore the file leaves it: it leaves the file and the
// mesh, with a warning, beside a worker that has its container.
func TestWorkerRemove_NodeWithoutContainer(t *testing.T) {
	nodesConf := "# Generated by sind\n" +
		"NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"NodeName=worker-1 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"NodeName=worker-3 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"PartitionName=all Nodes=worker-0,worker-1,worker-3 Default=YES MaxTime=INFINITE State=UP\n"
	base := workerRemoveOnCall(t, nodesConf)
	m := &mock.Executor{OnCall: func(args []string, stdin string) mock.Result {
		switch {
		case args[0] == "ps" && slices.Contains(args, "volume=sind-journal"):
			return mock.Result{} // not monitored
		case args[0] == "exec" && args[1] == "sind-ssh":
			return mock.Result{Stdout: "worker-0.dev.sind.sind ssh-ed25519 A\nworker-1.dev.sind.sind ssh-ed25519 B\nworker-3.dev.sind.sind ssh-ed25519 C\n"}
		}
		return base(args, stdin)
	}}
	client := docker.NewClient(m)
	mgr := mesh.NewManager(client, mesh.DefaultRealm)
	var warned []string
	mgr.OnWarning = func(msg string) { warned = append(warned, msg) }

	err := WorkerRemove(t.Context(), client, mgr, "dev", []string{"worker-3", "worker-1"})

	require.NoError(t, err)
	assert.Equal(t, []string{`node "worker-3" of cluster "dev" had no container: removed it from sind-nodes.conf and the mesh only`}, warned)
	writes := nodesConfWrites(m.Calls)
	require.Len(t, writes, 1)
	assert.Equal(t, "# Generated by sind\n"+
		"NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n"+
		"PartitionName=all Nodes=worker-0 Default=YES MaxTime=INFINITE State=UP\n", writes[0])
	assert.Positive(t, countCalls(m.Calls, "exec", "sind-dev-controller", "scontrol"))
	assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"))
	assert.Zero(t, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-3"))
	var hosts string
	for _, c := range m.Calls {
		if c.Args[0] == "exec" && c.Args[1] == "-i" && c.Args[2] == "sind-ssh" {
			hosts = c.Stdin
		}
	}
	assert.Equal(t, "worker-0.dev.sind.sind ssh-ed25519 A\n", hosts, "the known_hosts entries of both workers are gone")
	assert.Equal(t, 1, countCalls(m.Calls, "exec", "-i", "sind-ssh"))
}

// TestWorkerRemove_NodeWithoutContainerNotInConf covers names without a
// container that sind-nodes.conf does not define either, or that sind
// cannot look up there: they fail as not found, and nothing changes.
func TestWorkerRemove_NodeWithoutContainerNotInConf(t *testing.T) {
	const notFound = `node "worker-3" not found in cluster "dev"`
	for name, tc := range map[string]struct {
		conf, labels, state, want string
	}{
		"not in the file":   {conf: "NodeName=worker-1 CPUs=2 RealMemory=2048 State=UNKNOWN\n", want: notFound},
		"no file":           {conf: "", want: notFound},
		"unmanaged cluster": {conf: "NodeName=worker-3 CPUs=2 RealMemory=2048 State=UNKNOWN\n", labels: ",sind.managed=false", want: notFound},
		"stopped controller": {
			conf: "NodeName=worker-3 CPUs=2 RealMemory=2048 State=UNKNOWN\n", state: "exited",
			want: notFound + " (sind-nodes.conf could not be checked: controller sind-dev-controller is not running (exited): " +
				"sind updates sind-nodes.conf and reconfigures Slurm through it; start or unfreeze it first)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			state := cmp.Or(tc.state, "running")
			base := workerRemoveOnCall(t, tc.conf)
			onCall := func(args []string, stdin string) mock.Result {
				if args[0] == "ps" {
					return mock.Result{Stdout: testutil.NDJSON(
						testutil.PsEntry{ID: "abc", Names: "sind-dev-controller", State: state, Image: "img:1",
							Labels: "sind.realm=sind,sind.cluster=dev,sind.role=controller" + tc.labels},
						testutil.PsEntry{ID: "c1", Names: "sind-dev-worker-1", State: "running", Image: "img:1",
							Labels: "sind.realm=sind,sind.cluster=dev,sind.role=worker"},
					)}
				}
				return base(args, stdin)
			}

			m, err := removeWorkers(t, onCall, "worker-1", "worker-3")

			require.ErrorIs(t, err, ErrNodeNotFound)
			assert.EqualError(t, err, tc.want)
			assert.Empty(t, nodesConfWrites(m.Calls))
			assert.Zero(t, countCalls(m.Calls, "rm"))
		})
	}
}

func TestWorkerRemove_ClusterNotFound(t *testing.T) {
	client := docker.NewClient(notFoundExecutor(t, mock.Result{}))
	mgr := mesh.NewManager(client, "ci-42")

	err := WorkerRemove(t.Context(), client, mgr, "dev", []string{"worker-0"})

	require.ErrorIs(t, err, ErrClusterNotFound)
	assert.EqualError(t, err, `cluster "dev" not found in realm "ci-42"`)
}

// --- WorkerRemove (unmanaged) ---

func TestWorkerRemove_Unmanaged(t *testing.T) {
	// sind-nodes.conf missing → treat as unmanaged (no slurm config update).
	onCall := workerRemoveOnCall(t, "") // empty nodesConf → ReadFile fails

	m, err := removeWorkers(t, onCall, "worker-1")

	require.NoError(t, err)

	assert.Zero(t, countCalls(m.Calls, "exec", "sind-dev-controller", "scontrol"), "should not call scontrol reconfigure for unmanaged removal")
	assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"), "container should be removed")
}

func TestWorkerRemove_ControllerNotRunning(t *testing.T) {
	// Without a running controller sind cannot take managed workers out of
	// sind-nodes.conf, so it removes nothing rather than leave Slurm nodes
	// without containers.
	for _, state := range []string{"exited", "paused"} {
		t.Run(state, func(t *testing.T) {
			base := workerRemoveOnCall(t, "NodeName=worker-1 CPUs=2 RealMemory=2048 State=UNKNOWN\n")
			onCall := func(args []string, stdin string) mock.Result {
				if args[0] == "ps" {
					return mock.Result{Stdout: testutil.NDJSON(
						testutil.PsEntry{ID: "abc", Names: "sind-dev-controller", State: state, Image: "img:1",
							Labels: "sind.cluster=dev,sind.role=controller"},
						testutil.PsEntry{ID: "c1", Names: "sind-dev-worker-1", State: "running", Image: "img:1",
							Labels: "sind.cluster=dev,sind.role=worker"},
					)}
				}
				return base(args, stdin)
			}

			m, err := removeWorkers(t, onCall, "worker-1")

			require.ErrorContains(t, err, "controller sind-dev-controller is not running ("+state+")")
			assert.Len(t, m.Calls, 1, "nothing but the listing")
		})
	}
}

func TestWorkerRemove_UnmanagedWorkerWithStoppedController(t *testing.T) {
	// Unmanaged workers are not in sind-nodes.conf: removing them needs no
	// controller.
	base := workerRemoveOnCall(t, "")
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "ps" {
			return mock.Result{Stdout: testutil.NDJSON(
				testutil.PsEntry{ID: "abc", Names: "sind-dev-controller", State: "exited", Image: "img:1",
					Labels: "sind.cluster=dev,sind.role=controller"},
				testutil.PsEntry{ID: "c1", Names: "sind-dev-worker-1", State: "running", Image: "img:1",
					Labels: "sind.cluster=dev,sind.role=worker,sind.managed=false"},
			)}
		}
		return base(args, stdin)
	}

	m, err := removeWorkers(t, onCall, "worker-1")

	require.NoError(t, err)
	assertNoSlurmChanges(t, m.Calls)
	assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"))
}

func TestWorkerRemove_ReadError(t *testing.T) {
	// Only a missing file means that the user replaced the configuration;
	// another read failure stops the removal.
	base := workerRemoveOnCall(t, "")
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "exec" && args[1] == "sind-dev-controller" && args[2] == "cat" {
			return mock.Result{Err: fmt.Errorf("daemon gone")}
		}
		return base(args, stdin)
	}

	m, err := removeWorkers(t, onCall, "worker-1")

	require.EqualError(t, err, "reading sind-nodes.conf: daemon gone")
	assert.Zero(t, countCalls(m.Calls, "rm"))
}

func TestWorkerRemove_NodeNotInConf(t *testing.T) {
	// A removal that was killed after it wrote sind-nodes.conf leaves the
	// worker in slurmctld: the next one has to reconfigure it. With slurmctld
	// down, that is a warning, and the worker goes.
	onCall := workerRemoveOnCall(t, "# Generated by sind\n"+
		"NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n"+
		"PartitionName=all Nodes=worker-0 Default=YES MaxTime=INFINITE State=UP\n")

	for name, reconfigure := range map[string]error{"slurmctld up": nil, "slurmctld down": errors.New("slurmctld down")} {
		t.Run(name, func(t *testing.T) {
			m := &mock.Executor{OnCall: func(args []string, stdin string) mock.Result {
				if strings.Join(args, " ") == "exec sind-dev-controller scontrol reconfigure" {
					return mock.Result{Err: reconfigure}
				}
				return onCall(args, stdin)
			}}
			client := docker.NewClient(m)
			mgr, all := warningManager(client)

			require.NoError(t, WorkerRemove(t.Context(), client, mgr, "dev", []string{"worker-1"}))
			warnings := slices.DeleteFunc(*all, func(w string) bool { return !strings.Contains(w, "slurmctld") })

			assert.Empty(t, nodesConfWrites(m.Calls))
			assert.Equal(t, 1, countCalls(m.Calls, "exec", "sind-dev-controller", "scontrol", "reconfigure"))
			assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"))
			if reconfigure == nil {
				assert.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0], "slurmctld may still have the nodes worker-1")
		})
	}
}

func TestWorkerRemove_ReconfigureError(t *testing.T) {
	// A failed reconfigure keeps the containers, and their DNS records and
	// known_hosts entries: the mesh is not touched.
	nodesConf := "# Generated by sind\n" +
		"NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"NodeName=worker-1 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"PartitionName=all Nodes=worker-0,worker-1 Default=YES MaxTime=INFINITE State=UP\n"
	base := workerRemoveOnCall(t, nodesConf)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "exec" && args[1] == "sind-dev-controller" && args[2] == "scontrol" {
			return mock.Result{Err: fmt.Errorf("slurmctld down")}
		}
		return base(args, stdin)
	}

	m, err := removeWorkers(t, onCall, "worker-1")

	require.EqualError(t, err, "reconfiguring slurmctld: slurmctld down")
	assert.Zero(t, countCalls(m.Calls, "rm"))
	assert.False(t, slices.ContainsFunc(m.Calls, func(c mock.Call) bool {
		args := strings.Join(c.Args, " ")
		return strings.Contains(args, "sind-dns") || strings.Contains(args, "sind-ssh")
	}), "no call to the mesh")
	writes := nodesConfWrites(m.Calls)
	require.Len(t, writes, 2)
	assert.NotContains(t, writes[0], "worker-1")
	assert.Equal(t, nodesConf, writes[1], "the file lists worker-1 again, so a retry reconfigures")
}

// TestWorkerRemove_NodeWithoutContainerReconfigureError covers a worker
// without a container whose removal from sind-nodes.conf fails: it is not
// reported as removed.
func TestWorkerRemove_NodeWithoutContainerReconfigureError(t *testing.T) {
	nodesConf := "# Generated by sind\n" +
		"NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"NodeName=worker-3 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"PartitionName=all Nodes=worker-0,worker-3 Default=YES MaxTime=INFINITE State=UP\n"
	base := workerRemoveOnCall(t, nodesConf)
	m := &mock.Executor{OnCall: func(args []string, stdin string) mock.Result {
		if args[0] == "exec" && args[1] == "sind-dev-controller" && args[2] == "scontrol" {
			return mock.Result{Err: fmt.Errorf("slurmctld down")}
		}
		return base(args, stdin)
	}}
	client := docker.NewClient(m)
	mgr := mesh.NewManager(client, mesh.DefaultRealm)
	var warned []string
	mgr.OnWarning = func(msg string) { warned = append(warned, msg) }

	err := WorkerRemove(t.Context(), client, mgr, "dev", []string{"worker-3"})

	require.EqualError(t, err, "reconfiguring slurmctld: slurmctld down")
	assert.Empty(t, warned)
}

func TestWorkerRemove_ReconfigureAndRestoreError(t *testing.T) {
	// The original file cannot be written back either: both errors count.
	nodesConf := "# Generated by sind\n" +
		"NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"NodeName=worker-1 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"PartitionName=all Nodes=worker-0,worker-1 Default=YES MaxTime=INFINITE State=UP\n"
	base := workerRemoveOnCall(t, nodesConf)
	onCall := func(args []string, stdin string) mock.Result {
		switch {
		case args[0] == "exec" && args[1] == "sind-dev-controller" && args[2] == "scontrol":
			return mock.Result{Err: fmt.Errorf("slurmctld down")}
		case args[0] == "exec" && args[1] == "-i" && stdin == nodesConf:
			return mock.Result{Err: fmt.Errorf("controller gone")}
		}
		return base(args, stdin)
	}

	m, err := removeWorkers(t, onCall, "worker-1")

	require.EqualError(t, err, "reconfiguring slurmctld: slurmctld down\nrestoring sind-nodes.conf: controller gone")
	assert.Zero(t, countCalls(m.Calls, "rm"))
}

func TestWorkerRemove_UnmanagedCluster(t *testing.T) {
	// The user's configuration of an unmanaged cluster is never edited, even
	// if it has a sind-nodes.conf.
	base := workerRemoveOnCall(t, "NodeName=worker-1 CPUs=2 RealMemory=2048 State=UNKNOWN\n")
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "ps" {
			return mock.Result{Stdout: unmanagedClusterContainers("worker-0", "worker-1")}
		}
		return base(args, stdin)
	}

	m, err := removeWorkers(t, onCall, "worker-1")

	require.NoError(t, err)
	assertNoSlurmChanges(t, m.Calls)
	assert.True(t, slices.ContainsFunc(m.Calls, func(c mock.Call) bool {
		return c.Args[0] == "rm" && slices.Contains(c.Args, "sind-dev-worker-1")
	}), "container removed")
}

// --- Additional test combinatorics ---

func TestWorkerAdd_MultipleNodes(t *testing.T) {
	m, nodes, err := addWorkers(t, workerAddOnCall(t), WorkerAddOptions{
		ClusterName: "dev",
		Count:       2,
		CPUs:        2,
		Memory:      "2g",
		TmpSize:     "1g",
	})

	require.NoError(t, err)
	require.Len(t, nodes, 2)
	assert.Equal(t, "worker-1", nodes[0].ShortName())
	assert.Equal(t, "worker-2", nodes[1].ShortName())
	// The compose container number of each one is its index, from 1.
	for name, number := range map[string]string{"sind-dev-worker-1": "2", "sind-dev-worker-2": "3"} {
		args, created := createArgs(m.Calls, name)
		require.True(t, created, name)
		assert.Contains(t, args, "com.docker.compose.container-number="+number, name)
	}

	// Both nodes appear in the sind-nodes.conf update.
	writes := nodesConfWrites(m.Calls)
	require.Len(t, writes, 1)
	assert.Contains(t, writes[0], "worker-1")
	assert.Contains(t, writes[0], "worker-2")
}

func TestWorkerAdd_ExplicitImage(t *testing.T) {
	m, _, err := addWorkers(t, workerAddOnCall(t), WorkerAddOptions{
		ClusterName: "dev",
		Count:       1,
		Image:       "custom:v1",
		CPUs:        2,
		Memory:      "2g",
		TmpSize:     "1g",
	})

	require.NoError(t, err)

	args, ok := createArgs(m.Calls, "sind-dev-worker-1")
	require.True(t, ok)
	assert.Contains(t, args, "custom:v1", "should use explicit image")
	assert.NotContains(t, args, "img:1", "should not use controller image")
	assert.Equal(t, 1, countSlurmdProbes(m.Calls, "custom:v1"), "Slurm version checked")
}

// An image that the daemon has is not pulled without --pull, and nothing
// says that images are pulled.
func TestPullWorkerImages_ImagePresent(t *testing.T) {
	var m mock.Executor
	m.AddResult("sha256:0123\n", "", nil) // image inspect: the image is local
	var logs bytes.Buffer
	ctx := sindlog.With(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)))

	require.NoError(t, pullWorkerImages(ctx, docker.NewClient(&m), WorkerAddOptions{Image: "custom:v1"}, false))

	require.Len(t, m.Calls, 1)
	assert.Equal(t, []string{"image", "inspect", "--format", "{{.Id}}", "custom:v1"}, m.Calls[0].Args)
	assert.NotContains(t, logs.String(), "pulling images")
}

func TestWorkerAdd_ExplicitImagePull(t *testing.T) {
	// --pull pulls the image for the version check; creating the workers
	// then uses the pulled image.
	m, _, err := addWorkers(t, workerAddOnCall(t), WorkerAddOptions{
		ClusterName: "dev", Count: 1, Image: "custom:v2", Pull: true,
	})
	require.NoError(t, err)

	assert.Equal(t, 1, countCalls(m.Calls, "pull", "custom:v2"))
	assert.Equal(t, 1, countSlurmdProbes(m.Calls, "custom:v2"))
	args, ok := createArgs(m.Calls, "sind-dev-worker-1")
	require.True(t, ok)
	assert.NotContains(t, args, "--pull")
}

func TestWorkerAdd_ExplicitImageVersionMismatch(t *testing.T) {
	// slurmd must not be newer than slurmctld, and sind labels every node
	// with the cluster's version.
	base := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "run" {
			return mock.Result{Stdout: "daemon slurmd slurm 26.05.7\n"}
		}
		return base(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev", Count: 1, Image: "ghcr.io/gsi-hpc/sind-node:latest", Pull: true,
	})

	require.EqualError(t, err, `image ghcr.io/gsi-hpc/sind-node:latest has Slurm 26.05.7, but cluster "dev" runs Slurm 25.11.0: managed workers need the cluster's version`)
	assert.Zero(t, countCalls(m.Calls, "create"))
}

func TestWorkerAdd_ExplicitImageVersionError(t *testing.T) {
	base := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "run" {
			return mock.Result{Err: fmt.Errorf("pull access denied")}
		}
		return base(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev", Count: 1, Image: "custom:v1",
	})

	require.EqualError(t, err, "probing image custom:v1: pull access denied")
	assert.Zero(t, countCalls(m.Calls, "create"))
}

func TestWorkerAdd_ExplicitImageWithoutSlurmctld(t *testing.T) {
	// A worker runs slurmd alone: an image without slurmctld serves it,
	// one without slurmd does not.
	for _, tt := range []struct{ probe, wantErr string }{
		{"daemon slurmd slurm 25.11.0\n", ""},
		{"missing slurmd\n", "image slurmd-only:1 has no slurmd, which managed workers run"},
	} {
		base := workerAddOnCall(t)
		onCall := func(args []string, stdin string) mock.Result {
			if args[0] == "run" && slices.Contains(args, "slurmctld") {
				return mock.Result{Stderr: "exec: \"slurmctld\": executable file not found in $PATH\n", Err: testutil.ExitCode1(t)}
			}
			if args[0] == "run" && slices.Contains(args, "slurmd-only:1") {
				return mock.Result{Stdout: tt.probe}
			}
			return base(args, stdin)
		}

		m, _, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1, Image: "slurmd-only:1"})

		if tt.wantErr != "" {
			require.EqualError(t, err, tt.wantErr)
			continue
		}
		require.NoError(t, err)
		assert.Equal(t, 1, countSlurmdProbes(m.Calls, "slurmd-only:1"))
	}
}

// countSlurmdProbes counts the probes of slurmd (slurm.ProbeImage) in image.
func countSlurmdProbes(calls []mock.Call, image string) int {
	n := 0
	for _, c := range calls {
		if i := slices.Index(c.Args, image); c.Args[0] == "run" && i > 0 && c.Args[i-1] == "/bin/sh" && c.Args[len(c.Args)-1] == slurm.Slurmd {
			n++
		}
	}
	return n
}

// TestWorkerAdd_NoNsdelegate checks that a Docker host without nsdelegate
// fails create worker before any container exists, probed with the
// controller's image by ID, which the daemon has.
func TestWorkerAdd_NoNsdelegate(t *testing.T) {
	base := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if isNsdelegateProbe(args) {
			return mock.Result{Stdout: "cgroup /sys/fs/cgroup cgroup2 ro,nosuid,nodev,noexec,relatime 0 0\n"}
		}
		return base(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1})
	require.ErrorIs(t, err, ErrNoNsdelegate)
	assert.Contains(t, err.Error(), "sudo mount -o remount,nsdelegate /sys/fs/cgroup\n")
	assert.Equal(t, 1, countCalls(m.Calls, "run", "--rm", "--network", "none", "--entrypoint", "cat", testControllerImageID, "/proc/self/mounts"))
	assert.Zero(t, countCalls(m.Calls, "create"), "no worker container")
	assert.Zero(t, countCalls(m.Calls, "rm"), "nothing to roll back")
	assert.Empty(t, nodesConfWrites(m.Calls))
}

func TestWorkerAdd_ExplicitImageUnmanaged(t *testing.T) {
	// Unmanaged workers run no slurmd of sind's: their image is pulled but
	// not checked.
	m, _, err := addWorkers(t, workerAddOnCall(t), WorkerAddOptions{
		ClusterName: "dev", Count: 1, Image: "plain:1", Pull: true, Unmanaged: true,
	})
	require.NoError(t, err)

	for _, c := range m.Calls {
		assert.False(t, c.Args[0] == "run" && slices.Contains(c.Args, "plain:1"), "no version check: %v", c.Args)
	}
	assert.Equal(t, 1, countCalls(m.Calls, "pull", "plain:1"))
	args, ok := createArgs(m.Calls, "sind-dev-worker-1")
	require.True(t, ok)
	assert.NotContains(t, args, "--pull")
}

func TestWorkerAddOptions_Check(t *testing.T) {
	tests := []struct {
		name    string
		opts    WorkerAddOptions
		field   string
		wantErr string
	}{
		{"valid", WorkerAddOptions{Image: "img:1", Pull: true, CPUs: 2, CapAdd: []string{"SYS_ADMIN"}, Devices: []string{"/dev/fuse"}}, "", ""},
		{"negative cpus", WorkerAddOptions{CPUs: -1}, "CPUs", "WorkerAddOptions.CPUs must not be negative, got -1"},
		{"memory", WorkerAddOptions{Memory: "bogus"}, "Memory", `invalid WorkerAddOptions.Memory "bogus": want a number with an optional unit b, k, m, g, t or p, e.g. 512m or 1.5g`},
		{"tmp size", WorkerAddOptions{TmpSize: "1x"}, "TmpSize", `invalid WorkerAddOptions.TmpSize "1x": want a decimal number without a leading zero, with an optional unit k, m, g, t, p or e, or a percentage, e.g. 256m`},
		{"pull without image", WorkerAddOptions{Pull: true}, "Pull", "WorkerAddOptions.Pull needs WorkerAddOptions.Image: without one, new workers run the image of the cluster's newest worker, by ID"},
		{"cap-add", WorkerAddOptions{CapAdd: []string{"NOT_A_CAP"}}, "CapAdd", `unknown capability "NOT_A_CAP" in WorkerAddOptions.CapAdd`},
		{"cap-drop", WorkerAddOptions{CapDrop: []string{"net_raw"}}, "CapDrop", `unknown capability "net_raw" in WorkerAddOptions.CapDrop`},
		{"device", WorkerAddOptions{Devices: []string{"dev/fuse"}}, "Devices", `device "dev/fuse" in WorkerAddOptions.Devices: host path must be absolute`},
		{"security-opt", WorkerAddOptions{SecurityOpt: []string{"privileged"}}, "SecurityOpt", `unknown security option "privileged" in WorkerAddOptions.SecurityOpt: want label=, apparmor=, seccomp=, no-new-privileges, writable-cgroups= or systempaths=`},
		{"first in order", WorkerAddOptions{Memory: "bogus", Pull: true, CapAdd: []string{"NOT_A_CAP"}}, "Memory", `invalid WorkerAddOptions.Memory "bogus": want a number with an optional unit b, k, m, g, t or p, e.g. 512m or 1.5g`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.opts.Check()
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.EqualError(t, err, tt.wantErr)
			var optErr *OptionError
			require.ErrorAs(t, err, &optErr)
			assert.Equal(t, tt.field, optErr.Field)
			assert.NotNil(t, errors.Unwrap(err))
		})
	}
}

// TestWorkerAddOptions_CheckNamed checks that a caller names the options
// in the errors, as a command line names its flags.
func TestWorkerAddOptions_CheckNamed(t *testing.T) {
	err := WorkerAddOptions{Pull: true}.CheckNamed(func(field string) string { return "--" + strings.ToLower(field) })
	assert.EqualError(t, err, "--pull needs --image: without one, new workers run the image of the cluster's newest worker, by ID")
}

func TestWorkerAdd_InfraError(t *testing.T) {
	inner := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "inspect" && args[1] == "sind-dns" {
			return mock.Result{Err: fmt.Errorf("DNS container not running")}
		}
		return inner(args, stdin)
	}

	_, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev",
		Count:       1,
		CPUs:        2,
		Memory:      "2g",
		TmpSize:     "1g",
	})

	require.ErrorContains(t, err, "inspecting DNS container")
}

func TestWorkerAdd_SindNodesConfMissing(t *testing.T) {
	inner := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		// Make ReadFile for sind-nodes.conf fail
		if args[0] == "exec" && args[1] == "sind-dev-controller" && len(args) > 2 && args[2] == "cat" {
			return nodesConfMissing(t)
		}
		return inner(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev",
		Count:       1,
		CPUs:        2,
		Memory:      "2g",
		TmpSize:     "1g",
	})

	require.ErrorIs(t, err, ErrNodesConfMissing)
	assert.Zero(t, countCalls(m.Calls, "create"))
}

func TestWorkerAdd_ControllerNotRunning(t *testing.T) {
	// Managed workers need the controller to update sind-nodes.conf; a
	// stopped one is not reported as a missing file.
	for _, state := range []string{"exited", "paused"} {
		t.Run(state, func(t *testing.T) {
			base := workerAddOnCall(t)
			onCall := func(args []string, stdin string) mock.Result {
				if args[0] == "ps" {
					return mock.Result{Stdout: testutil.NDJSON(
						testutil.PsEntry{ID: "abc", Names: "sind-dev-controller", State: state, Image: "img:1",
							Labels: "sind.cluster=dev,sind.role=controller"},
						testutil.PsEntry{ID: "c0", Names: "sind-dev-worker-0", State: "running", Image: "img:1",
							Labels: "sind.cluster=dev,sind.role=worker"},
					)}
				}
				return base(args, stdin)
			}

			m, _, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1})

			require.ErrorContains(t, err, "controller sind-dev-controller is not running ("+state+")")
			assert.Zero(t, countCalls(m.Calls, "exec", "sind-dev-controller"))
			assert.Zero(t, countCalls(m.Calls, "create"))
		})
	}
}

func TestWorkerAdd_UnmanagedWithStoppedController(t *testing.T) {
	// Unmanaged workers leave Slurm alone and do not need the controller
	// to run.
	base := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "ps" {
			return mock.Result{Stdout: testutil.NDJSON(
				testutil.PsEntry{ID: "abc", Names: "sind-dev-controller", State: "exited", Image: "img:1",
					Labels: "sind.cluster=dev,sind.role=controller"},
			)}
		}
		return base(args, stdin)
	}

	m, nodes, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1, Unmanaged: true})

	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assertNoSlurmChanges(t, m.Calls)
}

func TestWorkerAdd_InvalidResources(t *testing.T) {
	// Invalid --memory and --tmp-size values fail before any docker call,
	// as in the config.
	for _, tt := range []struct {
		memory, tmpSize, wantErr string
	}{
		{"bogus", "1g", `invalid WorkerAddOptions.Memory "bogus"`},
		{"1.5g", "1.5g", `invalid WorkerAddOptions.TmpSize "1.5g"`},
	} {

		m, _, err := addWorkers(t, nil, WorkerAddOptions{
			ClusterName: "dev",
			Count:       1,
			CPUs:        2,
			Memory:      tt.memory,
			TmpSize:     tt.tmpSize,
		})

		require.ErrorContains(t, err, tt.wantErr)
		assert.Empty(t, m.Calls)
	}
}

func TestWorkerAdd_DockerMemorySyntax(t *testing.T) {
	// Docker's size syntax becomes RealMemory in MiB.
	m, _, err := addWorkers(t, workerAddOnCall(t), WorkerAddOptions{
		ClusterName: "dev",
		Count:       1,
		CPUs:        2,
		Memory:      "1.5GiB",
	})
	require.NoError(t, err)

	writes := nodesConfWrites(m.Calls)
	require.Len(t, writes, 1)
	assert.Contains(t, writes[0], "NodeName=worker-1 CPUs=2 RealMemory=1536 State=UNKNOWN")
}

func TestUpdateNodesConf_InvalidMemory(t *testing.T) {
	// WorkerAdd checks the memory first; updateNodesConf still refuses a
	// value it cannot convert instead of writing RealMemory=0.
	var m mock.Executor
	client := docker.NewClient(&m)

	err := updateNodesConf(t.Context(), client, "sind-dev-controller", "# Generated by sind\n", config.Section{}, []nodeRunConfig{{ShortName: "worker-1", CPUs: 1, Memory: "bogus"}})

	require.ErrorContains(t, err, `parsing memory "bogus" for worker-1`)
}

func TestWorkerRemove_MultipleNodes(t *testing.T) {
	nodesConf := "# Generated by sind\n" +
		"NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"NodeName=worker-1 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"PartitionName=all Nodes=worker-0,worker-1 Default=YES MaxTime=INFINITE State=UP\n"

	m, err := removeWorkers(t, workerRemoveOnCall(t, nodesConf), "worker-0", "worker-1")

	require.NoError(t, err)

	// Both worker containers are removed (rm -f handles kill internally).
	assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-0"))
	assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"))
}

func TestWorkerRemove_ListContainersError(t *testing.T) {
	onCall := func(args []string, _ string) mock.Result {
		if args[0] == "ps" {
			return mock.Result{Err: fmt.Errorf("docker daemon not running")}
		}
		return mock.Result{}
	}

	m, err := removeWorkers(t, onCall, "worker-0")

	require.ErrorContains(t, err, "listing containers")

	// The list call must be scoped by both realm and cluster labels.
	require.NotEmpty(t, m.Calls)
	psArgs := m.Calls[0].Args
	assert.Contains(t, psArgs, "label=sind.realm="+mesh.DefaultRealm)
	assert.Contains(t, psArgs, "label=sind.cluster=dev")
}

func TestWorkerAdd_DefaultCount(t *testing.T) {
	// A count of zero or less adds one worker.
	for _, count := range []int{0, -5} {
		_, nodes, err := addWorkers(t, workerAddOnCall(t), WorkerAddOptions{ClusterName: "dev", Count: count, CPUs: 2, Memory: "2g", TmpSize: "1g"})

		require.NoError(t, err)
		require.Len(t, nodes, 1)
		assert.Equal(t, "worker-1", nodes[0].ShortName())
	}
}

func TestWorkerAdd_Unmanaged_MultipleNodes(t *testing.T) {
	m, nodes, err := addWorkers(t, workerAddOnCall(t), WorkerAddOptions{
		ClusterName: "dev",
		Count:       2,
		CPUs:        2,
		Memory:      "2g",
		TmpSize:     "1g",
		Unmanaged:   true,
	})

	require.NoError(t, err)
	require.Len(t, nodes, 2)
	assert.Equal(t, "worker-1", nodes[0].ShortName())
	assert.Equal(t, "worker-2", nodes[1].ShortName())

	assertNoSlurmChanges(t, m.Calls)
}

func TestWorkerRemove_NoController(t *testing.T) {
	// When the controller is already gone (orphaned workers), removal should
	// skip slurm config update and still delete the containers.
	base := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "ps" { // only worker nodes, no controller
			return mock.Result{Stdout: testutil.NDJSON(testutil.PsEntry{ID: "c0", Names: "sind-dev-worker-0", State: "running", Image: "img:1",
				Labels: "sind.cluster=dev,sind.role=worker"})}
		}
		return base(args, stdin)
	}

	m, err := removeWorkers(t, onCall, "worker-0")

	require.NoError(t, err)

	assert.Zero(t, countCalls(m.Calls, "exec", "sind-dev-controller"), "should not interact with controller when it doesn't exist")
	assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-0"), "container should be removed even without controller")
}

func TestWorkerRemove_RejectsNonWorkers(t *testing.T) {
	// Only worker nodes can be removed with worker remove.
	ps := testutil.NDJSON(
		testutil.PsEntry{ID: "abc", Names: "sind-dev-controller", State: "running", Image: "img:1",
			Labels: "sind.cluster=dev,sind.role=controller"},
		testutil.PsEntry{ID: "sub", Names: "sind-dev-submitter", State: "running", Image: "img:1",
			Labels: "sind.cluster=dev,sind.role=submitter"},
		testutil.PsEntry{ID: "c0", Names: "sind-dev-worker-0", State: "running", Image: "img:1",
			Labels: "sind.cluster=dev,sind.role=worker"},
	)
	onCall := func(args []string, _ string) mock.Result {
		if args[0] == "ps" {
			return mock.Result{Stdout: ps}
		}
		return mock.Result{}
	}
	for _, node := range []string{"controller", "submitter"} {
		_, err := removeWorkers(t, onCall, node)

		assert.EqualError(t, err, fmt.Sprintf("node %q has role %q: only worker nodes can be removed", node, node))
	}
}

func TestWorkerRemove_DuplicateNames(t *testing.T) {
	// Duplicate names should be deduplicated — container removed only once.
	m, err := removeWorkers(t, workerRemoveOnCall(t, ""), "worker-1", "worker-1")

	require.NoError(t, err)

	assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"), "container should be removed exactly once")
}

func TestWorkerRemove_EmptyNames(t *testing.T) {
	// Empty shortNames is a no-op — no docker calls should be made.
	onCall := func(_ []string, _ string) mock.Result {
		return mock.Result{Err: fmt.Errorf("should not be called")}
	}

	m, err := removeWorkers(t, onCall)

	require.NoError(t, err)
	assert.Empty(t, m.Calls, "no docker calls should be made for empty shortNames")
}

// --- WorkerAdd error path tests ---

func TestWorkerAdd_ListError(t *testing.T) {
	onCall := func(args []string, _ string) mock.Result {
		if args[0] == "ps" {
			return mock.Result{Err: fmt.Errorf("docker daemon not running")}
		}
		return mock.Result{}
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev", Count: 1, CPUs: 2, Memory: "2g", TmpSize: "1g",
	})

	require.ErrorContains(t, err, "listing containers")

	// The list call must be scoped by both realm and cluster labels.
	require.NotEmpty(t, m.Calls)
	psArgs := m.Calls[0].Args
	assert.Contains(t, psArgs, "label=sind.realm="+mesh.DefaultRealm)
	assert.Contains(t, psArgs, "label=sind.cluster=dev")
}

func TestWorkerAdd_CreateNodeError(t *testing.T) {
	inner := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "create" {
			return mock.Result{Err: fmt.Errorf("image not found")}
		}
		return inner(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev", Count: 1, CPUs: 2, Memory: "2g", TmpSize: "1g",
	})

	require.EqualError(t, err, "node worker-1: creating container worker-1: image not found")
	assert.Zero(t, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"), "docker create made no container to roll back")
}

func TestWorkerAdd_SetupNodesError(t *testing.T) {
	// The setup of the new node fails: the error says so, and the node is
	// rolled back.
	inner := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "exec" && len(args) > 2 && args[2] == "sh" &&
			strings.Contains(strings.Join(args, " "), "ssh-keyscan") {
			return mock.Result{Err: errors.New("setup broke")}
		}
		return inner(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev", Count: 1, CPUs: 2, Memory: "2g", TmpSize: "1g",
	})

	require.EqualError(t, err, "node worker-1: running the node setup: setup broke")
	assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"), "the new worker is rolled back")
}

func TestWorkerAdd_RegisterNodesError(t *testing.T) {
	inner := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		// Fail on DNS CopyFromContainer (cp ... sind-dns:... -)
		if args[0] == "cp" && len(args) == 3 && args[2] == "-" && strings.Contains(args[1], "sind-dns") {
			return mock.Result{Err: fmt.Errorf("DNS container crashed")}
		}
		return inner(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev", Count: 1, CPUs: 2, Memory: "2g", TmpSize: "1g",
	})

	// The rollback cannot read the Corefile either.
	require.EqualError(t, err, "registering DNS: reading DNS Corefile: DNS container crashed\nrolling back: removing DNS records: reading DNS Corefile: DNS container crashed")
	assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"), "the new worker is rolled back")
}

func TestWorkerAdd_CleansUpOnFailure(t *testing.T) {
	// When enableSlurm fails (after containers exist), cleanup should run.
	inner := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "exec" && len(args) > 3 &&
			strings.Contains(args[1], "worker") && args[2] == "systemctl" && args[3] == "enable" {
			return mock.Result{Err: fmt.Errorf("systemctl failed")}
		}
		return inner(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev", Count: 1, CPUs: 2, Memory: "2g", TmpSize: "1g",
	})

	require.ErrorContains(t, err, "systemctl failed")
	assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"), "cleanup should remove the new worker container")
}

func TestWorkerAdd_RollbackSkipsUncreatedWorkers(t *testing.T) {
	// docker create fails for worker-2: the rollback removes worker-1 and
	// leaves worker-2 alone, without a warning about a container that
	// never existed.
	inner := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "create" && slices.Contains(args, "sind-dev-worker-2") {
			return mock.Result{Stderr: "invalid argument\n", Err: fmt.Errorf("exit status 125")}
		}
		return inner(args, stdin)
	}
	pipes := &mock.Pipes{}
	t.Cleanup(pipes.CloseAll)
	// The failed create of worker-2 cancels that of worker-1: one that ran
	// by then finishes, and the rollback removes its container, and one that
	// did not run yet never does.
	m := &mock.Executor{IgnoreContext: true, OnCall: onCall, OnStart: pipes.OnStart}
	client := docker.NewClient(m)
	var logs strings.Builder
	ctx := sindlog.With(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)))

	_, err := WorkerAdd(ctx, client, mesh.NewManager(client, mesh.DefaultRealm), WorkerAddOptions{ClusterName: "dev", Count: 2, Interval: time.Millisecond})

	require.ErrorContains(t, err, "creating container worker-2")
	assert.NotContains(t, logs.String(), "already gone")
	_, created := createArgs(m.Calls, "sind-dev-worker-1")
	assert.Equal(t, created, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1") == 1)
	assert.Zero(t, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-2"))
	for _, c := range m.Calls {
		assert.False(t, c.Args[0] == "inspect" && c.Args[len(c.Args)-1] == "sind-dev-worker-2",
			"no diagnostics for a worker that was never created: %v", c.Args)
	}
}

func TestWorkerAdd_CleanupErrors(t *testing.T) {
	// When cleanup itself encounters errors (RemoveKnownHosts, RemoveContainer),
	// those errors are logged but do not mask the original failure.
	inner := workerAddOnCall(t)
	inCleanup := false
	knownHostsWrites := 0
	onCall := func(args []string, stdin string) mock.Result {
		// Make enableSlurm fail to trigger cleanup.
		if args[0] == "exec" && len(args) > 3 &&
			strings.Contains(args[1], "worker") && args[2] == "systemctl" && args[3] == "enable" {
			inCleanup = true
			return mock.Result{Err: fmt.Errorf("systemctl failed")}
		}
		// Mesh registration runs next to enableSlurm and may write
		// known_hosts after slurmd failed; only cleanup's writes fail.
		isWrite := args[0] == "exec" && args[1] == "-i"
		if isWrite && strings.Contains(strings.Join(args, " "), "known_hosts") {
			knownHostsWrites++
			if knownHostsWrites == 1 {
				return inner(args, stdin)
			}
		}
		if !inCleanup {
			return inner(args, stdin)
		}
		// During cleanup: make RemoveKnownHost and RemoveContainer fail.
		if isWrite {
			return mock.Result{Err: fmt.Errorf("write failed")}
		}
		if args[0] == "rm" {
			return mock.Result{Err: fmt.Errorf("container locked")}
		}
		return inner(args, stdin)
	}

	_, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev", Count: 1, CPUs: 2, Memory: "2g", TmpSize: "1g",
	})

	require.ErrorContains(t, err, "systemctl failed")
}

func TestWorkerAdd_NoCleanupOnValidationFailure(t *testing.T) {
	// When validation fails (before containers), cleanup should NOT run.
	inner := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "inspect" && args[1] == "sind-dev-controller" {
			return mock.Result{Err: fmt.Errorf("container not running")}
		}
		return inner(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev", Count: 1, CPUs: 2, Memory: "2g", TmpSize: "1g",
	})

	require.ErrorContains(t, err, "inspecting controller")
	assert.Zero(t, countCalls(m.Calls, "rm"), "cleanup should not run when validation fails")
}

func TestWorkerAdd_ReadsNodesConfOnce(t *testing.T) {
	// sind-nodes.conf is read once, before any container exists; the update
	// builds on that content.
	m, _, err := addWorkers(t, workerAddOnCall(t), WorkerAddOptions{ClusterName: "dev", Count: 1})
	require.NoError(t, err)

	assert.Equal(t, 1, countCalls(m.Calls, "exec", "sind-dev-controller", "cat", "/etc/slurm/sind-nodes.conf"))
	assert.Equal(t, 1, countCalls(m.Calls, "inspect", "sind-dev-controller"))
}

func TestWorkerAdd_ReadNodesConfError(t *testing.T) {
	// A read that fails for another reason than a missing file is
	// reported as it is, before any container exists.
	inner := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "exec" && args[1] == "sind-dev-controller" && len(args) > 2 && args[2] == "cat" {
			return mock.Result{Err: fmt.Errorf("daemon gone")}
		}
		return inner(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1})

	require.EqualError(t, err, "reading sind-nodes.conf: daemon gone")
	assert.Zero(t, countCalls(m.Calls, "create"))
}

// statefulNodesConf serves sind-nodes.conf from memory on top of base, so
// that each read returns the last write.
func statefulNodesConf(base func([]string, string) mock.Result, content string) func([]string, string) mock.Result {
	var mu sync.Mutex
	return func(args []string, stdin string) mock.Result {
		joined := strings.Join(args, " ")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case args[0] == "exec" && args[1] == "sind-dev-controller" && args[2] == "cat":
			return mock.Result{Stdout: content}
		case args[0] == "exec" && args[1] == "-i" && args[2] == "sind-dev-controller" && strings.Contains(joined, "sind-nodes.conf"):
			content = stdin
			return mock.Result{}
		}
		return base(args, stdin)
	}
}

func TestWorkerAdd_RollbackRemovesNodesFromConf(t *testing.T) {
	// A failure after sind-nodes.conf got the new nodes takes them out
	// again, so a retry does not define them twice.
	original := "# Generated by sind\n" +
		"NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"PartitionName=all Nodes=worker-0 Default=YES MaxTime=INFINITE State=UP\n"
	for _, tt := range []struct {
		name string
		fail func(args []string) bool
	}{
		{"slurmd fails", func(args []string) bool {
			return args[0] == "exec" && len(args) > 3 && args[1] == "sind-dev-worker-1" && args[2] == "systemctl" && args[3] == "enable"
		}},
		{"reconfigure fails", func(args []string) bool {
			return args[0] == "exec" && args[1] == "sind-dev-controller" && args[2] == "scontrol"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			failed := false
			base := statefulNodesConf(workerAddOnCall(t), original)
			onCall := func(args []string, stdin string) mock.Result {
				if !failed && tt.fail(args) {
					failed = true
					return mock.Result{Err: fmt.Errorf("boom")}
				}
				return base(args, stdin)
			}

			m, _, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1})

			require.ErrorContains(t, err, "boom")
			writes := nodesConfWrites(m.Calls)
			require.Len(t, writes, 2, "added, then removed")
			assert.Contains(t, writes[0], "NodeName=worker-1")
			assert.Equal(t, original, writes[1])
			assert.Equal(t, 2, countCalls(m.Calls, "exec", "sind-dev-controller", "scontrol", "reconfigure"))
			assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"))
		})
	}
}

func TestWorkerAdd_RollbackWritesOriginalNodesConf(t *testing.T) {
	// A write cut short, as by an older sind's truncating write, leaves an
	// empty file. The rollback writes back what WorkerAdd read before the
	// update, not what it would find now, which would drop every worker
	// from Slurm.
	original := "# Generated by sind\n" +
		"NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"PartitionName=all Nodes=worker-0 Default=YES\n"
	base := statefulNodesConf(workerAddOnCall(t), original)
	failed := false
	onCall := func(args []string, stdin string) mock.Result {
		if !failed && args[0] == "exec" && args[1] == "-i" && strings.Contains(strings.Join(args, " "), "sind-nodes.conf") {
			failed = true
			base(args, "")
			return mock.Result{Err: fmt.Errorf("signal: killed")}
		}
		return base(args, stdin)
	}

	m, _, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1})

	require.ErrorContains(t, err, "updating sind-nodes.conf: signal: killed")
	writes := nodesConfWrites(m.Calls)
	require.Len(t, writes, 2, "added, then reverted")
	assert.Equal(t, original, writes[1])
	assert.Equal(t, 1, countCalls(m.Calls, "exec", "sind-dev-controller", "cat", "/etc/slurm/sind-nodes.conf"), "read once, before the update")
}

func TestWriteNodesConfAndReconfigure_Cancelled(t *testing.T) {
	// The --wait deadline or Ctrl+C does not stop the write of
	// sind-nodes.conf, which replaces the file in one step; the reconfigure
	// after it does stop.
	var e mock.Executor
	e.AddResult("", "", nil)
	client := docker.NewClient(&e)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := writeNodesConfAndReconfigure(ctx, client, "sind-dev-controller", "# Generated by sind\n")

	require.ErrorIs(t, err, context.Canceled)
	assert.EqualError(t, err, "reconfiguring slurmctld: context canceled")
	require.Len(t, e.Calls, 1)
	assert.Equal(t, []string{"exec", "-i", "sind-dev-controller", "sh", "-c"}, e.Calls[0].Args[:5])
	assert.Equal(t, []string{"sh", "/etc/slurm/sind-nodes.conf", "20"}, e.Calls[0].Args[6:])
	assert.Equal(t, "# Generated by sind\n", e.Calls[0].Stdin)
}

func TestWriteNodesConfAndReconfigure_RollbackDeadline(t *testing.T) {
	// Under a rollback whose deadline has passed, the write of
	// sind-nodes.conf ends too, so a hung Docker daemon cannot hold the
	// rollback past RollbackTimeout.
	var e mock.Executor
	client := docker.NewClient(&e)
	ctx, cancel := context.WithDeadline(context.WithoutCancel(t.Context()), time.Now().Add(-time.Second))
	defer cancel()

	err := writeNodesConfAndReconfigure(detach.Rollback(ctx), client, "sind-dev-controller", "# Generated by sind\n")

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.EqualError(t, err, "updating sind-nodes.conf: context deadline exceeded")
	assert.Empty(t, e.Calls)
}

func TestWorkerAdd_RollbackNodesConfErrors(t *testing.T) {
	// A failed revert is reported after the original error, as the other
	// rollback failures are; the containers go anyway.
	for _, tt := range []struct {
		name string
		fail func(args []string) bool
		want string
	}{
		{"write", func(args []string) bool {
			return args[0] == "exec" && args[1] == "-i" && args[2] == "sind-dev-controller" && strings.Contains(strings.Join(args, " "), "sind-nodes.conf")
		}, "updating sind-nodes.conf: revert failed"},
		{"reconfigure", func(args []string) bool {
			return args[0] == "exec" && args[1] == "sind-dev-controller" && args[2] == "scontrol"
		}, "reconfiguring slurmctld: revert failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := workerAddOnCall(t)
			slurmdFailed := false
			onCall := func(args []string, stdin string) mock.Result {
				if args[0] == "exec" && len(args) > 3 && args[1] == "sind-dev-worker-1" && args[2] == "systemctl" && args[3] == "enable" {
					slurmdFailed = true
					return mock.Result{Err: fmt.Errorf("slurmd failed")}
				}
				if slurmdFailed && tt.fail(args) {
					return mock.Result{Err: fmt.Errorf("revert failed")}
				}
				return base(args, stdin)
			}

			m, _, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1})

			require.ErrorContains(t, err, "slurmd failed")
			assert.Contains(t, err.Error(), "\nrolling back: restoring sind-nodes.conf: "+tt.want)
			assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"), "containers removed anyway")
		})
	}
}

func TestWorkerAdd_RetryReplacesLeftoverNode(t *testing.T) {
	// A NodeName line an older sind left behind for the name the new worker
	// gets is replaced, not defined a second time.
	leftover := "# Generated by sind\n" +
		"NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"NodeName=worker-1 CPUs=1 RealMemory=512 State=UNKNOWN\n" +
		"PartitionName=all Nodes=worker-0,worker-1 Default=YES MaxTime=INFINITE State=UP\n"

	m, _, err := addWorkers(t, statefulNodesConf(workerAddOnCall(t), leftover), WorkerAddOptions{ClusterName: "dev", Count: 1, CPUs: 2, Memory: "2g"})
	require.NoError(t, err)

	writes := nodesConfWrites(m.Calls)
	require.Len(t, writes, 1)
	assert.Equal(t, "# Generated by sind\n"+
		"NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n"+
		"NodeName=worker-1 CPUs=2 RealMemory=2048 State=UNKNOWN\n"+
		"PartitionName=all Nodes=worker-0,worker-1 Default=YES MaxTime=INFINITE State=UP\n", writes[0])
}

func TestWorkerAdd_NewPartitionKeepsMainDefault(t *testing.T) {
	// Without managed workers, sind-nodes.conf has no partition line. The
	// one the new worker brings is not the default when slurm.conf, here
	// through a slurm.main fragment, declares one: sind-nodes.conf comes
	// after it, and its default would win.
	for _, tt := range []struct {
		name     string
		fragment string
		want     string
	}{
		{"main default", "PartitionName=debug Nodes=ALL Default=YES\n", "Default=NO"},
		{"no main default", "PartitionName=debug Nodes=ALL\n", "Default=YES"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := statefulNodesConf(workerAddOnCall(t), "# Generated by sind\n")
			onCall := func(args []string, stdin string) mock.Result {
				switch {
				case slices.Equal(args, []string{"exec", "sind-dev-controller", "cat", "/etc/slurm/slurm.conf"}):
					return mock.Result{Stdout: "ClusterName=dev\ninclude /etc/slurm/slurm.conf.d/partitions.conf\ninclude /etc/slurm/sind-nodes.conf\n"}
				case slices.Equal(args, []string{"exec", "sind-dev-controller", "cat", "/etc/slurm/slurm.conf.d/partitions.conf"}):
					return mock.Result{Stdout: tt.fragment}
				}
				return base(args, stdin)
			}

			m, _, err := addWorkers(t, onCall, WorkerAddOptions{ClusterName: "dev", Count: 1, CPUs: 2, Memory: "2g"})
			require.NoError(t, err)

			writes := nodesConfWrites(m.Calls)
			require.Len(t, writes, 1)
			assert.Equal(t, "# Generated by sind\n"+
				"NodeName=worker-1 CPUs=2 RealMemory=2048 State=UNKNOWN\n"+
				"PartitionName=all Nodes=worker-1 "+tt.want+"\n", writes[0])
		})
	}
}

func TestWorkerAdd_WriteNodesConfError(t *testing.T) {
	inner := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "exec" && args[1] == "-i" &&
			strings.Contains(strings.Join(args, " "), "sind-dev-controller") {
			return mock.Result{Err: fmt.Errorf("disk full")}
		}
		return inner(args, stdin)
	}

	_, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev", Count: 1, CPUs: 2, Memory: "2g", TmpSize: "1g",
	})

	require.ErrorContains(t, err, "updating sind-nodes.conf")
}

func TestWorkerAdd_ScontrolReconfigureError(t *testing.T) {
	inner := workerAddOnCall(t)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "exec" && args[1] == "sind-dev-controller" && len(args) > 2 && args[2] == "scontrol" {
			return mock.Result{Err: fmt.Errorf("slurmctld not responding")}
		}
		return inner(args, stdin)
	}

	_, _, err := addWorkers(t, onCall, WorkerAddOptions{
		ClusterName: "dev", Count: 1, CPUs: 2, Memory: "2g", TmpSize: "1g",
	})

	require.ErrorContains(t, err, "reconfiguring slurmctld")
}

// --- WorkerRemove error path tests ---

func TestWorkerRemove_RemoveNodesConfError(t *testing.T) {
	nodesConf := "# Generated by sind\n" +
		"NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"NodeName=worker-1 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"PartitionName=all Nodes=worker-0,worker-1 Default=YES MaxTime=INFINITE State=UP\n"

	inner := workerRemoveOnCall(t, nodesConf)
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "exec" && args[1] == "-i" &&
			strings.Contains(strings.Join(args, " "), "sind-dev-controller") {
			return mock.Result{Err: fmt.Errorf("disk full")}
		}
		return inner(args, stdin)
	}

	_, err := removeWorkers(t, onCall, "worker-1")

	require.ErrorContains(t, err, "updating sind-nodes.conf")
}

// TestWorkerRemove_DeregisterMeshContinuesOnDNSFailure verifies that a DNS
// update failure during worker removal is logged and swallowed — workers
// should still be removed.
func TestWorkerRemove_DeregisterMeshContinuesOnDNSFailure(t *testing.T) {
	inner := workerRemoveOnCall(t, "")
	onCall := func(args []string, stdin string) mock.Result {
		if args[0] == "cp" && len(args) == 3 && args[2] == "-" && strings.Contains(args[1], "sind-dns") {
			return mock.Result{Err: fmt.Errorf("DNS container crashed")}
		}
		return inner(args, stdin)
	}

	_, err := removeWorkers(t, onCall, "worker-1")
	require.NoError(t, err)
}

// --- Lifecycle ---

// workerLifecycleOnCall handles both add and remove flows in sequence.
// The cluster starts with controller + worker-0. WorkerAdd creates worker-1,
// then WorkerRemove deletes worker-1.
func workerLifecycleOnCall(t *testing.T) func([]string, string) mock.Result {
	t.Helper()
	base := workerAddOnCall(t)
	var added atomic.Bool
	return func(args []string, stdin string) mock.Result {
		switch {
		case args[0] == "ps" && added.Load():
			return mock.Result{Stdout: workerContainers("worker-0", "worker-1")}
		case args[0] == "create":
			added.Store(true)
		}
		return base(args, stdin)
	}
}

func TestWorkerAddRemoveLifecycle(t *testing.T) {
	var m mock.Executor
	m.OnCall = workerLifecycleOnCall(t)
	client := docker.NewClient(&m)
	mgr := mesh.NewManager(client, mesh.DefaultRealm)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Add a managed worker.
	nodes, err := WorkerAdd(ctx, client, mgr, WorkerAddOptions{
		ClusterName: "dev",
		Count:       1,
		CPUs:        2,
		Memory:      "2g",
		TmpSize:     "1g",
		Interval:    time.Millisecond,
	})

	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Equal(t, "worker-1", nodes[0].ShortName())
	assert.Equal(t, config.RoleWorker, nodes[0].Role)
	assert.Equal(t, StateRunning, nodes[0].State)

	// Remove the worker.
	err = WorkerRemove(ctx, client, mgr, "dev", []string{"worker-1"})
	require.NoError(t, err)

	_, created := createArgs(m.Calls, "sind-dev-worker-1")
	assert.True(t, created, "worker-1 should be created during add")
	assert.Equal(t, 1, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"), "worker-1 should be removed during remove")
}

// --- findController ---

func TestFindController(t *testing.T) {
	entry := func(short string, state docker.ContainerState) docker.ContainerListEntry {
		return docker.ContainerListEntry{Name: ContainerName(mesh.DefaultRealm, "dev", short), State: state}
	}
	worker := entry("worker-0", docker.StateRunning)
	tests := []struct {
		name       string
		containers []docker.ContainerListEntry
		want       string
	}{
		{name: "single controller", containers: []docker.ContainerListEntry{entry("controller", docker.StateRunning), worker}, want: "sind-dev-controller"},
		{name: "stopped single controller", containers: []docker.ContainerListEntry{entry("controller", docker.StateExited), worker}, want: "sind-dev-controller"},
		{name: "pair prefers primary", containers: []docker.ContainerListEntry{entry("controller-backup", docker.StateRunning), entry("controller", docker.StateRunning)}, want: "sind-dev-controller"},
		{name: "primary stopped after failover", containers: []docker.ContainerListEntry{entry("controller", docker.StateExited), entry("controller-backup", docker.StateRunning)}, want: "sind-dev-controller-backup"},
		{name: "primary gone", containers: []docker.ContainerListEntry{entry("controller-backup", docker.StateRunning), worker}, want: "sind-dev-controller-backup"},
		{name: "both stopped", containers: []docker.ContainerListEntry{entry("controller", docker.StateExited), entry("controller-backup", docker.StateExited)}, want: "sind-dev-controller"},
		{name: "no controller", containers: []docker.ContainerListEntry{worker}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := findController(tt.containers, mesh.DefaultRealm, "dev")
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, docker.ContainerName(tt.want), got.Name)
		})
	}
}

func TestClusterManaged(t *testing.T) {
	entry := func(short string, state docker.ContainerState, managed string) docker.ContainerListEntry {
		return docker.ContainerListEntry{
			Name:   ContainerName(mesh.DefaultRealm, "dev", short),
			State:  state,
			Labels: docker.Labels{LabelManaged: managed},
		}
	}
	tests := []struct {
		name       string
		containers []docker.ContainerListEntry
		want       bool
	}{
		{name: "managed controller", containers: []docker.ContainerListEntry{entry("controller", docker.StateRunning, "true")}, want: true},
		{name: "unmanaged controller", containers: []docker.ContainerListEntry{entry("controller", docker.StateRunning, "false")}},
		{name: "label from the backup after failover", containers: []docker.ContainerListEntry{
			entry("controller", docker.StateExited, "true"), entry("controller-backup", docker.StateRunning, "false"),
		}},
		{name: "unmanaged worker of a managed cluster", containers: []docker.ContainerListEntry{
			entry("controller", docker.StateRunning, "true"), entry("worker-0", docker.StateRunning, "false"),
		}, want: true},
		{name: "no controller", containers: []docker.ContainerListEntry{entry("worker-0", docker.StateRunning, "false")}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, clusterManaged(tt.containers, mesh.DefaultRealm, "dev"))
		})
	}
}

// --- worker shape ---

func TestNewestWorker(t *testing.T) {
	entry := func(short string, managed string) docker.ContainerListEntry {
		labels := docker.Labels{}
		if managed != "" {
			labels[LabelManaged] = managed
		}
		return docker.ContainerListEntry{Name: ContainerName(mesh.DefaultRealm, "dev", short), Labels: labels}
	}
	tests := []struct {
		name       string
		containers []docker.ContainerListEntry
		managed    bool
		want       string
	}{
		{"highest index", []docker.ContainerListEntry{entry("controller", ""), entry("worker-2", ""), entry("worker-10", ""), entry("worker-9", "")}, true, "sind-dev-worker-10"},
		{"managed like the new ones", []docker.ContainerListEntry{entry("worker-0", ""), entry("worker-1", "false")}, true, "sind-dev-worker-0"},
		{"unmanaged like the new ones", []docker.ContainerListEntry{entry("worker-0", "false"), entry("worker-1", "")}, false, "sind-dev-worker-0"},
		{"any worker without a match", []docker.ContainerListEntry{entry("worker-0", ""), entry("worker-1", "")}, false, "sind-dev-worker-1"},
		{"worker-0 alone without a match", []docker.ContainerListEntry{entry("worker-0", "")}, false, "sind-dev-worker-0"},
		{"no worker", []docker.ContainerListEntry{entry("controller", ""), entry("worker-x", "")}, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := newestWorker(tt.containers, mesh.DefaultRealm, "dev", tt.managed)
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, docker.ContainerName(tt.want), got)
		})
	}
}

func TestExistingWorkerShape_Fallback(t *testing.T) {
	// A worker docker reports no limits for keeps the fallback's.
	fallback := defaultWorkerShape("sha256:ctrl")

	shape := existingWorkerShape(t.Context(), &docker.ContainerInfo{}, fallback, false)

	assert.Equal(t, fallback, shape)
}

func TestExistingWorkerShape_TaskAffinityCapability(t *testing.T) {
	// SYS_NICE is left out only where sind added it itself: on a managed
	// worker of a cluster whose slurm.conf enables task/affinity, unless the
	// worker drops the capability.
	for _, tt := range []struct {
		name         string
		labels       docker.Labels
		capDrop      []string
		taskAffinity bool
		want         []string
	}{
		{"added by sind", nil, nil, true, []string{"SYS_ADMIN"}},
		{"no task/affinity", nil, nil, false, []string{"SYS_ADMIN", "SYS_NICE"}},
		{"unmanaged worker", docker.Labels{LabelManaged: "false"}, nil, true, []string{"SYS_ADMIN", "SYS_NICE"}},
		{"all dropped", nil, []string{"ALL"}, true, []string{"SYS_ADMIN", "SYS_NICE"}},
		{"dropped", nil, []string{"CAP_SYS_NICE"}, true, []string{"SYS_ADMIN", "SYS_NICE"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			info := &docker.ContainerInfo{Labels: tt.labels, HostConfig: docker.HostConfig{
				CapAdd: []string{"CAP_SYS_ADMIN", "CAP_SYS_NICE"}, CapDrop: tt.capDrop,
			}}

			shape := existingWorkerShape(t.Context(), info, defaultWorkerShape("sha256:ctrl"), tt.taskAffinity)

			assert.Equal(t, tt.want, shape.CapAdd)
		})
	}
}

func TestExistingWorkerShape_CapDrop(t *testing.T) {
	// The capabilities that every node drops are left out, so that --cap-add
	// gives one of them to a new worker; one dropped from ALL is the user's.
	for _, tt := range []struct {
		name               string
		capAdd, drop, want []string
	}{
		{"default", nil, []string{"CAP_MKNOD", "CAP_NET_RAW"}, nil},
		{"older worker", nil, nil, nil},
		{"another", []string{"CAP_NET_RAW"}, []string{"CAP_MKNOD", "CAP_SETFCAP"}, []string{"SETFCAP"}},
		{"from all", []string{"CAP_ALL"}, []string{"CAP_NET_RAW"}, []string{"NET_RAW"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			info := &docker.ContainerInfo{HostConfig: docker.HostConfig{CapAdd: tt.capAdd, CapDrop: tt.drop}}

			shape := existingWorkerShape(t.Context(), info, defaultWorkerShape("sha256:ctrl"), false)

			assert.Equal(t, tt.want, shape.CapDrop)
		})
	}
}

func TestMemoryArg(t *testing.T) {
	for bytes, want := range map[int64]string{
		512 << 20:        "512m",
		2 << 30:          "2g",
		1536 << 20:       "1536m",
		1 << 40:          "1024g",
		1000 << 10:       "1000k",
		(1 << 30) + 1024: "1048577k",
		(64 << 20) + 1:   "67108865b",
	} {
		assert.Equal(t, want, memoryArg(bytes), bytes)
	}
}

func TestTmpfsSize(t *testing.T) {
	assert.Equal(t, "1g", tmpfsSize("rw,nosuid,nodev,size=1g"))
	assert.Equal(t, "256m", tmpfsSize("size=256m,mode=1777"))
	assert.Empty(t, tmpfsSize("rw,nosuid"))
	assert.Empty(t, tmpfsSize(""))
}

func TestCapabilityNames(t *testing.T) {
	assert.Equal(t, []string{"SYS_ADMIN", "NET_ADMIN", "ALL"}, capabilityNames([]string{"CAP_SYS_ADMIN", "CAP_SYS_NICE", "net_admin", "ALL"}, taskAffinityCapability))
	assert.Equal(t, []string{"SYS_NICE"}, capabilityNames([]string{"CAP_SYS_NICE"}))
	assert.Nil(t, capabilityNames(nil))
}

func TestDeviceArgs(t *testing.T) {
	assert.Equal(t, []string{"/dev/fuse", "/dev/sda:/dev/xvdc:rwm", "/dev/kvm:/dev/kvm:r"}, deviceArgs([]docker.DeviceMapping{
		{PathOnHost: "/dev/fuse", PathInContainer: "/dev/fuse", CgroupPermissions: "rwm"},
		{PathOnHost: "/dev/sda", PathInContainer: "/dev/xvdc", CgroupPermissions: "rwm"},
		{PathOnHost: "/dev/kvm", PathInContainer: "/dev/kvm", CgroupPermissions: "r"},
	}))
	assert.Nil(t, deviceArgs(nil))
}

func TestExtraSecurityOpts(t *testing.T) {
	var warned []string
	ctx := sindlog.WithWarn(t.Context(), func(msg string) { warned = append(warned, msg) })

	extra := extraSecurityOpts(ctx, "sind-dev-worker-0", docker.HostConfig{SecurityOpt: []string{
		"writable-cgroups=true", "label=disable", "apparmor=unconfined", `seccomp={"defaultAction":"SCMP_ACT_ALLOW"}`, "seccomp=unconfined",
	}})

	assert.Equal(t, []string{"apparmor=unconfined", "seccomp=unconfined"}, extra)
	assert.Equal(t, []string{"not inheriting the seccomp profile of sind-dev-worker-0: pass it with --security-opt seccomp=FILE"}, warned)
	assert.Equal(t, []string{"writable-cgroups=true", "label=disable"}, nodeSecurityOpts())
}

func TestExtraSecurityOpts_SystemPaths(t *testing.T) {
	// The docker CLI turns systempaths=unconfined into empty masked and
	// read-only paths, which docker inspect reports as [].
	opts := func(paths string, securityOpt ...string) []string {
		var inspect struct{ HostConfig docker.HostConfig }
		require.NoError(t, json.Unmarshal([]byte(`{"HostConfig":{"SecurityOpt":["label=disable"],"MaskedPaths":`+paths+`,"ReadonlyPaths":`+paths+`}}`), &inspect))
		inspect.HostConfig.SecurityOpt = append(inspect.HostConfig.SecurityOpt, securityOpt...)
		return extraSecurityOpts(t.Context(), "sind-dev-worker-0", inspect.HostConfig)
	}

	assert.Equal(t, []string{"systempaths=unconfined"}, opts(`[]`))
	assert.Empty(t, opts(`null`), "docker reports no paths")
	assert.Empty(t, opts(`["/proc/kcore"]`), "the default masks")
	assert.Equal(t, []string{"systempaths=unconfined"}, opts(`[]`, "systempaths=unconfined"), "once, should docker report it")
}
