// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GSI-HPC/go-clikit/fanout"
	"github.com/GSI-HPC/go-clikit/progress"
	"github.com/GSI-HPC/go-clikit/progress/display"
	"github.com/GSI-HPC/go-clikit/progress/progresstest"
	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/internal/testutil"
	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/GSI-HPC/sind/pkg/docker"
	"github.com/GSI-HPC/sind/pkg/mesh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

// endSpan ends a span failed with the work's error, unless the context
// had been canceled for another reason first: then the work was stopped,
// and the span ends canceled with the work's error as its text.
func TestEndSpan(t *testing.T) {
	failure := errors.New("node worker-0: image not found")
	sibling := errors.New("node worker-1: image not found")
	canceled := func(cause error) context.Context {
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(cause)
		return ctx
	}
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want string
	}{
		{"ok", canceled(sibling), nil, "step s: ok\n"},
		{"failed first", t.Context(), failure, "step s: failed (target): node worker-0: image not found\n"},
		{"failed, and so canceled the group", canceled(failure), failure, "step s: failed (target): node worker-0: image not found\n"},
		{"stopped by a sibling", canceled(sibling), failure, "step s: canceled (canceled): node worker-0: image not found\n"},
		{"interrupted", canceled(nil), failure, "step s: canceled (canceled): node worker-0: image not found\n"},
		{"timed out", expired, fmt.Errorf("waiting: %w", context.DeadlineExceeded), "step s: failed (timeout): waiting: context deadline exceeded\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, w := progresstest.Watch(t.Context(), t)
			_, span := progress.Start(ctx, progress.KindStep, "s")
			endSpan(tc.ctx, span, tc.err)
			assert.Equal(t, tc.want, w.Finish())
		})
	}
	assert.ErrorIs(t, stopped{failure}, failure)
}

// nodesOnCall answers the docker commands of setupNodes for nodes that get
// ready at once, except as override says.
func nodesOnCall(t *testing.T, override func(args []string) (mock.Result, bool)) func([]string, string) mock.Result {
	return func(args []string, _ string) mock.Result {
		if r, ok := override(args); ok {
			return r
		}
		joined := strings.Join(args, " ")
		switch {
		case args[0] == "inspect":
			return mock.Result{Stdout: inspectJSON(t, args[1], "running", map[docker.NetworkName]string{"sind-dev-net": "10.0.1.1"})}
		case strings.Contains(joined, "is-system-running"):
			return mock.Result{Stdout: "running\n"}
		case strings.Contains(joined, "/dev/tcp"):
			return mock.Result{Stdout: "SSH-2.0-OpenSSH_9.0\n"}
		case strings.Contains(joined, "is-active"):
			return mock.Result{Stdout: "active\n"}
		case strings.Contains(joined, "ssh-keyscan"):
			return mock.Result{Stdout: "localhost ssh-ed25519 AAAA-hostkey\n"}
		}
		return mock.Result{Stdout: "cid\n"}
	}
}

// nodeConfigs returns the run configs of workers named names.
func workerConfigs(names ...string) []nodeRunConfig {
	configs := make([]nodeRunConfig, len(names))
	for i, name := range names {
		configs[i] = nodeRunConfig{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: name, Role: config.RoleWorker, Image: "img:1"}
	}
	return configs
}

// The nodes are the step "nodes", with a target for each node, all queued
// before the first runs, each waiting for its node to get ready.
func TestSetupNodes_ReportsTheNodes(t *testing.T) {
	ctx, w := progresstest.Watch(t.Context(), t)
	_, _, err := setupNodesWith(ctx, t, func([]string) (mock.Result, bool) { return mock.Result{}, false },
		append([]nodeRunConfig{controllerConfig}, workerConfigs("worker-0", "worker-1")...)...)

	require.NoError(t, err)
	w.Finish()
	assert.Equal(t, `step nodes total=3 [fold]: ok
  target controller role=controller: ok
    wait ready: ok
  target worker-[0-1] role=worker: ok
    wait ready: ok
`, testutil.WithoutCalls(w.Events()))
}

// holdUntil is a mock.Executor.Before that holds back the calls that held
// matches until a call that matches has started for each of started.
func holdUntil(held func(args []string) bool, started ...func(args []string) bool) func(args []string) {
	waits := make([]func(), len(started))
	marks := make([]func(), len(started))
	for i := range started {
		done := make(chan struct{})
		marks[i] = sync.OnceFunc(func() { close(done) })
		waits[i] = func() {
			select {
			case <-done:
			case <-time.After(10 * time.Second): // the test then fails on what it got
			}
		}
	}
	return func(args []string) {
		for i, match := range started {
			if match(args) {
				marks[i]()
			}
		}
		if held(args) {
			for _, wait := range waits {
				wait()
			}
		}
	}
}

// createsClusterNetwork matches the docker network create of cluster dev.
func createsClusterNetwork(args []string) bool {
	return args[0] == "network" && args[1] == "create" && slices.Contains(args, "sind-dev-net")
}

// A node's setup is the call "setup", with its docker exec under it,
// ended with the setup's error; stopped by a sibling's failure, it ends
// canceled.
func TestSetupNode_IsTheCallSetup(t *testing.T) {
	stoppedBy := func(cause error) context.Context {
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(cause)
		return ctx
	}
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		stdout string
		want   string
	}{
		{"ok", t.Context(), "localhost ssh-ed25519 AAAA-hostkey\n", "call setup: ok\n  call docker exec [hidden]: ok\n"},
		{"failed", t.Context(), "", "call setup: failed (target): setting up SSH: no ed25519 host key found\n  call docker exec [hidden]: ok\n"},
		{"stopped by a sibling", stoppedBy(errors.New("node worker-1: image not found")), "",
			"call setup: canceled (canceled): running the node setup: context canceled\n  call docker exec [hidden]: canceled (canceled): context canceled\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, w := progresstest.Watch(tc.ctx, t)
			var m mock.Executor
			m.AddResult(tc.stdout, "", nil)

			_, _ = setupNode(ctx, docker.NewClient(&m), "sind-dev-worker-0", nodeRunConfig{}, "ssh-ed25519 AAAA-test-key\n")

			assert.Equal(t, tc.want, w.Finish())
		})
	}
}

// The first node that fails cancels the others: their targets end
// canceled, not failed, and the error is that of the node that failed.
func TestSetupNodes_AFailedNodeCancelsTheOthers(t *testing.T) {
	ctx, w := progresstest.Watch(t.Context(), t)
	// The docker calls are answered after the cancel too, and the create
	// that fails waits for the others, so that every node gets as far as its
	// wait, whichever ran first.
	m := &mock.Executor{IgnoreContext: true, OnCall: nodesOnCall(t, func(args []string) (mock.Result, bool) {
		switch {
		case args[0] == "create" && strings.Contains(strings.Join(args, " "), "sind-dev-worker-0"):
			return mock.Result{Err: errors.New("image not found")}, true
		case args[0] == "inspect":
			// The other nodes never get ready.
			return mock.Result{Stdout: inspectJSON(t, args[1], "created", nil)}, true
		}
		return mock.Result{}, false
	})}
	creates := func(node string) func([]string) bool {
		return func(args []string) bool {
			return args[0] == "create" && strings.Contains(strings.Join(args, " "), "sind-dev-"+node)
		}
	}
	m.Before = holdUntil(creates("worker-0"), creates("worker-1"), creates("worker-2"))
	_, err := setupNodesOn(ctx, m, workerConfigs("worker-0", "worker-1", "worker-2")...)

	require.EqualError(t, err, "node worker-0: creating container worker-0: image not found")
	w.Finish()
	assert.Equal(t, `step nodes total=3 [fold]: failed (target): node worker-0: creating container worker-0: image not found
  target worker-0 role=worker: failed (target): node {}: creating container {}: image not found
  target worker-[1-2] role=worker: canceled (canceled): node {}: context canceled; last probe error: probe container: container sind-dev-{} is created, expected running
    wait ready message=container: canceled (canceled): context canceled; last probe error: probe container: container sind-dev-{} is created, expected running
`, testutil.WithoutCalls(w.Events()))
}

// The pull is the step "pull images", with a target for each image it
// pulls, only when it pulls one; what waits for it shows the wait "images"
// while the pull inspects and pulls the images.
func TestStartPull_ReportsThePulls(t *testing.T) {
	exitErr := testutil.ExitCode1(t)
	for _, tc := range []struct {
		name    string
		present []string
		want    string
	}{
		{"nothing to pull", []string{"img:1", "other:2"}, "wait images: ok\n"},
		{"a missing image", []string{"img:1"}, "step pull images total=1 [fold,show-lines]: ok\n  target other:2 message=up to date unit=bytes [show-lines]: ok\nwait images: ok\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, w := progresstest.Watch(t.Context(), t)
			m := &mock.Executor{OnCall: func(args []string, _ string) mock.Result {
				if isImageExists(args) {
					for _, image := range tc.present {
						if args[4] == image {
							return mock.Result{Stdout: "sha256:local\n"}
						}
					}
					return mock.Result{Stderr: "Error: No such image: " + args[4] + "\n", Err: exitErr}
				}
				return mock.Result{}
			}}
			g, gctx := errgroup.WithContext(ctx)
			p := startPull(gctx, gctx, g, docker.NewClient(m), []string{"img:1", "other:2"}, false)
			require.NoError(t, g.Wait())
			require.NoError(t, p.err)
			w.Finish()
			assert.Equal(t, tc.want, testutil.WithoutCalls(w.Events()))
		})
	}
}

// A pull that fails fails its target and the step; the checks that waited
// for it are stopped, not failed. The rollback removes what the checks
// created.
func TestCreate_AFailedPullStopsThePreflight(t *testing.T) {
	ctx, w := progresstest.Watch(t.Context(), t)
	cfg := createCfg()
	cfg.Pull = true

	// The pull fails once the cluster network is being created, so that the
	// rollback has something to remove.
	m := createExecutor(t, pullOnCall(mock.Result{Err: errors.New("manifest unknown")}))
	m.IgnoreContext = true
	m.Before = holdUntil(func(args []string) bool { return args[0] == "pull" }, createsClusterNetwork)
	err := runCreateOn(ctx, t, m, cfg, false)

	require.EqualError(t, err, "pulling img:1: manifest unknown")
	w.Finish()
	assert.Equal(t, `step preflight [hidden]: canceled (canceled): pulling img:1: manifest unknown
  wait images [hidden]: canceled (canceled): pulling img:1: manifest unknown
step pull images total=1 [fold,show-lines]: failed (target): pulling img:1: manifest unknown
  target img:1 unit=bytes [show-lines]: failed (target): pulling {}: manifest unknown
step rollback: ok
`, testutil.WithoutCalls(w.Events()))
}

// An inspection of the images that fails before any pull fails the
// preflight, which shows it: there is no step "pull images" to show it, so
// the preflight is not stopped by a pull.
func TestCreate_AFailedImageInspectionFailsThePreflight(t *testing.T) {
	ctx, w := progresstest.Watch(t.Context(), t)
	// The inspection fails once the cluster network is being created, so
	// that the rollback has something to remove.
	m := createExecutor(t, func(args []string, _ string) (mock.Result, bool) {
		return mock.Result{Err: errors.New("docker daemon unavailable")}, isImageExists(args)
	})
	m.IgnoreContext = true
	m.Before = holdUntil(isImageExists, createsClusterNetwork)
	err := runCreateOn(ctx, t, m, createCfg(), false)

	require.EqualError(t, err, "inspecting image img:1: docker daemon unavailable")
	w.Finish()
	assert.Equal(t, `step preflight [hidden]: failed (target): inspecting image img:1: docker daemon unavailable
  wait images [hidden]: canceled (canceled): inspecting image img:1: docker daemon unavailable
step rollback: ok
`, testutil.WithoutCalls(w.Events()))
}

// A Create reports its steps: the hidden preflight, the nodes, the mesh
// registration, Slurm, the accounts and the home directories; each node is
// a target of the nodes and of Slurm.
func TestCreate_ReportsItsSteps(t *testing.T) {
	ctx, w := progresstest.Watch(t.Context(), t)
	var registered atomic.Int32

	_, err := runCreate(ctx, t, accountsCfg(), false, accountsOnCall(&registered, mock.Result{}))

	require.NoError(t, err)
	w.Finish()
	assert.Equal(t, `step accounts: ok
  wait ready: ok
step home directories: ok
step mesh registration: ok
step nodes total=3 [fold]: ok
  target controller role=controller: ok
    wait ready: ok
  target db role=db: ok
    wait ready: ok
  target worker-0 role=worker: ok
    wait ready: ok
step preflight [hidden]: ok
  wait images [hidden]: ok
step slurm total=3 [fold]: ok
  target controller role=controller: ok
    wait ready: ok
  target db role=db: ok
    wait ready: ok
  target worker-0 role=worker: ok
    wait ready: ok
  wait ready: ok
`, testutil.WithoutCalls(w.Events()))
}

// A db node that fails ends the step: the nodes that did not start end
// canceled with it.
func TestEnableSlurm_ReportsTheNodes(t *testing.T) {
	var m mock.Executor
	m.OnCall = func(args []string, _ string) mock.Result {
		if args[1] == "sind-dev-db" && args[2] == "systemctl" && args[3] == "enable" {
			return mock.Result{Err: errors.New("mariadb failed")}
		}
		return mock.Result{}
	}
	ctx, w := progresstest.Watch(t.Context(), t)
	configs := []nodeRunConfig{
		{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "controller", Role: config.RoleController, Managed: true},
		{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "db", Role: config.RoleDB, Managed: true},
		{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "worker-0", Role: config.RoleWorker, Managed: true},
		{Realm: mesh.DefaultRealm, ClusterName: "dev", ShortName: "worker-1", Role: config.RoleWorker},
	}

	err := enableSlurm(ctx, docker.NewClient(&m), mesh.DefaultRealm, "dev", "sind-dev-controller", configs, time.Millisecond, nil)

	require.ErrorContains(t, err, "enabling mariadb on db: mariadb failed")
	w.Finish()
	assert.Equal(t, `step slurm total=3 [fold]: failed (target): enabling mariadb on db: mariadb failed\nmariadb journal:\n
  target controller role=controller: canceled (canceled): not finished
  target db role=db: failed (target): enabling mariadb on {}: mariadb failed\nmariadb journal:\n
  target worker-0 role=worker: canceled (canceled): not finished
`, testutil.WithoutCalls(w.Events()))
}

// WorkerAdd reports the same steps as Create for the nodes it adds.
func TestWorkerAdd_ReportsItsSteps(t *testing.T) {
	ctx, w := progresstest.Watch(t.Context(), t)
	pipes := &mock.Pipes{}
	defer pipes.CloseAll()
	var m mock.Executor
	m.OnCall = workerAddOnCall(t)
	m.OnStart = pipes.OnStart
	client := docker.NewClient(&m)

	_, err := WorkerAdd(ctx, client, mesh.NewManager(client, mesh.DefaultRealm), WorkerAddOptions{ClusterName: "dev", Count: 2, Interval: time.Millisecond})

	require.NoError(t, err)
	w.Finish()
	assert.Equal(t, `step mesh registration: ok
step nodes total=2 [fold]: ok
  target worker-[1-2] role=worker: ok
    wait ready: ok
step slurm total=2 [fold]: ok
  target worker-[1-2] role=worker: ok
    wait ready: ok
  wait ready: ok
`, testutil.WithoutCalls(w.Events()))
}

// A power action is the step its verb names, with a target for each node,
// named as a node argument names it, here in the cluster dev, and with its
// role, under which its docker call runs. A node that fails does not stop
// the others; the error names its container, as before the step.
func TestPower_ReportsTheNodes(t *testing.T) {
	ctx, w := progresstest.Watch(t.Context(), t)
	var m mock.Executor
	m.OnCall = func(args []string, _ string) mock.Result {
		switch {
		case args[0] == "ps":
			return mock.Result{Stdout: powerContainers()}
		case args[0] == "stop" && args[1] == "sind-dev-worker-0":
			return mock.Result{Err: errors.New("container already stopped")}
		}
		return mock.Result{}
	}

	err := PowerShutdown(ctx, docker.NewClient(&m), mesh.DefaultRealm, "dev", []string{"controller", "worker-0", "worker-1"})

	require.EqualError(t, err, "stopping sind-dev-worker-0: container already stopped")
	assert.Equal(t, `call docker ps [hidden]: ok
step stopping total=3 limit=8 [fold]: failed (target): stopping sind-dev-worker-0: container already stopped
  target controller.dev role=controller: ok
    call docker stop [hidden]: ok
  target worker-0.dev role=worker: failed (target): container already stopped
    call docker stop [hidden]: failed (target): container already stopped
  target worker-1.dev role=worker: ok
    call docker stop [hidden]: ok
`, w.Finish())
}

// A node of the default cluster is named by its short name, and a node of
// another cluster with its cluster too, so that a command that acts on
// both tells them apart: the summary counts worker-0 and worker-0.dev as
// two nodes.
func TestPower_TellsTheClustersApart(t *testing.T) {
	// The summary counts a command that ran a second or longer: each
	// event is a second after the one before.
	var clock atomic.Int64
	summary, capture := &display.Summary{}, &progresstest.Capture{}
	bus := progress.NewBus(progress.BusOptions{
		Sinks: []progress.Sink{summary, capture},
		Now:   func() time.Time { return time.Unix(clock.Add(1), 0) },
	})
	ctx, command := progress.Start(progress.WithBus(t.Context(), bus), progress.KindCommand, "power shutdown")
	var m mock.Executor
	m.OnCall = func(args []string, _ string) mock.Result {
		switch {
		case args[0] == "ps" && slices.Contains(args, "label="+LabelCluster+"=dev"):
			return mock.Result{Stdout: powerContainers()}
		case args[0] == "ps":
			return mock.Result{Stdout: testutil.NDJSON(testutil.PsEntry{ID: "c4", Names: "sind-default-worker-0",
				State: "running", Image: "img:1", Labels: "sind.cluster=default,sind.role=worker"})}
		case args[0] == "stop" && args[1] == "sind-dev-worker-0":
			return mock.Result{Err: errors.New("container already stopped")}
		}
		return mock.Result{}
	}
	client := docker.NewClient(&m)

	require.NoError(t, PowerShutdown(ctx, client, mesh.DefaultRealm, config.DefaultClusterName, []string{"worker-0"}))
	err := PowerShutdown(ctx, client, mesh.DefaultRealm, "dev", []string{"worker-0"})
	command.End(err)

	require.EqualError(t, err, "stopping sind-dev-worker-0: container already stopped")
	bus.Close()
	progresstest.Check(t, capture.Events())
	assert.Equal(t, `command power shutdown: failed (target): stopping sind-dev-worker-0: container already stopped
  step stopping total=1 limit=8 [fold]: failed (target): stopping sind-dev-worker-0: container already stopped
    target worker-0.dev role=worker: failed (target): container already stopped
  step stopping total=1 limit=8 [fold]: ok
    target worker-0 role=worker: ok
`, testutil.WithoutCalls(capture.Events()))
	assert.Contains(t, summary.Line(), ": 1 ok, 1 failed")
}

// The failures of the nodes are joined in the order of the nodes, each
// naming its container, as errors.Join joined them before the step.
func TestPower_JoinsTheFailures(t *testing.T) {
	var m mock.Executor
	m.OnCall = func(args []string, _ string) mock.Result {
		switch args[0] {
		case "ps":
			return mock.Result{Stdout: powerContainers()}
		case "pause":
			return mock.Result{Err: fmt.Errorf("%s is not running", args[1])}
		}
		return mock.Result{}
	}

	err := PowerFreeze(t.Context(), docker.NewClient(&m), mesh.DefaultRealm, "dev", []string{"worker-1", "controller", "worker-0"})

	require.EqualError(t, err, "pausing sind-dev-worker-1: sind-dev-worker-1 is not running\n"+
		"pausing sind-dev-controller: sind-dev-controller is not running\n"+
		"pausing sind-dev-worker-0: sind-dev-worker-0 is not running")
	assert.Equal(t, progress.ClassTarget, progress.Classify(err, nil))
}

// Once the context has ended no node is tried: each fails with the
// context's error and ends canceled, and so does the step.
func TestForEachContainer_Interrupted(t *testing.T) {
	ctx, w := progresstest.Watch(t.Context(), t)
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	targets := []powerTarget{
		{container: "sind-dev-worker-0", node: "worker-0", role: "worker"},
		{container: "sind-dev-worker-1", node: "worker-1", role: "worker"},
	}

	done, err := forEachContainer(ctx, targets, "stopping", func(context.Context, docker.ContainerName) error {
		t.Error("a node was tried")
		return nil
	})

	assert.Empty(t, done)
	require.ErrorIs(t, err, context.Canceled)
	assert.EqualError(t, err, "stopping sind-dev-worker-0: context canceled\nstopping sind-dev-worker-1: context canceled")
	assert.Equal(t, progress.ClassCanceled, progress.Classify(err, nil))
	assert.Equal(t, `step stopping total=2 limit=8 [fold]: canceled (canceled): stopping sind-dev-worker-0: context canceled\nstopping sind-dev-worker-1: context canceled
  target worker-[0-1] role=worker: canceled (canceled): context canceled
`, w.Finish())
}

// A panic in the work for a node becomes that node's error, which names
// sind whether a Bus is there or not, and the other nodes are done. The
// line and the stack go to the Bus's panic log with a Bus, and to the
// writer WithPanicLog names without one, the command's stderr.
func TestForEachContainer_Panic(t *testing.T) {
	targets := []powerTarget{
		{container: "sind-dev-worker-0", node: "worker-0", role: "worker"},
		{container: "sind-dev-worker-1", node: "worker-1", role: "worker"},
	}
	for _, withBus := range []bool{true, false} {
		t.Run(fmt.Sprintf("a Bus: %v", withBus), func(t *testing.T) {
			var busLog, ctxLog strings.Builder
			ctx := WithPanicLog(t.Context(), &ctxLog)
			if withBus {
				// The Bus names no program: sind's pools name it.
				bus := progress.NewBus(progress.BusOptions{PanicLog: &busLog})
				defer bus.Close()
				ctx = progress.WithBus(ctx, bus)
			}

			done, err := forEachContainer(ctx, targets, "stopping", func(_ context.Context, name docker.ContainerName) error {
				if name == "sind-dev-worker-0" {
					panic("boom")
				}
				return nil
			})

			assert.Equal(t, targets[1:], done)
			assert.EqualError(t, err, `stopping sind-dev-worker-0: sind panicked; this is a bug, please report it: "boom"`)
			_, isPanic := errors.AsType[*fanout.PanicError](err)
			assert.True(t, isPanic, "the panic is in the error")
			written, unused := &busLog, &ctxLog
			if !withBus {
				written, unused = &ctxLog, &busLog
			}
			assert.True(t, strings.HasPrefix(written.String(), `sind: panic while working on worker-0: "boom"`+"\ngoroutine "), written.String())
			assert.Empty(t, unused.String())
		})
	}
}

// Once the context has ended no cluster is tried: each fails with the
// context's error, worded as when each was tried then and failed at its
// first lookup, and ends canceled, as the step does.
func TestDeleteAll_Interrupted(t *testing.T) {
	ctx, w := progresstest.Watch(t.Context(), t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	f := &realmFake{t: t, clusters: map[string][]string{"dev": {"controller"}, "prod": {"controller"}}}
	var m mock.Executor
	m.OnCall = func(args []string, stdin string) mock.Result {
		if args[0] == "ps" && args[len(args)-1] == "label="+LabelCluster {
			// The interrupt comes while DeleteAll finds the clusters.
			cancel()
		} else if args[0] == "ps" {
			t.Errorf("a cluster was tried: %v", args)
		}
		return f.onCall(args, stdin)
	}
	c := docker.NewClient(&m)

	err := DeleteAll(ctx, c, mesh.NewManager(c, mesh.DefaultRealm))

	require.ErrorIs(t, err, context.Canceled)
	assert.EqualError(t, err, "deleting cluster dev: listing containers: context canceled\n"+
		"deleting cluster prod: listing containers: context canceled")
	assert.Equal(t, progress.ClassCanceled, progress.Classify(err, nil))
	w.Finish()
	assert.Equal(t, `step clusters total=2 limit=4 [fold]: canceled (canceled): deleting cluster dev: listing containers: context canceled\ndeleting cluster prod: listing containers: context canceled
  target dev,prod: canceled (canceled): context canceled
`, testutil.WithoutCalls(w.Events()), "no update of the monitoring stack")
}

// TestDeleteAll_InterruptedCleanup checks that delete cluster --all,
// interrupted after it listed a cluster, still takes it out of the mesh, as
// cleanup that ignores the interrupt, without warnings, and does not
// update the monitoring stack.
func TestDeleteAll_InterruptedCleanup(t *testing.T) {
	ctx, w := progresstest.Watch(t.Context(), t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	f := &realmFake{t: t,
		clusters: map[string][]string{"test": {"controller"}},
		fail: func(args []string) bool {
			if args[0] == "rm" && args[3] == "sind-test-controller" {
				cancel()
				return true
			}
			return false
		},
	}
	var m mock.Executor
	m.OnCall = f.onCall
	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)
	mgr.OnWarning = func(msg string) { t.Errorf("unexpected warning: %s", msg) }

	err := DeleteAll(ctx, c, mgr)

	require.ErrorContains(t, err, "deleting cluster test: removing container sind-test-controller: ")
	w.Finish()
	events := testutil.WithoutCalls(w.Events())
	assert.Contains(t, events, "step mesh deregistration: ok\n")
	assert.NotContains(t, events, "step monitoring")
}

// delete cluster --all deletes the clusters as the step "clusters", with a
// target for each, under which the cluster's steps have no targets of
// their own; one that fails does not stop the others, and the error names
// it, as before the step. The mesh stays for the cluster that is left, so
// the deleted ones leave it, and the stack, if any, forgets their nodes.
func TestDeleteAll_ReportsTheClusters(t *testing.T) {
	ctx, w := progresstest.Watch(t.Context(), t)
	f := &realmFake{t: t,
		clusters: map[string][]string{"dev": {"controller", "worker-0"}, "prod": {"controller"}, "test": {"controller"}},
		fail: func(args []string) bool {
			return args[0] == "rm" && args[3] == "sind-test-controller"
		},
	}
	var m mock.Executor
	m.OnCall = f.onCall
	c := docker.NewClient(&m)

	err := DeleteAll(ctx, c, mesh.NewManager(c, mesh.DefaultRealm))

	require.EqualError(t, err, "deleting cluster test: removing container sind-test-controller: docker daemon unavailable")
	w.Finish()
	assert.Equal(t, `step clusters total=3 limit=4 [fold]: failed (target): deleting cluster test: removing container sind-test-controller: docker daemon unavailable
  target dev,prod: ok
    step network: ok
    step nodes: ok
  target test: failed (target): removing container sind-{}-controller: docker daemon unavailable
    step nodes: failed (target): removing container sind-{}-controller: docker daemon unavailable
step mesh deregistration: ok
step monitoring [hidden]: ok
`, testutil.WithoutCalls(w.Events()))
}
