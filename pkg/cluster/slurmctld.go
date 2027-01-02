// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/GSI-HPC/sind/internal/detach"
	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/GSI-HPC/sind/pkg/docker"
	sindlog "github.com/GSI-HPC/sind/pkg/log"
	"github.com/GSI-HPC/sind/pkg/mesh"
)

// readdressTimeout bounds the scontrol reconfigure of readdressWorkers,
// which retries for a slurmctld that does not answer.
const readdressTimeout = 30 * time.Second

// readdressWorkers makes slurmctld resolve the addresses of its nodes again
// after a power command started managed workers. slurmctld keeps the address
// of a node once it has used it, and Docker can give a started node another
// one: slurmctld would send the jobs of worker-0 to the worker that has its
// old address now. A controller that started with the workers resolves them
// anew, so this asks one that ran before, and does nothing without one. The
// nodes are up by then, so failures are warnings (meshMgr.Warn).
func readdressWorkers(ctx context.Context, client *docker.Client, meshMgr *mesh.Manager, clusterName string, started []powerTarget) {
	if !slices.ContainsFunc(started, func(t powerTarget) bool { return config.Role(t.role) == config.RoleWorker }) {
		return
	}
	warn := func(err error) {
		meshMgr.Warn(ctx, fmt.Sprintf("slurmctld of cluster %q may send jobs to the old addresses of the started workers, until `scontrol reconfigure` runs on a controller: %v", clusterName, err))
	}
	realm := meshMgr.Realm
	containers, err := clusterContainers(ctx, client, realm, clusterName)
	if err != nil {
		warn(err)
		return
	}
	managedWorker := false
	var others []docker.ContainerListEntry // the containers that ran before
	for _, c := range containers {
		if slices.ContainsFunc(started, func(t powerTarget) bool { return t.container == c.Name }) {
			managedWorker = managedWorker || managedWorkerLabels(c.Labels)
		} else {
			others = append(others, c)
		}
	}
	if !managedWorker {
		return
	}
	controller, ok := findController(others, realm, clusterName)
	if !ok || controller.State != docker.StateRunning || !isManaged(controller.Labels) {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, readdressTimeout)
	defer cancel()
	if err := reconfigureSlurmctld(rctx, client, controller.Name); err != nil {
		warn(err)
		return
	}
	prepareFailover(ctx, client, meshMgr, clusterName, others)
}

// reconfigureSlurmctld makes the slurmctld in control read the Slurm
// configuration again. The standby of a controller pair needs more, see
// prepareFailover.
func reconfigureSlurmctld(ctx context.Context, client *docker.Client, controllerName docker.ContainerName) error {
	if _, err := client.Exec(ctx, controllerName, "scontrol", "reconfigure"); err != nil {
		return fmt.Errorf("reconfiguring slurmctld: %w", err)
	}
	return nil
}

// prepareFailover makes the nodes that the slurmctld in control of a
// controller pair was just reconfigured with known to a takeover. containers
// are the cluster's; without a backup controller, it does nothing. It takes
// two steps:
//
//   - A takeover takes its nodes from the node state that the slurmctld in
//     control saved. scontrol reconfigure starts a new slurmctld process, and
//     the old one saves its nodes, those before the change, as it ends. A
//     second reconfigure saves the nodes of the first. Without it, a
//     controller that takes over after an outage lacks the added nodes, or
//     exits for a removed one that the state has and sind-nodes.conf lacks.
//   - scontrol reconfigure does not reach the standby, which keeps the nodes
//     it read at its start and exits when it takes over with others. Its
//     slurmctld is restarted; try-restart leaves one that is down alone, and
//     a stopped container reads the configuration when it starts.
//
// The change of the cluster is done by then, so failures are warnings
// (meshMgr.Warn). It ignores the cancellation of ctx (internal/detach), as
// Slurm has the change already.
func prepareFailover(ctx context.Context, client *docker.Client, meshMgr *mesh.Manager, clusterName string, containers []docker.ContainerListEntry) {
	pair := []docker.ContainerName{ // by SlurmctldHost index
		ContainerName(meshMgr.Realm, clusterName, string(config.RoleController)),
		ContainerName(meshMgr.Realm, clusterName, ControllerBackupShortName),
	}
	if !slices.ContainsFunc(containers, func(c docker.ContainerListEntry) bool { return c.Name == pair[1] }) {
		return
	}
	controller, ok := findController(containers, meshMgr.Realm, clusterName)
	if !ok || controller.State != docker.StateRunning {
		return
	}
	ctx, cancel := detach.Context(ctx)
	defer cancel()
	warn := func(err error) {
		meshMgr.Warn(ctx, fmt.Sprintf("a failover of cluster %q may not know the change of its nodes: %v", clusterName, err))
	}
	if err := reconfigureSlurmctld(ctx, client, controller.Name); err != nil {
		warn(err)
		return
	}
	for _, name := range pair {
		if !slices.ContainsFunc(containers, func(c docker.ContainerListEntry) bool {
			return c.Name == name && c.State == docker.StateRunning
		}) {
			return
		}
	}
	hb, ok := readHeartbeat(ctx, client, controller.Name)
	if !ok || hb.age > heartbeatMaxAge || hb.index < 0 || hb.index >= len(pair) {
		warn(errors.New("the slurmctld heartbeat does not tell which controller is the standby, whose slurmctld needs a restart"))
		return
	}
	standby := pair[1-hb.index]
	sindlog.From(ctx).DebugContext(ctx, "restarting the slurmctld of the standby controller", "container", string(standby))
	if _, err := client.Exec(ctx, standby, "systemctl", "try-restart", "slurmctld"); err != nil {
		warn(fmt.Errorf("restarting slurmctld on %s: %w", standby, err))
	}
}

const (
	// handBackTimeout bounds how long a power command waits for the
	// slurmctld of a started primary controller to run the cluster.
	handBackTimeout = time.Minute

	// handBackInterval is the time between two looks at its heartbeat.
	handBackInterval = 200 * time.Millisecond
)

// stopBackupScript stops slurmctld, and prints a word if it ran.
const stopBackupScript = "if systemctl -q is-active slurmctld; then echo stopping; systemctl stop slurmctld; fi"

// holdBackup stops the slurmctld of the backup controller when targets, the
// nodes about to start, hold the primary of a controller pair. Call release
// with the nodes that started: it waits until the primary runs the cluster
// and starts the slurmctld of the backup again.
//
// A primary that starts while the backup is in control asks for the control
// back, and Slurm lets it read the saved state while the backup still writes
// it. slurmctld replaces a state file with two renames, and a primary that
// looks between them finds no job_state and starts without the jobs. A
// backup that is stopped has written its state.
//
// The start of the nodes does not depend on it, so failures are warnings
// (meshMgr.Warn). release ignores the cancellation of ctx
// (internal/detach): the cluster would be left without its backup.
func holdBackup(ctx context.Context, client *docker.Client, meshMgr *mesh.Manager, clusterName string, targets []powerTarget) (release func(started []powerTarget)) {
	primary := ContainerName(meshMgr.Realm, clusterName, string(config.RoleController))
	backup := ContainerName(meshMgr.Realm, clusterName, ControllerBackupShortName)
	isPrimary := func(t powerTarget) bool { return t.container == primary }
	nothing := func([]powerTarget) {}
	if !slices.ContainsFunc(targets, isPrimary) {
		return nothing
	}
	warn := func(err error) {
		meshMgr.Warn(ctx, fmt.Sprintf("handing the control of cluster %q back to its primary controller: %v", clusterName, err))
	}
	containers, err := clusterContainers(ctx, client, meshMgr.Realm, clusterName)
	if err != nil {
		warn(err)
		return nothing
	}
	runs := func(name docker.ContainerName) bool {
		return slices.ContainsFunc(containers, func(c docker.ContainerListEntry) bool {
			return c.Name == name && c.State == docker.StateRunning && isManaged(c.Labels)
		})
	}
	if runs(primary) || !runs(backup) {
		return nothing
	}
	out, err := client.Exec(ctx, backup, "sh", "-c", stopBackupScript)
	if err != nil {
		warn(fmt.Errorf("stopping slurmctld on %s: %w", backup, err))
	} else if out == "" {
		return nothing // it did not run, and stays so
	}
	begin := time.Now()
	return func(started []powerTarget) {
		if slices.ContainsFunc(started, isPrimary) {
			if err := waitRunsCluster(ctx, client, primary, begin); err != nil {
				warn(err)
			}
		}
		sctx, cancel := detach.Context(ctx)
		defer cancel()
		if _, err := client.Exec(sctx, backup, "systemctl", "start", "slurmctld"); err != nil {
			warn(fmt.Errorf("starting slurmctld on %s: %w", backup, err))
		}
	}
}

// waitRunsCluster waits until the slurmctld of the primary controller has
// written a heartbeat after begin, which it does once it has read the saved
// state.
func waitRunsCluster(ctx context.Context, client *docker.Client, primary docker.ContainerName, begin time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, handBackTimeout)
	defer cancel()
	for {
		// The age is the difference of two times in whole seconds, so it can
		// be up to a second too low.
		if hb, ok := readHeartbeat(ctx, client, primary); ok && hb.index == 0 && hb.age+time.Second < time.Since(begin) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for slurmctld on %s: %w", primary, ctx.Err())
		case <-time.After(handBackInterval):
		}
	}
}
