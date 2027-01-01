// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/internal/observability"
	"github.com/GSI-HPC/sind/internal/testutil"
	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/GSI-HPC/sind/pkg/docker"
	"github.com/GSI-HPC/sind/pkg/mesh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stackFirst answers a call with f, else with base.
func stackFirst(f *stackFake, base func([]string, string) mock.Result) func([]string, string) mock.Result {
	return func(args []string, stdin string) mock.Result {
		if r, ok := f.handle(args, stdin); ok {
			return r
		}
		return base(args, stdin)
	}
}

// failNth fails the n-th call (from 1) whose joined arguments start with
// prefix, and answers every other call with base.
func failNth(t *testing.T, prefix string, n int, base func([]string, string) mock.Result) func([]string, string) mock.Result {
	seen := 0
	return func(args []string, stdin string) mock.Result {
		if strings.HasPrefix(strings.Join(args, " "), prefix) {
			seen++
			if seen == n {
				return mock.Result{Stderr: "boom\n", Err: testutil.ExitCode1(t)}
			}
		}
		return base(args, stdin)
	}
}

// --- WorkerAdd and WorkerRemove ---

// monitoredController answers the controller's docker inspect with a
// controller that mounts the journal volume.
func monitoredController(t *testing.T, base func([]string, string) mock.Result) func([]string, string) mock.Result {
	return func(args []string, stdin string) mock.Result {
		if len(args) > 1 && args[0] == "inspect" && args[1] == "sind-dev-controller" {
			var out []map[string]any
			require.NoError(t, json.Unmarshal([]byte(nodeInspectJSON(t, "sind-dev-controller", nodeInspect{
				Image: testControllerImageID, Labels: testControllerLabels(),
				Networks: map[docker.NetworkName]string{"sind-dev-net": "10.0.1.1"},
			})), &out))
			out[0]["Mounts"] = []map[string]string{{"Type": "volume", "Name": "sind-journal", "Destination": "/var/log/journal"}}
			b, _ := json.Marshal(out)
			return mock.Result{Stdout: string(b)}
		}
		return base(args, stdin)
	}
}

// addMonitoredWorker runs WorkerAdd of one worker on a monitored cluster
// with the realm's stack in f, the calls answered by onCall wrapped
// around the cluster's.
func addMonitoredWorker(t *testing.T, f *stackFake, wrap func(func([]string, string) mock.Result) func([]string, string) mock.Result) (*mock.Executor, error) {
	t.Helper()
	base := monitoredController(t, stackFirst(f, workerAddOnCall(t)))
	if wrap != nil {
		base = wrap(base)
	}
	m, _, err := addWorkers(t, base, WorkerAddOptions{ClusterName: "dev", Count: 1, CPUs: 2, Memory: "2g", TmpSize: "1g"})
	return m, err
}

func TestWorkerAdd_Monitored(t *testing.T) {
	f := newStackFake(t).withStack()
	m, err := addMonitoredWorker(t, f, nil)
	require.NoError(t, err)

	args, ok := createArgs(m.Calls, "sind-dev-worker-1")
	require.True(t, ok)
	assert.Contains(t, args, "type=volume,source=sind-journal,target=/var/log/journal,volume-subpath=dev/worker-1")
	assert.Contains(t, args, "sind.monitoring=true")
	assert.Equal(t, 1, countCalls(m.Calls, "exec", "sind-alloy", "sh"))
	assert.Equal(t, 2, countCalls(m.Calls, "cp", "-", "sind-alloy:/etc/alloy"))
	assert.True(t, f.called("run --rm --network none --entrypoint /bin/sh sha256:f00d"))
}

// TestWorkerAdd_MonitoredPullFails checks that an image of the monitoring
// stack that cannot be pulled fails the command before the upgrade of the
// stack removes a container, which would be missing from then on.
func TestWorkerAdd_MonitoredPullFails(t *testing.T) {
	f := newStackFake(t).withStack()
	f.containers["sind-prometheus"].labels[observability.LabelVersion] = "older"
	m, err := addMonitoredWorker(t, f, func(base func([]string, string) mock.Result) func([]string, string) mock.Result {
		return func(args []string, stdin string) mock.Result {
			switch {
			case args[0] == "image" && args[len(args)-1] == observability.PrometheusImage:
				return mock.Result{Stderr: "Error response from daemon: No such image: " + observability.PrometheusImage, Err: testutil.ExitCode1(t)}
			case args[0] == "image" && slices.Contains(observability.Images(), args[len(args)-1]):
				return mock.Result{Stdout: "sha256:0123\n"}
			case args[0] == "pull":
				return mock.Result{Stderr: "no route to host", Err: testutil.ExitCode1(t)}
			}
			return base(args, stdin)
		}
	})
	require.ErrorContains(t, err, "pulling "+observability.PrometheusImage)
	assert.Equal(t, 1, countCalls(m.Calls, "pull"), "only the missing image")
	assert.False(t, f.called("rm"), "no container of the stack is removed")
	_, created := createArgs(m.Calls, "sind-dev-worker-1")
	assert.False(t, created)

	// So does a daemon that cannot say which images it has.
	_, err = addMonitoredWorker(t, f, func(base func([]string, string) mock.Result) func([]string, string) mock.Result {
		return func(args []string, stdin string) mock.Result {
			if args[0] == "image" && args[len(args)-1] == observability.PrometheusImage {
				return mock.Result{Stderr: "Error response from daemon: layer store is broken", Err: testutil.ExitCode1(t)}
			}
			return base(args, stdin)
		}
	})
	require.ErrorContains(t, err, "inspecting image "+observability.PrometheusImage)
	assert.False(t, f.called("rm"))
}

func TestWorkerAdd_MonitoredUnsupportedImage(t *testing.T) {
	f := newStackFake(t).withStack()
	f.version = "25.11.2"
	m, err := addMonitoredWorker(t, f, nil)
	require.ErrorIs(t, err, ErrImageUnsupported)
	_, created := createArgs(m.Calls, "sind-dev-worker-1")
	assert.False(t, created)

	f.fail["run"] = mock.Result{Err: testutil.ExitCode1(t)}
	_, err = addMonitoredWorker(t, f, nil)
	require.ErrorContains(t, err, "probing image")
}

func TestWorkerAdd_MonitoredExplicitImage(t *testing.T) {
	// One probe of the image checks its version and its monitoring.
	f := newStackFake(t).withStack()
	base := monitoredController(t, stackFirst(f, workerAddOnCall(t)))
	m, _, err := addWorkers(t, base, WorkerAddOptions{ClusterName: "dev", Count: 1, Image: "custom:v1"})
	require.EqualError(t, err, `image custom:v1 has Slurm 26.05.7, but cluster "dev" runs Slurm 25.11.0: managed workers need the cluster's version`)
	assert.Equal(t, 1, countSlurmdProbes(m.Calls, "custom:v1"))
	assert.False(t, slices.ContainsFunc(m.Calls, func(c mock.Call) bool {
		return c.Args[0] == "run" && slices.Contains(c.Args, "slurmctld")
	}), "no slurmctld -V")
}

func TestWorkerAdd_MonitoredStackErrors(t *testing.T) {
	for prefix, want := range map[string]string{
		"network inspect sind-mesh":                      "checking mesh network: exit status 1",
		"inspect sind-grafana sind-prometheus sind-loki": "inspecting the monitoring stack: exit status 1",
		"exec sind-alloy sh":                             "resetting journal directories: exit status 1",
	} {
		t.Run(prefix, func(t *testing.T) {
			f := newStackFake(t).withStack()
			f.fail[prefix] = mock.Result{Err: testutil.ExitCode1(t)}
			m, err := addMonitoredWorker(t, f, nil)
			require.ErrorContains(t, err, want)
			_, created := createArgs(m.Calls, "sind-dev-worker-1")
			assert.False(t, created)
		})
	}
}

func TestWorkerAdd_MonitoredSyncFails(t *testing.T) {
	// The second sync, which adds the workers, fails: they go again, and
	// the stack forgets them.
	f := newStackFake(t).withStack()
	m, err := addMonitoredWorker(t, f, func(base func([]string, string) mock.Result) func([]string, string) mock.Result {
		return failNth(t, "info", 2, base)
	})
	require.ErrorContains(t, err, "adding the workers to the monitoring stack")
	assert.Positive(t, countCalls(m.Calls, "rm", "-f", "-v", "sind-dev-worker-1"))
	var removes int
	for _, c := range m.Calls {
		if c.Args[0] == "exec" && c.Args[1] == "sind-alloy" && c.Args[len(c.Args)-2] == "remove" && c.Args[len(c.Args)-1] == "/var/log/sind/dev/worker-1" {
			removes++
		}
	}
	assert.Equal(t, 1, removes)
}

func TestWorkerRemove_Monitored(t *testing.T) {
	nodesConf := "NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"NodeName=worker-1 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"PartitionName=all Nodes=worker-0,worker-1 Default=YES MaxTime=INFINITE State=UP\n"
	f := newStackFake(t).withStack()
	f.nodes = []docker.ContainerListEntry{monitoredNode("dev", "worker-0", "worker"), monitoredNode("dev", "worker-1", "worker")}
	m := &mock.Executor{OnCall: stackFirst(f, workerRemoveOnCall(t, nodesConf))}
	client := docker.NewClient(m)

	require.NoError(t, WorkerRemove(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), "dev", []string{"worker-1"}))
	last := m.Calls[len(m.Calls)-1].Args
	assert.Equal(t, []string{"exec", "sind-alloy", "sh"}, last[:3])
	assert.Equal(t, "/var/log/sind/dev/worker-1", last[len(last)-1])

	// The workers stay known to the stack while their containers do.
	m = &mock.Executor{OnCall: failNth(t, "rm -f -v sind-dev-worker-1", 1, stackFirst(f, workerRemoveOnCall(t, nodesConf)))}
	client = docker.NewClient(m)
	require.ErrorContains(t, WorkerRemove(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), "dev", []string{"worker-1"}),
		"removing container sind-dev-worker-1")
	assert.Zero(t, countCalls(m.Calls, "exec", "sind-alloy"))

	// A failed listing of the monitored nodes changes nothing: the
	// workers stay in Slurm and the mesh.
	f.fail["ps"] = mock.Result{Err: testutil.ExitCode1(t)}
	m = &mock.Executor{OnCall: stackFirst(f, workerRemoveOnCall(t, nodesConf))}
	client = docker.NewClient(m)
	require.ErrorContains(t, WorkerRemove(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), "dev", []string{"worker-1"}), "listing monitored nodes")
	assert.Empty(t, nodesConfWrites(m.Calls))
	assert.Zero(t, countCalls(m.Calls, "exec", "sind-dev-controller", "scontrol"))
	assert.False(t, slices.ContainsFunc(m.Calls, func(c mock.Call) bool {
		return slices.Contains(c.Args, "sind-dns") || slices.Contains(c.Args, "sind-ssh")
	}), "no call to the mesh")
}

// --- PowerOn ---

func TestPower_On_Monitoring(t *testing.T) {
	var written string
	f := newStackFake(t).withStack().stopped()
	m := &mock.Executor{OnCall: powerOnCall(t, func(args []string, stdin string) (mock.Result, bool) {
		if r, ok := f.handle(args, stdin); ok {
			return r, true
		}
		if args[0] == "inspect" && args[1] == "sind-dev-worker-0" {
			return mock.Result{Stdout: startedNodesJSON("10.0.9.2")}, true
		}
		return meshCall(t, nil, &written)(args, stdin)
	})}
	client := docker.NewClient(m)

	require.NoError(t, PowerOn(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), "dev", []string{"worker-0"}))
	assert.Equal(t, docker.StateRunning, f.containers["sind-grafana"].state)
	assert.Contains(t, written, "grafana.sind.sind")

	// A stack that does not start fails the command of a monitored
	// cluster, and of one that sind cannot tell.
	f.nodes = []docker.ContainerListEntry{monitoredNode("dev", "worker-0", "worker")}
	f.stopped()
	f.fail["start sind-loki"] = mock.Result{Err: testutil.ExitCode1(t)}
	err := PowerOn(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), "dev", []string{"worker-0"})
	require.ErrorContains(t, err, "starting the monitoring stack")

	f.fail["ps -a --no-trunc --format json --filter label=sind.realm=sind --filter label=sind.role --filter volume="] = mock.Result{Err: testutil.ExitCode1(t)}
	err = PowerOn(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), "dev", []string{"worker-0"})
	require.ErrorContains(t, err, "starting the monitoring stack")
	delete(f.fail, "ps -a --no-trunc --format json --filter label=sind.realm=sind --filter label=sind.role --filter volume=")

	// For a cluster that the stack does not collect, it is a warning.
	f.nodes = []docker.ContainerListEntry{monitoredNode("prod", "worker-0", "worker")}
	mgr := mesh.NewManager(client, mesh.DefaultRealm)
	var warned []string
	mgr.OnWarning = func(msg string) { warned = append(warned, msg) }
	require.NoError(t, PowerOn(t.Context(), client, mgr, "dev", []string{"worker-0"}))
	require.Len(t, warned, 1)
	assert.Contains(t, warned[0], `starting the monitoring stack of realm "sind": starting loki container: `)
}

// --- Delete ---

func TestCleanupRealm(t *testing.T) {
	f := newStackFake(t).withStack()
	realm := &realmFake{t: t, clusters: map[string][]string{}}
	m := &mock.Executor{OnCall: stackFirst(f, realm.onCall)}
	client := docker.NewClient(m)

	require.NoError(t, cleanupRealm(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm)))
	assert.Empty(t, f.containers)
	assert.Empty(t, f.volumes)
	assert.Less(t, slices.Index(removed(m), "sind-grafana"), slices.Index(removed(m), "sind-journal"))
	assert.Less(t, slices.Index(removed(m), "sind-journal"), slices.Index(removed(m), "sind-mesh"),
		"a cleanup cut short leaves no volume of the stack without the mesh")

	for prefix, want := range map[string]string{
		"ps -a --no-trunc --format json --filter label=com.docker.compose.project": "removing the monitoring stack: listing the monitoring containers",
		"volume ls --format json --filter label=com.docker.compose.project":        "removing the monitoring stack's volumes: listing the monitoring volumes",
	} {
		f := newStackFake(t).withStack()
		f.fail[prefix] = mock.Result{Err: testutil.ExitCode1(t)}
		m := &mock.Executor{OnCall: stackFirst(f, realm.onCall)}
		client := docker.NewClient(m)
		require.ErrorContains(t, cleanupRealm(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm)), want, prefix)
	}

	// A failed removal of the volumes leaves the mesh, which a later
	// delete finds.
	f = newStackFake(t).withStack()
	f.fail["volume rm sind-journal"] = mock.Result{Err: testutil.ExitCode1(t)}
	m = &mock.Executor{OnCall: stackFirst(f, realm.onCall)}
	client = docker.NewClient(m)
	require.ErrorContains(t, cleanupRealm(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm)), "removing the monitoring stack's volumes: removing volume sind-journal")
	assert.NotContains(t, removed(m), "sind-mesh")
}

func TestDelete_Monitored(t *testing.T) {
	f := newStackFake(t).withStack()
	f.nodes = []docker.ContainerListEntry{monitoredNode("dev", "controller", "controller")}
	// Each delete lists the cluster's containers anew.
	newBase := func() func([]string, string) mock.Result {
		return deleteOnCall(t, testutil.ExitCode1(t), "dev", deleteOnCallOpts{
			containers:    []testutil.PsEntry{{ID: "a", Names: "sind-dev-controller", State: "running", Image: "img", Labels: "sind.realm=sind,sind.cluster=dev,sind.role=controller"}},
			networkExists: true,
			volumes:       []string{"config", "munge", "data"},
			otherClusters: true,
		})
	}
	m := &mock.Executor{OnCall: stackFirst(f, newBase())}
	client := docker.NewClient(m)

	require.NoError(t, Delete(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), "dev"))
	assert.Len(t, f.containers, 4, "another cluster keeps the stack")
	last := m.Calls[len(m.Calls)-1].Args
	assert.Equal(t, []string{"exec", "sind-alloy", "sh"}, last[:3])
	assert.Equal(t, "/var/log/sind/dev", last[len(last)-1])

	// A delete that fails after the containers are gone still takes the
	// cluster out of the stack: a retry finds no containers to tell it by.
	m = &mock.Executor{OnCall: failNth(t, "volume rm sind-dev-config", 1, stackFirst(f, newBase()))}
	client = docker.NewClient(m)
	require.ErrorContains(t, Delete(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), "dev"), "removing volume sind-dev-config")
	last = m.Calls[len(m.Calls)-1].Args
	assert.Equal(t, []string{"exec", "sind-alloy", "sh"}, last[:3])
	assert.Equal(t, "/var/log/sind/dev", last[len(last)-1])

	// A failed listing of the monitored nodes changes nothing, the mesh
	// included.
	f.fail["ps -a --no-trunc --format json --filter label=sind.realm=sind --filter label=sind.role --filter volume="] = mock.Result{Err: testutil.ExitCode1(t)}
	m = &mock.Executor{OnCall: stackFirst(f, newBase())}
	client = docker.NewClient(m)
	require.ErrorContains(t, Delete(t.Context(), client, mesh.NewManager(client, mesh.DefaultRealm), "dev"), "listing monitored nodes")
	assert.Empty(t, meshUpdates(m))
	assert.Zero(t, countCalls(m.Calls, "rm"))
}

// --- Status ---

// meshHealthOnCall answers GetNetworkHealth's inspects of a running mesh
// and cluster network.
func meshHealthOnCall(t *testing.T) func([]string, string) mock.Result {
	return func(args []string, _ string) mock.Result {
		switch {
		case args[0] == "network" && args[1] == "inspect":
			return mock.Result{Stdout: netInspect(args[2], "172.19.0.0/16", "172.19.0.1")}
		case args[0] == "inspect":
			return mock.Result{Stdout: meshContainerInspect(args[1], "running")}
		}
		t.Errorf("unexpected call %v", args)
		return mock.Result{Err: testutil.ExitCode1(t)}
	}
}

// TestGetNetworkHealth_UnknownService checks that a stack service that
// NetworkHealth has no field of is left out, by its name, rather than
// taken for another by its place.
func TestGetNetworkHealth_UnknownService(t *testing.T) {
	saved := observability.Services
	observability.Services = append([]observability.Service{"tempo"}, saved...)
	t.Cleanup(func() { observability.Services = saved })
	f := newStackFake(t).withStack()
	f.containers["sind-alloy"].state = docker.StateExited
	client := docker.NewClient(&mock.Executor{OnCall: stackFirst(f, meshHealthOnCall(t))})

	health, err := GetNetworkHealth(t.Context(), client, "sind", "dev")

	require.NoError(t, err)
	require.NotNil(t, health.Alloy)
	assert.False(t, *health.Alloy)
	assert.Equal(t, map[string]bool{"grafana": true, "prometheus": true, "loki": true, "alloy": false}, health.StackHealth(),
		"a service without a field is left out")
}

func TestGetNetworkHealth_MonitoringStack(t *testing.T) {
	f := newStackFake(t).withStack()
	f.containers["sind-alloy"].state = docker.StateExited
	client := docker.NewClient(&mock.Executor{OnCall: stackFirst(f, meshHealthOnCall(t))})

	health, err := GetNetworkHealth(t.Context(), client, "sind", "dev")
	require.NoError(t, err)
	ready := func(b *bool) bool { require.NotNil(t, b); return *b }
	assert.True(t, ready(health.Grafana))
	assert.True(t, ready(health.Prometheus))
	assert.True(t, ready(health.Loki))
	assert.False(t, ready(health.Alloy))
	assert.Equal(t, map[string]bool{"grafana": true, "prometheus": true, "loki": true, "alloy": false}, health.StackHealth())
	assert.Empty(t, (&NetworkHealth{}).StackHealth(), "no stack")

	b, err := json.Marshal(health)
	require.NoError(t, err)
	assert.Contains(t, string(b), `"grafana_ok":true`)
	assert.Contains(t, string(b), `"alloy_ok":false`)

	// Without Grafana to check them, running services count as healthy.
	f.containers["sind-grafana"].state = docker.StateExited
	health, err = GetNetworkHealth(t.Context(), client, "sind", "dev")
	require.NoError(t, err)
	assert.False(t, ready(health.Grafana))
	assert.True(t, ready(health.Prometheus))
	assert.True(t, ready(health.Loki))
	assert.False(t, ready(health.Alloy))

	f.fail["ps"] = mock.Result{Err: testutil.ExitCode1(t)}
	_, err = GetNetworkHealth(t.Context(), client, "sind", "dev")
	require.ErrorContains(t, err, "listing the monitoring containers")
}

func TestGetNetworkHealth_NoStackOmitsFields(t *testing.T) {
	f := newStackFake(t)
	client := docker.NewClient(&mock.Executor{OnCall: stackFirst(f, meshHealthOnCall(t))})
	health, err := GetNetworkHealth(t.Context(), client, "sind", "dev")
	require.NoError(t, err)
	b, err := json.Marshal(health)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "grafana_ok")
}

// monitoredInfo returns the docker inspect result of a node of cluster dev
// that mounts its journal directory, with the subpath in its host
// configuration when subpath is not empty.
func monitoredInfo(shortName, subpath string) *docker.ContainerInfo {
	info := &docker.ContainerInfo{
		Name:   ContainerName("sind", "dev", shortName),
		Mounts: []docker.Mount{{Type: docker.MountVolume, Name: "sind-journal", Destination: "/var/log/journal"}},
	}
	if subpath != "" {
		info.HostConfig.Mounts = []docker.HostMount{
			{Type: docker.MountVolume, Source: "sind-dev-config", Target: "/etc/slurm"},
			{Type: docker.MountVolume, Source: "sind-journal", Target: "/var/log/journal", VolumeOptions: docker.VolumeOptions{Subpath: subpath}},
		}
	}
	return info
}

// The subpath of the journal mount is the directory that the node mounts
// of the journal volume, whatever its name: only that mount tells it, not
// a bind mount or another volume with a subpath.
func TestJournalMount_SubpathOfTheMount(t *testing.T) {
	info := monitoredInfo("controller", "renamed/controller")
	info.HostConfig.Mounts = append(info.HostConfig.Mounts,
		docker.HostMount{Type: docker.MountBind, Source: "sind-journal", Target: "/mnt", VolumeOptions: docker.VolumeOptions{Subpath: "bind/controller"}},
		docker.HostMount{Type: docker.MountVolume, Source: "sind-dev-data", Target: "/data", VolumeOptions: docker.VolumeOptions{Subpath: "data/controller"}},
	)

	mount, ok := journalMount("sind", "dev", []*docker.ContainerInfo{{Name: "sind-dev-db"}, info})

	require.True(t, ok)
	assert.Equal(t, MountPoint{Path: "/var/log/journal", Source: "sind-journal", Subpath: "renamed", Type: config.StorageVolume}, mount)

	_, ok = journalMount("sind", "dev", []*docker.ContainerInfo{{Name: "sind-dev-db"}})
	assert.False(t, ok, "no node mounts the journal volume")
}

func TestGetMountPoints_Journal(t *testing.T) {
	f := newStackFake(t).withStack()
	base := func(args []string, _ string) mock.Result {
		if args[0] == "volume" && args[1] == "ls" {
			return volumeLs("sind-dev-config", "sind-dev-munge", "sind-dev-data")
		}
		t.Errorf("unexpected call %v", args)
		return mock.Result{Err: testutil.ExitCode1(t)}
	}
	client := docker.NewClient(&mock.Executor{OnCall: stackFirst(f, base)})

	mounts, err := GetMountPoints(t.Context(), client, "sind", "dev", []*docker.ContainerInfo{{Name: "sind-dev-db"}, monitoredInfo("controller", "dev/controller")})
	require.NoError(t, err)
	assert.Equal(t, MountPoint{Path: "/var/log/journal", Source: "sind-journal", Subpath: "dev", Type: config.StorageVolume, OK: true}, mounts[len(mounts)-1])

	// Without the subpath, the cluster's directory is assumed.
	delete(f.volumes, "sind-journal")
	mounts, err = GetMountPoints(t.Context(), client, "sind", "dev", []*docker.ContainerInfo{monitoredInfo("controller", "")})
	require.NoError(t, err)
	assert.Equal(t, MountPoint{Path: "/var/log/journal", Source: "sind-journal", Subpath: "dev", Type: config.StorageVolume}, mounts[len(mounts)-1])

	f.fail["volume inspect sind-journal"] = mock.Result{Stderr: "permission denied\n", Err: testutil.ExitCode1(t)}
	_, err = GetMountPoints(t.Context(), client, "sind", "dev", []*docker.ContainerInfo{monitoredInfo("controller", "")})
	require.ErrorContains(t, err, "checking volumes")
}

func TestGetStatus_Monitoring(t *testing.T) {
	f := newStackFake(t).withStack()
	base := fullStatusOnCall(t)
	m := &mock.Executor{OnCall: stackFirst(f, func(args []string, stdin string) mock.Result {
		r := base(args, stdin)
		if args[0] != "inspect" {
			return r
		}
		var infos []map[string]any
		require.NoError(t, json.Unmarshal([]byte(r.Stdout), &infos))
		for _, info := range infos {
			info["Mounts"] = []map[string]string{{"Type": "volume", "Name": "sind-journal", "Destination": "/var/log/journal"}}
		}
		b, _ := json.Marshal(infos)
		return mock.Result{Stdout: string(b)}
	})}
	status, err := GetStatus(t.Context(), docker.NewClient(m), "sind", "dev")
	require.NoError(t, err)
	assert.True(t, status.Monitoring)
	assert.Equal(t, "sind-journal", status.Mounts[len(status.Mounts)-1].Source)
	require.NotNil(t, status.Network.Grafana)
}
