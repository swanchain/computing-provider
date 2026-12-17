package computing

import (
	"errors"
	"regexp"
	"strings"
	"sync"
)

// Reasoning parameters arrive in more spellings than any one backend accepts.
//
//   - reasoning_effort: OpenAI clients often default to "medium", and a
//     llama.cpp chat template answers any level it does not define with a 400
//     ("reasoning_effort \"medium\" is not supported by the chat template,
//     supported levels: low, high, xhigh"). The node learns the levels from
//     that answer, retries once with the nearest one, and maps every later
//     request for the same backend and model before sending it.
//     SGLang and vLLM refuse such a level with a validation error listing
//     the allowed values, which is read the same way. A level with no
//     nearest one ("auto", "default", "") is dropped so the server default
//     applies; "off" and "disabled" mean "none".
//   - reasoning: {"enabled": false} (OpenRouter's spelling) is ignored by
//     llama.cpp, vLLM and SGLang, so the model thinks at length anyway. For
//     those backends it becomes chat_template_kwargs.enable_thinking=false,
//     and reasoning.effort becomes reasoning_effort.
//   - On llama.cpp, thinking turned off with enable_thinking=false also gets
//     reasoning_effort "none" when it carries no effort of its own. A server
//     started with a default effort (--reasoning-effort low) otherwise
//     renders both, and Qwen4's template refuses the pair as "Conflicting
//     thinking settings" with a 500.
//
// A field the client set itself is never overwritten.

// effortOrder ranks reasoning_effort levels from least to most thinking.
var effortOrder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

func effortRank(level string) int {
	for i, l := range effortOrder {
		if l == level {
			return i
		}
	}
	return -1
}

// nearestEffort picks the supported level closest to want: the lowest
// supported level at or above it, else the highest supported level. So with
// low/high/xhigh, minimal→low, medium→high and max→xhigh. A level outside
// effortOrder ("auto", "default") has no nearest one.
func nearestEffort(want string, supported []string) (string, bool) {
	if len(supported) == 0 {
		return "", false
	}
	for _, s := range supported {
		if s == want {
			return want, true
		}
	}
	r := effortRank(want)
	if r < 0 {
		return "", false
	}
	best, bestRank := "", -1
	highest, highestRank := "", -1
	for _, s := range supported {
		sr := effortRank(s)
		if sr < 0 {
			continue
		}
		if sr >= r && (bestRank < 0 || sr < bestRank) {
			best, bestRank = s, sr
		}
		if sr > highestRank {
			highest, highestRank = s, sr
		}
	}
	if best != "" {
		return best, true
	}
	if highest != "" {
		return highest, true
	}
	return "", false
}

var unsupportedEffortRe = regexp.MustCompile(`reasoning_effort "([^"]*)" is not supported by the chat template, supported levels: ([A-Za-z0-9_, ]+)`)

// literalEffortRe matches the request validation error of OpenAI-compatible
// Python servers (SGLang, vLLM): a pydantic literal_error located at
// ('body', 'reasoning_effort', "literal['none','minimal',...]").
var literalEffortRe = regexp.MustCompile(`'reasoning_effort',\s*\\*"literal\[([^\]]*)\]`)

// unsupportedEffortLevels reads the levels a backend offered out of its
// rejection of a reasoning_effort, or nil when err is not that rejection.
func unsupportedEffortLevels(err error) []string {
	var mse *ModelServerError
	if !errors.As(err, &mse) || mse.StatusCode != 400 {
		return nil
	}
	var list string
	for _, text := range []string{mse.Message, string(mse.Body)} {
		if m := unsupportedEffortRe.FindStringSubmatch(text); m != nil {
			list = m[2]
			break
		}
		if m := literalEffortRe.FindStringSubmatch(text); m != nil {
			list = m[1]
			break
		}
	}
	var levels []string
	for _, l := range strings.Split(list, ",") {
		if l = strings.Trim(strings.TrimSpace(l), `'"\`); l != "" {
			levels = append(levels, l)
		}
	}
	return levels
}

// effortLevelCache remembers, per backend endpoint and model, the levels its
// chat template accepts, so only the first unsupported request pays a retry.
type effortLevelCache struct {
	mu     sync.Mutex
	levels map[string][]string
}

func (c *effortLevelCache) get(endpoint, model string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.levels[endpoint+"\x00"+model]
}

func (c *effortLevelCache) set(endpoint, model string, levels []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.levels == nil {
		c.levels = make(map[string][]string)
	}
	c.levels[endpoint+"\x00"+model] = levels
}

var reasoningEffortLevels effortLevelCache

// reasoningBackend is what a model's backend understands of the reasoning
// fields. chatTemplate: it renders the chat template itself and so takes
// chat_template_kwargs (sending that to a hosted API or a proxy could be
// refused as an unknown parameter). effortNone: it takes reasoning_effort
// "none" even though its rejection of other levels does not list it, as
// llama.cpp does.
type reasoningBackend struct {
	chatTemplate bool
	effortNone   bool
}

func reasoningBackendOf(m ModelMapping) reasoningBackend {
	switch detectEngineName(m) {
	case "llama.cpp":
		return reasoningBackend{chatTemplate: true, effortNone: true}
	case "vllm", "sglang":
		return reasoningBackend{chatTemplate: true}
	}
	return reasoningBackend{}
}

// adaptReasoning rewrites the reasoning fields of a chat request in place and
// reports whether it changed anything. supported is the backend's known
// reasoning_effort levels, nil when not yet learned.
func adaptReasoning(req map[string]interface{}, b reasoningBackend, supported []string) bool {
	changed := false
	if b.chatTemplate {
		if r, ok := req["reasoning"].(map[string]interface{}); ok {
			effort, _ := r["effort"].(string)
			if enabled, ok := r["enabled"].(bool); (ok && !enabled) || effort == "none" {
				kw, _ := req["chat_template_kwargs"].(map[string]interface{})
				if kw == nil {
					kw = map[string]interface{}{}
				}
				if _, set := kw["enable_thinking"]; !set {
					kw["enable_thinking"] = false
					req["chat_template_kwargs"] = kw
					changed = true
				}
			} else if effort != "" {
				if _, set := req["reasoning_effort"]; !set {
					req["reasoning_effort"] = effort
					changed = true
				}
			}
		}
	}
	if b.chatTemplate {
		// Some clients put a Responses-API reasoning object in
		// reasoning_effort ({"effort":"low","summary":"auto"}). Every
		// OpenAI-compatible server wants a string there and answers 400.
		switch v := req["reasoning_effort"].(type) {
		case map[string]interface{}:
			if e, ok := v["effort"].(string); ok {
				req["reasoning_effort"] = e
			} else if enabled, ok := v["enabled"].(bool); ok && !enabled {
				req["reasoning_effort"] = "none"
			} else {
				delete(req, "reasoning_effort")
			}
			changed = true
		case bool:
			delete(req, "reasoning_effort")
			changed = true
		}
		// A number is left alone: SGLang accepts a float effort.
	}
	if b.chatTemplate && moveThinkingParts(req) {
		changed = true
	}
	if b.effortNone {
		if kw, ok := req["chat_template_kwargs"].(map[string]interface{}); ok && kw["enable_thinking"] == false {
			if _, set := req["reasoning_effort"]; !set {
				req["reasoning_effort"] = "none"
				changed = true
			}
		}
	}
	if want, ok := req["reasoning_effort"].(string); ok && len(supported) > 0 {
		// Spellings no backend lists: case, and "off" for thinking disabled.
		norm := strings.ToLower(strings.TrimSpace(want))
		switch norm {
		case "off", "disabled", "disable", "false":
			norm = "none"
		}
		set := func(v string) {
			if v != want {
				req["reasoning_effort"] = v
				changed = true
			}
		}
		switch {
		case norm == "none" && (b.effortNone || containsString(supported, "none")):
			// llama.cpp accepts "none" although its list of levels leaves it out.
			set("none")
		case norm == "none":
			// No level means "off"; mapping to the lowest would turn
			// thinking on. Leave the choice to the template's default.
			delete(req, "reasoning_effort")
			changed = true
		case containsString(supported, norm):
			set(norm)
		default:
			if got, ok := nearestEffort(norm, supported); ok {
				set(got)
			} else {
				// "auto", "default", "": no level to map to, so the server's
				// own default applies rather than a 400.
				delete(req, "reasoning_effort")
				changed = true
			}
		}
	}
	return changed
}

// remapRejectedEffort handles a backend's rejection of a reasoning_effort:
// it records the levels the backend offered and maps req's effort to the
// nearest one. True means req changed and is worth sending once more.
func remapRejectedEffort(err error, endpoint, model string, req map[string]interface{}) bool {
	levels := unsupportedEffortLevels(err)
	if levels == nil {
		return false
	}
	reasoningEffortLevels.set(endpoint, model, levels)
	return adaptReasoning(req, reasoningBackend{}, levels)
}

// isThinkingPart reports whether a message content part carries the model's
// earlier reasoning: Anthropic's {"type":"thinking"} and
// {"type":"redacted_thinking"} blocks, also seen without their type.
func isThinkingPart(p map[string]interface{}) bool {
	switch p["type"] {
	case "thinking", "redacted_thinking", "reasoning":
		return true
	case nil:
		_, t := p["thinking"]
		_, r := p["redacted_thinking"]
		return t || r
	}
	return false
}

// moveThinkingParts takes thinking blocks out of assistant message content,
// which SGLang and vLLM refuse with a 400 (they accept only text there). The
// visible reasoning goes to reasoning_content, which those servers accept and
// the chat template may render, unless the message already has one; redacted
// blocks carry nothing readable and are dropped. Reports whether it changed
// anything.
func moveThinkingParts(req map[string]interface{}) bool {
	msgs, _ := req["messages"].([]interface{})
	changed := false
	for _, mi := range msgs {
		m, ok := mi.(map[string]interface{})
		if !ok || m["role"] != "assistant" {
			continue
		}
		parts, ok := m["content"].([]interface{})
		if !ok {
			continue
		}
		var kept []interface{}
		var thoughts []string
		for _, pi := range parts {
			p, ok := pi.(map[string]interface{})
			if !ok || !isThinkingPart(p) {
				kept = append(kept, pi)
				continue
			}
			if t, ok := p["thinking"].(string); ok && t != "" {
				thoughts = append(thoughts, t)
			} else if t, ok := p["text"].(string); ok && t != "" && p["type"] == "reasoning" {
				thoughts = append(thoughts, t)
			}
		}
		if len(kept) == len(parts) {
			continue
		}
		changed = true
		if len(kept) == 0 {
			m["content"] = ""
		} else {
			m["content"] = kept
		}
		if _, set := m["reasoning_content"]; !set && len(thoughts) > 0 {
			m["reasoning_content"] = strings.Join(thoughts, "\n\n")
		}
	}
	return changed
}
