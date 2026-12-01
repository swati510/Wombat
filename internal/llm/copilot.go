package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// copilot talks to the GitHub Copilot API with a GitHub OAuth token (the one
// `gh auth token` prints, or a fine-grained token with Copilot access). The
// gateway serves each model on its own protocol: Anthropic messages for
// Claude, the Responses API for GPT and Grok, chat completions for the rest.
// The /models listing names each model's endpoints, so routing follows it and
// only guesses by model family when the listing is unavailable.
type copilot struct {
	name string
	base string
	key  string
	http *http.Client

	mu        sync.Mutex
	endpoints map[string][]string
	loaded    bool
}

// CopilotBase is the Copilot API root. Business and Enterprise seats may be
// served from a different host; set base_url to override it.
const CopilotBase = "https://api.githubcopilot.com"

func newCopilot(name, base, key string) *copilot {
	if strings.TrimSpace(base) == "" {
		base = CopilotBase
	}
	return &copilot{
		name:      name,
		base:      strings.TrimRight(base, "/"),
		key:       key,
		http:      &http.Client{Timeout: 30 * time.Second},
		endpoints: map[string][]string{},
	}
}

func (c *copilot) Name() string { return c.name }

type copilotModel struct {
	ID                 string   `json:"id"`
	ModelPickerEnabled bool     `json:"model_picker_enabled"`
	SupportedEndpoints []string `json:"supported_endpoints"`
	Capabilities       struct {
		Type string `json:"type"`
	} `json:"capabilities"`
}

func (c *copilot) fetchModels(ctx context.Context) ([]copilotModel, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/models", nil)
	if err != nil {
		return nil, err
	}
	c.headers(false)(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError(c.name, resp)
	}
	var out struct {
		Data []copilotModel `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	c.mu.Lock()
	for _, m := range out.Data {
		c.endpoints[strings.ToLower(m.ID)] = m.SupportedEndpoints
	}
	c.loaded = true
	c.mu.Unlock()
	return out.Data, nil
}

// protocolFor picks the adapter for a model from the endpoints the gateway
// lists for it, preferring the model's native protocol.
func (c *copilot) protocolFor(ctx context.Context, model string) string {
	c.mu.Lock()
	loaded := c.loaded
	c.mu.Unlock()
	if !loaded {
		mctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, _ = c.fetchModels(mctx)
		cancel()
	}
	c.mu.Lock()
	eps, ok := c.endpoints[strings.ToLower(strings.TrimSpace(model))]
	c.mu.Unlock()
	if ok && len(eps) > 0 {
		return copilotProtocolFromEndpoints(eps)
	}
	return classifyCopilotModel(model)
}

func copilotProtocolFromEndpoints(eps []string) string {
	has := map[string]bool{}
	for _, e := range eps {
		has[e] = true
	}
	switch {
	case has["/v1/messages"]:
		return "messages"
	case has["/responses"]:
		return "responses"
	default:
		return "openai"
	}
}

// classifyCopilotModel is the fallback when /models is unreachable or does
// not list the model.
func classifyCopilotModel(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(m, "claude-"):
		return "messages"
	case strings.HasPrefix(m, "gpt-4"), strings.HasPrefix(m, "gpt-3"):
		return "openai"
	case strings.HasPrefix(m, "gpt-"), strings.HasPrefix(m, "grok"), strings.HasPrefix(m, "o1"),
		strings.HasPrefix(m, "o3"), strings.HasPrefix(m, "o4"):
		return "responses"
	default:
		return "openai"
	}
}

// headers sets Copilot auth and the integration headers the gateway requires.
// X-Initiator marks whether the request was started by the user or by the
// agent continuing its own turn (tool results), which Copilot bills
// differently.
func (c *copilot) headers(agentTurn bool) func(*http.Request) {
	return func(r *http.Request) {
		r.Header.Del("x-api-key")
		if c.key != "" {
			r.Header.Set("Authorization", "Bearer "+c.key)
		}
		r.Header.Set("User-Agent", UserAgent)
		r.Header.Set("Editor-Version", UserAgent)
		r.Header.Set("Copilot-Integration-Id", "vscode-chat")
		r.Header.Set("Openai-Intent", "conversation-agent")
		if agentTurn {
			r.Header.Set("X-Initiator", "agent")
		} else {
			r.Header.Set("X-Initiator", "user")
		}
	}
}

func copilotAgentTurn(msgs []Message) bool {
	if len(msgs) == 0 {
		return false
	}
	return msgs[len(msgs)-1].Role != "user"
}

func (c *copilot) member(protocol string, agentTurn bool) Provider {
	hdrs := c.headers(agentTurn)
	switch protocol {
	case "messages":
		p := newAnthropic(c.name, c.base, c.key)
		p.prepare = hdrs
		return p
	case "responses":
		p := newResponses(c.name, c.base, c.key)
		p.prepare = hdrs
		return p
	default:
		p := newOpenAI(c.name, c.base, c.key, 0)
		p.prepare = hdrs
		return p
	}
}

func (c *copilot) Chat(ctx context.Context, req Request, onDelta func(string)) (*Result, error) {
	protocol := c.protocolFor(ctx, req.Model)
	return c.member(protocol, copilotAgentTurn(req.Messages)).Chat(ctx, req, onDelta)
}

// ListModels returns the chat models Copilot offers in its model picker.
func (c *copilot) ListModels(ctx context.Context) ([]string, error) {
	all, err := c.fetchModels(ctx)
	if err != nil {
		return nil, err
	}
	var models []string
	for _, m := range all {
		if m.Capabilities.Type != "chat" || !m.ModelPickerEnabled || len(m.SupportedEndpoints) == 0 {
			continue
		}
		models = append(models, m.ID)
	}
	sort.Strings(models)
	return models, nil
}
