// SPDX-License-Identifier: LGPL-3.0-or-later

package ui

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GSI-HPC/sind/internal/ui/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runStore fills the store with a run of each recording, a task for the one
// that goes on, and a terminal run: ids r-mid, r-ok, r-failed, r-canceled.
func runStore(t *testing.T, ts *testServer) (mid, ok, failed, canceled store.Run) {
	t.Helper()
	mid = runFixtureAs(t, "create-ok.jsonl", 59, "r-mid", "trace-mid")
	ok = runFixtureAs(t, "create-ok.jsonl", -1, "r-ok", "trace-ok")
	failed = runFixtureAs(t, "create-failed.jsonl", -1, "r-failed", "trace-failed")
	canceled = runFixtureAs(t, "create-canceled.jsonl", -1, "r-canceled", "trace-canceled")
	ts.st.SetRuns([]store.Run{mid, ok, failed, canceled})
	ts.st.AddTask(store.Task{ID: "t-mid", Action: "create-cluster", Cluster: "dev", Display: "sind create cluster dev", Trace: "trace-mid", Start: runAt(0), Status: store.TaskRunning})
	return mid, ok, failed, canceled
}

func TestRunPageRenders(t *testing.T) {
	ts := runTestServer(t, runNow)
	runStore(t, ts)

	w := ts.get("/runs/r-mid")
	require.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	for _, want := range []string{
		"<title>create cluster dev · sind ui</title>",
		`<div class="crumbs"><a href="/activity">Activity</a> / <span class="mono">r-mid</span></div>`,
		`<span class="pill run">running</span>`,
		"from sind ui",
		`action="/tasks/t-mid/cancel"`,
		`<summary class="btn" aria-label="Stop create cluster dev…">Stop…</summary>`,
		`<b>Stop create cluster dev?</b> sind removes the nodes it has made so far (rollback). The saved config stays.`,
		`data-stop-keep>Keep running</button>`,
		`name="csrf" value="` + ts.csrf + `"`,
		`data-doc-title="▸ nodes 0/3 · sind ui" data-keep-live>`,
		`<span hidden data-gantt="{&#34;origin&#34;:` + fmt.Sprint(runAt(0).UnixMilli()) + `,&#34;last&#34;:`,
		`&#34;title&#34;:&#34;create cluster dev&#34;`,
		`&#34;n&#34;:&#34;nodes&#34;`,
		`<div class="gantt" data-g="gantt">`,
		"/events?f=rail&amp;f=run-command&amp;f=run-facts&amp;f=run-head&amp;f=run-outcome&amp;f=run-summary&amp;f=tasks&amp;f=tasks-menu&amp;id=r-mid&amp;nav=activity&amp;run=r-mid",
		`/css/run.css`, `/js/run.js`, `/js/gantt.js`,
	} {
		assert.True(t, strings.Contains(body, want), "the page lacks %s", want)
	}
	assert.NotContains(t, body, `class="tstrip`, "the strip does not repeat the run on show")
	assert.NotContains(t, body, "style=", "the CSP allows no inline style")
	assert.NotContains(t, body, "<script>", "no inline script")
	assert.NotContains(t, body, "What failed")
	assert.NotContains(t, body, "from a terminal, so sind ui cannot stop it")

	// Equal input, equal HTML: the live stream sends only what changed.
	assert.Equal(t, body, ts.get("/runs/r-mid").Body.String())

	failed := ts.get("/runs/r-failed").Body.String()
	assert.Contains(t, failed, `<section class="panel rout bad" aria-labelledby="rout-t">`)
	assert.NotContains(t, failed, "data-keep-live", "an ended run lets the stream of a hidden tab go")
	assert.Contains(t, failed, `<h2 id="rout-t">create cluster failed</h2>`)
	assert.Contains(t, failed, `worker-[1-2] ran out of the 5m wait · sind rolled back · nothing is left`)
	assert.Contains(t, failed, `<b class="mono">worker-[1-2]</b>`)
	assert.Contains(t, failed, `<p class="rout-say"><span data-word="munge">munge</span> on worker-[1-2] did not start in time. Without munge, the nodes cannot talk to slurmctld.</p>`)
	assert.Contains(t, failed, `<b>Why this often happens</b>`)
	assert.Contains(t, failed, `<a class="btn" href="/doctor">Check the host in Doctor</a>`)
	assert.Contains(t, failed, `<button type="button" class="btn" data-pg-copy-text="setting up nodes: node worker-1: timed out; last probe error: probe munge: munge not ready">Copy the error</button>`)
	assert.Contains(t, failed, `Try again with a 10m wait, at the top, opens New cluster, rebuilt from the event log.`)
	assert.Contains(t, failed, `<span class="pill bad">failed</span>`)
	assert.NotContains(t, failed, "from a terminal, so sind ui cannot stop it", "an ended run has nothing to stop")
	// From a terminal: the command of its title, to copy with a note on
	// its flags, and New cluster rebuilt from the run.
	assert.Contains(t, failed, `<div class="cmdlabel">What the event log names</div><div class="cmd"><code>sind create cluster</code>`)
	assert.Contains(t, failed, `<p class="hint">Its flags and config are not in the log.</p>`)
	assert.Contains(t, failed, `data-pg-copy-text="# The event log keeps no flags of this command; add them, such as --config FILE.`+"\n"+`sind create cluster" aria-label="Copy sind create cluster with a note on its flags">Copy with a note</button>`)
	assert.Contains(t, failed, `<a class="btn primary" href="/clusters/new?from=r-failed">Try again with a 10m wait…</a>`)
	assert.NotContains(t, failed, `aria-label="Copy sind create cluster">Copy</button>`, "a command from the log is copied with its note only")

	canceled := ts.get("/runs/r-canceled").Body.String()
	assert.Contains(t, canceled, `<section class="panel rout warn" aria-labelledby="rout-t">`)
	assert.NotContains(t, canceled, "Copy the error", "a stopped run has no error to copy")
	assert.Contains(t, canceled, `<span class="pill warn">stopped</span>`)

	ok := ts.get("/runs/r-ok").Body.String()
	assert.NotContains(t, ok, "rout-fail")
	assert.Contains(t, ok, `&#34;state&#34;:&#34;ok&#34;`)
	assert.Contains(t, ok, "Show progress", "the dock holds the cards of the other runs")
}

func TestRunPageOffersToTryAgain(t *testing.T) {
	ts := runTestServer(t, runNow)
	runStore(t, ts)
	end := runAt(60)
	ts.st.AddTask(store.Task{
		ID: "t-failed", Action: "create-cluster", Cluster: "dev", Realm: "sind", Trace: "trace-failed",
		Display:    "sind create cluster --config /c/dev.yaml",
		Form:       map[string][]string{"realm": {"sind"}, "name": {"dev"}},
		ConfigPath: "/c/dev.yaml", Config: "name: dev\nrealm: sind\n",
		Start: runAt(0), End: &end, Status: store.TaskFailed,
	})
	body := ts.get("/runs/r-failed").Body.String()
	head := runFragment(t, ts, runNow, "run-head", "id", "r-failed")
	for _, want := range []string{
		`<div class="cmdlabel">Command</div><div class="cmd"><code>sind create cluster --config /c/dev.yaml</code><button type="button" data-pg-copy aria-label="Copy sind create cluster --config /c/dev.yaml">Copy</button></div>`,
		`<details class="runcfg"><summary>Config used</summary><div class="runcfg-path mono">/c/dev.yaml</div><pre class="mono">name: dev` + "\n" + `realm: sind` + "\n" + `</pre></details>`,
		// Back, the dialog with a longer wait, as nodes ran out of
		// theirs, and Try again, in that order.
		`<div class="actions"><a class="btn" href="/clusters">Open Clusters</a><a class="btn primary" href="/clusters/new?task=t-failed&amp;wait=10m">Try again with a 10m wait…</a><form class="inline" method="post" action="/tasks/t-failed/retry"`,
		`<button type="submit" class="btn">Try again</button>`,
	} {
		assert.Contains(t, body, want)
	}
	assert.NotContains(t, body, "style=", "the CSP allows no inline style")

	// Clear ended hides the command, and the run page keeps all of it.
	require.Equal(t, http.StatusNoContent, ts.post("/tasks/clear", "").Code)
	assert.Equal(t, head, runFragment(t, ts, runNow, "run-head", "id", "r-failed"))
}

func TestRunPageTerminalNote(t *testing.T) {
	ts := runTestServer(t, runNow)
	run := runFixtureAs(t, "create-ok.jsonl", 59, "r-term", "trace-term")
	ts.st.SetRuns([]store.Run{run})
	body := ts.get("/runs/r-term").Body.String()
	assert.Contains(t, body, "This run was started from a terminal, so sind ui cannot stop it. Press Ctrl-C in that terminal to stop it.")
	assert.NotContains(t, body, "/cancel")
	assert.Contains(t, body, "from a terminal")
}

func TestRunPageNotFound(t *testing.T) {
	ts := runTestServer(t, runNow)
	w := ts.get("/runs/nope")
	assert.Equal(t, http.StatusNotFound, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "sind ui shows no run nope.")
	assert.Contains(t, body, "sind ui keeps the newest 200 runs of the activity log, which Activity lists; the log can hold older ones.")
	assert.Contains(t, body, `<a class="btn primary" href="/activity">Activity</a>`)
	assert.NotContains(t, body, "may have been deleted")
	// A task of that id is the closest match.
	ts.st.AddTask(store.Task{ID: "t 1", Display: "sind create cluster dev", Start: runAt(0), Status: store.TaskRunning})
	body = ts.get("/runs/t%201").Body.String()
	assert.Contains(t, body, `<a class="btn primary" href="/tasks/t%201">Task t 1</a>`)
}

func TestRunPageTitleOfARunWithoutTitle(t *testing.T) {
	ts := runTestServer(t, runNow)
	ts.st.SetRuns([]store.Run{{ID: "bare"}})
	w := ts.get("/runs/bare")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "<title>Run bare · sind ui</title>")
	// Nothing in it breaks the page: no spans, no clock.
	assert.Contains(t, w.Body.String(), `data-gantt="{&#34;origin&#34;:0,&#34;last&#34;:0,&#34;state&#34;:&#34;running&#34;,&#34;title&#34;:&#34;&#34;,&#34;spans&#34;:[{`)
}

func TestRunFragmentsOfAGoneRun(t *testing.T) {
	ts := runTestServer(t, runNow)
	for _, name := range runFragments {
		html := runFragment(t, ts, runNow, name, "id", "gone")
		if name == "run-head" {
			assert.Contains(t, html, "This run is gone", name)
			continue
		}
		assert.Empty(t, html, name)
	}
}

func TestRunFragmentsOfAnEmptyRun(t *testing.T) {
	// Partial logs: a run with a command and nothing else, and one with
	// spans of an unknown parent, must render.
	ts := runTestServer(t, runNow)
	ts.st.SetRuns([]store.Run{
		{ID: "r1", Title: "x", Root: store.Span{Kind: "command"}},
		{ID: "r2", Title: "y", Root: runSp("command", "y", runKids(runSp("target", "orphan", runStartedAt(1))))},
	})
	for _, id := range []string{"r1", "r2"} {
		for _, name := range runFragments {
			runFragment(t, ts, runNow, name, "id", id)
		}
		assert.Equal(t, http.StatusOK, ts.get("/runs/"+id).Code)
	}
}

func TestRunStreamSendsWhatChanged(t *testing.T) {
	ts := runTestServer(t, runNow)
	mid, _, _, _ := runStore(t, ts)
	c := ts.connect("f=run-summary&f=run-head&f=tasks&id=r-mid&run=r-mid")

	// A change of another run does not touch the run page; the dock hides
	// this run, and it is the dock only that other runs change.
	other := runFixtureAs(t, "create-ok.jsonl", 59, "r-other", "trace-other")
	ts.st.SetRuns([]store.Run{mid, other}, "r-other")
	e := c.next()
	assert.Equal(t, "tasks", e.name)
	assert.Contains(t, e.data, "terminal")
	c.quiet(60 * time.Millisecond)

	// The run grew: its parts change.
	grown := runFixtureAs(t, "create-ok.jsonl", 70, "r-mid", "trace-mid")
	ts.st.SetRuns([]store.Run{grown, other}, "r-mid")
	got := map[string]string{}
	for len(got) < 1 {
		e = c.next()
		got[e.name] = e.data
	}
	assert.Contains(t, got["run-summary"], "nodes 1/3")
	c.cancel()
	c.waitServed()
}

// TestRunFragmentsOfEveryPrefix renders every part of the progress display
// for the run after each line of each recording, as a viewer who opens the
// page at any moment sees it: no error. A sample of the prefixes, every
// fourth one and the whole recording, it also renders at the run's start
// and an hour after it, and each twice, for the same HTML: rendering all
// of them so took a third of the package's time under the race detector.
// The recordings run in parallel, each on a server of its own.
func TestRunFragmentsOfEveryPrefix(t *testing.T) {
	for _, file := range []string{"create-ok.jsonl", "create-failed.jsonl", "create-canceled.jsonl", "interleaved.jsonl"} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()
			ts := runTestServer(t, runNow)
			data := runFixture(t, file, -1)
			require.NotEmpty(t, data, file)
			lines := strings.Count(runReadFixture(t, file), "\n") + 1
			for n := 1; n <= lines; n += 3 {
				runs := runFixture(t, file, n)
				ts.st.SetRuns(runs)
				id := fmt.Sprint(file, n)
				ts.st.AddTask(store.Task{ID: id, Trace: "other", Status: store.TaskRunning, Start: runAt(0)})
				sampled := n%12 == 1 || n+3 > lines
				times := []time.Time{runAt(30)}
				if sampled {
					times = []time.Time{runAt(0), runAt(30), runAt(3600)}
				}
				for _, run := range runs {
					for _, now := range times {
						for _, name := range runFragments {
							first := runFragment(t, ts, now, name, "id", run.ID)
							if sampled {
								assert.Equal(t, first, runFragment(t, ts, now, name, "id", run.ID), "%s after %d lines", name, n)
							}
						}
					}
				}
				runFragment(t, ts, runAt(30), "run-list")
				runFragment(t, ts, runAt(30), "tasks")
				ts.st.UpdateTask(id, func(t *store.Task) { t.End, t.Status = runPtr(runAt(1)), store.TaskOK })
			}
		})
	}
}
