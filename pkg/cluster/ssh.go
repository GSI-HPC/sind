// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"context"
	"fmt"

	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/GSI-HPC/sind/pkg/docker"
)

// EnterNode is where sind enter and sind exec run.
type EnterNode struct {
	// Name is the short name of the node.
	Name string
	// WorkDir is the directory they start in: the node's data mount point.
	WorkDir string
	// User is the cluster user they run as unless told otherwise: the
	// host's user on a cluster that shares a host directory
	// (config.Cluster.DataUser), or empty for root.
	User string
}

// FindEnterNode determines the target node for sind enter and sind exec.
// The target is "submitter" if present in the cluster, otherwise the
// controller: in a primary/backup pair the one in control, falling back to
// "controller" when that cannot be determined. In an unmanaged cluster sind
// does not know which controller is in control, so the running one is
// picked, preferring "controller".
func FindEnterNode(ctx context.Context, client *docker.Client, realm, clusterName string) (EnterNode, error) {
	entries, err := existingClusterContainers(ctx, client, realm, clusterName)
	if err != nil {
		return EnterNode{}, err
	}

	target, node, err := enterTarget(ctx, client, realm, clusterName, entries)
	if err != nil {
		return EnterNode{}, err
	}
	return EnterNode{Name: target, WorkDir: dataMountPath(node.Labels), User: dataUser(node.Labels)}, nil
}

// EnterTarget returns the name and the working directory of FindEnterNode.
//
// Deprecated: use FindEnterNode, which also tells the user.
func EnterTarget(ctx context.Context, client *docker.Client, realm, clusterName string) (target, workDir string, err error) {
	node, err := FindEnterNode(ctx, client, realm, clusterName)
	return node.Name, node.WorkDir, err
}

// enterTarget picks the target of FindEnterNode from the cluster's containers
// and returns its short name and container.
func enterTarget(ctx context.Context, client *docker.Client, realm, clusterName string, entries []docker.ContainerListEntry) (string, docker.ContainerListEntry, error) {
	for _, e := range entries {
		if config.Role(e.Labels[LabelRole]) == config.RoleSubmitter {
			return string(config.RoleSubmitter), e, nil
		}
	}
	controller, ok := findController(entries, realm, clusterName)
	if !ok {
		return "", docker.ContainerListEntry{}, fmt.Errorf("no submitter or controller found in cluster %q", clusterName)
	}
	primary := ContainerName(realm, clusterName, string(config.RoleController))
	if controller.Name != primary {
		// Only the backup runs.
		return ControllerBackupShortName, controller, nil
	}
	if !isManaged(controller.Labels) {
		return string(config.RoleController), controller, nil
	}
	// Both controllers run: the heartbeat tells whether the backup has
	// taken over (e.g. after scontrol takeover, which leaves the primary
	// container running without slurmctld).
	for _, e := range entries {
		if e.Name == ContainerName(realm, clusterName, ControllerBackupShortName) && e.State == docker.StateRunning {
			if hb, ok := readHeartbeat(ctx, client, controller.Name); ok && hb.inControl(1, true) {
				return ControllerBackupShortName, e, nil
			}
		}
	}
	return string(config.RoleController), controller, nil
}
