package dashboard

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestEnsureAccessTokenCreatesAndReusesOwnerOnlyToken(t *testing.T) {
	dir := t.TempDir()
	token, path, err := EnsureAccessToken(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(token) < 40 {
		t.Fatalf("token length = %d, want a 256-bit encoded token", len(token))
	}
	if path != filepath.Join(dir, AccessTokenFile) {
		t.Fatalf("path = %q", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("mode = %04o, want 0600", got)
	}
	again, _, err := EnsureAccessToken(dir)
	if err != nil {
		t.Fatal(err)
	}
	if again != token {
		t.Fatal("token changed between reads")
	}
}

func TestProtectWrites(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(ProtectWrites("secret"))
	r.GET("/resource", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	r.POST("/resource", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	for _, test := range []struct {
		name   string
		method string
		header string
		want   int
	}{
		{name: "read stays public", method: http.MethodGet, want: http.StatusNoContent},
		{name: "write without token", method: http.MethodPost, want: http.StatusUnauthorized},
		{name: "write with wrong token", method: http.MethodPost, header: "Bearer nope", want: http.StatusUnauthorized},
		{name: "write with token", method: http.MethodPost, header: "Bearer secret", want: http.StatusNoContent},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(test.method, "/resource", nil)
			if test.header != "" {
				req.Header.Set("Authorization", test.header)
			}
			response := httptest.NewRecorder()
			r.ServeHTTP(response, req)
			if response.Code != test.want {
				t.Fatalf("status = %d, want %d", response.Code, test.want)
			}
		})
	}
}

func TestDisabledAuthLetsEveryCallerThrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	SetAuthDisabled(true)
	t.Cleanup(func() { SetAuthDisabled(false) })

	r := gin.New()
	r.POST("/write", ProtectWrites("secret"), func(c *gin.Context) { c.Status(http.StatusNoContent) })
	r.GET("/settings", RequireAccess("secret"), func(c *gin.Context) { c.Status(http.StatusNoContent) })

	for _, test := range []struct{ method, path string }{
		{http.MethodPost, "/write"},
		{http.MethodGet, "/settings"},
	} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(test.method, test.path, nil))
		if rec.Code != http.StatusNoContent {
			t.Errorf("%s %s with auth disabled = %d, want 204", test.method, test.path, rec.Code)
		}
	}

	SetAuthDisabled(false)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/write", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("re-enabled auth answered %d, want 401", rec.Code)
	}
}

func TestAPIAnswersWithoutToken(t *testing.T) {
	for _, test := range []struct {
		name string
		code int
		want bool
	}{
		{"open api", http.StatusOK, true},
		{"token required", http.StatusUnauthorized, false},
		{"error", http.StatusInternalServerError, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/computing/inference/settings" || r.Header.Get("Authorization") != "" {
					t.Errorf("probe %s %s with auth %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
				}
				w.WriteHeader(test.code)
			}))
			defer srv.Close()
			if got := APIAnswersWithoutToken(srv.URL); got != test.want {
				t.Fatalf("got %v, want %v", got, test.want)
			}
		})
	}
	if APIAnswersWithoutToken("http://127.0.0.1:1") {
		t.Fatal("an unreachable API read as open")
	}
}

// The roles route by route: plain monitoring is open, sensitive reads need a
// viewer, settings and every write need the operator. A viewer token must
// never be able to change the node.
func TestRolesPerRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tokens := Tokens{Operator: "op-token", Viewer: "view-token"}
	r := gin.New()
	r.Use(AllowedHosts())
	api := r.Group("/api", tokens.ProtectWrites())
	ok := func(c *gin.Context) { c.Status(http.StatusOK) }
	api.GET("/status", ok)
	api.POST("/models/x/disable", ok)
	api.Group("/sensitive", tokens.RequireRole(RoleViewer)).GET("/proxy-accounts", ok)
	api.Group("/settings", tokens.RequireRole(RoleOperator)).GET("", ok)

	for _, c := range []struct {
		method, path, token string
		want                int
	}{
		{"GET", "/api/status", "", 200},
		{"GET", "/api/sensitive/proxy-accounts", "", 401},
		{"GET", "/api/sensitive/proxy-accounts", "wrong", 401},
		{"GET", "/api/sensitive/proxy-accounts", "view-token", 200},
		{"GET", "/api/sensitive/proxy-accounts", "op-token", 200},
		{"GET", "/api/settings", "view-token", 401},
		{"GET", "/api/settings", "op-token", 200},
		{"POST", "/api/models/x/disable", "", 401},
		{"POST", "/api/models/x/disable", "view-token", 401},
		{"POST", "/api/models/x/disable", "op-token", 200},
	} {
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Host = "127.0.0.1:9087" // httptest's default example.com is refused by the Host check
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s %s token=%q: %d, want %d", c.method, c.path, c.token, rec.Code, c.want)
		}
	}
}

// An empty viewer token must not match an empty bearer value.
func TestEmptyViewerTokenGrantsNothing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/x", Tokens{Operator: "op"}.RequireRole(RoleViewer), func(c *gin.Context) { c.Status(200) })
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("empty bearer with no viewer token: %d, want 401", rec.Code)
	}
}

func TestLoadViewerToken(t *testing.T) {
	dir := t.TempDir()
	if tok, err := LoadViewerToken(dir); err != nil || tok != "" {
		t.Fatalf("no file: %q, %v; want empty and no error", tok, err)
	}
	path := filepath.Join(dir, ViewerTokenFile)
	if err := os.WriteFile(path, []byte("view-token\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tok, err := LoadViewerToken(dir)
	if err != nil || tok != "view-token" {
		t.Fatalf("got %q, %v", tok, err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %04o, want 0600", info.Mode().Perm())
	}
}

// A DNS-rebinding page reaches the dashboard under its own domain; the
// dashboard forwards the operator's token, so it must refuse that Host.
func TestDashboardRefusesForeignHost(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(AllowedHosts())
	r.GET("/", func(c *gin.Context) { c.Status(200) })
	for host, want := range map[string]int{"127.0.0.1:3060": 200, "40.49.6.2:3060": 200, "rebind.attacker.example:3060": 421} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Host %s: %d, want %d", host, rec.Code, want)
		}
	}
}

// A browser sends Origin on a cross-site POST, and a simple one needs no
// preflight: the change would be made even though the page cannot read the
// answer. Same-origin dashboard calls and non-browser clients must still work.
func TestSameOriginWrites(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(AllowedHosts(), SameOriginWrites())
	r.POST("/x", func(c *gin.Context) { c.Status(200) })
	r.GET("/x", func(c *gin.Context) { c.Status(200) })
	cases := []struct {
		method, origin string
		want           int
	}{
		{"POST", "https://evil.example", 403},
		{"POST", "null", 403},
		{"POST", "", 200},                      // curl, SDKs, the dashboard proxy
		{"POST", "http://40.49.6.2:3060", 200}, // the dashboard on the LAN
		{"POST", "http://127.0.0.1:3060", 200}, // the dashboard on loopback
		{"POST", "http://localhost:5173", 200}, // the Vite dev server
		{"GET", "https://evil.example", 200},   // reads are not changed
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, "/x", strings.NewReader("{}"))
		req.Host = "127.0.0.1:9087"
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		req.Header.Set("Content-Type", "text/plain")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s with Origin %q: %d, want %d", tc.method, tc.origin, rec.Code, tc.want)
		}
	}
}
