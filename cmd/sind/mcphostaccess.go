// SPDX-License-Identifier: LGPL-3.0-or-later

package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/GSI-HPC/sind/internal/envvar"
	"github.com/GSI-HPC/sind/pkg/cluster"
	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/spf13/cobra"
)

// addHostAccessFlag adds --host-access to `sind mcp start` and `sind mcp
// stream`.
func addHostAccessFlag(cmd *cobra.Command) {
	cmd.Flags().Bool("host-access", false, "let the tools open the host to nodes: shared directories, capabilities, devices, "+
		"security options and containers outside sind (default: "+envvar.MCPHostAccess+", else false)")
}

// setHostAccess settles for the tool processes of cmd, `sind mcp start`,
// whether they may open the host to nodes: --host-access, else
// SIND_MCP_HOST_ACCESS, else not. It sets the variable, which the tool
// processes inherit and refuseHostAccess reads.
func setHostAccess(cmd *cobra.Command) error {
	allow, _ := cmd.Flags().GetBool("host-access")
	if env, ok := envvar.Lookup(envvar.MCPHostAccess); ok && !cmd.Flags().Changed("host-access") {
		var err error
		if allow, err = parseHostAccessEnv(env); err != nil {
			return err
		}
	}
	return os.Setenv(envvar.MCPHostAccess, strconv.FormatBool(allow))
}

// parseHostAccessEnv reads a value of SIND_MCP_HOST_ACCESS, a boolean.
func parseHostAccessEnv(value string) (bool, error) {
	allow, err := strconv.ParseBool(value)
	if err != nil {
		return false, invalidEnvValue(envvar.MCPHostAccess, value, "true or false")
	}
	return allow, nil
}

// refuseHostAccess returns an error when this process runs a tool call of
// an MCP server that does not let its tools open the host to nodes, and the
// call would: openings says how, one entry each. An AI client reads what
// jobs write, and so can be talked into a call; root in a node is all that
// it gets without the user's word. Outside an MCP server it returns nil.
func refuseHostAccess(openings []string) error {
	env, ok := envvar.Lookup(envvar.MCPHostAccess)
	if !ok || len(openings) == 0 {
		return nil
	}
	if allow, err := parseHostAccessEnv(env); err != nil || allow {
		return err
	}
	return fmt.Errorf("this MCP server does not open the host to nodes (%s); leave that out, with \"volume\" as the data, "+
		"or have the user start the server with --host-access or %s=true", strings.Join(openings, "; "), envvar.MCPHostAccess)
}

// clusterOpenings returns what cfg opens of the host to its nodes, for
// refuseHostAccess: the host directory that they share, whichever it is,
// and the capabilities, devices and security options.
func clusterOpenings(cfg *config.Cluster) []string {
	var openings []string
	if ds := cfg.Storage.DataStorage; ds.UsesHostPath() {
		openings = append(openings, "every node mounts "+ds.HostPath+" read-write")
	}
	nodes := *cfg
	nodes.Storage.DataStorage = config.DataStorage{Type: config.StorageVolume}
	return append(openings, cluster.HostAccessNotes(&nodes)...)
}
