package computing

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeProxy is a CLIProxyAPI management API holding a set of auth files.
type fakeProxy struct {
	mu        sync.Mutex
	files     map[string]string // name -> content
	disabled  map[string]bool
	calls     []string
	failFetch bool
	weights   map[string]int64
	strategy  string
}

func (p *fakeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer mk" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	p.calls = append(p.calls, r.Method+" "+r.URL.Path)
	name := r.URL.Query().Get("name")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v0/management/auth-files":
		files := []map[string]any{}
		for n := range p.files {
			f := map[string]any{"name": n, "provider": "claude", "disabled": p.disabled[n]}
			if w, ok := p.weights[n]; ok {
				f["weight"] = w
			}
			files = append(files, f)
		}
		json.NewEncoder(w).Encode(map[string]any{"files": files})
	case r.Method == http.MethodGet && r.URL.Path == "/v0/management/auth-files/download":
		if p.failFetch {
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"error":"read failed"}`)
			return
		}
		c, ok := p.files[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		io.WriteString(w, c)
	case r.Method == http.MethodPatch && r.URL.Path == "/v0/management/auth-files/status":
		var req struct {
			Name     string `json:"name"`
			Disabled *bool  `json:"disabled"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if _, ok := p.files[req.Name]; !ok || req.Disabled == nil {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":"auth file not found"}`)
			return
		}
		p.disabled[req.Name] = *req.Disabled
		io.WriteString(w, `{"status":"ok"}`)
	case r.Method == http.MethodPatch && r.URL.Path == "/v0/management/auth-files/fields":
		var req struct {
			Name   string `json:"name"`
			Weight *int64 `json:"weight"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if _, ok := p.files[req.Name]; !ok || req.Weight == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if p.weights == nil {
			p.weights = map[string]int64{}
		}
		p.weights[req.Name] = *req.Weight
		io.WriteString(w, `{"status":"ok"}`)
	case r.Method == http.MethodGet && r.URL.Path == "/v0/management/routing/strategy":
		json.NewEncoder(w).Encode(map[string]string{"strategy": p.strategy})
	case r.Method == http.MethodPut && r.URL.Path == "/v0/management/routing/strategy":
		var req struct {
			Value string `json:"value"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		p.strategy = req.Value
		io.WriteString(w, `{"status":"ok"}`)
	case r.Method == http.MethodDelete && r.URL.Path == "/v0/management/auth-files":
		if _, ok := p.files[name]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(p.files, name)
		io.WriteString(w, `{"status":"ok"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newProxyActionService(t *testing.T) (*InferenceService, *fakeProxy, string) {
	t.Helper()
	fp := &fakeProxy{
		files:    map[string]string{"claude-a@example.com.json": `{"type":"claude","refresh_token":"r"}`, "claude-b@example.com.json": `{"type":"claude"}`},
		disabled: map[string]bool{},
		strategy: "round-robin",
	}
	srv := httptest.NewServer(fp)
	t.Cleanup(srv.Close)
	s := NewInferenceService("test-node", t.TempDir())
	s.modelMappings["anthropic/claude"] = ModelMapping{Endpoint: srv.URL}
	s.usageSampler = NewBackendUsageSampler(nil)
	s.usageSampler.managementKey = "mk"
	return s, fp, srv.URL
}

func TestDisableAndEnableAProxyLogin(t *testing.T) {
	s, fp, ep := newProxyActionService(t)
	ctx := context.Background()
	if err := s.SetProxyAccountDisabled(ctx, ep+"/", "claude-a@example.com.json", true); err != nil {
		t.Fatal(err)
	}
	if !fp.disabled["claude-a@example.com.json"] {
		t.Fatal("login not disabled")
	}
	if err := s.SetProxyAccountDisabled(ctx, ep, "claude-a@example.com.json", false); err != nil {
		t.Fatal(err)
	}
	if fp.disabled["claude-a@example.com.json"] {
		t.Fatal("login not re-enabled")
	}
	if _, ok := fp.files["claude-a@example.com.json"]; !ok {
		t.Fatal("disabling must not remove the auth file")
	}
}

func TestRemoveAProxyLoginKeepsACopy(t *testing.T) {
	s, fp, ep := newProxyActionService(t)
	backup, err := s.RemoveProxyAccount(context.Background(), ep, "claude-a@example.com.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := fp.files["claude-a@example.com.json"]; ok {
		t.Fatal("login still on the proxy")
	}
	if _, ok := fp.files["claude-b@example.com.json"]; !ok {
		t.Fatal("removed the wrong login")
	}
	if !strings.HasPrefix(backup, filepath.Join(s.cpPath, "proxy-removed")+string(filepath.Separator)) {
		t.Fatalf("copy at %s, want under $CP_PATH/proxy-removed", backup)
	}
	got, err := os.ReadFile(backup)
	if err != nil || string(got) != `{"type":"claude","refresh_token":"r"}` {
		t.Fatalf("copy = %q, %v", got, err)
	}
	if fi, _ := os.Stat(backup); fi.Mode().Perm() != 0o600 {
		t.Fatalf("copy mode %v, want 0600: it holds the account's tokens", fi.Mode().Perm())
	}
}

func TestRemoveIsRefusedWhenTheCopyCannotBeMade(t *testing.T) {
	s, fp, ep := newProxyActionService(t)
	fp.failFetch = true
	if _, err := s.RemoveProxyAccount(context.Background(), ep, "claude-a@example.com.json"); err == nil {
		t.Fatal("removed a login it could not back up")
	}
	if _, ok := fp.files["claude-a@example.com.json"]; !ok {
		t.Fatal("login deleted although the backup failed")
	}
	for _, c := range fp.calls {
		if strings.HasPrefix(c, http.MethodDelete) {
			t.Fatalf("DELETE sent although the backup failed: %v", fp.calls)
		}
	}
}

func TestProxyActionsOnlyReachConfiguredProxiesAndListedLogins(t *testing.T) {
	s, fp, ep := newProxyActionService(t)
	other := httptest.NewServer(fp) // a proxy no model uses
	defer other.Close()
	ctx := context.Background()
	cases := []struct{ name, ep, file string }{
		{"unconfigured proxy", other.URL, "claude-a@example.com.json"},
		{"unlisted login", ep, "claude-z@example.com.json"},
		{"path in name", ep, "../config.json"},
		{"not a json file", ep, "config.yaml"},
	}
	for _, c := range cases {
		if err := s.SetProxyAccountDisabled(ctx, c.ep, c.file, true); !errors.Is(err, ErrProxyAccountNotFound) {
			t.Errorf("%s: disable err = %v, want not found", c.name, err)
		}
		if _, err := s.RemoveProxyAccount(ctx, c.ep, c.file); !errors.Is(err, ErrProxyAccountNotFound) {
			t.Errorf("%s: remove err = %v, want not found", c.name, err)
		}
	}
	if len(fp.files) != 2 || len(fp.disabled) != 0 {
		t.Fatalf("proxy changed: files=%v disabled=%v", fp.files, fp.disabled)
	}
}

func TestProxyActionsKeepTheKeyOnThisMachine(t *testing.T) {
	s, _, _ := newProxyActionService(t)
	remote := "http://10.255.255.1:8317"
	s.modelMappings["openai/remote"] = ModelMapping{Endpoint: remote}
	err := s.SetProxyAccountDisabled(context.Background(), remote, "codex-a.json", true)
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("err = %v, want refusal to send the key off this machine", err)
	}
}

// Weights are written first and the proxy is then switched to weighted
// round-robin, so it never runs the new strategy on the old weights.
func TestSetProxyLoginWeights(t *testing.T) {
	s, fp, ep := newProxyActionService(t)
	ctx := context.Background()
	err := s.SetProxyAccountWeights(ctx, ep, map[string]int64{"claude-a@example.com.json": 3, "claude-b@example.com.json": 1})
	if err != nil {
		t.Fatal(err)
	}
	if fp.weights["claude-a@example.com.json"] != 3 || fp.weights["claude-b@example.com.json"] != 1 {
		t.Errorf("weights = %v", fp.weights)
	}
	if fp.strategy != WeightedRoundRobin {
		t.Errorf("strategy = %q, want %q", fp.strategy, WeightedRoundRobin)
	}
	lastPatch, put := -1, -1
	for i, c := range fp.calls {
		switch c {
		case "PATCH /v0/management/auth-files/fields":
			lastPatch = i
		case "PUT /v0/management/routing/strategy":
			put = i
		}
	}
	if put < lastPatch {
		t.Errorf("strategy switched before the weights were written: %v", fp.calls)
	}

	// Already weighted: the strategy is left alone.
	fp.calls = nil
	if err := s.SetProxyAccountWeights(ctx, ep, map[string]int64{"claude-a@example.com.json": 1}); err != nil {
		t.Fatal(err)
	}
	for _, c := range fp.calls {
		if strings.HasPrefix(c, "PUT ") {
			t.Errorf("strategy rewritten although already weighted: %v", fp.calls)
		}
	}

	// The report carries both.
	r := s.ProxyAccounts(ctx)
	if len(r.Instances) != 1 || r.Instances[0].RoutingStrategy != WeightedRoundRobin {
		t.Fatalf("report = %+v", r)
	}
	for _, a := range r.Instances[0].Accounts {
		if a.File == "claude-a@example.com.json" && (a.Weight == nil || *a.Weight != 1) {
			t.Errorf("weight not reported: %+v", a)
		}
	}
}

// A bad name or weight changes nothing at all.
func TestSetProxyLoginWeightsRefusesBeforeChangingAnything(t *testing.T) {
	s, fp, ep := newProxyActionService(t)
	ctx := context.Background()
	cases := []struct {
		name    string
		weights map[string]int64
		want    error
	}{
		{"unknown login", map[string]int64{"claude-a@example.com.json": 2, "claude-x@example.com.json": 1}, ErrProxyAccountNotFound},
		{"zero", map[string]int64{"claude-a@example.com.json": 0}, ErrInvalidProxyWeights},
		{"too large", map[string]int64{"claude-a@example.com.json": maxProxyWeight + 1}, ErrInvalidProxyWeights},
		{"path", map[string]int64{"../claude-a@example.com.json": 1}, ErrProxyAccountNotFound},
		{"none", map[string]int64{}, ErrInvalidProxyWeights},
	}
	for _, c := range cases {
		if err := s.SetProxyAccountWeights(ctx, ep, c.weights); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
	if len(fp.weights) != 0 || fp.strategy != "round-robin" {
		t.Errorf("a refused request changed the proxy: weights %v, strategy %q", fp.weights, fp.strategy)
	}
	if err := s.SetProxyAccountWeights(ctx, "http://127.0.0.1:9", map[string]int64{"claude-a@example.com.json": 1}); !errors.Is(err, ErrProxyAccountNotFound) {
		t.Errorf("a proxy no model uses: err = %v", err)
	}
}
