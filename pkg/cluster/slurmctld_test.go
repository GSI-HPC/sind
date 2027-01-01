// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/internal/testutil"
	"github.com/GSI-HPC/sind/pkg/docker"
	"github.com/GSI-HPC/sind/pkg/mesh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slurmctldCalls returns the docker exec calls of m that change a slurmctld,
// without "exec", in order.
func slurmctldCalls(m *mock.Executor) []string {
	var calls []string
	for _, c := range m.Calls {
		if line := strings.Join(c.Args, " "); strings.HasSuffix(line, " scontrol reconfigure") || strings.Contains(line, " systemctl ") {
			calls = append(calls, strings.TrimPrefix(line, "exec sind-dev-"))
		}
	}
	return calls
}

// warningManager returns a mesh manager of realm sind and the warnings it gives.
func warningManager(client *docker.Client) (*mesh.Manager, *[]string) {
	mgr := mesh.NewManager(client, mesh.DefaultRealm)
	var warned []string
	mgr.OnWarning = func(msg string) { warned = append(warned, msg) }
	return mgr, &warned
}

func TestPrepareFailover(t *testing.T) {
	const running, exited = docker.StateRunning, docker.StateExited
	fresh := func(index uint64) mock.Result {
		return mock.Result{Stdout: heartbeatOutput(1000, 995, index)}
	}
	tests := []struct {
		name            string
		primary, backup docker.ContainerState
		heartbeat       mock.Result
		fail            string // the call that fails
		want            []string
		wantWarning     string
	}{
		{name: "no backup controller", primary: running},
		{name: "primary in control", primary: running, backup: running, heartbeat: fresh(0),
			want: []string{"controller scontrol reconfigure", "controller-backup systemctl try-restart slurmctld"}},
		{name: "backup in control", primary: running, backup: running, heartbeat: fresh(1),
			want: []string{"controller scontrol reconfigure", "controller systemctl try-restart slurmctld"}},
		{name: "primary stopped", primary: exited, backup: running,
			want: []string{"controller-backup scontrol reconfigure"}},
		{name: "backup stopped", primary: running, backup: exited,
			want: []string{"controller scontrol reconfigure"}},
		{name: "both stopped", primary: exited, backup: exited},
		{name: "stale heartbeat", primary: running, backup: running, heartbeat: mock.Result{Stdout: heartbeatOutput(1000, 900, 0)},
			want: []string{"controller scontrol reconfigure"}, wantWarning: "does not tell which controller is the standby"},
		{name: "no heartbeat", primary: running, backup: running, heartbeat: mock.Result{Err: errors.New("no file")},
			want: []string{"controller scontrol reconfigure"}, wantWarning: "does not tell which controller is the standby"},
		{name: "reconfigure fails", primary: running, backup: running, fail: "scontrol",
			want: []string{"controller scontrol reconfigure"}, wantWarning: "reconfiguring slurmctld: failed"},
		{name: "restart fails", primary: running, backup: running, heartbeat: fresh(0), fail: "systemctl",
			want:        []string{"controller scontrol reconfigure", "controller-backup systemctl try-restart slurmctld"},
			wantWarning: "restarting slurmctld on sind-dev-controller-backup: failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var m mock.Executor
			m.OnCall = func(args []string, _ string) mock.Result {
				switch {
				case isHeartbeatRead(args):
					return tt.heartbeat
				case tt.fail != "" && args[2] == tt.fail:
					return mock.Result{Err: errors.New("failed")}
				}
				return mock.Result{}
			}
			client := docker.NewClient(&m)
			mgr, warned := warningManager(client)
			containers := []docker.ContainerListEntry{{Name: "sind-dev-controller", State: tt.primary}, {Name: "sind-dev-worker-0", State: running}}
			if tt.backup != "" {
				containers = append(containers, docker.ContainerListEntry{Name: "sind-dev-controller-backup", State: tt.backup})
			}

			prepareFailover(t.Context(), client, mgr, "dev", containers)

			assert.Equal(t, tt.want, slurmctldCalls(&m))
			if tt.wantWarning == "" {
				assert.Empty(t, *warned)
				return
			}
			assert.Len(t, *warned, 1)
			assert.Contains(t, strings.Join(*warned, ""), tt.wantWarning)
		})
	}
}

// controllerCalls are the slurmctldCalls of m on the controllers.
func controllerCalls(m *mock.Executor) []string {
	return slices.DeleteFunc(slurmctldCalls(m), func(c string) bool { return !strings.HasPrefix(c, "controller") })
}

// withBackup adds a running controller-backup to the containers that docker
// ps of base lists, and answers the calls of prepareFailover with the
// primary in control.
func withBackup(base func([]string, string) mock.Result) func([]string, string) mock.Result {
	backup := testutil.NDJSON(testutil.PsEntry{ID: "b", Names: "sind-dev-controller-backup", State: "running", Image: "img:1",
		Labels: "sind.realm=sind,sind.cluster=dev,sind.role=controller"})
	return func(args []string, stdin string) mock.Result {
		switch {
		case args[0] == "ps":
			r := base(args, stdin)
			r.Stdout = strings.TrimSuffix(r.Stdout, "\n") + "\n" + backup
			return r
		case isHeartbeatRead(args):
			return mock.Result{Stdout: heartbeatOutput(1000, 995, 0)}
		case args[0] == "exec" && args[1] == "sind-dev-controller-backup":
			return mock.Result{}
		}
		return base(args, stdin)
	}
}

// failoverCalls are the calls that change a slurmctld after an update of
// sind-nodes.conf in a cluster with a backup controller.
var failoverCalls = []string{
	"controller scontrol reconfigure",
	"controller scontrol reconfigure",
	"controller-backup systemctl try-restart slurmctld",
}

func TestWorkerAdd_BackupController(t *testing.T) {
	m, _, err := addWorkers(t, withBackup(workerAddOnCall(t)), WorkerAddOptions{ClusterName: "dev", Count: 1})

	require.NoError(t, err)
	assert.Equal(t, failoverCalls, controllerCalls(m))
}

// TestWorkerAdd_BackupControllerRollback covers a worker whose slurmd does
// not start: the rollback takes the worker from both controllers again.
func TestWorkerAdd_BackupControllerRollback(t *testing.T) {
	base := withBackup(workerAddOnCall(t))
	m, _, err := addWorkers(t, func(args []string, stdin string) mock.Result {
		if args[0] == "exec" && args[1] == "sind-dev-worker-1" && len(args) > 3 && args[2] == "systemctl" && args[3] == "enable" {
			return mock.Result{Err: errors.New("slurmd failed")}
		}
		return base(args, stdin)
	}, WorkerAddOptions{ClusterName: "dev", Count: 1})

	require.ErrorContains(t, err, "slurmd failed")
	assert.Equal(t, slices.Concat(failoverCalls, failoverCalls), controllerCalls(m))
}

func TestWorkerRemove_BackupController(t *testing.T) {
	nodesConf := "NodeName=worker-0 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"NodeName=worker-1 CPUs=2 RealMemory=2048 State=UNKNOWN\n" +
		"PartitionName=all Nodes=worker-0,worker-1 Default=YES MaxTime=INFINITE State=UP\n"

	m, err := removeWorkers(t, withBackup(workerRemoveOnCall(t, nodesConf)), "worker-1")

	require.NoError(t, err)
	assert.Equal(t, failoverCalls, controllerCalls(m))
}

// --- readdressWorkers ---

func TestReaddressWorkers(t *testing.T) {
	entry := func(name string, state docker.ContainerState, role, managed string) testutil.PsEntry {
		return testutil.PsEntry{ID: name, Names: "sind-dev-" + name, State: string(state), Image: "img:1",
			Labels: "sind.realm=sind,sind.cluster=dev,sind.role=" + role + ",sind.managed=" + managed}
	}
	controller := entry("controller", docker.StateRunning, "controller", "true")
	worker := entry("worker-0", docker.StateRunning, "worker", "true")
	reconfigure := []string{"controller scontrol reconfigure"}
	tests := []struct {
		name        string
		containers  []testutil.PsEntry
		started     []string
		psErr, err  error
		want        []string
		wantWarning string
	}{
		{name: "worker", containers: []testutil.PsEntry{controller, worker}, started: []string{"worker-0"}, want: reconfigure},
		{name: "no worker", containers: []testutil.PsEntry{controller, worker}, started: []string{"controller"}},
		{name: "nothing started", containers: []testutil.PsEntry{controller, worker}},
		{name: "unmanaged worker", containers: []testutil.PsEntry{controller, entry("worker-0", docker.StateRunning, "worker", "false")}, started: []string{"worker-0"}},
		{name: "unmanaged cluster", containers: []testutil.PsEntry{entry("controller", docker.StateRunning, "controller", "false"), worker}, started: []string{"worker-0"}},
		{name: "controller started too", containers: []testutil.PsEntry{controller, worker}, started: []string{"controller", "worker-0"}},
		{name: "controller stopped", containers: []testutil.PsEntry{entry("controller", docker.StateExited, "controller", "true"), worker}, started: []string{"worker-0"}},
		{name: "primary started too, backup in control",
			containers: []testutil.PsEntry{controller, entry("controller-backup", docker.StateRunning, "controller", "true"), worker},
			started:    []string{"controller", "worker-0"}, want: []string{"controller-backup scontrol reconfigure", "controller-backup scontrol reconfigure"}},
		{name: "list fails", started: []string{"worker-0"}, psErr: errors.New("no daemon"), wantWarning: "no daemon"},
		{name: "reconfigure fails", containers: []testutil.PsEntry{controller, worker}, started: []string{"worker-0"}, err: errors.New("no answer"),
			want: reconfigure, wantWarning: "old addresses of the started workers, until `scontrol reconfigure` runs on a controller: reconfiguring slurmctld: no answer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var m mock.Executor
			m.OnCall = func(args []string, _ string) mock.Result {
				if args[0] == "ps" {
					return mock.Result{Stdout: testutil.NDJSON(tt.containers...), Err: tt.psErr}
				}
				return mock.Result{Err: tt.err}
			}
			client := docker.NewClient(&m)
			mgr, warned := warningManager(client)
			var started []powerTarget
			for _, name := range tt.started {
				role, _, _ := strings.Cut(name, "-")
				started = append(started, powerTarget{container: docker.ContainerName("sind-dev-" + name), node: name, role: role})
			}

			readdressWorkers(t.Context(), client, mgr, "dev", started)

			assert.Equal(t, tt.want, slurmctldCalls(&m))
			if tt.wantWarning == "" {
				assert.Empty(t, *warned)
				return
			}
			assert.Len(t, *warned, 1)
			assert.Contains(t, strings.Join(*warned, ""), tt.wantWarning)
		})
	}
}

// --- holdBackup ---

func TestHoldBackup(t *testing.T) {
	entry := func(name string, state docker.ContainerState, managed string) testutil.PsEntry {
		return testutil.PsEntry{ID: name, Names: "sind-dev-" + name, State: string(state), Image: "img:1",
			Labels: "sind.realm=sind,sind.cluster=dev,sind.role=controller,sind.managed=" + managed}
	}
	down, up := entry("controller", docker.StateExited, "true"), entry("controller", docker.StateRunning, "true")
	backup := entry("controller-backup", docker.StateRunning, "true")
	stop, start := "controller-backup sh -c "+stopBackupScript, "controller-backup systemctl start slurmctld"
	failed := errors.New("failed")
	tests := []struct {
		name       string
		containers []testutil.PsEntry
		targets    []string
		notStarted bool
		// booted is how long the primary takes to write its heartbeat, 0
		// for never.
		booted      time.Duration
		idle        bool // the backup's slurmctld does not run
		psErr       error
		fail        string // the command on the backup that fails
		want        []string
		wantWait    time.Duration
		wantWarning string
	}{
		{name: "primary starts", containers: []testutil.PsEntry{down, backup}, targets: []string{"controller", "worker-0"},
			booted: 3 * time.Second, want: []string{stop, start}, wantWait: 3 * time.Second},
		{name: "worker starts", containers: []testutil.PsEntry{down, backup}, targets: []string{"worker-0"}},
		{name: "backup starts", containers: []testutil.PsEntry{up, backup}, targets: []string{"controller-backup"}},
		{name: "primary runs", containers: []testutil.PsEntry{up, backup}, targets: []string{"controller"}},
		{name: "no backup", containers: []testutil.PsEntry{down}, targets: []string{"controller"}},
		{name: "backup down", containers: []testutil.PsEntry{down, entry("controller-backup", docker.StateExited, "true")}, targets: []string{"controller"}},
		{name: "unmanaged", containers: []testutil.PsEntry{entry("controller", docker.StateExited, "false"), entry("controller-backup", docker.StateRunning, "false")},
			targets: []string{"controller"}},
		{name: "slurmctld of the backup does not run", containers: []testutil.PsEntry{down, backup}, targets: []string{"controller"}, idle: true, want: []string{stop}},
		{name: "primary does not start", containers: []testutil.PsEntry{down, backup}, targets: []string{"controller"}, notStarted: true, want: []string{stop, start}},
		{name: "primary never runs the cluster", containers: []testutil.PsEntry{down, backup}, targets: []string{"controller"}, want: []string{stop, start},
			wantWait: handBackTimeout, wantWarning: "waiting for slurmctld on sind-dev-controller: context deadline exceeded"},
		{name: "list fails", targets: []string{"controller"}, psErr: failed, wantWarning: "failed"},
		{name: "stop fails", containers: []testutil.PsEntry{down, backup}, targets: []string{"controller"}, notStarted: true, fail: "sh",
			want: []string{stop, start}, wantWarning: "stopping slurmctld on sind-dev-controller-backup: failed"},
		{name: "start fails", containers: []testutil.PsEntry{down, backup}, targets: []string{"controller"}, notStarted: true, fail: "systemctl",
			want: []string{stop, start}, wantWarning: "starting slurmctld on sind-dev-controller-backup: failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				begin := time.Now()
				var m mock.Executor
				m.OnCall = func(args []string, _ string) mock.Result {
					switch {
					case args[0] == "ps":
						return mock.Result{Stdout: testutil.NDJSON(tt.containers...), Err: tt.psErr}
					case isHeartbeatRead(args):
						// Until the primary runs the cluster, the file has the
						// heartbeat from before its outage.
						written := begin
						if tt.booted > 0 && time.Since(begin) >= tt.booted {
							written = begin.Add(tt.booted)
						}
						return mock.Result{Stdout: heartbeatOutput(uint64(time.Now().Unix()), uint64(written.Unix()), 0)}
					case args[2] == tt.fail:
						return mock.Result{Err: failed}
					case args[2] == "sh" && !tt.idle:
						return mock.Result{Stdout: "stopping\n"}
					}
					return mock.Result{}
				}
				client := docker.NewClient(&m)
				mgr, warned := warningManager(client)
				var targets []powerTarget
				for _, name := range tt.targets {
					targets = append(targets, powerTarget{container: docker.ContainerName("sind-dev-" + name), node: name})
				}

				release := holdBackup(t.Context(), client, mgr, "dev", targets)
				if tt.notStarted {
					targets = nil
				}
				release(targets)

				var got []string
				for _, c := range m.Calls {
					if c.Args[0] == "exec" && !isHeartbeatRead(c.Args) {
						got = append(got, strings.TrimPrefix(strings.Join(c.Args[1:], " "), "sind-dev-"))
					}
				}
				assert.Equal(t, tt.want, got)
				assert.InDelta(t, tt.wantWait.Seconds(), time.Since(begin).Seconds(), 1.5)
				if tt.wantWarning == "" {
					assert.Empty(t, *warned)
					return
				}
				assert.Len(t, *warned, 1)
				assert.Contains(t, strings.Join(*warned, ""), tt.wantWarning)
			})
		})
	}
}

// TestHoldBackup_Interrupted checks that an interrupt ends the wait for the
// primary, and not the start of the backup.
func TestHoldBackup_Interrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var m mock.Executor
	m.OnCall = func(args []string, _ string) mock.Result {
		switch {
		case args[0] == "ps":
			label := "sind.realm=sind,sind.cluster=dev,sind.role=controller"
			return mock.Result{Stdout: testutil.NDJSON(
				testutil.PsEntry{ID: "a", Names: "sind-dev-controller", State: "exited", Labels: label},
				testutil.PsEntry{ID: "b", Names: "sind-dev-controller-backup", State: "running", Labels: label})}
		case isHeartbeatRead(args):
			cancel()
		case args[2] == "sh":
			return mock.Result{Stdout: "stopping\n"}
		}
		return mock.Result{}
	}
	client := docker.NewClient(&m)
	mgr, warned := warningManager(client)
	targets := []powerTarget{{container: "sind-dev-controller"}}

	holdBackup(ctx, client, mgr, "dev", targets)(targets)

	assert.Equal(t, []string{"exec", "sind-dev-controller-backup", "systemctl", "start", "slurmctld"}, m.Calls[len(m.Calls)-1].Args)
	assert.Len(t, *warned, 1)
}
