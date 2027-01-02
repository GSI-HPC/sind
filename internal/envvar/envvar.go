// SPDX-License-Identifier: LGPL-3.0-or-later

// Package envvar names the SIND_* environment variables that sind reads, and
// reads them. A variable stands in for a flag, or for an argument, that the
// command line does not give: the command line comes first, then the
// variable, then the config file, which only create cluster reads, then the
// default. A variable set to the empty string counts as not set, except
// SIND_PROGRESS_LOG, whose empty value asks for no event log.
package envvar

import (
	"os"
	"slices"
)

// The variables that stand in for a flag or an argument.
const (
	// Realm stands in for --realm.
	Realm = "SIND_REALM"
	// Cluster stands in for the cluster argument of the commands that
	// take one, and for the cluster of a node argument that names none.
	Cluster = "SIND_CLUSTER"
	// Output stands in for the --output of get and doctor.
	Output = "SIND_OUTPUT"
	// Verbose stands in for -v: a number, 2 for -vv.
	Verbose = "SIND_VERBOSE"
	// Wait stands in for the --wait of create cluster and create worker,
	// and of the power commands that start nodes: on, reboot, cycle and
	// unfreeze.
	Wait = "SIND_WAIT"
	// Pull stands in for the --pull of create cluster and create worker.
	Pull = "SIND_PULL"
	// Data stands in for the --data of create cluster. As --data, it gives
	// way to a config that sets where the data is.
	Data = "SIND_DATA"
	// Progress stands in for --progress.
	Progress = "SIND_PROGRESS"
	// ProgressLog stands in for --progress-log.
	ProgressLog = "SIND_PROGRESS_LOG"
)

// The variables that stand in for nothing on the command line, or concern
// the MCP server alone.
const (
	// LogTimestamps, set to "false", leaves the time stamp off log lines.
	// The MCP server sets it for the sind processes of its tool calls,
	// whose stderr a call returns.
	LogTimestamps = "SIND_LOG_TIMESTAMPS"
	// MCPHostAccess stands in for the --host-access of mcp start and mcp
	// stream, which set it for the sind processes of their tool calls:
	// those refuse to open the host to nodes when it is "false".
	MCPHostAccess = "SIND_MCP_HOST_ACCESS"
	// MCPToken is the bearer token of sind mcp stream, which a command
	// line would show to the other users of the host.
	MCPToken = "SIND_MCP_TOKEN" //nolint:gosec // G101: the name of the variable, not a token
)

// CommandLine lists the variables that stand in for a flag or an argument.
// sind ui runs its commands without the values its own environment gives
// them, so that a run does what its command line says, and sets one of
// them itself, SIND_PROGRESS to none. It leaves SIND_PROGRESS_LOG unset,
// so that its children write the default activity log, which it reads,
// and move it aside at 8 MiB.
var CommandLine = []string{Realm, Cluster, Output, Verbose, Wait, Pull, Data, Progress, ProgressLog}

// All lists every variable that sind reads.
var All = append(slices.Clone(CommandLine), LogTimestamps, MCPHostAccess, MCPToken)

// Lookup returns the value of the variable name, and whether it is set to
// one: an empty variable counts as not set.
func Lookup(name string) (string, bool) {
	value := os.Getenv(name)
	return value, value != ""
}
