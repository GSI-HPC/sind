// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"errors"
	"slices"
	"strings"
	"testing"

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
