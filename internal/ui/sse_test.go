// SPDX-License-Identifier: LGPL-3.0-or-later

package ui

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/GSI-HPC/go-clikit/localweb/localwebtest"
	"github.com/GSI-HPC/sind/internal/ui/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sseEvent is one event of a stream, or a comment line.
type sseEvent struct {
	name, data string
}

// sseClient reads a stream of /events from a real server.
type sseClient struct {
	t *testing.T
	// opening is what the stream opened with: an event for each fragment.
	opening []sseEvent
	events  chan sseEvent
	cancel  context.CancelFunc
	// served closes when the server's handler has returned.
	served chan struct{}
}

// connect opens /events?query in the session of ts, on a real HTTP server,
// and reads what the stream opens with: the retry time and an event for
// each fragment.
func (ts *testServer) connect(query string) *sseClient {
	ts.t.Helper()
	served := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.h.ServeHTTP(w, r)
		close(served)
	}))
	ts.t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	ts.t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, "GET", srv.URL+"/events?"+query, nil)
	require.NoError(ts.t, err)
	req.Host = "127.0.0.1:7878"
	req.AddCookie(ts.cookie)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(ts.t, err)
	require.Equal(ts.t, http.StatusOK, resp.StatusCode)
	require.Equal(ts.t, "text/event-stream", resp.Header.Get("Content-Type"))
	c := &sseClient{t: ts.t, events: make(chan sseEvent, 64), cancel: cancel, served: served}
	go func() {
		defer func() { _ = resp.Body.Close() }()
		defer close(c.events)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<20)
		var name string
		var data []string
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, ": "):
				c.events <- sseEvent{name: "comment", data: strings.TrimPrefix(line, ": ")}
			case strings.HasPrefix(line, "retry: "):
				c.events <- sseEvent{name: "retry", data: strings.TrimPrefix(line, "retry: ")}
			case line == "" && name != "":
				c.events <- sseEvent{name, strings.Join(data, "\n")}
				name, data = "", nil
			case strings.HasPrefix(line, "event: "):
				name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				data = append(data, strings.TrimPrefix(line, "data: "))
			}
		}
	}()
	q, err := url.ParseQuery(query)
	require.NoError(ts.t, err)
	require.Equal(ts.t, sseEvent{"retry", "2000"}, c.next())
	var names []string
	for range q["f"] {
		e := c.next()
		names = append(names, e.name)
		c.opening = append(c.opening, e)
	}
	require.ElementsMatch(ts.t, q["f"], names, "the stream opens with every fragment")
	return c
}

// next returns the next event, or fails after a second.
func (c *sseClient) next() sseEvent {
	c.t.Helper()
	select {
	case e, ok := <-c.events:
		require.True(c.t, ok, "the stream ended")
		return e
	case <-time.After(2 * time.Second):
		require.FailNow(c.t, "no event")
		return sseEvent{}
	}
}

// quiet fails when an event arrives within d.
func (c *sseClient) quiet(d time.Duration) {
	c.t.Helper()
	select {
	case e := <-c.events:
		assert.Fail(c.t, "unexpected event", "%s: %s", e.name, e.data)
	case <-time.After(d):
	}
}

// waitServed waits for the handler to return.
func (c *sseClient) waitServed() {
	c.t.Helper()
	select {
	case <-c.served:
	case <-time.After(2 * time.Second):
		require.FailNow(c.t, "the handler did not return")
	}
}

func TestEventsRefusesBadQueries(t *testing.T) {
	ts := newTestServer(t).login()
	var many []string
	for i := range maxFragments + 1 {
		many = append(many, fmt.Sprintf("f=frag%d", i))
	}
	for query, want := range map[string]int{
		"":                      http.StatusBadRequest,
		"f=nope":                http.StatusBadRequest,
		"f=count&f=nope":        http.StatusBadRequest,
		strings.Join(many, "&"): http.StatusBadRequest,
		"f=one-run&id=" + strings.Repeat("a", maxParamLen+1): http.StatusBadRequest,
		"f=count&nav=" + strings.Repeat("a", maxParamLen+1):  http.StatusBadRequest,
		"f=one-run&id=bad":  http.StatusBadRequest,
		"f=one-run&id=nope": http.StatusNotFound,
		"f=one-run&id=boom": http.StatusInternalServerError,
	} {
		assert.Equal(t, want, ts.get("/events?"+query).Code, query)
	}
}

func TestEventsRequestKeepsDeclaredParamsOnly(t *testing.T) {
	ts := newTestServer(t).login()
	r := request("GET", "/events?f=one-run&f=count&f=one-run&id=x&id=y&other=1&q=2&nav=clusters")
	frags, v, err := ts.srv.eventsRequest(r)
	require.NoError(t, err)
	require.Len(t, frags, 2, "a fragment named twice is rendered once")
	assert.Equal(t, "count", frags[0].Name)
	assert.Equal(t, "one-run", frags[1].Name)
	assert.Equal(t, Params{"id": {"x", "y"}}, v.Params)
	assert.Equal(t, "clusters", v.Nav)
}

func TestEventsSendsAChangedFragmentOnly(t *testing.T) {
	ts := newTestServer(t).login()
	c := ts.connect("f=count&f=same&f=runs&f=one-run&id=x")
	assert.Contains(t, c.opening, sseEvent{"count", "tasks=0"})
	c.quiet(80 * time.Millisecond) // then nothing until a change

	// A task changes the count. "same" depends on the topic too, renders
	// the same HTML, and is not sent.
	ts.st.AddTask(store.Task{ID: "t1"})
	assert.Equal(t, sseEvent{"count", "tasks=1"}, c.next())
	c.quiet(80 * time.Millisecond)

	// A run changes: "runs" depends on the prefix, "one-run" on its run.
	ts.st.SetRuns([]store.Run{{ID: "x", Title: "delete cluster dev"}, {ID: "y"}}, "x")
	got := map[string]string{}
	for range 2 {
		e := c.next()
		got[e.name] = e.data
	}
	assert.Equal(t, map[string]string{"runs": "runs=2", "one-run": "run=delete cluster dev"}, got)
	c.quiet(80 * time.Millisecond)

	// Another run changes: "one-run" is not about it, and "runs" is the
	// same HTML as before.
	ts.st.SetRuns([]store.Run{{ID: "x", Title: "delete cluster dev"}, {ID: "z"}}, "z")
	c.quiet(120 * time.Millisecond)
	// A change back to what was sent before sends again, as the browser
	// holds the newer HTML.
	ts.st.SetRuns([]store.Run{{ID: "x", Title: "delete cluster dev"}}, "z")
	assert.Equal(t, sseEvent{"runs", "runs=1"}, c.next())
}

func TestEventsOpenWithAChangeBetweenPageAndStream(t *testing.T) {
	// A change that lands after the page was rendered, before the stream
	// opens, is in what the stream opens with, and is not sent again.
	ts := newTestServer(t).login()
	ts.st.AddTask(store.Task{ID: "early"})
	c := ts.connect("f=count")
	assert.Equal(t, []sseEvent{{"count", "tasks=1"}}, c.opening)
	c.quiet(80 * time.Millisecond)
	ts.st.AddTask(store.Task{ID: "late"})
	assert.Equal(t, sseEvent{"count", "tasks=2"}, c.next())
}

func TestEventsRailFollowsAnyTopicAndNav(t *testing.T) {
	ts := newTestServer(t).login()
	ts.srv.reg.SetNavCount("nodes", func(sn store.Snapshot, _ string, _ time.Time) NavCount {
		return NavCount{Text: fmt.Sprint(len(sn.Runs))}
	})
	c := ts.connect("f=rail&nav=nodes")
	ts.st.SetRuns([]store.Run{{ID: "a"}, {ID: "b"}})
	e := c.next()
	assert.Equal(t, "rail", e.name)
	assert.Regexp(t, `<a class="nav on" href="/nodes" aria-current="page"><svg class="g" aria-hidden="true"><use href="/static/[0-9a-f]{12}/icons.svg#nodes"></use></svg>Nodes<span class="n">2</span></a>`, e.data)
}

func TestEventsKeepAliveAndDisconnect(t *testing.T) {
	ts := newTestServer(t).login()
	ts.srv.keepAlive = 30 * time.Millisecond
	c := ts.connect("f=count")
	assert.Equal(t, sseEvent{"comment", "keep-alive"}, c.next())
	assert.Equal(t, sseEvent{"comment", "keep-alive"}, c.next())
	c.cancel()
	c.waitServed()
}

func TestEventsEndWithTheServer(t *testing.T) {
	ts := newTestServer(t).login()
	c := ts.connect("f=count")
	ts.cancel()
	c.waitServed()
}

func TestEventsSkipAFragmentThatFails(t *testing.T) {
	ts := newTestServer(t).login()
	var logs bytes.Buffer
	ts.srv.log = slog.New(slog.NewTextHandler(&logs, nil))
	c := ts.connect("f=one-run&f=count&id=x")
	// The run goes away: "one-run" cannot render now, "count" goes on.
	ts.st.SetRuns(nil, "x")
	ts.st.AddTask(store.Task{ID: "t"})
	assert.Equal(t, sseEvent{"count", "tasks=1"}, c.next())
	c.quiet(50 * time.Millisecond)
	assert.Contains(t, logs.String(), `fragment=one-run`)
	assert.Contains(t, logs.String(), "not found")
}

func TestLiveEvents(t *testing.T) {
	ts, base := liveServer(t)
	c := localwebtest.Login(t, base, "the-token")
	r := c.Events(t, "/events?f=count&f=same")
	assert.Equal(t, sseEvent{"count", "tasks=0"}, readEvent(t, r))
	assert.Equal(t, sseEvent{"same", "always the same"}, readEvent(t, r))
	assert.Equal(t, "2000", r.Retry)

	ts.st.AddTask(store.Task{ID: "t1"})
	assert.Equal(t, sseEvent{"count", "tasks=1"}, readEvent(t, r))
}

// readEvent returns the next event of r.
func readEvent(t *testing.T, r *localwebtest.Reader) sseEvent {
	t.Helper()
	e, err := r.Next()
	require.NoError(t, err)
	return sseEvent{e.Name, e.Data}
}

// The fragments of a Share load once for each render of the stream, and a
// Load that fails fails them all.
func TestEventsLoadAShareOnce(t *testing.T) {
	ts := newTestServer(t)
	var loads int
	var fail error
	load := func(v *View) error {
		loads++
		v.Data = 7
		return fail
	}
	frags := []Fragment{
		{Name: "count", Topics: []store.Topic{store.TopicTasks}, Load: load, Share: "x"},
		{Name: "runs", Prefixes: []string{"run"}, Load: load, Share: "x"},
		ts.srv.reg.fragments["rail"],
	}
	v := ts.srv.newView(Params{})
	events, err := ts.srv.renderEvents(frags, v, nil)
	require.NoError(t, err)
	require.Len(t, events, 3)
	assert.Equal(t, sseEvent{"count", "tasks=7"}, sseEvent{events[0].Name, events[0].Data})
	assert.Equal(t, 1, loads, "one Load for the two fragments of the Share")

	loads, fail = 0, assert.AnError
	events, err = ts.srv.renderEvents(frags, v, []store.Topic{store.TopicTasks, store.RunTopic("x")})
	require.NoError(t, err)
	require.Len(t, events, 1, "both fail, and the rail goes on")
	assert.Equal(t, "rail", events[0].Name)
	assert.Equal(t, 1, loads)

	_, err = ts.srv.renderEvents(frags, v, nil)
	assert.ErrorIs(t, err, assert.AnError)
}

// The fragments of each page share its Load.
func TestPageFragmentsShareTheirLoad(t *testing.T) {
	for share, frags := range map[string][]Fragment{
		"page-overview": pgOverviewFragments(), "page-clusters": pgPageFragments(pgClustersPage, pgListTopics),
		"pg-cluster": pgClusterFragments(), "pg-node": pgNodeFragments(),
		"dock": {tasksFragment("tasks"), tasksFragment("tasks-menu")},
	} {
		require.NotEmpty(t, frags)
		for _, f := range frags {
			assert.Equal(t, share, f.Share, f.Name)
		}
	}
}

// TestFragmentHTML_SharesLoads checks that the fragments of a page render
// that share a Load run it once, as those of an event do.
func TestFragmentHTML_SharesLoads(t *testing.T) {
	ts := newTestServer(t)
	loads := 0
	for _, name := range []string{"count", "same"} {
		f := ts.srv.reg.fragments[name]
		f.Share = "x"
		f.Load = func(*View) error { loads++; return nil }
		ts.srv.reg.fragments[name] = f
	}
	v := ts.srv.newView(Params{})
	for _, name := range []string{"count", "same", "count"} {
		_, err := ts.srv.fragmentHTML(name, v)
		require.NoError(t, err)
	}
	assert.Equal(t, 1, loads)
	_, err := ts.srv.fragmentHTML("one-run", v)
	require.NoError(t, err, "a fragment of no Share loads on its own")
}
