// SPDX-License-Identifier: LGPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/GSI-HPC/go-nodeset"
	"github.com/GSI-HPC/sind/internal/envvar"
	"github.com/GSI-HPC/sind/pkg/cluster"
	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/spf13/cobra"
)

// noArgs is the argument check of a command that takes no argument. It
// says so in the words of cobra's other arity checks, where cobra.NoArgs
// reports the first argument as an unknown command.
func noArgs(_ *cobra.Command, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("accepts no arguments, received %d", len(args))
	}
	return nil
}

// optionalCluster is the argument check of a command whose only, optional
// argument is a cluster name.
func optionalCluster(cmd *cobra.Command, args []string) error {
	if err := cobra.MaximumNArgs(1)(cmd, args); err != nil {
		return err
	}
	if len(args) == 1 {
		return config.CheckName("cluster", args[0])
	}
	return nil
}

// defaultClusterHelp is the line of the Long of a command that names the
// optional cluster argument arg.
func defaultClusterHelp(arg string) string {
	return arg + " defaults to " + envvar.Cluster + `, else "` + config.DefaultClusterName + `".`
}

// nodesHelp describes the NODES argument of the commands that take node
// sets, power and delete worker.
const nodesHelp = `NODES is one or more node arguments: a node (worker-0), a node of a cluster
(worker-0.dev) or a node set (worker-[0-3], worker-[0-3].dev). The cluster
defaults to ` + envvar.Cluster + `, else "default". Quote a node set from the
shell, which would otherwise expand worker-[0-3] to the files in the
working directory that match it.`

// nodeHelp describes the NODE argument of the commands that act on one
// node, ssh, logs and get node.
const nodeHelp = `NODE is a node (worker-0) or a node of a cluster (worker-0.dev). The
cluster defaults to ` + envvar.Cluster + `, else "default".`

// nodesExample returns the Example of a command that takes node sets: a
// quoted node set, and node, a node of another cluster.
func nodesExample(command, node string) string {
	return "  " + command + " 'worker-[0-3]'\n  " + command + " " + node
}

// clusterArg returns the cluster named by the argument of a command that
// optionalCluster checks; without one, the cluster SIND_CLUSTER names, else
// the default cluster (envvar.ResolveCluster).
func clusterArg(args []string) (string, error) {
	if len(args) > 0 {
		return args[0], nil
	}
	return envvar.ResolveCluster("")
}

// nodeTarget is a resolved node with its short name and cluster.
type nodeTarget struct {
	ShortName string
	Cluster   string
}

// errNoGroups answers every @group reference in a node argument.
var errNoGroups = errors.New("sind has no node groups")

// noGroups is the group resolver of node arguments. sind has no node groups,
// so a reference to one is an error rather than a set of no nodes.
type noGroups struct{}

func (noGroups) Resolve(string, string) (string, error) { return "", errNoGroups }
func (noGroups) All(string) (string, error)             { return "", errNoGroups }

// parseNodeArgs evaluates a node set expression, such as
// "worker-[0-3].dev!worker-2.dev", and resolves the cluster of each node it
// names. Whitespace is a union, as a comma is, so the arguments of a command
// may be joined with a space. Each name is split at its last "." into
// <shortName>.<cluster>, the cluster defaulting to SIND_CLUSTER, else
// "default" (withDefaultCluster), and a node named with and without its
// cluster is one target. The targets come in go-nodeset's order: by
// the name with its numbers left out, then by number. An expression that
// names no node is a usage error, and so is one that names nodes of two
// clusters whose names differ only in zero padding (see paddingClash), one
// whose operators would miss a node named with and without its cluster (see
// suffixClash), and one that is not NODE[.CLUSTER], such as an FQDN (see
// parseNodeName). An invalid SIND_CLUSTER is an error, but no usage error.
func parseNodeArgs(expr string) ([]nodeTarget, error) {
	set, err := nodeset.ParseWith(expr, noGroups{})
	if err != nil {
		return nil, argsErrorf("expanding nodes: %w", err)
	}
	if first, second, found := paddingClash(expr); found {
		return nil, argsErrorf("expanding nodes: %s and %s differ only in zero padding, so a node set takes them for one node, "+
			"but they are in two clusters, %s and %s; name the nodes of each cluster in a command of its own",
			first, second, clusterSuffix(first), clusterSuffix(second))
	}
	names := set.Expand()
	targets := make([]nodeTarget, len(names))
	for i, name := range names {
		// The typed term is looked up only for an error: finding it
		// expands the terms of expr again.
		typed := func() string { return typedTerm(expr, name) }
		if targets[i], err = parseNodeName(name, typed); err != nil {
			return nil, err
		}
	}
	// After the names, so that a name that is not valid comes before an
	// invalid SIND_CLUSTER, and before the empty set an operator that
	// missed a node may leave.
	first, second, found, err := suffixClash(expr)
	if err != nil {
		return nil, err
	}
	if found {
		return nil, argsErrorf("expanding nodes: %s and %s are one node, but !, & and ^ compare names as written and take them for two; "+
			"write its cluster the same way throughout the expression", first, second)
	}
	if len(names) == 0 {
		return nil, argsErrorf("expanding nodes: %q names no node", expr)
	}
	return withDefaultCluster(targets)
}

// withDefaultCluster gives the targets of the names without a cluster the
// cluster that SIND_CLUSTER names, else the default cluster
// (envvar.ResolveCluster), which it resolves only for them. A node that is
// then there twice, as worker-0 and worker-0.default are, is kept once, at
// its first place.
func withDefaultCluster(targets []nodeTarget) ([]nodeTarget, error) {
	if !slices.ContainsFunc(targets, func(t nodeTarget) bool { return t.Cluster == "" }) {
		return targets, nil
	}
	name, err := envvar.ResolveCluster("")
	if err != nil {
		return nil, err
	}
	nodes := make([]nodeTarget, 0, len(targets))
	seen := make(map[nodeTarget]bool, len(targets))
	for _, t := range targets {
		if t.Cluster == "" {
			t.Cluster = name
		}
		if !seen[t] {
			seen[t] = true
			nodes = append(nodes, t)
		}
	}
	return nodes, nil
}

// parseOneNode parses the node argument of a command that acts on one node,
// such as ssh, logs and get node, named command in the error: a node set
// that names any other number of nodes is a usage error.
func parseOneNode(command, arg string) (nodeTarget, error) {
	targets, err := parseNodeArgs(arg)
	if err != nil {
		return nodeTarget{}, err
	}
	if len(targets) != 1 {
		return nodeTarget{}, argsErrorf("%s requires exactly one node, got %d", command, len(targets))
	}
	return targets[0], nil
}

// typedTerm returns the term of the node set expression expr that names
// name, as the user typed it, such as worker-[0-1].dev for worker-0.dev,
// for the errors about name. Without one, it returns name.
func typedTerm(expr, name string) string {
	for _, term := range nodeTerms(expr) {
		if set, err := nodeset.Parse(term); err == nil && slices.Contains(set.Expand(), name) {
			return term
		}
	}
	return name
}

// parseNodeName splits one node name into <shortName>.<cluster>, and checks
// both parts; the cluster of a name without one is "", for
// withDefaultCluster. A name with more dots is not NODE[.CLUSTER]: the FQDN
// that get nodes prints is NODE.CLUSTER.REALM.sind, which the node commands
// do not take, as they act in the realm of --realm. The errors quote what
// typed returns, the term of the node argument that named name.
func parseNodeName(name string, typed func() string) (nodeTarget, error) {
	t := nodeTarget{ShortName: name}
	dot := strings.LastIndex(name, ".")
	if dot >= 0 {
		t.ShortName, t.Cluster = name[:dot], name[dot+1:]
	}
	if t.ShortName == "" || dot >= 0 && t.Cluster == "" {
		return nodeTarget{}, argsErrorf("invalid node name %q", typed())
	}
	if strings.Contains(t.ShortName, ".") {
		if strings.HasSuffix(name, "."+cluster.DNSSuffix) {
			return nodeTarget{}, argsErrorf("use NODE[.CLUSTER], not the FQDN %q", typed())
		}
		return nodeTarget{}, argsErrorf("invalid node name %q: want NODE[.CLUSTER]", typed())
	}
	if err := config.CheckName("node", t.ShortName); err != nil {
		term := typed()
		if t.ShortName == term {
			return nodeTarget{}, argsError(err)
		}
		// The short name of a name with a cluster, or of a node set.
		return nodeTarget{}, argsErrorf("invalid node name %q: %w", term, config.CheckName("short", t.ShortName))
	}
	if t.Cluster != "" {
		if err := config.CheckName("cluster", t.Cluster); err != nil {
			return nodeTarget{}, argsErrorf("invalid node name %q: %w", typed(), err)
		}
	}
	return t, nil
}

// clusterSuffix returns the cluster that a node name names: what follows its
// last ".", "" for a name without one.
func clusterSuffix(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[i+1:]
	}
	return ""
}

// paddingClash finds two names in expr that go-nodeset takes for one node,
// as they differ only in zero padding, though they name nodes of two
// clusters: worker-0.dev1 and worker-0.dev01. The padding of the cluster
// suffix's numbers is no more part of a name's identity than the short
// name's, so the expression would act on one of the two nodes only, while
// sind's clusters dev1 and dev01 are two. It returns the two names as the
// terms of expr write them, and found false when there are none.
//
// Each term is expanded on its own, so that every spelling is seen, and
// only when the cluster suffix of one of them holds a number, the only way
// two clusters' names can differ only in padding.
func paddingClash(expr string) (first, second string, found bool) {
	terms := nodeTerms(expr)
	if !slices.ContainsFunc(terms, func(term string) bool {
		return strings.ContainsAny(clusterSuffix(term), "0123456789")
	}) {
		return "", "", false
	}
	seen := nodeset.New()
	for _, term := range terms {
		set, err := nodeset.Parse(term)
		if err != nil {
			// expr parsed, so its terms do too; a term that does not
			// names nothing to compare.
			continue
		}
		for _, name := range set.Expand() {
			prev, ok := seen.Canonical(name)
			switch {
			case !ok:
				_ = seen.Add(name) // a name Expand returned parses
			case clusterSuffix(prev) != clusterSuffix(name):
				return prev, name, true
			}
		}
	}
	return "", "", false
}

// suffixClash finds a node of the default cluster that expr names both
// without and with its cluster suffix, worker-2 and worker-2.default, when
// expr has an operator !, & or ^. go-nodeset compares the names as written,
// so the operator does not match the two, while a command takes them for one
// node: worker-[0-3]!worker-2.default would act on worker-2. It returns the
// two names as the terms of expr write them, and found false when there are
// none. The short names match as go-nodeset matches them, without their
// zero padding, the clusters as sind's do, byte for byte: worker-2.dev01 is
// no node of the cluster dev1. It resolves the default cluster
// (envvar.ResolveCluster) only for a short name that expr names both with
// and without a cluster.
func suffixClash(expr string) (first, second string, found bool, err error) {
	terms := nodeTerms(expr)
	hasSuffix := func(term string) bool { return strings.Contains(term, ".") }
	if !hasSetOperator(expr) || !slices.ContainsFunc(terms, hasSuffix) ||
		!slices.ContainsFunc(terms, func(term string) bool { return !hasSuffix(term) }) {
		return "", "", false, nil
	}
	def := ""
	// seen holds the short names, so that their zero padding does not
	// count, and spellings the names that named each, as written.
	seen := nodeset.New()
	spellings := make(map[string][]string)
	for _, term := range terms {
		set, err := nodeset.Parse(term)
		if err != nil {
			continue // as in paddingClash
		}
		for _, name := range set.Expand() {
			short := strings.TrimSuffix(name, "."+clusterSuffix(name))
			key, ok := seen.Canonical(short)
			if !ok {
				_ = seen.Add(short) // a part of a name Expand returned parses
				key = short
			}
			for _, prev := range spellings[key] {
				if hasSuffix(prev) == hasSuffix(name) {
					continue
				}
				if def == "" {
					if def, err = envvar.ResolveCluster(""); err != nil {
						return "", "", false, err
					}
				}
				if clusterSuffix(prev)+clusterSuffix(name) == def {
					return prev, name, true, nil
				}
			}
			if !slices.Contains(spellings[key], name) {
				spellings[key] = append(spellings[key], name)
			}
		}
	}
	return "", "", false, nil
}

// hasSetOperator reports whether the node set expression expr has an
// operator !, & or ^ outside brackets.
func hasSetOperator(expr string) bool {
	depth := 0
	for i := 0; i < len(expr); i++ {
		switch c := expr[i]; {
		case c == '[':
			depth++
		case c == ']':
			depth--
		case depth == 0 && strings.IndexByte("!&^", c) >= 0:
			return true
		}
	}
	return false
}

// nodeTerms splits a node set expression into its terms, the operands of
// its operators, as go-nodeset reads them: a comma, whitespace, "!", "&"
// and "^" outside brackets end a term, and empty terms are left out.
func nodeTerms(expr string) []string {
	var terms []string
	start, depth := 0, 0
	end := func(i int) {
		if term := strings.TrimSpace(expr[start:i]); term != "" {
			terms = append(terms, term)
		}
		start = i + 1
	}
	for i := 0; i < len(expr); i++ {
		switch c := expr[i]; {
		case c == '[':
			depth++
		case c == ']':
			depth--
		case depth > 0:
		case strings.IndexByte(", \t\n\r!&^", c) >= 0:
			end(i)
		}
	}
	end(len(expr))
	return terms
}

// clusterNodes is the short names of the targets in one cluster.
type clusterNodes struct {
	Cluster    string
	ShortNames []string
}

// groupByCluster groups node targets by cluster, keeping their order: the
// clusters come in the order of their first node.
func groupByCluster(targets []nodeTarget) []clusterNodes {
	var groups []clusterNodes
	index := make(map[string]int)
	for _, t := range targets {
		i, ok := index[t.Cluster]
		if !ok {
			i = len(groups)
			index[t.Cluster] = i
			groups = append(groups, clusterNodes{Cluster: t.Cluster})
		}
		groups[i].ShortNames = append(groups[i].ShortNames, t.ShortName)
	}
	return groups
}
