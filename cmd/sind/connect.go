// SPDX-License-Identifier: LGPL-3.0-or-later

package main

import (
	"context"
	"strings"

	"github.com/GSI-HPC/sind/pkg/cluster"
	"github.com/GSI-HPC/sind/pkg/docker"
	"github.com/GSI-HPC/sind/pkg/mesh"
	"github.com/spf13/cobra"
)

func newConnectCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "connect",
		Short: "Connect a resource to the realm",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "container CONTAINER...",
		Short: "Attach containers outside sind to the realm's networks",
		Long: `Attach containers outside sind, such as kind nodes, to the realm's mesh
network and every cluster network, so that they can reach the realm's DNS
server and its nodes. To resolve the realm's names, a container must send
its queries for the realm's zone to that server, as the CoreDNS server
block of sind get coredns-config does. Clusters created later are
connected to them too, while the realm has a cluster. Deleting a cluster
or the realm detaches them, and deleting the realm's last cluster takes
the realm's mesh, so that a cluster created after it is not connected to
them.`,
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeContainers(cluster.ConnectableContainers),
		RunE: withProgressOn(containersTarget, func(cmd *cobra.Command, args []string) error {
			if err := refuseHostAccess([]string{"nodes reach " + strings.Join(args, ", ")}); err != nil {
				return err
			}
			return runExternal(cmd, args, cluster.Connect)
		}),
	})
	return cmd
}

func newDisconnectCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "disconnect",
		Short: "Disconnect a resource from the realm",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "container CONTAINER...",
		Short: "Detach containers outside sind from the realm's networks",
		Long: `Detach containers outside sind from every network of the realm that they
join, the mesh network last, so that clusters created later are not
connected to them. The containers keep running.`,
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeContainers(cluster.ExternalContainers),
		RunE: withProgressOn(containersTarget, func(cmd *cobra.Command, args []string) error {
			return runExternal(cmd, args, cluster.Disconnect)
		}),
	})
	return cmd
}

// runExternal runs cluster.Connect or cluster.Disconnect on the named
// containers under the realm lock, which keeps a cluster create from adding
// a network meanwhile.
func runExternal(cmd *cobra.Command, args []string,
	op func(ctx context.Context, client *docker.Client, meshMgr *mesh.Manager, names ...docker.ContainerName) error,
) error {
	names := make([]docker.ContainerName, len(args))
	for i, a := range args {
		names[i] = docker.ContainerName(a)
	}
	return inLockedRealm(cmd, func(ctx context.Context, client *docker.Client, meshMgr *mesh.Manager) error {
		return op(ctx, client, meshMgr, names...)
	})
}
