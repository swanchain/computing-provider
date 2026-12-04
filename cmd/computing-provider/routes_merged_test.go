package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/swanchain/computing-provider-v2/conf"
	"github.com/swanchain/computing-provider-v2/internal/computing"
)

func TestMergeRoutesTagsEachMachineAndReportsFailures(t *testing.T) {
	var gotWindow string
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotWindow = r.URL.Query().Get("window")
		_ = json.NewEncoder(w).Encode(computing.RouteMap{
			Links:    []computing.RouteLink{{Source: "hub", Model: "Qwen/Qwen4-35B-A3B", Backend: "http://127.0.0.1:30030", Requests: 187}},
			Backends: []computing.RouteBackend{{Endpoint: "http://127.0.0.1:30030", Health: "up"}},
		})
	}))
	defer peer.Close()
	local := computing.RouteMap{Window: "24h",
		Links:    []computing.RouteLink{{Source: "hub", Model: "zai-org/GLM-4.7-Flash", Backend: "http://localhost:30000", Requests: 12}},
		Backends: []computing.RouteBackend{{Endpoint: "http://localhost:30000", Health: "up"}},
	}
	peers := []conf.Peer{{Name: "gb10", URL: peer.URL}, {Name: "gone", URL: "http://127.0.0.1:1"}}
	m := mergeRoutes(context.Background(), local, "nova", peers)
	if gotWindow != "24h" {
		t.Fatalf("peer asked for window %q", gotWindow)
	}
	if len(m.Links) != 2 || m.Links[0].Machine != "nova" || m.Links[1].Machine != "gb10" || m.Links[1].Requests != 187 {
		t.Fatalf("links %+v", m.Links)
	}
	if len(m.Backends) != 2 || m.Backends[1].Machine != "gb10" {
		t.Fatalf("backends %+v", m.Backends)
	}
	if m.Errors["gone"] == "" || len(m.Machines) != 3 {
		t.Fatalf("errors %v machines %v", m.Errors, m.Machines)
	}
}
