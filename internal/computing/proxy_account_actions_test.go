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
			files = append(files, map[string]any{"name": n, "provider": "claude", "disabled": p.disabled[n]})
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
