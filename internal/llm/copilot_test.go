package llm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const copilotModelsJSON = `{"data":[
 {"id":"claude-sonnet-5.5","model_picker_enabled":true,"supported_endpoints":["/v1/messages","/chat/completions"],"capabilities":{"type":"chat"}},
 {"id":"gpt-6-luna","model_picker_enabled":true,"supported_endpoints":["/responses","ws:/responses"],"capabilities":{"type":"chat"}},
 {"id":"gemini-3.8-flash","model_picker_enabled":true,"supported_endpoints":["/chat/completions"],"capabilities":{"type":"chat"}},
 {"id":"gpt-4o","model_picker_enabled":false,"capabilities":{"type":"chat"}},
 {"id":"text-embedding-3-small","model_picker_enabled":false,"capabilities":{"type":"embeddings"}}
]}`

func copilotServer(t *testing.T, models *int32, hit func(*http.Request)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			atomic.AddInt32(models, 1)
			io.WriteString(w, copilotModelsJSON)
			return
		}
		hit(r)
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/v1/messages":
			io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		case "/responses":
			io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
		default:
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}
	}))
}

func TestCopilotRoutesByListedEndpoints(t *testing.T) {
	var models int32
	var gotPath, gotAuth, gotAPIKey, gotIntegration, gotInitiator string
	srv := copilotServer(t, &models, func(r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotAPIKey = r.Header.Get("x-api-key")
		gotIntegration = r.Header.Get("Copilot-Integration-Id")
		gotInitiator = r.Header.Get("X-Initiator")
	})
	defer srv.Close()

	p := newCopilot("copilot", srv.URL, "gho_test")
	cases := map[string]string{
		"claude-sonnet-5.5": "/v1/messages",
		"gpt-6-luna":        "/responses",
		"gemini-3.8-flash":  "/chat/completions",
	}
	for model, want := range cases {
		res, err := p.Chat(context.Background(), Request{Model: model, MaxTokens: 64, Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		if err != nil {
			t.Fatalf("%s: %v", model, err)
		}
		if res.Content != "ok" {
			t.Errorf("%s: content = %q", model, res.Content)
		}
		if gotPath != want {
			t.Errorf("%s: path = %s, want %s", model, gotPath, want)
		}
		if gotAuth != "Bearer gho_test" {
			t.Errorf("%s: Authorization = %q", model, gotAuth)
		}
		if gotAPIKey != "" {
			t.Errorf("%s: x-api-key leaked: %q", model, gotAPIKey)
		}
		if gotIntegration == "" {
			t.Errorf("%s: missing Copilot-Integration-Id", model)
		}
		if gotInitiator != "user" {
			t.Errorf("%s: X-Initiator = %q, want user", model, gotInitiator)
		}
	}
	if n := atomic.LoadInt32(&models); n != 1 {
		t.Errorf("/models fetched %d times, want 1", n)
	}

	_, err := p.Chat(context.Background(), Request{Model: "gemini-3.8-flash", Messages: []Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Name: "x", Arguments: "{}"}}},
		{Role: "tool", ToolCallID: "1", Content: "done"},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotInitiator != "agent" {
		t.Errorf("tool-result turn X-Initiator = %q, want agent", gotInitiator)
	}
}

func TestCopilotListModelsFiltersPicker(t *testing.T) {
	var models int32
	srv := copilotServer(t, &models, func(*http.Request) {})
	defer srv.Close()
	got, err := newCopilot("copilot", srv.URL, "k").ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "claude-sonnet-5.5,gemini-3.8-flash,gpt-6-luna" {
		t.Errorf("models = %v", got)
	}
}

func TestClassifyCopilotModelFallback(t *testing.T) {
	cases := map[string]string{
		"claude-opus-5.5":  "messages",
		"gpt-6.2-sol":      "responses",
		"grok-4.7":         "responses",
		"gpt-4o":           "openai",
		"gemini-4-neon":    "openai",
		"kimi-k3":          "openai",
		"unknown-model-01": "openai",
	}
	for model, want := range cases {
		if got := classifyCopilotModel(model); got != want {
			t.Errorf("classify(%s) = %s, want %s", model, got, want)
		}
	}
}

// TestCopilotLive hits the real Copilot API. It runs only with
// WOMBAT_COPILOT_LIVE=1 and a token in COPILOT_GITHUB_TOKEN.
func TestCopilotLive(t *testing.T) {
	key := os.Getenv("COPILOT_GITHUB_TOKEN")
	if os.Getenv("WOMBAT_COPILOT_LIVE") == "" || key == "" {
		t.Skip("set WOMBAT_COPILOT_LIVE=1 and COPILOT_GITHUB_TOKEN to run")
	}
	p := newCopilot("copilot", "", key)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	models, err := p.ListModels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d models", len(models))
	for _, m := range strings.Split(envOr("WOMBAT_COPILOT_LIVE_MODELS", "claude-haiku-4.5,gpt-6-luna,gemini-3.8-flash"), ",") {
		res, err := p.Chat(ctx, Request{Model: m, MaxTokens: 512, Messages: []Message{{Role: "user", Content: "Reply with the single word: pong"}}}, nil)
		if err != nil {
			t.Errorf("%s (%s): %v", m, p.protocolFor(ctx, m), err)
			continue
		}
		t.Logf("%s via %s: %q in=%d out=%d", m, p.protocolFor(ctx, m), strings.TrimSpace(res.Content), res.Usage.In, res.Usage.Out)
		if !strings.Contains(strings.ToLower(res.Content), "pong") {
			t.Errorf("%s: unexpected reply %q", m, res.Content)
		}
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
