// SPDX-License-Identifier: LGPL-3.0-or-later

package ui

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/GSI-HPC/go-clikit/progress"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/internal/testutil"
	"github.com/GSI-HPC/sind/internal/ui/activity"
	"github.com/GSI-HPC/sind/internal/ui/store"
	"github.com/GSI-HPC/sind/pkg/cluster"
	"github.com/GSI-HPC/sind/pkg/docker"
	"github.com/GSI-HPC/sind/pkg/mesh"
)

// powerLog is the event log of one sind power shutdown, as sind writes it:
// the command span names the clusters, and pkg/cluster the nodes of each.
func powerLog(t *testing.T, clusters string, nodes map[string][]string) []byte {
	t.Helper()
	var m mock.Executor
	m.OnCall = func(args []string, _ string) mock.Result {
		if args[0] != "ps" {
			return mock.Result{}
		}
		var ps []testutil.PsEntry
		for c, shorts := range nodes {
			if slices.Contains(args, "label="+cluster.LabelCluster+"="+c) {
				for _, s := range shorts {
					ps = append(ps, testutil.PsEntry{ID: c + s, Names: "sind-" + c + "-" + s, State: "running", Image: "img:1",
						Labels: "sind.cluster=" + c + ",sind.role=worker"})
				}
			}
		}
		return mock.Result{Stdout: testutil.NDJSON(ps...)}
	}
	var out bytes.Buffer
	log := progress.NewLog(&out, progress.LogOptions{Program: "sind", Version: "test", RunID: "r1", AdvanceEvery: -1})
	bus := progress.NewBus(progress.BusOptions{Sinks: []progress.Sink{log}, Program: "sind"})
	ctx, command := progress.Start(progress.WithBus(context.Background(), bus), progress.KindCommand, "power shutdown", progress.Node(clusters))
	client := docker.NewClient(&m)
	for _, c := range []string{"dev", "prod"} {
		if shorts, ok := nodes[c]; ok {
			require.NoError(t, cluster.PowerShutdown(ctx, client, mesh.DefaultRealm, c, shorts))
		}
	}
	command.End(nil)
	bus.Close()
	require.NoError(t, log.Close())
	return out.Bytes()
}

// reduce gives the one run of an event log.
func reduce(t *testing.T, log []byte) store.Run {
	t.Helper()
	r := activity.NewReducer(5)
	for _, line := range bytes.Split(bytes.TrimSpace(log), []byte("\n")) {
		r.Take(line)
	}
	runs := r.Runs()
	require.Len(t, runs, 1)
	return runs[0]
}

// The title of a power command names its nodes as sind takes them, from
// the names that pkg/cluster gives the targets, so that the node pages
// find the run and the run page offers a command that sind takes.
func TestRunTitleOfARealPowerLog(t *testing.T) {
	dev := func(short string) pgNode { return pgNode{Cluster: "dev", Short: short, Arg: short + ".dev"} }
	run := reduce(t, powerLog(t, "dev", map[string][]string{"dev": {"worker-0", "worker-1"}}))
	assert.Equal(t, "power shutdown worker-[0-1].dev", run.Title)
	assert.True(t, pgNamesNode(run.Title, dev("worker-1")))
	assert.Equal(t, []string{"power", "shutdown", "worker-[0-1].dev"}, runLogWords(run))

	// Nodes of two clusters: one command, a step for each cluster.
	run = reduce(t, powerLog(t, "dev,prod", map[string][]string{"dev": {"worker-0", "worker-1"}, "prod": {"worker-0"}}))
	assert.Equal(t, "power shutdown worker-[0-1].dev,worker-0.prod", run.Title)
	assert.True(t, pgNamesNode(run.Title, pgNode{Cluster: "prod", Short: "worker-0", Arg: "worker-0.prod"}))
	assert.True(t, pgNamesNode(run.Title, dev("worker-0")))
}
