package dashboard

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestOpenAPIGuardRechecksAfterTTL(t *testing.T) {
	var open atomic.Bool
	var probes atomic.Int32
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	g := &openAPIGuard{
		probe: func() bool { probes.Add(1); return open.Load() },
		ttl:   30 * time.Second,
		now:   func() time.Time { return now },
	}
	if g.apiOpen() {
		t.Fatal("closed API reported open")
	}
	// The daemon restarts with --no-auth; the cached answer holds until the TTL.
	open.Store(true)
	now = now.Add(10 * time.Second)
	if g.apiOpen() || probes.Load() != 1 {
		t.Fatalf("re-probed inside the TTL (probes=%d)", probes.Load())
	}
	now = now.Add(25 * time.Second)
	if !g.apiOpen() {
		t.Fatal("an API that became open was not noticed after the TTL")
	}
}

// api answers /settings with 200 when open (no token needed), 401 otherwise,
// and 200 on everything else so a proxied call that gets through is visible.
func fakeAPI(open *atomic.Bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/computing/inference/settings" && !open.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
}

func proxyStatus(s *Server, remote string) int {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Any("/api/*path", s.proxyAPI)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/computing/inference/models/reload", nil)
	req.RemoteAddr = remote
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}

func TestProxyRefusesNetworkClientsWhileAPIIsOpen(t *testing.T) {
	var open atomic.Bool
	api := fakeAPI(&open)
	defer api.Close()

	s := NewServer("0.0.0.0", "3060", api.URL)
	if s.openAPI == nil {
		t.Fatal("a dashboard on a network address has no open-API guard")
	}

	// Normal case: the API requires a token, and LAN clients are proxied.
	if code := proxyStatus(s, "40.49.6.9:5555"); code != http.StatusOK {
		t.Fatalf("token-protected API, LAN client: %d, want 200", code)
	}

	// The daemon restarts with --no-auth after the dashboard started.
	open.Store(true)
	s.openAPI.checkedAt = time.Time{} // skip the TTL
	if code := proxyStatus(s, "40.49.6.9:5555"); code != http.StatusForbidden {
		t.Fatalf("open API, LAN client: %d, want 403", code)
	}
	if code := proxyStatus(s, "127.0.0.1:5555"); code != http.StatusOK {
		t.Fatalf("open API, loopback client: %d, want 200", code)
	}
}

func TestLoopbackDashboardHasNoGuard(t *testing.T) {
	if NewServer("127.0.0.1", "3060", "http://127.0.0.1:1").openAPI != nil {
		t.Fatal("a loopback dashboard should proxy every (local) client")
	}
}
