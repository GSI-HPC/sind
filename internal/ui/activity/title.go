// SPDX-License-Identifier: LGPL-3.0-or-later

package activity

import (
	"slices"
	"strings"

	"github.com/GSI-HPC/sind/internal/ui/nodefold"
	"github.com/GSI-HPC/sind/internal/ui/store"
	"github.com/GSI-HPC/sind/pkg/cluster"
)

// nodeCommand reports whether the command of the name works on nodes, so
// that its title names them rather than their cluster: a power command,
// create worker and delete worker.
func nodeCommand(name string) bool {
	return strings.HasPrefix(name, "power ") || name == "create worker" || name == "delete worker"
}

// NodeNames returns the names of the nodes that a run works on, as sind
// takes them (cluster.QualifiedNodeName), in the order the log names them,
// each once: the targets with a role, as sind gives a node's target, but for
// those of the step rollback, which undoes the work. A power command and the
// readiness of --wait name a target with its cluster, create worker and
// delete worker by its short name, which gets the cluster of the command,
// so that each node has one name.
func NodeNames(root store.Span) []string {
	var names []string
	for _, c := range root.Children {
		if c.Kind == KindStep && c.Name == "rollback" {
			continue
		}
		Walk(store.Span{Children: []store.Span{c}}, func(s store.Span) {
			if s.Kind != KindTarget || s.Role == "" || s.Node == "" {
				return
			}
			name := s.Node
			if !strings.Contains(name, ".") && root.Node != "" && !strings.Contains(root.Node, ",") {
				name = cluster.QualifiedNodeName(root.Node, name)
			}
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		})
	}
	return names
}

// title is how a user reads the command of a run: the name of its command
// span and what it works on, as "create cluster dev". A command that works
// on nodes names them, once the log has them, as sind takes them: "power
// reboot worker-[0-2].dev", "create worker worker-2.legacy", "power on
// worker-0.dev,worker-0.prod".
func title(root store.Span) string {
	words := root.Name
	if root.Node == "" {
		return words
	}
	names := NodeNames(root)
	if !nodeCommand(root.Name) || len(names) == 0 {
		return words + " " + root.Node
	}
	return words + " " + strings.Join(nodefold.Words(names), ",")
}
