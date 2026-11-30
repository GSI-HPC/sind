// SPDX-License-Identifier: LGPL-3.0-or-later

package activity

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/GSI-HPC/sind/internal/ui/store"
)

// nodeTarget is the target of a node in a step of a test.
func nodeTarget(node, role string) store.Span {
	return store.Span{Kind: KindTarget, Name: node, Node: node, Role: role}
}

func TestTitleNamesTheNodes(t *testing.T) {
	step := func(name string, targets ...store.Span) store.Span {
		return store.Span{Kind: KindStep, Name: name, Children: targets}
	}
	workers := step("nodes", nodeTarget("worker-0", "worker"), nodeTarget("worker-1", "worker"), nodeTarget("worker-2", "worker"))
	// A power command names its targets as sind takes them, with the
	// cluster (pkg/cluster/power.go).
	powered := step("stopping", nodeTarget("worker-0.dev", "worker"), nodeTarget("worker-1.dev", "worker"), nodeTarget("worker-2.dev", "worker"))
	for name, tc := range map[string]struct {
		root store.Span
		want string
	}{
		"a power command names its nodes": {
			store.Span{Name: "power reboot", Node: "dev", Children: []store.Span{powered}}, "power reboot worker-[0-2].dev",
		},
		"a power command of the default cluster": {
			store.Span{Name: "power reboot", Node: "default", Children: []store.Span{step("stopping", nodeTarget("worker-0", "worker"), nodeTarget("worker-1", "worker"))}}, "power reboot worker-[0-1]",
		},
		"the readiness of --wait names the same nodes": {
			store.Span{Name: "create worker", Node: "dev", Children: []store.Span{
				step("nodes", nodeTarget("worker-3", "worker"), nodeTarget("worker-4", "worker")),
				step("readiness", nodeTarget("worker-3.dev", "worker"), nodeTarget("worker-4.dev", "worker")),
			}}, "create worker worker-[3-4].dev",
		},
		"create worker names the new one": {
			store.Span{Name: "create worker", Node: "legacy", Children: []store.Span{
				step("nodes", nodeTarget("worker-2", "worker")), step("rollback", nodeTarget("worker-9", "worker")),
			}}, "create worker worker-2.legacy",
		},
		"the default cluster has no suffix": {
			store.Span{Name: "delete worker", Node: "default", Children: []store.Span{workers}}, "delete worker worker-[0-2]",
		},
		"before the log names the nodes": {
			store.Span{Name: "power on", Node: "dev"}, "power on dev",
		},
		"a target without a role is no node": {
			store.Span{Name: "power on", Node: "dev", Children: []store.Span{step("mesh", store.Span{Kind: KindTarget, Name: "dns", Node: "dns"})}}, "power on dev",
		},
		"nodes of several clusters": {
			store.Span{Name: "power on", Node: "dev,legacy", Children: []store.Span{
				step("starting", nodeTarget("worker-0.dev", "worker"), nodeTarget("worker-1.dev", "worker"), nodeTarget("worker-0.legacy", "worker")),
			}}, "power on worker-[0-1].dev,worker-0.legacy",
		},
		"nodes of several clusters before the log names them": {
			store.Span{Name: "power on", Node: "dev,legacy"}, "power on dev,legacy",
		},
		"a command of the cluster": {
			store.Span{Name: "create cluster", Node: "dev", Children: []store.Span{workers}}, "create cluster dev",
		},
		"no target": {store.Span{Name: "doctor"}, "doctor"},
	} {
		assert.Equal(t, tc.want, title(tc.root), name)
	}
}

func TestNodeNamesOnce(t *testing.T) {
	root := store.Span{Children: []store.Span{
		{Kind: KindStep, Name: "stopping", Children: []store.Span{nodeTarget("worker-1", "worker")}},
		{Kind: KindStep, Name: "starting", Children: []store.Span{{Kind: KindBatch, Children: []store.Span{nodeTarget("worker-1", "worker"), nodeTarget("worker-0", "worker")}}}},
	}}
	assert.Equal(t, []string{"worker-1", "worker-0"}, NodeNames(root))
}

func TestReducerTitleAndCommand(t *testing.T) {
	r := NewReducer(5)
	r.Take(ev("start", runA, "2026-01-01T00:00:00Z", `"span":"r1","kind":"command","name":"power reboot","node":"dev"`))
	r.Take(ev("start", runA, "2026-01-01T00:00:01Z", `"span":"s1","parent":"r1","kind":"step","name":"stopping"`))
	r.Take(ev("start", runA, "2026-01-01T00:00:01Z", `"span":"t1","parent":"s1","kind":"target","name":"worker-4.dev","node":"worker-4.dev","role":"worker"`))
	run := r.Runs()[0]
	assert.Equal(t, "power reboot worker-4.dev", run.Title)
	assert.Equal(t, "power reboot dev", run.Command)
}
