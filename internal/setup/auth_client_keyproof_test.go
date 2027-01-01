package setup

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A provider API key is proved; an account session token is still a bearer
// token. Neither request may carry the provider key itself.
func TestProviderKeyIsProvedAndSessionTokenIsBearer(t *testing.T) {
	const key = "sk-prov-0123456789abcdef0123456789abcdef0123456789abcdef"
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := &AuthClient{baseURL: srv.URL, httpClient: srv.Client()}
	var out map[string]any
	if err := c.doRequestWithBearerToken("GET", "/provider/status", key, nil, &out); err != nil {
		t.Fatalf("status with a provider key: %v", err)
	}
	if err := c.doRequestWithBearerToken("POST", "/user/me/provider-keys", "session.token.value", map[string]string{"name": "n"}, &out); err != nil {
		t.Fatalf("request with a session token: %v", err)
	}
	if len(auths) != 2 {
		t.Fatalf("requests seen: %d", len(auths))
	}
	if !strings.HasPrefix(auths[0], "SwanKey id=") || strings.Contains(auths[0], "sk-prov-") {
		t.Errorf("provider key request Authorization = %q", auths[0])
	}
	if auths[1] != "Bearer session.token.value" {
		t.Errorf("session token request Authorization = %q", auths[1])
	}
}

// No environment setting turns the proof back into the key.
func TestEnvironmentCannotMakeSetupSendTheKey(t *testing.T) {
	t.Setenv("INFERENCE_KEY_AUTH_MODE", "send")
	const key = "sk-prov-0123456789abcdef0123456789abcdef0123456789abcdef"
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := &AuthClient{baseURL: srv.URL, httpClient: srv.Client()}
	var out map[string]any
	if err := c.doRequestWithBearerToken("GET", "/provider/status", key, nil, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(auth, "SwanKey id=") || strings.Contains(auth, "sk-prov-") {
		t.Errorf("Authorization = %q, want a proof", auth)
	}
}
