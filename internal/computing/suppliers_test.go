package computing

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBackendSuppliersShareOneShape(t *testing.T) {
	backendEngines = supplierEngines{known: map[string]supplierEngine{}}
	engines := map[string]string{"http://localhost:8317": "cliproxy", "http://localhost:30000": "llamacpp"}
	got := backendSuppliers([]RouteBackend{
		{Endpoint: "http://localhost:8317", Roles: []string{"hub"}, Models: []string{"b", "a"}, Health: "up"},
		{Endpoint: "http://localhost:30000", Models: []string{"m"}, Health: "down", Error: "refused"},
	}, "nova", func(o string) string { return engines[o] })
	if len(got) != 2 {
		t.Fatalf("got %d suppliers", len(got))
	}
	llama, proxy := got[0], got[1] // sorted by ID
	if proxy.ID != "backend:http://localhost:8317" || proxy.Kind != SupplierBackend || proxy.Engine != "cliproxy" ||
		proxy.Machine != "nova" || proxy.RoutedThrough != "nova" || proxy.Models[0] != "a" {
		t.Fatalf("proxy %+v", proxy)
	}
	// Only a CLIProxyAPI has accounts; every supplier still names every view.
	if proxy.Views["accounts"] != ViewProvided || llama.Views["accounts"] != ViewNotProvided {
		t.Fatalf("accounts: proxy %q llama %q", proxy.Views["accounts"], llama.Views["accounts"])
	}
	for _, s := range got {
		for _, v := range SupplierViews {
			if s.Views[v] == "" {
				t.Errorf("%s does not say whether it has %s", s.ID, v)
			}
		}
	}
	if llama.Health != "down" || llama.Error != "refused" {
		t.Fatalf("llama %+v", llama)
	}
	for _, v := range SupplierViews {
		if NodeViews(true)[v] != ViewProvided || NodeViews(false)[v] != ViewError {
			t.Fatalf("node view %s", v)
		}
	}
}

func TestSupplierEngineIsRememberedOnceKnown(t *testing.T) {
	c := supplierEngines{known: map[string]supplierEngine{}}
	calls := 0
	answer := "unknown"
	probe := func(string) string { calls++; return answer }
	c.get("o", probe)
	c.get("o", probe) // unknown, asked recently: not asked again yet
	if calls != 1 {
		t.Fatalf("an unidentified backend was probed %d times in a row", calls)
	}
	c.known["o"] = supplierEngine{engine: "unknown", at: time.Now().Add(-supplierEngineRetry - time.Second)}
	answer = "vllm"
	if c.get("o", probe) != "vllm" || c.get("o", probe) != "vllm" || calls != 2 {
		t.Fatalf("calls %d", calls)
	}
}

func TestProbeSupplierEngineTellsLlamaCppAndCLIProxyApart(t *testing.T) {
	llama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/props" {
			http.NotFound(w, r)
		}
	}))
	defer llama.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"message":"CLI Proxy API Server"}`))
	}))
	defer proxy.Close()
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	// A newer SGLang has no /get_server_args and answers Ollama's /api/tags.
	sglang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/get_model_info" && r.URL.Path != "/api/tags" {
			http.NotFound(w, r)
		}
	}))
	defer sglang.Close()
	for origin, want := range map[string]string{llama.URL: "llamacpp", proxy.URL: "cliproxy", other.URL: "unknown", sglang.URL: "sglang"} {
		if got := probeSupplierEngine(origin); got != want {
			t.Errorf("%s identified as %q, want %q", origin, got, want)
		}
	}
}

func TestRequestHistoryFiltersByBackend(t *testing.T) {
	m := NewInferenceMetrics()
	m.requestHistory = []RequestMetric{
		{RequestID: "a", BackendEndpoint: "http://localhost:8317"},
		{RequestID: "b", BackendEndpoint: "http://localhost:30000"},
		{RequestID: "c"},
	}
	page := m.QueryRequestHistory(RequestHistoryQuery{Backend: "http://localhost:30000"})
	if page.Total != 1 || page.Requests[0].RequestID != "b" {
		t.Fatalf("page %+v", page)
	}
}
