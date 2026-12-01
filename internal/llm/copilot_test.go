package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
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

// fakeCopilot plays both GitHub (token exchange, user info) and the Copilot
// API. A GitHub token starting "ghu_" is a Copilot-app token and exchanges for
// "tid_<n>"; any other token is refused by the exchange and used directly.
type fakeCopilot struct {
	srv *httptest.Server

	mu         sync.Mutex
	exchanges  int
	models     int
	unauthOnce bool
	modelsDown bool
	last       *http.Request
	paths      []string
}

func newFakeCopilot(t *testing.T) *fakeCopilot {
	t.Helper()
	f := &fakeCopilot{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCopilot) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	auth := r.Header.Get("Authorization")
	switch r.URL.Path {
	case "/copilot_internal/v2/token":
		if !strings.HasPrefix(auth, "token ghu_") {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"message":"Resource not accessible by integration"}`)
			return
		}
		f.exchanges++
		json.NewEncoder(w).Encode(map[string]any{
			"token":      "tid_" + string(rune('0'+f.exchanges)),
			"expires_at": time.Now().Add(30 * time.Minute).Unix(),
			"refresh_in": 1500,
			"endpoints":  map[string]string{"api": f.srv.URL},
		})
		return
	case "/copilot_internal/user":
		if auth == "token bad" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"message":"Bad credentials"}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"endpoints": map[string]string{"api": f.srv.URL}})
		return
	case "/models":
		f.models++
		if f.modelsDown {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, copilotModelsJSON)
		return
	}
	f.last = r.Clone(context.Background())
	f.paths = append(f.paths, r.URL.Path)
	if f.unauthOnce {
		f.unauthOnce = false
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"token expired"}`)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	switch r.URL.Path {
	case "/v1/messages":
		io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	case "/responses":
		io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	default:
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}
}

func (f *fakeCopilot) provider(key, base string) *copilot {
	c := newCopilot("copilot", base, "", key)
	c.githubAPI = f.srv.URL
	return c
}

func (f *fakeCopilot) lastHeader(k string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.last == nil {
		return ""
	}
	return f.last.Header.Get(k)
}

func userMsg() []Message { return []Message{{Role: "user", Content: "hi"}} }

func TestCopilotRoutesByListedEndpoints(t *testing.T) {
	f := newFakeCopilot(t)
	p := f.provider("gho_cli", "")
	cases := map[string]string{
		"claude-sonnet-5.5": "/v1/messages",
		"gpt-6-luna":        "/responses",
		"gemini-3.8-flash":  "/chat/completions",
	}
	for model, want := range cases {
		res, err := p.Chat(context.Background(), Request{Model: model, MaxTokens: 64, Messages: userMsg()}, nil)
		if err != nil {
			t.Fatalf("%s: %v", model, err)
		}
		if res.Content != "ok" {
			t.Errorf("%s: content = %q", model, res.Content)
		}
		if got := f.paths[len(f.paths)-1]; got != want {
			t.Errorf("%s: path = %s, want %s", model, got, want)
		}
		if got := f.lastHeader("Authorization"); got != "Bearer gho_cli" {
			t.Errorf("%s: Authorization = %q (a non-app token is used directly)", model, got)
		}
		if got := f.lastHeader("x-api-key"); got != "" {
			t.Errorf("%s: x-api-key leaked: %q", model, got)
		}
		if f.lastHeader("Copilot-Integration-Id") == "" {
			t.Errorf("%s: missing Copilot-Integration-Id", model)
		}
		if got := f.lastHeader("X-Initiator"); got != "user" {
			t.Errorf("%s: X-Initiator = %q, want user", model, got)
		}
	}
	if f.models != 1 {
		t.Errorf("/models fetched %d times, want 1", f.models)
	}

	_, err := p.Chat(context.Background(), Request{Model: "gemini-3.8-flash", Messages: []Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "1", Name: "x", Arguments: "{}"}}},
		{Role: "tool", ToolCallID: "1", Content: "done"},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.lastHeader("X-Initiator"); got != "agent" {
		t.Errorf("tool-result turn X-Initiator = %q, want agent", got)
	}
}

func TestCopilotExchangesAppTokenAndRefreshesOn401(t *testing.T) {
	f := newFakeCopilot(t)
	p := f.provider("ghu_editor", "")
	if _, err := p.Chat(context.Background(), Request{Model: "claude-sonnet-5.5", Messages: userMsg()}, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.lastHeader("Authorization"); got != "Bearer tid_1" {
		t.Fatalf("Authorization = %q, want the exchanged Copilot token", got)
	}
	// The gateway revokes the token early: Chat refreshes once and retries.
	f.mu.Lock()
	f.unauthOnce = true
	f.mu.Unlock()
	resets := 0
	res, err := p.Chat(context.Background(), Request{Model: "claude-sonnet-5.5", Messages: userMsg(), OnReset: func() { resets++ }}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != "ok" || f.exchanges != 2 || resets != 1 {
		t.Errorf("content=%q exchanges=%d resets=%d, want ok/2/1", res.Content, f.exchanges, resets)
	}
	if got := f.lastHeader("Authorization"); got != "Bearer tid_2" {
		t.Errorf("Authorization after refresh = %q", got)
	}
}

func TestCopilotSessionCachedUntilRefresh(t *testing.T) {
	f := newFakeCopilot(t)
	p := f.provider("ghu_editor", "")
	for i := 0; i < 3; i++ {
		if _, err := p.session(context.Background(), false); err != nil {
			t.Fatal(err)
		}
	}
	if f.exchanges != 1 {
		t.Errorf("exchanges = %d, want 1", f.exchanges)
	}
	p.sess.refresh = time.Now().Add(-time.Second)
	if _, err := p.session(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if f.exchanges != 2 {
		t.Errorf("exchanges after expiry = %d, want 2", f.exchanges)
	}
}

func TestCopilotErrors(t *testing.T) {
	f := newFakeCopilot(t)
	_, err := f.provider("", "").Chat(context.Background(), Request{Model: "gpt-6-luna", Messages: userMsg()}, nil)
	if err == nil || !strings.Contains(err.Error(), "wombat login copilot") {
		t.Errorf("no token: err = %v, want a login hint", err)
	}
	_, err = f.provider("bad", "").Chat(context.Background(), Request{Model: "gpt-6-luna", Messages: userMsg()}, nil)
	if err == nil || !strings.Contains(err.Error(), "wombat login copilot") {
		t.Errorf("bad token: err = %v, want a login hint", err)
	}
}

func TestCopilotBaseURLOverride(t *testing.T) {
	f := newFakeCopilot(t)
	other := newFakeCopilot(t)
	p := f.provider("ghu_editor", other.srv.URL+"/")
	if _, err := p.Chat(context.Background(), Request{Model: "gemini-3.8-flash", Messages: userMsg()}, nil); err != nil {
		t.Fatal(err)
	}
	if len(other.paths) != 1 || len(f.paths) != 0 {
		t.Errorf("override not honoured: override hits=%v account hits=%v", other.paths, f.paths)
	}
	if newCopilot("c", CopilotBase, "", "k").override != "" {
		t.Error("the default base must not pin the API host")
	}
}

func TestCopilotFailedModelsLookupNotRepeated(t *testing.T) {
	f := newFakeCopilot(t)
	f.modelsDown = true
	p := f.provider("gho_cli", "")
	for i := 0; i < 3; i++ {
		if _, err := p.Chat(context.Background(), Request{Model: "claude-sonnet-5.5", Messages: userMsg()}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if f.models != 1 {
		t.Errorf("/models tried %d times while down, want 1", f.models)
	}
	if got := f.paths[len(f.paths)-1]; got != "/v1/messages" {
		t.Errorf("fallback route = %s, want /v1/messages", got)
	}
	// After the retry window the listing is tried again and used once it is back.
	f.mu.Lock()
	f.modelsDown = false
	f.mu.Unlock()
	p.mu.Lock()
	p.modelsTried = time.Now().Add(-copilotModelsRetry)
	p.mu.Unlock()
	if _, err := p.Chat(context.Background(), Request{Model: "gemini-3.8-flash", Messages: userMsg()}, nil); err != nil {
		t.Fatal(err)
	}
	if f.models != 2 || !p.loaded {
		t.Errorf("models=%d loaded=%v after retry window, want 2/true", f.models, p.loaded)
	}
}

func TestCopilotWarmSharedWithFirstRequest(t *testing.T) {
	f := newFakeCopilot(t)
	p := f.provider("ghu_editor", "")
	done := make(chan struct{})
	go func() { p.warm(); close(done) }()
	if _, err := p.Chat(context.Background(), Request{Model: "gpt-6-luna", Messages: userMsg()}, nil); err != nil {
		t.Fatal(err)
	}
	<-done
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.exchanges != 1 || f.models != 1 {
		t.Errorf("exchanges=%d models=%d, want 1/1 (warm-up and first request share the work)", f.exchanges, f.models)
	}
	if got := f.paths[len(f.paths)-1]; got != "/responses" {
		t.Errorf("route = %s, want /responses from the listing", got)
	}
}

func TestCopilotListModelsFiltersPicker(t *testing.T) {
	f := newFakeCopilot(t)
	got, err := f.provider("gho_cli", "").ListModels(context.Background())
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

func TestGitHubHosts(t *testing.T) {
	if GitHubAPIBase("") != "https://api.github.com" || GitHubWebBase("") != "https://github.com" {
		t.Error("github.com defaults")
	}
	if got := GitHubAPIBase("https://Acme.ghe.com/"); got != "https://api.acme.ghe.com" {
		t.Errorf("ghe.com api = %s", got)
	}
}

func TestCopilotDeviceLogin(t *testing.T) {
	var polls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("client_id") != CopilotClientID {
			t.Errorf("client_id = %q", r.Form.Get("client_id"))
		}
		switch r.URL.Path {
		case "/login/device/code":
			io.WriteString(w, `{"device_code":"dev","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","expires_in":60,"interval":5}`)
		case "/login/oauth/access_token":
			if r.Form.Get("device_code") != "dev" {
				t.Errorf("device_code = %q", r.Form.Get("device_code"))
			}
			if atomic.AddInt32(&polls, 1) < 2 {
				io.WriteString(w, `{"error":"authorization_pending"}`)
				return
			}
			io.WriteString(w, `{"access_token":"ghu_new","token_type":"bearer"}`)
		}
	}))
	defer srv.Close()
	oldBase, oldFloor := githubWebBaseFor, copilotPollFloor
	githubWebBaseFor = func(string) string { return srv.URL }
	copilotPollFloor = time.Millisecond
	defer func() { githubWebBaseFor, copilotPollFloor = oldBase, oldFloor }()

	dc, err := StartCopilotLogin(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if dc.UserCode != "ABCD-1234" {
		t.Errorf("user code = %q", dc.UserCode)
	}
	dc.Interval = 0 // poll at the floor instead of GitHub's 5 s
	token, err := FinishCopilotLogin(context.Background(), "", dc)
	if err != nil {
		t.Fatal(err)
	}
	if token != "ghu_new" || atomic.LoadInt32(&polls) != 2 {
		t.Errorf("token=%q polls=%d", token, polls)
	}
}

// TestCopilotLive hits the real Copilot API. It runs only with
// WOMBAT_COPILOT_LIVE=1 and a token in COPILOT_GITHUB_TOKEN.
func TestCopilotLive(t *testing.T) {
	key := os.Getenv("COPILOT_GITHUB_TOKEN")
	if os.Getenv("WOMBAT_COPILOT_LIVE") == "" || key == "" {
		t.Skip("set WOMBAT_COPILOT_LIVE=1 and COPILOT_GITHUB_TOKEN to run")
	}
	p := newCopilot("copilot", "", "", key)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	models, err := p.ListModels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d models via %s", len(models), p.sess.base)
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
