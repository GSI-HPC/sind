// SPDX-License-Identifier: LGPL-3.0-or-later

package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/GSI-HPC/go-clikit/fanout"
	"github.com/GSI-HPC/go-clikit/progress"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// logRun runs the targets under a Bus whose event log is appended to path,
// in the trace tc.
func logRun(t *testing.T, path string, tc progress.TraceContext, targets ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	log := progress.NewLog(f, progress.LogOptions{Program: "sind"})
	bus := progress.NewBus(progress.BusOptions{Sinks: []progress.Sink{log}, Program: "sind", Trace: tc})
	ctx, span := progress.Start(progress.WithBus(t.Context(), bus), progress.KindCommand, "create cluster")
	_, err = fanout.Map(ctx, targets, fanout.MapOptions[string]{Step: "start the nodes"},
		func(context.Context, string) (struct{}, error) { return struct{}{}, nil })
	require.NoError(t, err)
	span.End(nil)
	bus.Close()
	require.NoError(t, log.Close())
}

func newTrace(t *testing.T) progress.TraceContext {
	t.Helper()
	tc, err := progress.NewTraceContext(rand.Reader)
	require.NoError(t, err)
	return tc
}

func TestFollowToolProgress_OnlyTheCallsTrace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "activity.jsonl")
	mine, other := newTrace(t), newTrace(t)
	// What the log held before the call is not sent.
	logRun(t, path, other, "old1", "old2")

	var mu sync.Mutex
	var got []string
	finish := followToolProgress(t.Context(), path, mine.ID, func(_ context.Context, done, total float64, message string) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, fmt.Sprintf("%v/%v %s", done, total, message))
		return nil
	})
	logRun(t, path, other, "other1")
	logRun(t, path, mine, "n1", "n2", "n3")
	finish()
	finish()

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, got)
	assert.Equal(t, "3/3 start the nodes: 3/3 done", got[len(got)-1])
	for _, g := range got {
		assert.Contains(t, g, "start the nodes", "nothing of the other runs")
	}
}

func TestFollowToolProgress_MissingLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gone", "activity.jsonl")
	finish := followToolProgress(t.Context(), path, newTrace(t).ID, func(context.Context, float64, float64, string) error {
		t.Error("sent progress for a log that is not there")
		return nil
	})
	finish()
}

func TestWithToolProgress_NoToken(t *testing.T) {
	ctx := t.Context()
	got, finish := withToolProgress(ctx, &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "sind_get_nodes"}})
	finish()
	assert.Equal(t, ctx, got, "a call without a token runs as before")

	params := &mcp.CallToolParamsRaw{Name: "sind_get_nodes"}
	params.SetProgressToken("tok")
	got, finish = withToolProgress(ctx, &mcp.CallToolRequest{Params: params})
	finish()
	assert.Equal(t, ctx, got, "so does one that has no session to send on")
}

func TestToolProgressRelay(t *testing.T) {
	var r toolProgressRelay
	params := &mcp.CallToolParamsRaw{Name: "sind_create_cluster"}
	params.SetProgressToken("outer")
	req := &mcp.CallToolRequest{Params: params}
	token, forget := r.add(t.Context(), req)
	other, forgetOther := r.add(t.Context(), req)
	assert.NotEqual(t, token, other)
	defer forgetOther()

	// None of these reach a client: they must be dropped, not panic.
	note := func(token any) *mcp.ProgressNotificationClientRequest {
		return &mcp.ProgressNotificationClientRequest{Params: &mcp.ProgressNotificationParams{ProgressToken: token, Progress: 1}}
	}
	r.handle(t.Context(), note("not mine"))
	r.handle(t.Context(), note(float64(token)))
	r.handle(t.Context(), note(token))
	forget()
	r.handle(t.Context(), note(float64(token)))
	r.handle(t.Context(), note(float64(999)))
}

// TestToolProgressRelay_RequestStream checks that a client without a GET
// stream of its own gets the progress of its call, on the event stream that
// answers the call.
func TestToolProgressRelay_RequestStream(t *testing.T) {
	var relay toolProgressRelay
	server := mcp.NewServer(&mcp.Implementation{Name: "stream"}, nil)
	server.AddTool(&mcp.Tool{Name: "work", InputSchema: map[string]any{"type": "object"}},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			token, forget := relay.add(ctx, req)
			defer forget()
			// The inner server's notification comes with a context of its own.
			relay.handle(context.Background(), &mcp.ProgressNotificationClientRequest{
				Params: &mcp.ProgressNotificationParams{ProgressToken: float64(token), Progress: 1, Message: "half"},
			})
			return &mcp.CallToolResult{}, nil
		})
	srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer srv.Close()

	got := make(chan *mcp.ProgressNotificationParams, 1)
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, n *mcp.ProgressNotificationClientRequest) { got <- n.Params },
	})
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: srv.URL, DisableStandaloneSSE: true}, nil)
	require.NoError(t, err)
	defer func() { _ = session.Close() }()
	params := &mcp.CallToolParams{Name: "work"}
	params.SetProgressToken("mine")
	_, err = session.CallTool(t.Context(), params)
	require.NoError(t, err)
	select {
	case n := <-got:
		assert.Equal(t, "mine", n.ProgressToken)
		assert.Equal(t, "half", n.Message)
	case <-time.After(5 * time.Second):
		t.Fatal("no progress on the stream of the call")
	}
}
