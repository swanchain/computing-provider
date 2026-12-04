package computing

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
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
