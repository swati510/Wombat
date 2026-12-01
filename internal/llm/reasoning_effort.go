package llm

import (
	"regexp"
	"strconv"
	"strings"
)

// reasoningEffort maps a level to the OpenAI reasoning_effort value. An empty
// level means "use the provider default", which sends nothing.
func reasoningEffort(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "off", "none", "minimal":
		return "minimal"
	case "low":
		return "low"
	case "medium", "default":
		return "medium"
	case "high", "max":
		return "high"
	}
	return ""
}

// thinkingBudget maps a level to an Anthropic thinking budget and the
// max_tokens to send with it. The API requires a budget of at least 1,024
// tokens that is smaller than max_tokens, so the output limit is raised to
// leave the requested answer room on top of the thinking. "off" and an empty
// level send no thinking block at all.
func thinkingBudget(level string, maxTokens int) (budget, total int, ok bool) {
	if maxTokens <= 0 {
		maxTokens = 4096
	}
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "low":
		budget = 2048
	case "medium", "default":
		budget = 8192
	case "high", "max":
		budget = 24576
	default:
		return 0, maxTokens, false
	}
	return budget, budget + maxTokens, true
}

// applyThinking adds the reasoning settings for an Anthropic messages request.
// Claude models from version 4.6 on (and the Fable and Mythos families)
// reject a fixed thinking budget: they think adaptively and take an effort
// level instead. Older Claude models and other models served over this
// protocol keep the budget form. An empty level leaves the model default.
func applyThinking(body map[string]any, provider, model, level string, maxTokens int) {
	level = strings.ToLower(strings.TrimSpace(level))
	if level == "" {
		return
	}
	if allowed, known := catalogueReasoning(provider, model); known && !allowed {
		return
	}
	if adaptiveThinkingModel(model) {
		effort := ""
		switch level {
		case "off", "none", "minimal", "low":
			// Current models cannot switch thinking off; the lowest effort is
			// the closest match.
			effort = "low"
		case "medium", "default":
			effort = "medium"
		case "high", "max":
			effort = "high"
		default:
			return
		}
		if level != "off" && level != "none" && level != "minimal" {
			body["thinking"] = map[string]any{"type": "adaptive"}
		}
		body["output_config"] = map[string]any{"effort": effort}
		return
	}
	budget, total, ok := thinkingBudget(level, maxTokens)
	if !ok {
		return
	}
	// Stay within the model's output limit when the catalogue knows it,
	// keeping at least 1,024 tokens of answer room; drop thinking rather than
	// send a request the API would reject.
	if info, known := catalogueLookup(provider, model); known && info.Output > 0 && total > info.Output {
		total = info.Output
		if budget > total-1024 {
			budget = total - 1024
		}
		if budget < 1024 {
			return
		}
	}
	body["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
	body["max_tokens"] = total
}

// bareClaudeID strips gateway and cloud prefixes such as "anthropic/",
// "anthropic." or "us.anthropic." so the version can be read.
func bareClaudeID(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(m, '/'); i >= 0 {
		m = m[i+1:]
	}
	if i := strings.Index(m, "claude-"); i > 0 && m[i-1] == '.' {
		m = m[i:]
	}
	return m
}

var claudeVersion = regexp.MustCompile(`^claude-(opus|sonnet|haiku|fable|mythos)-(\d+)(?:[.-](\d{1,2}))?(?:[-@.]|$)`)

// adaptiveThinkingModel reports whether a model takes adaptive thinking and
// an effort level rather than a thinking budget. It accepts both the
// Anthropic spelling (claude-sonnet-5-5) and the dotted one gateways use
// (claude-sonnet-5.5). Dated ids such as claude-sonnet-4-5-20250929 read as
// 4.5; old ids that put the version first (claude-3-5-sonnet) are older.
func adaptiveThinkingModel(model string) bool {
	m := claudeVersion.FindStringSubmatch(bareClaudeID(model))
	if m == nil {
		return false
	}
	if m[1] == "fable" || m[1] == "mythos" {
		return true
	}
	major, _ := strconv.Atoi(m[2])
	minor := 0
	if m[3] != "" {
		minor, _ = strconv.Atoi(m[3])
	}
	return major > 4 || (major == 4 && minor >= 6)
}
