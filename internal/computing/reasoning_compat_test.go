package computing

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestNearestEffort(t *testing.T) {
	levels := []string{"low", "high", "xhigh"}
	for want, exp := range map[string]string{
		"minimal": "low", "low": "low", "medium": "high", "high": "high", "xhigh": "xhigh", "max": "xhigh",
	} {
		got, ok := nearestEffort(want, levels)
		if !ok || got != exp {
			t.Errorf("nearestEffort(%q) = %q, %v; want %q", want, got, ok, exp)
		}
	}
	if _, ok := nearestEffort("medium", nil); ok {
		t.Error("no known levels must leave the effort alone")
	}
}

func TestAdaptReasoningDisableThinking(t *testing.T) {
	req := map[string]interface{}{"reasoning": map[string]interface{}{"enabled": false}}
	if !adaptReasoning(req, reasoningBackend{chatTemplate: true}, nil) {
		t.Fatal("reasoning.enabled=false not mapped")
	}
	kw, _ := req["chat_template_kwargs"].(map[string]interface{})
	if kw["enable_thinking"] != false {
		t.Fatalf("chat_template_kwargs = %v", req["chat_template_kwargs"])
	}

	// Not for a backend without a chat template: the field could be refused.
	req = map[string]interface{}{"reasoning": map[string]interface{}{"enabled": false}}
	if adaptReasoning(req, reasoningBackend{}, nil) || req["chat_template_kwargs"] != nil {
		t.Fatal("chat_template_kwargs added for a non-template backend")
	}

	// A value the client set is kept.
	req = map[string]interface{}{
		"reasoning":            map[string]interface{}{"enabled": false},
		"chat_template_kwargs": map[string]interface{}{"enable_thinking": true},
	}
	adaptReasoning(req, reasoningBackend{chatTemplate: true}, nil)
	if req["chat_template_kwargs"].(map[string]interface{})["enable_thinking"] != true {
		t.Fatal("client's enable_thinking overwritten")
	}
}

func TestAdaptReasoningEffort(t *testing.T) {
	req := map[string]interface{}{"reasoning": map[string]interface{}{"effort": "medium"}}
	adaptReasoning(req, reasoningBackend{chatTemplate: true}, []string{"low", "high", "xhigh"})
	if req["reasoning_effort"] != "high" {
		t.Fatalf("reasoning.effort medium -> %v, want high", req["reasoning_effort"])
	}
	req = map[string]interface{}{"reasoning_effort": "max"}
	adaptReasoning(req, reasoningBackend{}, []string{"low", "high", "xhigh"})
	if req["reasoning_effort"] != "xhigh" {
		t.Fatalf("max -> %v, want xhigh", req["reasoning_effort"])
	}
}

// fakeTemplateBackend answers like llama.cpp: a reasoning_effort outside
// low/high/xhigh is a 400 naming those levels. It records each effort it saw.
func fakeTemplateBackend(t *testing.T) (*httptest.Server, func() []interface{}) {
	var mu sync.Mutex
	var seen []interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]interface{}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		seen = append(seen, req["reasoning_effort"])
		mu.Unlock()
		if e, ok := req["reasoning_effort"].(string); ok && e != "low" && e != "high" && e != "xhigh" {
			w.WriteHeader(400)
			fmt.Fprintf(w, `{"error":{"code":400,"message":"reasoning_effort \"%s\" is not supported by the chat template, supported levels: low, high, xhigh","type":"invalid_request_error"}}`, e)
			return
		}
		if req["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []interface{} { mu.Lock(); defer mu.Unlock(); return append([]interface{}(nil), seen...) }
}

func TestForwardRetriesUnsupportedEffort(t *testing.T) {
	srv, seen := fakeTemplateBackend(t)
	model := "test/forward-effort"
	s := &InferenceService{modelMappings: map[string]ModelMapping{model: {Endpoint: srv.URL, Format: "gguf"}}}

	req := json.RawMessage(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"medium"}`)
	if _, err := s.forwardToDockerModelContext(context.Background(), srv.URL, req, model, "", ""); err != nil {
		t.Fatalf("forward: %v", err)
	}
	if got := seen(); len(got) != 2 || got[0] != "medium" || got[1] != "high" {
		t.Fatalf("efforts sent = %v, want [medium high]", got)
	}
	// Learned: the next request is mapped before it is sent.
	if _, err := s.forwardToDockerModelContext(context.Background(), srv.URL, req, model, "", ""); err != nil {
		t.Fatalf("second forward: %v", err)
	}
	if got := seen(); len(got) != 3 || got[2] != "high" {
		t.Fatalf("efforts sent = %v, want third to be high", got)
	}
}

func TestStreamRetriesUnsupportedEffort(t *testing.T) {
	srv, seen := fakeTemplateBackend(t)
	model := "test/stream-effort"
	s := &InferenceService{modelMappings: map[string]ModelMapping{model: {Endpoint: srv.URL, Format: "gguf"}}}

	req := json.RawMessage(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"minimal"}`)
	var chunks int
	res := s.streamFromDockerModelContext(context.Background(), srv.URL, req, model, "", "", func(chunk []byte, done bool) error {
		chunks++
		return nil
	})
	if res.Error != nil {
		t.Fatalf("stream: %v", res.Error)
	}
	if got := seen(); len(got) != 2 || got[0] != "minimal" || got[1] != "low" {
		t.Fatalf("efforts sent = %v, want [minimal low]", got)
	}
	if chunks == 0 {
		t.Fatal("no chunks forwarded after retry")
	}
}

func TestForwardDoesNotRetryOtherErrors(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":{"message":"context length exceeded","type":"invalid_request_error"}}`)
	}))
	defer srv.Close()
	model := "test/other-400"
	s := &InferenceService{modelMappings: map[string]ModelMapping{model: {Endpoint: srv.URL, Format: "gguf"}}}
	req := json.RawMessage(`{"model":"` + model + `","messages":[],"reasoning_effort":"medium"}`)
	if _, err := s.forwardToDockerModelContext(context.Background(), srv.URL, req, model, "", ""); err == nil {
		t.Fatal("expected error")
	}
	if calls != 1 {
		t.Fatalf("backend called %d times, want 1", calls)
	}
}

func TestAdaptReasoningThinkingOffOnLlamaCpp(t *testing.T) {
	llama := reasoningBackend{chatTemplate: true, effortNone: true}
	levels := []string{"low", "high", "xhigh"}

	// OpenRouter's spelling: both fields, so a server default effort cannot conflict.
	req := map[string]interface{}{"reasoning": map[string]interface{}{"enabled": false}}
	adaptReasoning(req, llama, levels)
	if req["reasoning_effort"] != "none" || req["chat_template_kwargs"].(map[string]interface{})["enable_thinking"] != false {
		t.Fatalf("got %v", req)
	}
	// The client's own enable_thinking=false gets the effort too.
	req = map[string]interface{}{"chat_template_kwargs": map[string]interface{}{"enable_thinking": false}}
	adaptReasoning(req, llama, levels)
	if req["reasoning_effort"] != "none" {
		t.Fatalf("enable_thinking=false without effort -> %v", req["reasoning_effort"])
	}
	// "none" survives learned levels that do not list it.
	req = map[string]interface{}{"reasoning_effort": "none"}
	adaptReasoning(req, llama, levels)
	if req["reasoning_effort"] != "none" {
		t.Fatalf("none remapped to %v", req["reasoning_effort"])
	}
	// An effort the client chose is kept.
	req = map[string]interface{}{"reasoning_effort": "high", "chat_template_kwargs": map[string]interface{}{"enable_thinking": false}}
	adaptReasoning(req, llama, levels)
	if req["reasoning_effort"] != "high" {
		t.Fatalf("client effort overwritten: %v", req["reasoning_effort"])
	}
	// Elsewhere an unsupported "none" is dropped, never turned into "low".
	req = map[string]interface{}{"reasoning_effort": "none"}
	adaptReasoning(req, reasoningBackend{}, levels)
	if _, set := req["reasoning_effort"]; set {
		t.Fatalf("unsupported none kept as %v", req["reasoning_effort"])
	}
	// vLLM/SGLang get enable_thinking but not the llama.cpp-only "none".
	req = map[string]interface{}{"reasoning": map[string]interface{}{"enabled": false}}
	adaptReasoning(req, reasoningBackend{chatTemplate: true}, nil)
	if _, set := req["reasoning_effort"]; set {
		t.Fatal("reasoning_effort none sent to a non-llama.cpp backend")
	}
}

func TestNearestEffortUnranked(t *testing.T) {
	if got, ok := nearestEffort("auto", []string{"low", "high"}); ok {
		t.Fatalf("auto mapped to %q", got)
	}
}

// sglangEffortError is SGLang's answer to reasoning_effort "auto".
const sglangEffortError = `{"object":"error","message":"2 validation errors:\n  {'type': 'literal_error', 'loc': ('body', 'reasoning_effort', \"literal['none','minimal','low','medium','high','xhigh','ultra','max']\"), 'msg': \"Input should be 'none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'ultra' or 'max'\", 'input': 'auto'}\n  {'type': 'float_parsing', 'loc': ('body', 'reasoning_effort', 'constrained-float'), 'msg': 'Input should be a valid number', 'input': 'auto'}","type":"Bad Request","param":null,"code":400}`

func TestUnsupportedEffortLevelsSGLang(t *testing.T) {
	levels := unsupportedEffortLevels(parseModelServerError(400, []byte(sglangEffortError)))
	want := []string{"none", "minimal", "low", "medium", "high", "xhigh", "ultra", "max"}
	if fmt.Sprint(levels) != fmt.Sprint(want) {
		t.Fatalf("levels = %v, want %v", levels, want)
	}
}

func TestParseModelServerErrorFlatFormat(t *testing.T) {
	mse := parseModelServerError(400, []byte(sglangEffortError))
	if !strings.HasPrefix(mse.Message, "2 validation errors") || len(mse.Message) <= 200 {
		t.Fatalf("message not taken whole from the SGLang error: %q", mse.Message)
	}
}

func TestAdaptReasoningNormalises(t *testing.T) {
	sg := []string{"none", "minimal", "low", "medium", "high", "xhigh", "ultra", "max"}
	for in, exp := range map[string]interface{}{"High": "high", " LOW ": "low", "off": "none", "Disabled": "none", "auto": nil, "default": nil, "": nil} {
		req := map[string]interface{}{"reasoning_effort": in}
		adaptReasoning(req, reasoningBackend{chatTemplate: true}, sg)
		got, set := req["reasoning_effort"]
		if exp == nil && set {
			t.Errorf("%q kept as %v, want dropped", in, got)
		}
		if exp != nil && got != exp {
			t.Errorf("%q -> %v, want %v", in, got, exp)
		}
	}
}

// fakeSGLang refuses any reasoning_effort outside its literal list the way
// SGLang does, and records what it was sent.
func TestStreamRetriesSGLangValidationError(t *testing.T) {
	var mu sync.Mutex
	var seen []interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		e, has := req["reasoning_effort"]
		if has {
			seen = append(seen, e)
		} else {
			seen = append(seen, "<unset>")
		}
		mu.Unlock()
		if s, ok := e.(string); ok && !containsString([]string{"none", "minimal", "low", "medium", "high", "xhigh", "ultra", "max"}, s) {
			w.WriteHeader(400)
			fmt.Fprint(w, sglangEffortError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	model := "test/sglang-effort"
	s := &InferenceService{modelMappings: map[string]ModelMapping{model: {Endpoint: srv.URL, Container: "x-sglang"}}}
	req := json.RawMessage(`{"model":"` + model + `","messages":[],"reasoning_effort":"auto"}`)
	res := s.streamFromDockerModelContext(context.Background(), srv.URL, req, model, "", "", func([]byte, bool) error { return nil })
	if res.Error != nil {
		t.Fatalf("stream: %v", res.Error)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "auto" || seen[1] != "<unset>" {
		t.Fatalf("sent %v, want [auto <unset>]", seen)
	}
}

func TestAdaptReasoningObjectEffort(t *testing.T) {
	sg := []string{"none", "minimal", "low", "medium", "high", "xhigh", "ultra", "max"}
	sglang := reasoningBackend{chatTemplate: true}
	cases := []struct {
		in   interface{}
		want interface{} // nil: field removed
	}{
		{map[string]interface{}{"effort": "low", "summary": "auto"}, "low"},
		{map[string]interface{}{"effort": "None"}, "none"},
		{map[string]interface{}{"summary": "auto"}, nil},
		{map[string]interface{}{"enabled": false}, "none"},
		{true, nil},
	}
	for _, c := range cases {
		req := map[string]interface{}{"reasoning_effort": c.in}
		if !adaptReasoning(req, sglang, sg) {
			t.Errorf("%v: not changed", c.in)
		}
		got, present := req["reasoning_effort"]
		if c.want == nil {
			if present {
				t.Errorf("%v: got %v, want removed", c.in, got)
			}
		} else if got != c.want {
			t.Errorf("%v: got %v, want %v", c.in, got, c.want)
		}
	}
	// SGLang also accepts a float effort, so a number is passed through.
	req0 := map[string]interface{}{"reasoning_effort": 0.5}
	if adaptReasoning(req0, sglang, nil) || req0["reasoning_effort"] != 0.5 {
		t.Errorf("number changed: %v", req0["reasoning_effort"])
	}
	// Without known levels the object is still unwrapped.
	req := map[string]interface{}{"reasoning_effort": map[string]interface{}{"effort": "high"}}
	adaptReasoning(req, sglang, nil)
	if req["reasoning_effort"] != "high" {
		t.Errorf("unwrapped without levels: got %v", req["reasoning_effort"])
	}
	// A backend whose template the node does not render for is left alone.
	req = map[string]interface{}{"reasoning_effort": map[string]interface{}{"effort": "high"}}
	if adaptReasoning(req, reasoningBackend{}, nil) {
		t.Error("changed a request for a backend it does not adapt")
	}
}

func TestMoveThinkingParts(t *testing.T) {
	req := map[string]interface{}{"messages": []interface{}{
		map[string]interface{}{"role": "user", "content": []interface{}{
			map[string]interface{}{"type": "text", "text": "q"},
		}},
		map[string]interface{}{"role": "assistant", "content": []interface{}{
			map[string]interface{}{"thinking": "first"},
			map[string]interface{}{"type": "redacted_thinking", "data": "xx"},
			map[string]interface{}{"type": "thinking", "thinking": "second"},
			map[string]interface{}{"type": "text", "text": "answer"},
		}},
		map[string]interface{}{"role": "assistant", "content": []interface{}{
			map[string]interface{}{"type": "thinking", "thinking": "only"},
		}, "tool_calls": []interface{}{}},
		map[string]interface{}{"role": "assistant", "content": "plain"},
	}}
	if !adaptReasoning(req, reasoningBackend{chatTemplate: true}, nil) {
		t.Fatal("not changed")
	}
	msgs := req["messages"].([]interface{})
	if n := len(msgs[0].(map[string]interface{})["content"].([]interface{})); n != 1 {
		t.Errorf("user content touched: %d parts", n)
	}
	a := msgs[1].(map[string]interface{})
	if parts := a["content"].([]interface{}); len(parts) != 1 || parts[0].(map[string]interface{})["text"] != "answer" {
		t.Errorf("assistant content = %v", a["content"])
	}
	if a["reasoning_content"] != "first\n\nsecond" {
		t.Errorf("reasoning_content = %q", a["reasoning_content"])
	}
	b := msgs[2].(map[string]interface{})
	if b["content"] != "" || b["reasoning_content"] != "only" {
		t.Errorf("thinking-only message = %v", b)
	}
	if msgs[3].(map[string]interface{})["content"] != "plain" {
		t.Error("string content touched")
	}

	// A backend the node does not render for is left alone.
	req2 := map[string]interface{}{"messages": []interface{}{
		map[string]interface{}{"role": "assistant", "content": []interface{}{
			map[string]interface{}{"type": "thinking", "thinking": "x"},
		}},
	}}
	if adaptReasoning(req2, reasoningBackend{}, nil) {
		t.Error("changed a request for a backend it does not adapt")
	}
}
