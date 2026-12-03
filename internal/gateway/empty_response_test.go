package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myrouter/myrouter/internal/guard"
	"github.com/myrouter/myrouter/internal/logx"
	"github.com/myrouter/myrouter/internal/model"
	"github.com/myrouter/myrouter/internal/provider"
	"github.com/myrouter/myrouter/internal/secret"
	"github.com/myrouter/myrouter/internal/store"
)

// TestEmptyStreamFallsBackToNextTarget is a regression test for the
// "HTTP 200 but no answer" failure mode.
//
// A reasoning model can end its turn inside the reasoning block: upstream
// answers 200 with a stream that carries reasoning deltas and then ends
// without a single content chunk. The client used to receive that empty turn
// and the agent harness kept retrying without progress. The gateway must now
// treat it as a failed target and fall back to the next model in the chain.
func TestEmptyStreamFallsBackToNextTarget(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "empty.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	var emptyHits, goodHits int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"reasoner"},{"id":"answerer"}]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "reasoner") {
			emptyHits++
			// Reasoning-only stream: 200 OK, no content chunk at all.
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking...\"}}]}\n\n")
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(30 * time.Millisecond)
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			if fl != nil {
				fl.Flush()
			}
			return
		}
		goodHits++
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"real answer\"}}]}\n\n")
		if fl != nil {
			fl.Flush()
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
	}))
	t.Cleanup(upstream.Close)

	box, _ := secret.New("test-key")
	registry := provider.NewRegistry(nil)
	engine := guard.New(db, &testGuardLog{})
	g := New(Options{DB: db, Registry: registry, Box: box, Guard: engine,
		Identity: guard.NewIdentity(nil), Log: logx.New(logx.LevelError), Version: "test"})

	now := store.Now()
	p := &model.Provider{ID: "ps", Name: "P", Type: "openai-compatible", BaseURL: upstream.URL, Enabled: true, CreatedAt: now}
	if err := db.CreateProvider(p); err != nil {
		t.Fatal(err)
	}
	ct, n, _ := box.Encrypt("k")
	_ = db.SaveCredential(p.ID, ct, n, 1, "k")
	reasonerID, _ := db.UpsertModel(&model.Model{ProviderID: p.ID, ModelID: "reasoner", DisplayName: "R", Available: true})
	answererID, _ := db.UpsertModel(&model.Model{ProviderID: p.ID, ModelID: "answerer", DisplayName: "A", Available: true})

	route := &model.Route{Alias: "empty-test", Enabled: true, Strategy: "priority", Retry: 0, TimeoutMS: 5000,
		FallbackOn: "rate_limit,timeout,upstream_5xx,network,billing,empty_response"}
	route.Targets = []model.RouteTarget{
		{ModelID: reasonerID, Role: "primary"},
		{ModelID: answererID, Role: "fallback"},
	}
	if err := db.SaveRoute(route); err != nil {
		t.Fatal(err)
	}
	key := &model.APIKey{ID: "ks", Name: "k", Prefix: "mr-sk-s", Hash: store.HashToken("empty-secret"), Enabled: true, CreatedAt: now}
	if err := db.CreateAPIKey(key); err != nil {
		t.Fatal(err)
	}

	prep := &PreparedRequest{
		RequestID: "req-empty",
		Input:     &ChatInput{Model: "empty-test", Stream: true, Messages: []provider.ChatMessage{provider.NewTextMessage("user", "hi")}},
		Route:     route,
		APIKey:    &model.APIKey{ID: "ks", Enabled: true},
		IP:        "1.2.3.4", EstTokens: 10, Started: time.Now(),
	}
	out, err := g.execute(context.Background(), prep)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if out.Err != nil {
		t.Fatalf("unexpected error: %v (category %s)", out.Err, out.Err.Category)
	}
	if out.Model == nil || out.Model.ModelID != "answerer" {
		t.Fatalf("expected fallback to answerer, got %+v", out.Model)
	}
	if emptyHits == 0 {
		t.Fatal("primary was never called")
	}
	if goodHits == 0 {
		t.Fatal("fallback was never called")
	}

	// The fallback stream must still reach the client with its content.
	var got strings.Builder
	for ev := range out.Stream {
		got.WriteString(ev.Delta)
	}
	if !strings.Contains(got.String(), "real answer") {
		t.Fatalf("fallback content missing, got %q", got.String())
	}
}

// TestEmptyResponseFallsBackToNextTarget covers the non-streaming variant:
// upstream answers 200 with an empty message body.
func TestEmptyResponseFallsBackToNextTarget(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "empty2.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"reasoner"},{"id":"answerer"}]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "reasoner") {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"1","model":"reasoner","choices":[{"message":{"role":"assistant","content":"","reasoning_content":"thinking"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"2","model":"answerer","choices":[{"message":{"role":"assistant","content":"real answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`)
	}))
	t.Cleanup(upstream.Close)

	box, _ := secret.New("test-key")
	registry := provider.NewRegistry(nil)
	engine := guard.New(db, &testGuardLog{})
	g := New(Options{DB: db, Registry: registry, Box: box, Guard: engine,
		Identity: guard.NewIdentity(nil), Log: logx.New(logx.LevelError), Version: "test"})

	now := store.Now()
	p := &model.Provider{ID: "ps", Name: "P", Type: "openai-compatible", BaseURL: upstream.URL, Enabled: true, CreatedAt: now}
	if err := db.CreateProvider(p); err != nil {
		t.Fatal(err)
	}
	ct, n, _ := box.Encrypt("k")
	_ = db.SaveCredential(p.ID, ct, n, 1, "k")
	reasonerID, _ := db.UpsertModel(&model.Model{ProviderID: p.ID, ModelID: "reasoner", DisplayName: "R", Available: true})
	answererID, _ := db.UpsertModel(&model.Model{ProviderID: p.ID, ModelID: "answerer", DisplayName: "A", Available: true})

	route := &model.Route{Alias: "empty-json", Enabled: true, Strategy: "priority", Retry: 0, TimeoutMS: 5000,
		FallbackOn: "rate_limit,timeout,upstream_5xx,network,billing,empty_response"}
	route.Targets = []model.RouteTarget{
		{ModelID: reasonerID, Role: "primary"},
		{ModelID: answererID, Role: "fallback"},
	}
	if err := db.SaveRoute(route); err != nil {
		t.Fatal(err)
	}
	key := &model.APIKey{ID: "ks", Name: "k", Prefix: "mr-sk-s", Hash: store.HashToken("empty-json-secret"), Enabled: true, CreatedAt: now}
	if err := db.CreateAPIKey(key); err != nil {
		t.Fatal(err)
	}

	prep := &PreparedRequest{
		RequestID: "req-empty-json",
		Input:     &ChatInput{Model: "empty-json", Stream: false, Messages: []provider.ChatMessage{provider.NewTextMessage("user", "hi")}},
		Route:     route,
		APIKey:    &model.APIKey{ID: "ks", Enabled: true},
		IP:        "1.2.3.4", EstTokens: 10, Started: time.Now(),
	}
	out, err := g.execute(context.Background(), prep)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if out.Err != nil {
		t.Fatalf("unexpected error: %v (category %s)", out.Err, out.Err.Category)
	}
	if out.Model == nil || out.Model.ModelID != "answerer" {
		t.Fatalf("expected fallback to answerer, got %+v", out.Model)
	}
	if out.Response == nil || out.Response.Content != "real answer" {
		t.Fatalf("unexpected fallback content: %+v", out.Response)
	}
}

// TestIsEmptyResponse pins the emptiness rules.
func TestIsEmptyResponse(t *testing.T) {
	cases := []struct {
		name string
		resp *provider.ChatResponse
		want bool
	}{
		{"empty content", &provider.ChatResponse{}, true},
		{"has content", &provider.ChatResponse{Content: "hi"}, false},
		{"has tool calls", &provider.ChatResponse{ToolCalls: json.RawMessage(`[{"id":"1"}]`)}, false},
		{"content filter", &provider.ChatResponse{Finish: "content_filter"}, false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := isEmptyResponse(c.resp); got != c.want {
			t.Fatalf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}
