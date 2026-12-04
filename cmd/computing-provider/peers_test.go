package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/swanchain/computing-provider-v2/conf"
)

func TestFetchPeerNodes(t *testing.T) {
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/computing/inference/status":
			w.Write([]byte(`{"connected":true,"node_name":"nova-gb10","version":"0.7.1","registered_models":["Qwen/Qwen4-35B-A3B"],"hub_registered_models":["Qwen/Qwen4-35B-A3B"]}`))
		case "/api/v1/computing/inference/models":
			w.Write([]byte(`{"models":[{"id":"Qwen/Qwen4-35B-A3B","state_string":"ready","health_string":"healthy","enabled":true},{"id":"x/local","state_string":"ready","health_string":"unknown","enabled":true,"local_only":true}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer good.Close()
	noModels := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/computing/inference/status" {
			w.Write([]byte(`{"connected":false,"registered_models":null}`))
			return
		}
		http.Error(w, "boom", 500)
	}))
	defer noModels.Close()
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()

	got := fetchPeerNodes(context.Background(), []conf.Peer{
		{Name: "gb10", URL: good.URL + "/"}, {Name: "half", URL: noModels.URL}, {Name: "dead", URL: dead.URL},
	})
	if len(got) != 3 || got[0].Name != "gb10" || got[1].Name != "half" || got[2].Name != "dead" {
		t.Fatalf("peers out of order or dropped: %+v", got)
	}
	g := got[0]
	if g.Error != "" || g.Connected == nil || !*g.Connected || g.NodeName != "nova-gb10" || len(g.HubRegisteredModels) != 1 {
		t.Fatalf("good peer: %+v", g)
	}
	if len(g.Models) != 2 || g.Models[0].State != "ready" || g.Models[0].Health != "healthy" || !g.Models[1].LocalOnly {
		t.Fatalf("good peer models: %+v", g.Models)
	}
	h := got[1]
	if h.Error != "models: HTTP 500" || h.Connected == nil || *h.Connected || h.RegisteredModels == nil || h.Models == nil {
		t.Fatalf("half peer should keep its status and name the failure, with empty lists not null: %+v", h)
	}
	if got[2].Error == "" || got[2].Connected != nil {
		t.Fatalf("dead peer should be reported with its error: %+v", got[2])
	}
}

func TestFetchPeerRequestsForwardsOnlyFilters(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		w.Write([]byte(`{"requests":[],"total":81,"limit":25,"offset":0}`))
	}))
	defer srv.Close()
	peers := []conf.Peer{{Name: "nova-gb10", URL: srv.URL}}

	q := url.Values{"limit": {"25"}, "model": {"Qwen/Qwen4-35B-A3B"}, "source": {"hub"}, "url": {"http://elsewhere"}, "token": {"x"}}
	page, ok, err := fetchPeerRequests(context.Background(), peers, "nova-gb10", q)
	if !ok || err != nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if gotPath != "/api/v1/computing/inference/requests" {
		t.Fatalf("path %q", gotPath)
	}
	if gotQuery != "limit=25&model=Qwen%2FQwen4-35B-A3B&source=hub" {
		t.Fatalf("forwarded query %q, want only the filters", gotQuery)
	}
	if string(page) != `{"requests":[],"total":81,"limit":25,"offset":0}` {
		t.Fatalf("page %s", page)
	}
	if _, ok, _ := fetchPeerRequests(context.Background(), peers, "unknown", q); ok {
		t.Fatal("read a peer that is not configured")
	}
}
