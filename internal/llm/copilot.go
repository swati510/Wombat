package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// copilot talks to the GitHub Copilot API for any Copilot subscriber. It
// starts from a GitHub OAuth token (from `wombat login copilot`, a Copilot
// editor plugin, the GitHub CLI, or an environment variable) and turns it into
// a session: tokens issued to Copilot apps are exchanged for short-lived
// Copilot tokens and refreshed before they expire; other tokens are sent as
// they are. Either way the API host comes from the account, so Business and
// Enterprise seats reach their own endpoint.
//
// The gateway serves each model on its own protocol: Anthropic messages for
// Claude, the Responses API for GPT and Grok, chat completions for the rest.
// The /models listing names each model's endpoints, so routing follows it and
// only guesses by model family when the listing is unavailable.
type copilot struct {
	name      string
	key       string
	githubAPI string
	override  string
	http      *http.Client

	mu        sync.Mutex
	sess      *copilotSession
	endpoints map[string][]string
	loaded    bool
	// modelsTried is when the /models listing was last tried for routing;
	// modelsInflight is closed when a load in progress finishes.
	modelsTried    time.Time
	modelsInflight chan struct{}
}

// CopilotBase is the shared Copilot API root, used when the account does not
// name its own. Setting base_url to anything else pins every request to it.
const CopilotBase = "https://api.githubcopilot.com"

// copilotModelsRetry is how long routing waits before retrying a failed
// /models listing.
var copilotModelsRetry = 5 * time.Minute

func newCopilot(name, base, host, key string) *copilot {
	override := strings.TrimRight(strings.TrimSpace(base), "/")
	if override == CopilotBase {
		override = ""
	}
	return &copilot{
		name:      name,
		key:       strings.TrimSpace(key),
		githubAPI: GitHubAPIBase(host),
		override:  override,
		http:      &http.Client{Timeout: 30 * time.Second},
		endpoints: map[string][]string{},
	}
}

func (c *copilot) Name() string { return c.name }

// session returns a usable token and API host, exchanging or refreshing the
// Copilot token when needed. force discards the cached session.
func (c *copilot) session(ctx context.Context, force bool) (*copilotSession, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !force && c.sess != nil && time.Now().Before(c.sess.refresh) {
		return c.sess, nil
	}
	if c.key == "" {
		return nil, errors.New(c.name + ": not signed in to GitHub Copilot: run `wombat login copilot`")
	}
	// The exchange only works for Copilot-app tokens; anything else is used
	// directly against the host GitHub assigns the account. Both lookups run
	// at once so a direct token costs one round trip, not two.
	type userAPI struct {
		base string
		code int
		err  error
	}
	userCh := make(chan userAPI, 1)
	uctx, cancelUser := context.WithCancel(ctx)
	defer cancelUser()
	go func() {
		base, code, err := copilotUserAPI(uctx, c.githubAPI, c.key)
		userCh <- userAPI{base, code, err}
	}()
	sess, code, err := exchangeCopilotToken(ctx, c.githubAPI, c.key)
	if err != nil {
		if code == 0 {
			return nil, err
		}
		u := <-userCh
		if u.err != nil && u.code == http.StatusUnauthorized {
			return nil, fmt.Errorf("%s: GitHub rejected the token (http 401): run `wombat login copilot`", c.name)
		}
		sess = &copilotSession{token: c.key, base: u.base, refresh: time.Now().Add(time.Hour)}
	}
	if sess.base == "" {
		sess.base = CopilotBase
	}
	sess.base = strings.TrimRight(sess.base, "/")
	if c.override != "" {
		sess.base = c.override
	}
	c.sess = sess
	return sess, nil
}

func isUnauthorized(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusUnauthorized
}

type copilotModel struct {
	ID                 string   `json:"id"`
	ModelPickerEnabled bool     `json:"model_picker_enabled"`
	SupportedEndpoints []string `json:"supported_endpoints"`
	Capabilities       struct {
		Type string `json:"type"`
	} `json:"capabilities"`
}

func (c *copilot) fetchModels(ctx context.Context) ([]copilotModel, error) {
	all, err := c.fetchModelsOnce(ctx, false)
	if isUnauthorized(err) {
		all, err = c.fetchModelsOnce(ctx, true)
	}
	return all, err
}

func (c *copilot) fetchModelsOnce(ctx context.Context, force bool) ([]copilotModel, error) {
	sess, err := c.session(ctx, force)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sess.base+"/models", nil)
	if err != nil {
		return nil, err
	}
	c.headers(sess.token, false)(req)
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
// lists for it, preferring the model's native protocol, and falls back to the
// model family when the listing is unavailable.
func (c *copilot) protocolFor(ctx context.Context, model string) string {
	c.ensureModels(ctx)
	c.mu.Lock()
	eps, ok := c.endpoints[strings.ToLower(strings.TrimSpace(model))]
	c.mu.Unlock()
	if ok && len(eps) > 0 {
		return copilotProtocolFromEndpoints(eps)
	}
	return classifyCopilotModel(model)
}

// ensureModels loads the /models listing once. A caller arriving while
// another load is in flight (such as warm) waits for it instead of starting
// its own; after a failure the listing is not retried for copilotModelsRetry.
func (c *copilot) ensureModels(ctx context.Context) {
	c.mu.Lock()
	if c.loaded {
		c.mu.Unlock()
		return
	}
	if ch := c.modelsInflight; ch != nil {
		c.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
		}
		return
	}
	if time.Since(c.modelsTried) < copilotModelsRetry {
		c.mu.Unlock()
		return
	}
	c.modelsTried = time.Now()
	ch := make(chan struct{})
	c.modelsInflight = ch
	c.mu.Unlock()

	mctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	_, _ = c.fetchModels(mctx)
	cancel()

	c.mu.Lock()
	c.modelsInflight = nil
	c.mu.Unlock()
	close(ch)
}

// warm signs in and loads the model listing in the background, so the first
// request does not pay for them. llm.New starts it.
func (c *copilot) warm() {
	if c.key == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := c.session(ctx, false); err != nil {
		return
	}
	c.ensureModels(ctx)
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
func (c *copilot) headers(token string, agentTurn bool) func(*http.Request) {
	return func(r *http.Request) {
		r.Header.Del("x-api-key")
		r.Header.Set("Authorization", "Bearer "+token)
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

func (c *copilot) member(sess *copilotSession, protocol string, agentTurn bool) Provider {
	hdrs := c.headers(sess.token, agentTurn)
	switch protocol {
	case "messages":
		p := newAnthropic(c.name, sess.base, sess.token)
		p.prepare = hdrs
		return p
	case "responses":
		p := newResponses(c.name, sess.base, sess.token)
		p.prepare = hdrs
		return p
	default:
		p := newOpenAI(c.name, sess.base, sess.token, 0)
		p.prepare = hdrs
		return p
	}
}

func (c *copilot) Chat(ctx context.Context, req Request, onDelta func(string)) (*Result, error) {
	sess, err := c.session(ctx, false)
	if err != nil {
		return nil, err
	}
	protocol := c.protocolFor(ctx, req.Model)
	agentTurn := copilotAgentTurn(req.Messages)
	res, err := c.member(sess, protocol, agentTurn).Chat(ctx, req, onDelta)
	if isUnauthorized(err) {
		// The Copilot token expired or was revoked early: refresh once.
		if sess, rerr := c.session(ctx, true); rerr == nil {
			if req.OnReset != nil {
				req.OnReset()
			}
			res, err = c.member(sess, protocol, agentTurn).Chat(ctx, req, onDelta)
		}
	}
	return res, err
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
