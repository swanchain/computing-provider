package computing

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/swanchain/computing-provider-v2/internal/keyproof"
)

const testProviderKey = "sk-prov-0123456789abcdef0123456789abcdef0123456789abcdef"

// fakeHub is the service side of a registration: it records everything the
// node sends (the upgrade request and every frame) and, when it answers
// challenges, checks the proof the way the service does.
type fakeHub struct {
	answerChallenge bool
	nonce           string

	mu       sync.Mutex
	seen     []string // upgrade URL, upgrade headers, then every frame, verbatim
	register chan RegisterPayload
}

func newFakeHub(t *testing.T, answerChallenge bool) (*fakeHub, string) {
	t.Helper()
	h := &fakeHub{answerChallenge: answerChallenge, nonce: "5f2d9c0e7a4b1836a0c1d2e3f4051627a8b9c0d1e2f30415263748596a7b8c9d", register: make(chan RegisterPayload, 1)}
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.note(r.URL.String())
		for k, v := range r.Header {
			h.note(k + ": " + strings.Join(v, ","))
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			h.note(string(raw))
			var msg Message
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			switch msg.Type {
			case MsgTypeAuthChallenge:
				if !h.answerChallenge {
					continue // a service that does not know the message ignores it
				}
				payload, _ := json.Marshal(AuthChallengePayload{Nonce: h.nonce, ExpiresIn: 60})
				out, _ := json.Marshal(Message{Type: MsgTypeAuthChallenge, RequestID: msg.RequestID, Payload: payload})
				_ = conn.WriteMessage(websocket.TextMessage, out)
			case MsgTypeRegister:
				var p RegisterPayload
				_ = json.Unmarshal(msg.Payload, &p)
				h.register <- p
			}
		}
	}))
	t.Cleanup(srv.Close)
	return h, "ws" + strings.TrimPrefix(srv.URL, "http")
}

func (h *fakeHub) note(s string) {
	h.mu.Lock()
	h.seen = append(h.seen, s)
	h.mu.Unlock()
}

func (h *fakeHub) everything() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.seen, "\n")
}

// connectedClient dials the fake hub and runs the client's real pumps on the
// connection, the way start and reconnect do.
func connectedClient(t *testing.T, wsURL, mode string) *InferenceClient {
	t.Helper()
	c := &InferenceClient{
		nodeID:        "node-under-test",
		apiKey:        testProviderKey,
		keyAuthMode:   mode,
		authChallenge: make(chan string, 1),
		wsURL:         wsURL,
		send:          make(chan []byte, 16),
		stopCh:        make(chan struct{}),
		pumpDone:      make(chan struct{}),
		metrics:       NewInferenceMetrics(),
	}
	if err := c.connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	done, conn := c.pumpDone, c.conn
	go c.readPumpWithDone(done, conn, 0)
	go c.writePumpWithDone(done, conn, 0)
	// Closing done first makes the pumps exit without asking for a reconnect.
	t.Cleanup(func() { close(done); conn.Close() })
	return c
}

// sendRegister does what register() does with the payload once it is built.
func sendRegister(t *testing.T, c *InferenceClient, payload RegisterPayload) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	out, _ := json.Marshal(Message{Type: MsgTypeRegister, RequestID: "reg", Payload: raw})
	c.send <- out
}

func TestRegisterProvesTheKeyAndNeverSendsIt(t *testing.T) {
	hub, url := newFakeHub(t, true)
	c := connectedClient(t, url, keyproof.ModeProof)

	payload := RegisterPayload{NodeID: c.nodeID}
	if err := c.applyKeyAuth(&payload); err != nil {
		t.Fatalf("applyKeyAuth: %v", err)
	}
	sendRegister(t, c, payload)

	select {
	case got := <-hub.register:
		if got.Token != "" {
			t.Errorf("register carried a token: %q", got.Token)
		}
		if got.KeyID != keyproof.KeyID(testProviderKey) {
			t.Errorf("key id = %q", got.KeyID)
		}
		// What the service computes for this connection's challenge and node.
		if want := keyproof.Seal(testProviderKey, keyproof.RegisterContext(hub.nonce, "node-under-test")); got.KeyProof != want {
			t.Errorf("proof does not verify against the challenge the service issued:\n got %s\nwant %s", got.KeyProof, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the service never received a register")
	}

	if all := hub.everything(); strings.Contains(all, testProviderKey) || strings.Contains(all, "sk-prov-") {
		t.Fatalf("the API key crossed the connection:\n%s", all)
	}
}

// A service that never answers the challenge must not get the key as a
// consolation: registration fails, and nothing sent contains the key.
func TestNoChallengeMeansNoRegistrationAndNoKey(t *testing.T) {
	old := authChallengeTimeout
	authChallengeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { authChallengeTimeout = old })

	hub, url := newFakeHub(t, false)
	c := connectedClient(t, url, keyproof.ModeProof)

	payload := RegisterPayload{NodeID: c.nodeID}
	err := c.applyKeyAuth(&payload)
	if err == nil {
		t.Fatal("registration proceeded without a challenge")
	}
	if payload.Token != "" || payload.KeyProof != "" {
		t.Errorf("payload carries credentials after a failed challenge: %+v", payload)
	}
	if !strings.Contains(err.Error(), "KeyAuthMode") {
		t.Errorf("error does not tell the operator about the switch: %v", err)
	}

	time.Sleep(100 * time.Millisecond) // let anything queued reach the service
	select {
	case p := <-hub.register:
		t.Fatalf("a register was sent anyway: %+v", p)
	default:
	}
	if all := hub.everything(); strings.Contains(all, testProviderKey) || strings.Contains(all, "sk-prov-") {
		t.Fatalf("the API key crossed the connection:\n%s", all)
	}
	if !strings.Contains(hub.everything(), `"auth_challenge"`) {
		t.Error("the node never asked for a challenge")
	}
}

// A challenge left from an earlier connection must not be used for this one.
func TestAStaleChallengeIsNotReused(t *testing.T) {
	hub, url := newFakeHub(t, true)
	c := connectedClient(t, url, keyproof.ModeProof)
	c.authChallenge <- "challenge-from-an-earlier-connection"

	payload := RegisterPayload{NodeID: c.nodeID}
	if err := c.applyKeyAuth(&payload); err != nil {
		t.Fatalf("applyKeyAuth: %v", err)
	}
	if want := keyproof.Seal(testProviderKey, keyproof.RegisterContext(hub.nonce, c.nodeID)); payload.KeyProof != want {
		t.Fatal("the proof was made for a stale challenge")
	}
}

// The explicit switch for a service without proof support.
func TestSendModeSendsTheKeyWithoutAChallenge(t *testing.T) {
	hub, url := newFakeHub(t, false)
	c := connectedClient(t, url, keyproof.ModeSend)

	payload := RegisterPayload{NodeID: c.nodeID}
	if err := c.applyKeyAuth(&payload); err != nil {
		t.Fatalf("applyKeyAuth: %v", err)
	}
	if payload.Token != testProviderKey || payload.KeyProof != "" {
		t.Fatalf("send mode payload = %+v", payload)
	}
	time.Sleep(100 * time.Millisecond)
	if strings.Contains(hub.everything(), `"auth_challenge"`) {
		t.Error("send mode asked for a challenge")
	}
}

// The status poll proves the key too.
func TestStatusPollProvesTheKey(t *testing.T) {
	var auth, uri string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, uri = r.Header.Get("Authorization"), r.URL.RequestURI()
		_, _ = w.Write([]byte(`{"status":"active","can_connect":true,"api_key_valid":true}`))
	}))
	defer srv.Close()

	c := &InferenceClient{apiKey: testProviderKey, keyAuthMode: keyproof.ModeProof, serviceURL: srv.URL}
	if _, err := c.checkProviderStatus(); err != nil {
		t.Fatalf("checkProviderStatus: %v", err)
	}
	if !strings.HasPrefix(auth, "SwanKey id="+keyproof.KeyID(testProviderKey)+", ts=") || strings.Contains(auth, "sk-prov-") {
		t.Fatalf("Authorization = %q", auth)
	}
	// The proof must be for the request that was actually sent.
	fields := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(auth, "SwanKey "), ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		fields[k] = v
	}
	var ts int64
	for _, ch := range fields["ts"] {
		ts = ts*10 + int64(ch-'0')
	}
	if want := keyproof.Seal(testProviderKey, keyproof.RequestContext(ts, "GET", uri, nil)); fields["proof"] != want {
		t.Fatalf("proof is not for GET %s at ts %d", uri, ts)
	}
}
