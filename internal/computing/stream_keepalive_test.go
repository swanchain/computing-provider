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
	"sync/atomic"
	"testing"
	"time"
)

// An upstream that is still prefilling or reasoning sends SSE comments rather
// than chunks. They must reach the caller as keepalives, and never be
// forwarded as chunks: the hub would pass one on to the consumer.
func TestBackendCommentLinesBecomeKeepalivesNotChunks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 3; i++ {
			fmt.Fprint(w, ": OPENROUTER PROCESSING\n\n")
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		fmt.Fprint(w, ":keep-alive\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var keepalives atomic.Int32
	ctx := withStreamKeepalive(context.Background(), func() { keepalives.Add(1) })
	s := &InferenceService{}
	chunks := 0
	res := s.streamFromDockerModelContext(ctx, srv.URL,
		[]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`), "m", "", "",
		func(chunk []byte, done bool) error {
			if !done {
				chunks++
			}
			return nil
		})
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if got := keepalives.Load(); got != 4 {
		t.Errorf("keepalives = %d, want 4 (one per comment line)", got)
	}
	if chunks != 1 {
		t.Errorf("chunks forwarded = %d, want 1: comments are not chunks", chunks)
	}
}

// Without a keepalive in the context (the local gateway) comments are skipped.
func TestStreamKeepaliveFromAPlainContextIsANoOp(t *testing.T) {
	streamKeepaliveFrom(context.Background())()
}

func countKeepalives(t *testing.T, c *InferenceClient) int {
	t.Helper()
	n := 0
	for _, m := range drain(t, c) {
		if m.Type == MsgTypeStreamKeepalive {
			n++
		}
	}
	return n
}

// Keepalives go only to a hub that said it accepts them, and at most once per
// interval however often the backend sends comments.
func TestStreamKeepalivesAreSentOnlyToAHubThatAcceptsThemAndThrottled(t *testing.T) {
	for _, accepts := range []bool{false, true} {
		c := &InferenceClient{metrics: NewInferenceMetrics(), send: make(chan []byte, 16)}
		c.hubStreamKeepalive.Store(accepts)
		c.SetStreamingInferenceHandler(func(ctx context.Context, id string, p InferencePayload, send func([]byte, bool) error) *StreamResult {
			for i := 0; i < 5; i++ {
				streamKeepaliveFrom(ctx)()
			}
			send([]byte(`{"choices":[{"delta":{"content":"hi"}}]}`), false)
			return &StreamResult{}
		})
		c.handleInference("r1", InferencePayload{ModelID: "m", Stream: true})

		want := 0
		if accepts {
			want = 1
		}
		if got := countKeepalives(t, c); got != want {
			t.Errorf("hub accepts=%v: %d keepalives sent, want %d", accepts, got, want)
		}
	}
}

// The flag follows the register ack, and a new registration clears it until
// the hub says so again, so a reconnect to an older hub stops keepalives.
func TestRegisterAckEnablesStreamKeepalive(t *testing.T) {
	c := &InferenceClient{metrics: NewInferenceMetrics(), send: make(chan []byte, 16)}
	c.handleMessage(ackMsg(t, AckPayload{Success: true, Message: "registered", StreamKeepalive: true}))
	if !c.hubStreamKeepalive.Load() {
		t.Fatal("register ack with stream_keepalive did not enable it")
	}
	c.handleMessage(ackMsg(t, AckPayload{Success: true, Message: "heartbeat"}))
	if !c.hubStreamKeepalive.Load() {
		t.Error("a heartbeat ack must not clear it")
	}
}

func ackMsg(t *testing.T, p AckPayload) Message {
	t.Helper()
	b, _ := json.Marshal(p)
	return Message{Type: MsgTypeAck, Payload: b}
}

// silentBackend is an engine that answers a stream, goes quiet for the given
// time while it "writes a tool call", then finishes. Its /metrics reports one
// running request and a token count that grows only while generating is true.
type silentBackend struct {
	silence    time.Duration
	generating bool
	metrics    bool // serve /metrics at all
	tokens     atomic.Int64
}

func (b *silentBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/metrics" {
		if !b.metrics {
			http.NotFound(w, r)
			return
		}
		tokens := b.tokens.Load()
		if b.generating {
			tokens = b.tokens.Add(40)
		}
		fmt.Fprintf(w, "# HELP sglang:num_running_reqs The number of running requests.\n")
		fmt.Fprintf(w, "sglang:num_running_reqs{model_name=\"m\",tp_rank=\"0\"} 1.0\n")
		fmt.Fprintf(w, "sglang:num_used_tokens{model_name=\"m\",tp_rank=\"0\"} %d.0\n", tokens)
		return
	}
	io.Copy(io.Discard, r.Body)
	w.Header().Set("Content-Type", "text/event-stream")
	sseChunk(w, `{"choices":[{"delta":{"reasoning_content":"thinking"}}]}`)
	time.Sleep(b.silence)
	sseChunk(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"write_file","arguments":"{}"}}]}}]}`)
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// streamWithKeepalives runs one stream against handler with the idle check
// due after idleAfter, and returns the keepalives called and chunks forwarded.
// A nil ctx gets a counting keepalive.
func streamWithKeepalives(t *testing.T, idleAfter time.Duration, ctx context.Context, handler http.Handler) (keepalives, chunks int) {
	t.Helper()
	old := streamIdleKeepaliveAfter
	streamIdleKeepaliveAfter = idleAfter
	defer func() { streamIdleKeepaliveAfter = old }()

	srv := httptest.NewServer(handler)
	defer srv.Close()

	var n atomic.Int32
	if ctx == nil {
		ctx = withStreamKeepalive(context.Background(), func() { n.Add(1) })
	}
	s := &InferenceService{}
	res := s.streamFromDockerModelContext(ctx, srv.URL,
		[]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`), "m", "", "",
		func(chunk []byte, done bool) error {
			if !done {
				chunks++
			}
			return nil
		})
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	return int(n.Load()), chunks
}

func sseChunk(w http.ResponseWriter, body string) {
	fmt.Fprintf(w, "data: %s\n\n", body)
	w.(http.Flusher).Flush()
}

// An engine that buffers a tool call sends neither chunks nor comments while
// it writes the arguments. While its gauges show tokens being generated, the
// node sends the keepalives itself.
func TestASilentEngineThatIsGeneratingIsKeptAlive(t *testing.T) {
	const idleAfter = 20 * time.Millisecond
	keepalives, chunks := streamWithKeepalives(t, idleAfter, nil,
		&silentBackend{silence: 12 * idleAfter, generating: true, metrics: true})
	if keepalives < 3 {
		t.Errorf("keepalives = %d during a silence of 12 intervals, want at least 3", keepalives)
	}
	if chunks != 2 {
		t.Errorf("chunks forwarded = %d, want 2", chunks)
	}
}

// An open connection is not evidence of work. An engine that holds the stream
// open while its token count stands still gets no keepalive, and the hub's
// inactivity limit applies as before.
func TestASilentEngineThatIsNotGeneratingGetsNoKeepalive(t *testing.T) {
	const idleAfter = 20 * time.Millisecond
	keepalives, _ := streamWithKeepalives(t, idleAfter, nil,
		&silentBackend{silence: 12 * idleAfter, generating: false, metrics: true})
	if keepalives != 0 {
		t.Errorf("keepalives = %d for an engine whose token count never moved, want 0", keepalives)
	}
}

// A backend whose work cannot be observed is not vouched for.
func TestASilentBackendWithoutMetricsGetsNoKeepalive(t *testing.T) {
	const idleAfter = 20 * time.Millisecond
	keepalives, _ := streamWithKeepalives(t, idleAfter, nil,
		&silentBackend{silence: 12 * idleAfter, generating: true, metrics: false})
	if keepalives != 0 {
		t.Errorf("keepalives = %d for a backend with no /metrics, want 0", keepalives)
	}
}

// A backend that keeps sending needs nobody to vouch for it, and is not asked
// for its metrics.
func TestASteadyStreamGetsNoIdleKeepalives(t *testing.T) {
	const idleAfter = 200 * time.Millisecond
	var metricsReads atomic.Int32
	keepalives, chunks := streamWithKeepalives(t, idleAfter, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			metricsReads.Add(1)
			return
		}
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 20; i++ {
			sseChunk(w, `{"choices":[{"delta":{"content":"x"}}]}`)
			time.Sleep(idleAfter / 10)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	if keepalives != 0 {
		t.Errorf("keepalives = %d for a stream that never paused, want 0", keepalives)
	}
	if got := metricsReads.Load(); got != 0 {
		t.Errorf("/metrics read %d times for a stream that never paused, want 0", got)
	}
	if chunks != 20 {
		t.Errorf("chunks forwarded = %d, want 20", chunks)
	}
}

// The local gateway's stream carries no keepalive; a silent backend is still
// relayed as before, and its metrics are left alone.
func TestASilentBackendWithoutAKeepaliveStillStreams(t *testing.T) {
	const idleAfter = 10 * time.Millisecond
	_, chunks := streamWithKeepalives(t, idleAfter, context.Background(),
		&silentBackend{silence: 5 * idleAfter, generating: true, metrics: true})
	if chunks != 2 {
		t.Errorf("chunks forwarded = %d, want 2", chunks)
	}
}

// The first reading of a silence only sets the baseline; a keepalive needs a
// running request and a token count that moved since the reading before.
func TestGenerationWitness(t *testing.T) {
	readings := []struct {
		a    backendActivity
		ok   bool
		want bool
		why  string
	}{
		{backendActivity{Running: 1, Tokens: 100}, true, false, "first reading is only a baseline"},
		{backendActivity{Running: 1, Tokens: 140}, true, true, "tokens moved with a request running"},
		{backendActivity{Running: 1, Tokens: 140}, true, false, "tokens stood still"},
		{backendActivity{Running: 0, Tokens: 90}, true, false, "tokens moved but nothing is running"},
		{backendActivity{}, false, false, "no reading"},
		{backendActivity{Running: 1, Tokens: 500}, true, false, "first reading after a failed one is a baseline again"},
		{backendActivity{Running: 2, Tokens: 460}, true, true, "a falling count is movement too: another request ended"},
	}
	i := 0
	w := &generationWitness{read: func() (backendActivity, bool) { r := readings[i]; return r.a, r.ok }}
	for ; i < len(readings); i++ {
		if got := w.working(); got != readings[i].want {
			t.Errorf("reading %d: working = %v, want %v (%s)", i, got, readings[i].want, readings[i].why)
		}
	}
	w.reset()
	i = 1
	if w.working() {
		t.Error("the first reading after reset must be a baseline")
	}
}

func TestParseBackendActivity(t *testing.T) {
	text := `# HELP sglang:num_running_reqs The number of running requests.
# TYPE sglang:num_running_reqs gauge
sglang:num_running_reqs{model_name="m",tp_rank="0"} 1.0
sglang:num_running_reqs{model_name="m",tp_rank="1"} 2.0
sglang:num_used_tokens{model_name="m",tp_rank="0"} 1236.0
sglang:num_used_tokens_swa{model_name="m",tp_rank="0"} 77.0
sglang:generation_tokens_total{model_name="m"} 120056.0
`
	a, ok := parseBackendActivity(strings.NewReader(text))
	if !ok || a.Running != 3 || a.Tokens != 1236 {
		t.Errorf("got %+v ok=%v, want Running 3, Tokens 1236", a, ok)
	}
	llama := `# HELP llamacpp:n_decode_total Total number of llama_decode() calls
# TYPE llamacpp:n_decode_total counter
llamacpp:n_decode_total 5123
llamacpp:requests_processing 1
llamacpp:tokens_predicted_total 900
`
	a, ok = parseBackendActivity(strings.NewReader(llama))
	if !ok || a.Running != 1 || a.Tokens != 5123 {
		t.Errorf("llama.cpp: got %+v ok=%v, want Running 1, Tokens 5123", a, ok)
	}
	if _, ok := parseBackendActivity(strings.NewReader("vllm:num_requests_running 1.0\n")); ok {
		t.Error("an engine with none of the known gauges must not be readable")
	}
}

// The idle check stops with the stream: nothing is called after it ends.
func TestIdleKeepalivesStopWhenTheStreamEnds(t *testing.T) {
	var n atomic.Int32
	var lastData atomic.Int64 // zero: silent since the epoch
	stop := keepaliveWhileIdle(context.Background(), 5*time.Millisecond, &lastData,
		func() bool { return true }, func() {}, func() { n.Add(1) })
	time.Sleep(40 * time.Millisecond)
	stop()
	after := n.Load()
	if after == 0 {
		t.Fatal("no keepalive while idle and working")
	}
	time.Sleep(40 * time.Millisecond)
	if got := n.Load(); got != after {
		t.Errorf("keepalives went from %d to %d after stop", after, got)
	}
}

// Comment lines and the idle check call the keepalive from different
// goroutines; together they still send at most one per interval.
func TestKeepalivesFromTwoGoroutinesAreThrottledTogether(t *testing.T) {
	c := &InferenceClient{metrics: NewInferenceMetrics(), send: make(chan []byte, 64)}
	c.hubStreamKeepalive.Store(true)
	c.SetStreamingInferenceHandler(func(ctx context.Context, id string, p InferencePayload, send func([]byte, bool) error) *StreamResult {
		keepalive := streamKeepaliveFrom(ctx)
		var wg sync.WaitGroup
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 200; i++ {
					keepalive()
				}
			}()
		}
		wg.Wait()
		send([]byte(`{"choices":[{"delta":{"content":"hi"}}]}`), false)
		return &StreamResult{}
	})
	c.handleInference("r1", InferencePayload{ModelID: "m", Stream: true})
	if got := countKeepalives(t, c); got != 1 {
		t.Errorf("%d keepalives sent within one interval, want 1", got)
	}
}
