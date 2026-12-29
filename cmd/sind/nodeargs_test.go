// SPDX-License-Identifier: LGPL-3.0-or-later

package main

import (
	"strings"
	"testing"

	"github.com/GSI-HPC/go-clikit/cobratree"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// targetNames renders targets as <shortName>.<cluster>, in order.
func targetNames(targets []nodeTarget) []string {
	names := make([]string, len(targets))
	for i, t := range targets {
		names[i] = t.ShortName + "." + t.Cluster
	}
	return names
}

func TestParseNodeArgs(t *testing.T) {
	tests := []struct {
		name string
		expr string
		want []string
	}{
		{"short name", "worker-0", []string{"worker-0.default"}},
		{"no number", "controller", []string{"controller.default"}},
		{"cluster suffix", "worker-0.dev", []string{"worker-0.dev"}},
		{"range", "worker-[0-2].dev", []string{"worker-0.dev", "worker-1.dev", "worker-2.dev"}},
		{"list", "worker-[0,2,5]", []string{"worker-0.default", "worker-2.default", "worker-5.default"}},
		{"padded range keeps its spelling", "worker-[00-02]", []string{"worker-00.default", "worker-01.default", "worker-02.default"}},
		{"step", "worker-[0-6/2]", []string{"worker-0.default", "worker-2.default", "worker-4.default", "worker-6.default"}},
		{"step with a list", "worker-[1-7/3,10]", []string{"worker-1.default", "worker-4.default", "worker-7.default", "worker-10.default"}},
		// Every number in a name is a dimension, the cluster's too; the
		// last number varies fastest.
		{"two dimensions", "worker-[0-1].dev[1-2]", []string{"worker-0.dev1", "worker-0.dev2", "worker-1.dev1", "worker-1.dev2"}},
		{"comma union", "controller.dev,worker-[0-1].prod", []string{"controller.dev", "worker-0.prod", "worker-1.prod"}},
		{"whitespace union", "worker-0 worker-1.dev\tcontroller", []string{"controller.default", "worker-0.default", "worker-1.dev"}},
		{"empty union operand", "worker-0,", []string{"worker-0.default"}},
		{"difference", "worker-[0-5]!worker-[2-3]", []string{"worker-0.default", "worker-1.default", "worker-4.default", "worker-5.default"}},
		{"intersection", "worker-[0-5]&worker-[4-9]", []string{"worker-4.default", "worker-5.default"}},
		{"symmetric difference", "worker-[0-3]^worker-[2-5]", []string{"worker-0.default", "worker-1.default", "worker-4.default", "worker-5.default"}},
		{"operator after whitespace", "worker-[0-3] !worker-1", []string{"worker-0.default", "worker-2.default", "worker-3.default"}},
		// Operators have no precedence: ((0-9 minus 0-4) and 3-6) is 5-6.
		{"left to right", "worker-[0-9]!worker-[0-4]&worker-[3-6]", []string{"worker-5.default", "worker-6.default"}},
		// Padding is not part of a node's identity; the first spelling wins.
		{"padding identity", "worker-1,worker-01", []string{"worker-1.default"}},
		{"padding identity first spelling", "worker-01,worker-1", []string{"worker-01.default"}},
		{"padding identity in a difference", "worker-[1-3]!worker-02", []string{"worker-1.default", "worker-3.default"}},
		{"duplicate", "worker-0,worker-0", []string{"worker-0.default"}},
		{"with and without its cluster", "worker-[0-2] worker-0.default", []string{"worker-0.default", "worker-1.default", "worker-2.default"}},
		// Clusters whose names differ in more than padding stay apart, and
		// so do nodes of padded clusters that are not one node.
		{"clusters apart", "worker-0.dev1,worker-0.dev2", []string{"worker-0.dev1", "worker-0.dev2"}},
		{"padded clusters, other nodes", "worker-0.dev1,worker-1.dev01", []string{"worker-0.dev1", "worker-1.dev01"}},
		{"padding identity in one cluster", "worker-1.dev01,worker-01.dev01", []string{"worker-1.dev01"}},
		// Sorted by the name with its numbers left out, then by number.
		{"order", "worker-10,worker-2.dev,controller,worker-1", []string{"controller.default", "worker-1.default", "worker-10.default", "worker-2.dev"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			targets, err := parseNodeArgs(tt.expr)
			require.NoError(t, err)
			assert.Equal(t, tt.want, targetNames(targets))
		})
	}
}

func TestParseNodeArgs_Errors(t *testing.T) {
	tests := []struct {
		name    string
		expr    string
		wantErr string
	}{
		{"unbalanced bracket", "worker-[", "expanding nodes: unbalanced ["},
		{"descending range", "worker-[3-1]", `expanding nodes: in "worker-[3-1]": descending range "3-1"`},
		{"bad range bound", "worker-[a-2]", `invalid range bound "a"`},
		{"empty range", "worker-[]", "empty range"},
		{"padding mismatch", "worker-[1-010]", "padded to different widths"},
		{"adjacent numbers", "worker-0[0,10]", "two numeric parts are adjacent"},
		{"range too large", "worker-[0-99999999]", "expands to more than 1048576"},
		{"group", "@compute", "expanding nodes: group @compute: sind has no node groups"},
		{"group of a source", "worker-0,@slurm:idle", "expanding nodes: group @slurm:idle: sind has no node groups"},
		{"all of a source", "@*", "expanding nodes: group @*: sind has no node groups"},
		{"leading dash", "-oProxyCommand=x", `expanding nodes: "-oProxyCommand=x" is not a host name: it begins with -`},
		{"leading dash in a range", "-w[0-1]", "it begins with -"},
		{"dangling operator", "worker-[0-3]&", "the & operator has no right operand"},
		{"operator without left operand", "!worker-0", "the ! operator has no left operand"},
		{"comma before operator", "worker-[0-3],!worker-0", "the ! operator has no left operand"},
		{"empty", "", `expanding nodes: "" names no node`},
		{"whitespace only", " \t", "names no node"},
		{"empty result", "worker-[0-1]!worker-[0-1]", `expanding nodes: "worker-[0-1]!worker-[0-1]" names no node`},
		{"empty short name", ".dev", `invalid node name ".dev"`},
		{"trailing dot", "worker-0.", `invalid node name "worker-0."`},
		{"fqdn", "controller.default.sind.sind", `use NODE[.CLUSTER], not the FQDN "controller.default.sind.sind"`},
		{"fqdn in a set", "worker-[0-1].dev.sind.sind", `use NODE[.CLUSTER], not the FQDN "worker-[0-1].dev.sind.sind"`},
		{"too many labels", "a.b.c", `invalid node name "a.b.c": want NODE[.CLUSTER]`},
		{"uppercase short name", "Worker-0", `invalid node name "Worker-0": it has uppercase letters`},
		{"underscore in short name", "worker_0.dev", `invalid node name "worker_0.dev": invalid short name "worker_0"`},
		{"invalid cluster", "worker-[0-1].my_cluster", `invalid node name "worker-[0-1].my_cluster": invalid cluster name "my_cluster"`},
		// go-nodeset would take each pair for one node, of the cluster
		// written first, and act on the other cluster's node not at all.
		{"clusters that differ only in padding", "worker-0.c01 worker-0.c1",
			"expanding nodes: worker-0.c01 and worker-0.c1 differ only in zero padding, so a node set takes them for one node, " +
				"but they are in two clusters, c01 and c1; name the nodes of each cluster in a command of its own"},
		{"padded clusters in a range", "worker-0.dev1,worker-[0-1].dev01", "worker-0.dev1 and worker-0.dev01 differ only in zero padding"},
		{"padded clusters in a difference", "worker-[0-3].dev1!worker-0.dev01", "worker-0.dev1 and worker-0.dev01 differ only in zero padding"},
		{"padded clusters in brackets", "worker-0.dev[01-02]&worker-0.dev2", "worker-0.dev02 and worker-0.dev2 differ only in zero padding"},
		// go-nodeset compares the names as written, so the operator would
		// miss the node that the command takes worker-2 and
		// worker-2.default for.
		{"exclusion with the default cluster", "worker-[0-3]!worker-2.default",
			"expanding nodes: worker-2 and worker-2.default are one node, but !, & and ^ compare names as written and take them for two; " +
				"write its cluster the same way throughout the expression"},
		{"exclusion without the default cluster", "worker-[0-3].default!worker-2", "worker-2.default and worker-2 are one node"},
		{"intersection", "worker-2.default&worker-[0-3]", "worker-2.default and worker-2 are one node"},
		{"symmetric difference with padding", "worker-[0-3]^worker-02.default", "worker-2 and worker-02.default are one node"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			targets, err := parseNodeArgs(tt.expr)
			require.ErrorContains(t, err, tt.wantErr)
			assert.Nil(t, targets)
			assert.True(t, cobratree.IsUsage(err), "a node argument error is a usage error")
		})
	}
}

// TestParseNodeArgs_ClusterFromEnv covers SIND_CLUSTER: the cluster of the
// names that name none, which sind checks only for them, after the names.
func TestParseNodeArgs_ClusterFromEnv(t *testing.T) {
	t.Setenv("SIND_CLUSTER", "dev")
	targets, err := parseNodeArgs("worker-0 controller.prod")
	require.NoError(t, err)
	assert.Equal(t, []string{"controller.prod", "worker-0.dev"}, targetNames(targets))

	// worker-0 is worker-0.dev, so a command acts on it once.
	targets, err = parseNodeArgs("worker-0,worker-0.dev")
	require.NoError(t, err)
	assert.Equal(t, []clusterNodes{{Cluster: "dev", ShortNames: []string{"worker-0"}}}, groupByCluster(targets))

	t.Setenv("SIND_CLUSTER", "Dev")
	targets, err = parseNodeArgs("worker-0.prod")
	require.NoError(t, err)
	assert.Equal(t, []string{"worker-0.prod"}, targetNames(targets))
	_, err = parseNodeArgs("worker-0.prod,worker-1")
	require.EqualError(t, err, `SIND_CLUSTER: invalid cluster name "Dev": it has uppercase letters`)
	assert.False(t, cobratree.IsUsage(err), "the variable is not the command line")
	_, err = parseNodeArgs("worker-1,Worker-2")
	assert.True(t, cobratree.IsUsage(err), "a name that is not valid comes first")
	_, err = parseNodeArgs("worker-[0-3]!worker-2.prod")
	require.EqualError(t, err, `SIND_CLUSTER: invalid cluster name "Dev": it has uppercase letters`,
		"an operator between names with and without a cluster needs the default cluster")
	for _, expr := range []string{"Worker-[0-3]!worker-2.prod", "Worker-[0-3]!Worker-2.prod"} {
		_, err = parseNodeArgs(expr)
		assert.True(t, cobratree.IsUsage(err), "a name that is not valid comes first: %s", expr)
	}
}

// TestParseNodeArgs_OperatorsAndTheDefaultCluster verifies that the
// operators may mix names with and without a cluster as long as they name
// no node of the default cluster both ways, and that a union may.
func TestParseNodeArgs_OperatorsAndTheDefaultCluster(t *testing.T) {
	t.Setenv("SIND_CLUSTER", "dev")
	for expr, want := range map[string][]string{
		"worker-[0-1]!worker-1.default":     {"worker-0.dev", "worker-1.dev"},
		"worker-[0-1].prod^worker-1":        {"worker-0.prod", "worker-1.dev", "worker-1.prod"},
		"worker-0,worker-0.dev":             {"worker-0.dev"},
		"worker-[0-1].dev!worker-1.dev":     {"worker-0.dev"},
		"worker-[0-1]!worker-1":             {"worker-0.dev"},
		"worker-[0-1]!worker-1,worker-1.ci": {"worker-0.dev", "worker-1.ci"},
	} {
		t.Run(expr, func(t *testing.T) {
			targets, err := parseNodeArgs(expr)
			require.NoError(t, err)
			assert.ElementsMatch(t, want, targetNames(targets))
		})
	}
	// The default cluster is the one SIND_CLUSTER names.
	_, err := parseNodeArgs("worker-[0-3]!worker-[1-2].dev")
	require.ErrorContains(t, err, "worker-1 and worker-1.dev are one node")
	_, err = parseNodeArgs("worker-[0-3]!worker-[01-02].dev")
	require.ErrorContains(t, err, "worker-1 and worker-01.dev are one node", "the short names' padding does not count")
	_, err = parseNodeArgs("worker-2.dev&worker-[0-3]")
	require.ErrorContains(t, err, "worker-2.dev and worker-2 are one node", "before the empty set")

	// The clusters dev1 and dev01 are two.
	t.Setenv("SIND_CLUSTER", "dev1")
	targets, err := parseNodeArgs("worker-[0-3]!worker-2.dev01")
	require.NoError(t, err)
	assert.Equal(t, []string{"worker-0.dev1", "worker-1.dev1", "worker-2.dev1", "worker-3.dev1"}, targetNames(targets))
}

// TestParseNodeArgs_QuotesTheTypedTerm verifies that the errors about a
// node name quote the term of the argument that named it, as typed, rather
// than the name it expanded to.
func TestParseNodeArgs_QuotesTheTypedTerm(t *testing.T) {
	for expr, want := range map[string]string{
		"Worker-[0-1]":          `invalid node name "Worker-[0-1]": invalid short name "Worker-0": it has uppercase letters`,
		"worker-0,Worker-1":     `invalid node name "Worker-1": it has uppercase letters`,
		"worker-[0-1].dev.sind": `use NODE[.CLUSTER], not the FQDN "worker-[0-1].dev.sind"`,
		"worker-0 Bad.Name":     `invalid node name "Bad.Name": invalid short name "Bad": it has uppercase letters`,
		"worker-0^a.b.[1-2]":    `invalid node name "a.b.[1-2]": want NODE[.CLUSTER]`,
	} {
		t.Run(expr, func(t *testing.T) {
			_, err := parseNodeArgs(expr)
			require.EqualError(t, err, want)
		})
	}
	assert.Equal(t, "worker-9", typedTerm("worker-[0-1]", "worker-9"), "a name no term names")
}

// TestParseNodeArgs_LinearInTheNames verifies that parsing a node set
// allocates in proportion to the names it expands to: the term a name was
// typed in is looked up only for an error, as finding it expands the terms
// once more for each name.
func TestParseNodeArgs_LinearInTheNames(t *testing.T) {
	const n = 1000
	allocs := testing.AllocsPerRun(1, func() {
		targets, err := parseNodeArgs("worker-[0-999].dev")
		require.NoError(t, err)
		require.Len(t, targets, n)
	})
	assert.Less(t, allocs, float64(10*n))
}

// TestParseOneNode verifies that the commands that act on one node accept
// a node set of one node, and refuse others alike.
func TestParseOneNode(t *testing.T) {
	target, err := parseOneNode("logs", "worker-[0-0].dev")
	require.NoError(t, err)
	assert.Equal(t, nodeTarget{ShortName: "worker-0", Cluster: "dev"}, target)
	target, err = parseOneNode("logs", "worker-0,worker-0.default")
	require.NoError(t, err, "one node, named with and without its cluster")
	assert.Equal(t, nodeTarget{ShortName: "worker-0", Cluster: "default"}, target)

	for _, path := range [][]string{{"get", "node"}, {"logs"}, {"ssh"}} {
		t.Run(strings.Join(path, " "), func(t *testing.T) {
			_, _, err := executeCommand(append(path, "worker-[0-1]")...)
			require.ErrorContains(t, err, strings.Join(path, " ")+" requires exactly one node, got 2 (usage: ")
		})
	}

	_, err = parseOneNode("logs", "worker-[")
	require.ErrorContains(t, err, "expanding nodes: ")
}

// The terms of an expression are what go-nodeset reads as the operands of
// its operators, brackets kept whole.
func TestNodeTerms(t *testing.T) {
	assert.Equal(t, []string{"worker-[0,2].dev1", "controller", "worker-1", "db", "w-[1-3]"},
		nodeTerms(" worker-[0,2].dev1,,controller\t!worker-1&db^w-[1-3] "))
	assert.Empty(t, nodeTerms(" , "))
}

// A term that does not parse names no node to compare: parseNodeArgs
// parsed the whole expression before.
func TestPaddingClash_SkipsATermThatDoesNotParse(t *testing.T) {
	_, _, found := paddingClash("worker-[.dev1,worker-0.dev01")
	assert.False(t, found)
}

// suffixClash skips a term that does not parse, as paddingClash does.
func TestSuffixClash_SkipsATermThatDoesNotParse(t *testing.T) {
	_, _, found, err := suffixClash("worker-[!worker-0.default")
	require.NoError(t, err)
	assert.False(t, found)
}

// An operator inside brackets is not one of the expression.
func TestHasSetOperator(t *testing.T) {
	assert.True(t, hasSetOperator("worker-[0-3]!worker-2"))
	assert.True(t, hasSetOperator("a&b"))
	assert.True(t, hasSetOperator("a^b"))
	assert.False(t, hasSetOperator("worker-[0!1],worker-[2^3]"))
	assert.False(t, hasSetOperator("worker-0 worker-1.dev"))
}

func TestNoGroups(t *testing.T) {
	_, err := noGroups{}.Resolve("", "compute")
	require.ErrorIs(t, err, errNoGroups)
	_, err = noGroups{}.All("slurm")
	require.ErrorIs(t, err, errNoGroups)
}

func TestGroupByCluster(t *testing.T) {
	targets := []nodeTarget{
		{ShortName: "worker-0", Cluster: "prod"},
		{ShortName: "worker-0", Cluster: "dev"},
		{ShortName: "worker-1", Cluster: "prod"},
		{ShortName: "controller", Cluster: "dev"},
	}

	assert.Equal(t, []clusterNodes{
		{Cluster: "prod", ShortNames: []string{"worker-0", "worker-1"}},
		{Cluster: "dev", ShortNames: []string{"worker-0", "controller"}},
	}, groupByCluster(targets))
}

// TestGroupByCluster_NamedTwice covers a node named with and without its
// cluster: a command acts on it once.
func TestGroupByCluster_NamedTwice(t *testing.T) {
	targets, err := parseNodeArgs("controller,controller.default,worker-0.dev,worker-0.dev")
	require.NoError(t, err)

	assert.Equal(t, []clusterNodes{
		{Cluster: "default", ShortNames: []string{"controller"}},
		{Cluster: "dev", ShortNames: []string{"worker-0"}},
	}, groupByCluster(targets))
}

func TestGroupByCluster_Empty(t *testing.T) {
	assert.Empty(t, groupByCluster(nil))
}

// TestNodeArgumentHelp verifies that the help of every command with an
// optional cluster says what leaving it out means, and that the commands
// that take node sets describe them alike.
func TestNodeArgumentHelp(t *testing.T) {
	for _, path := range []string{"create worker", "delete cluster", "get cluster", "get auth-key", "enter", "exec"} {
		t.Run(path, func(t *testing.T) {
			stdout, _, err := executeCommand(append(strings.Fields(path), "--help")...)
			require.NoError(t, err)
			assert.Contains(t, stdout, `defaults to SIND_CLUSTER, else "default".`)
		})
	}
	t.Run("create cluster", func(t *testing.T) {
		stdout, _, err := executeCommand("create", "cluster", "--help")
		require.NoError(t, err)
		assert.Contains(t, stdout, `NAME defaults to SIND_CLUSTER, else the name in the configuration, else "default".`)
	})
	for _, path := range []string{"power on", "delete worker"} {
		t.Run(path, func(t *testing.T) {
			stdout, _, err := executeCommand(append(strings.Fields(path), "--help")...)
			require.NoError(t, err)
			assert.Contains(t, stdout, "NODES is one or more node arguments")
			assert.Contains(t, stdout, `defaults to SIND_CLUSTER, else "default".`)
			assert.Contains(t, stdout, "sind "+path+" 'worker-[0-3]'")
		})
	}
}
