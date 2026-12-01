package llm

import (
	"encoding/json"
	"testing"

	"github.com/ramsterr/Wombat/internal/modelinfo"
)

func TestTrimStaleReasoning(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: "first"},
		{Role: "assistant", Content: "a1", Reasoning: "thought one", ReasoningItems: []json.RawMessage{json.RawMessage(`{"a":1}`)}},
		{Role: "user", Content: "second"},
		{Role: "assistant", Content: "a2", Reasoning: "thought two", ReasoningItems: []json.RawMessage{json.RawMessage(`{"b":2}`)}},
	}
	trimmed := TrimStaleReasoning(msgs)
	if trimmed[1].Reasoning != "" || trimmed[1].ReasoningItems != nil {
		t.Error("older reasoning should be dropped")
	}
	if trimmed[3].Reasoning != "thought two" || len(trimmed[3].ReasoningItems) != 1 {
		t.Error("the newest reasoning must be kept")
	}
	// the original messages are untouched: the session keeps the full text
	if msgs[1].Reasoning != "thought one" {
		t.Error("the source messages were modified")
	}
}

func TestTrimStaleReasoningWithoutAssistant(t *testing.T) {
	msgs := []Message{{Role: "user", Content: "hi"}}
	trimmed := TrimStaleReasoning(msgs)
	if len(trimmed) != 1 || trimmed[0].Content != "hi" {
		t.Errorf("trimmed = %+v", trimmed)
	}
}

func TestReasoningEffort(t *testing.T) {
	cases := map[string]string{
		"":        "",
		"off":     "minimal",
		"none":    "minimal",
		"low":     "low",
		"medium":  "medium",
		"default": "medium",
		"high":    "high",
		"bogus":   "",
	}
	for in, want := range cases {
		if got := reasoningEffort(in); got != want {
			t.Errorf("reasoningEffort(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestThinkingBudget(t *testing.T) {
	for _, level := range []string{"", "off", "none"} {
		if _, _, ok := thinkingBudget(level, 4096); ok {
			t.Errorf("%q must not send a thinking block", level)
		}
	}
	for _, level := range []string{"low", "medium", "high"} {
		budget, total, ok := thinkingBudget(level, 8192)
		if !ok || budget < 1024 || budget >= total || total-budget != 8192 {
			t.Errorf("%s: budget=%d max_tokens=%d ok=%v; need 1024 <= budget < max_tokens with the answer room kept", level, budget, total, ok)
		}
	}
	low, _, _ := thinkingBudget("low", 8192)
	high, _, _ := thinkingBudget("high", 8192)
	if low >= high {
		t.Error("higher levels must think more")
	}
}

func TestAdaptiveThinkingModel(t *testing.T) {
	cases := map[string]bool{
		"claude-sonnet-5-5":                      true,
		"claude-sonnet-5.5":                      true,
		"claude-opus-5-5":                        true,
		"claude-haiku-5-5":                       true,
		"claude-opus-4-6":                        true,
		"claude-sonnet-4.6":                      true,
		"claude-opus-5":                          true,
		"claude-fable-5-2":                       true,
		"claude-haiku-4-5":                       false,
		"claude-haiku-4.5":                       false,
		"claude-sonnet-4-5-20250929":             false,
		"claude-3-5-sonnet-20241022":             false,
		"claude-opus-4":                          false,
		"minimax-m3":                             false,
		"anthropic/claude-opus-4.6":              true,
		"anthropic.claude-sonnet-4-6":            true,
		"us.anthropic.claude-opus-4-7-v1:0":      true,
		"openrouter/anthropic/claude-3-5-sonnet": false,
	}
	for model, want := range cases {
		if got := adaptiveThinkingModel(model); got != want {
			t.Errorf("%s: adaptive = %v, want %v", model, got, want)
		}
	}
}

func TestApplyThinking(t *testing.T) {
	body := map[string]any{"max_tokens": 8192}
	applyThinking(body, "test", "claude-sonnet-5.5", "low", 8192)
	if body["thinking"].(map[string]any)["type"] != "adaptive" || body["output_config"].(map[string]any)["effort"] != "low" {
		t.Fatalf("current model: %v", body)
	}
	if _, ok := body["thinking"].(map[string]any)["budget_tokens"]; ok {
		t.Fatal("current models reject budget_tokens")
	}

	body = map[string]any{"max_tokens": 8192}
	applyThinking(body, "test", "claude-opus-5-5", "off", 8192)
	if _, ok := body["thinking"]; ok || body["output_config"].(map[string]any)["effort"] != "low" {
		t.Fatalf("off on a current model must lower effort, not send thinking: %v", body)
	}

	body = map[string]any{"max_tokens": 8192}
	applyThinking(body, "test", "claude-haiku-4-5", "medium", 8192)
	th := body["thinking"].(map[string]any)
	if th["type"] != "enabled" || th["budget_tokens"].(int) >= body["max_tokens"].(int) {
		t.Fatalf("older model needs a budget below max_tokens: %v", body)
	}

	body = map[string]any{}
	applyThinking(body, "test", "claude-sonnet-5.5", "", 8192)
	if len(body) != 0 {
		t.Fatalf("no level must send nothing: %v", body)
	}
}

func TestApplyThinkingStaysWithinOutputLimit(t *testing.T) {
	lookup := func(provider, model string) (modelinfo.Info, bool) {
		return modelinfo.Info{Output: 32000, Reasoning: true}, true
	}
	old := catalogueLookup
	catalogueLookup = lookup
	t.Cleanup(func() { catalogueLookup = old })

	body := map[string]any{}
	applyThinking(body, "anthropic", "claude-opus-4-1", "high", 8192)
	th := body["thinking"].(map[string]any)
	total := body["max_tokens"].(int)
	if total > 32000 || th["budget_tokens"].(int) >= total || th["budget_tokens"].(int) < 1024 {
		t.Fatalf("budget %v / max_tokens %d must fit the 32,000 output limit", th["budget_tokens"], total)
	}

	body = map[string]any{}
	applyThinking(body, "opencode", "claude-opus-4-1", "low", 32000)
	if th, ok := body["thinking"].(map[string]any); ok && body["max_tokens"].(int) > 32000 {
		t.Fatalf("over the limit: %v %v", th, body["max_tokens"])
	}
}
