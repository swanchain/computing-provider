package computing

import (
	"strings"
	"testing"
	"time"
)

// A benchmark prompt that gives up must take the backend call with it. It
// used to stop waiting but leave the call running, and the call held one of
// the model's concurrency slots for as long as the backend hung: at the
// model's limit, every routed request was refused with 429.
func TestTimedOutBenchmarkPromptReleasesItsSlot(t *testing.T) {
	srv, aborted, _ := slowBackend(t, false)
	s := NewInferenceService("test-node", t.TempDir())
	s.modelMappings["m"] = ModelMapping{Endpoint: srv.URL}
	s.concurrencyLimiter.SetModelMax("m", 1)
	c := &InferenceClient{metrics: NewInferenceMetrics()}
	c.inferenceHandler = s.handleInference

	prompt := BenchmarkPrompt{ID: "p1", Prompt: "hi"}
	r := c.runBenchmarkPrompt("m", prompt, 100*time.Millisecond)
	if !strings.Contains(r.Error, "timed out") {
		t.Fatalf("first prompt: error = %q, want a timeout", r.Error)
	}

	deadline := time.Now().Add(2 * time.Second)
	for s.concurrencyLimiter.GetMetrics().PerModelActive["m"] != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the timed-out prompt still holds the model's only slot")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !aborted.Load() {
		t.Error("the backend never saw the abandoned request end")
	}

	r = c.runBenchmarkPrompt("m", prompt, 100*time.Millisecond)
	if strings.Contains(r.Error, "429") || strings.Contains(r.Error, "concurrency") {
		t.Fatalf("second prompt was refused for capacity: %q", r.Error)
	}
}
