package computing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func getVia(t *testing.T, url string) error {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{DialTLSContext: dialBackendTLS}}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, url+"/v1/models", nil)
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
	}
	return err
}

// Backend clients used to accept any certificate while sending the model's
// api_key. A self-signed backend is now refused unless its model opts out.
func TestBackendTLSVerifiesUnlessTheModelOptsOut(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	t.Cleanup(func() { setInsecureTLSHosts(nil) })

	setInsecureTLSHosts(map[string]ModelMapping{"m": {Endpoint: srv.URL}})
	if err := getVia(t, srv.URL); err == nil {
		t.Fatal("a self-signed backend was accepted with verification on")
	}

	setInsecureTLSHosts(map[string]ModelMapping{"m": {Endpoint: "http://other:1", LocalEndpoint: srv.URL, TLSInsecure: true}})
	if err := getVia(t, srv.URL); err != nil {
		t.Fatalf("tls_insecure on the model's local_endpoint host: %v", err)
	}

	// Another model's opt-out does not cover a host it does not name.
	setInsecureTLSHosts(map[string]ModelMapping{"other": {Endpoint: "https://elsewhere.example", TLSInsecure: true}})
	if err := getVia(t, srv.URL); err == nil {
		t.Fatal("an opt-out for another host was applied to this one")
	}
}

// Verification is real verification, not a refusal of everything: a
// certificate from a trusted root for the right host passes.
func TestBackendTLSAcceptsATrustedCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	t.Cleanup(func() { backendRootCAs = nil; setInsecureTLSHosts(nil) })
	setInsecureTLSHosts(nil)

	backendRootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	if err := getVia(t, srv.URL); err != nil {
		t.Fatalf("trusted certificate refused: %v", err)
	}
}

// The field must survive a models.json round trip into the mapping.
func TestTLSInsecureReachesTheMapping(t *testing.T) {
	m := mappingFor(&RegisteredModel{Endpoint: "https://x", TLSInsecure: true})
	if !m.TLSInsecure {
		t.Fatal("tls_insecure was dropped between the registry and the mapping")
	}
}
