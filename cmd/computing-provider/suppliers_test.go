package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/swanchain/computing-provider-v2/conf"
	"github.com/swanchain/computing-provider-v2/internal/computing"
)

func TestNodeSuppliersReportHealthAndModels(t *testing.T) {
	yes, no := true, false
	got := nodeSuppliers([]peerNode{
		{Name: "gb10", Connected: &yes, HubRegisteredModels: []string{"q"}, Models: []peerModel{
			{ID: "q", Enabled: true}, {ID: "failing", Enabled: true}, {ID: "off"}, {ID: "mine", Enabled: true, LocalOnly: true},
		}},
		{Name: "idle", Connected: &no},
		{Name: "gone", Error: "HTTP 502"},
	})
	if got[0].ID != "node:gb10" || got[0].Health != "up" || got[0].RoutedThrough != "" || got[0].Engine != "computing-provider" {
		t.Fatalf("%+v", got[0])
	}
	if len(got[0].Models) != 2 || got[0].Models[0] != "failing" || got[0].Models[1] != "q" {
		t.Fatalf("models %v: a failing hub model must stay listed, disabled and local-only ones not", got[0].Models)
	}
	if got[1].Health != "down" || got[1].Views["models"] != computing.ViewProvided {
		t.Fatalf("%+v", got[1])
	}
	if got[2].Health != "unknown" || got[2].Views["logs"] != computing.ViewError || got[2].Error == "" {
		t.Fatalf("%+v", got[2])
	}
}

func TestSupplierViewReadsANodeThroughItsOwnAPI(t *testing.T) {
	var gotPath string
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path + "?" + r.URL.RawQuery
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer peer.Close()
	peers := []conf.Peer{{Name: "gb10", URL: peer.URL}, {Name: "gone", URL: "http://127.0.0.1:1"}}
	ctx := context.Background()
	view := func(id, v string) (int, string) {
		status, _, local := supplierView(ctx, nil, "me", peers, id, v, computing.SupplierViewQuery{Window: "15m"}, "x=1")
		return status, local
	}

	if status, _ := view("node:gb10", "capacity"); status != 200 || gotPath != "/api/v1/computing/inference/request-management?x=1" {
		t.Fatalf("status %d path %q", status, gotPath)
	}
	for v, path := range nodeViewPaths {
		if _, ok, _ := fetchPeerRead(ctx, peers, "gb10", path, ""); !ok {
			t.Errorf("view %s maps to %q, which a peer read does not permit", v, path)
		}
	}
	for _, v := range computing.SupplierViews {
		if nodeViewPath(v, "m") == "" {
			t.Errorf("a node has no read for view %s", v)
		}
	}
	// This node's own view is served by its own route, not fetched.
	if status, local := view("node:me", "hardware"); status != 0 || local != "metrics" {
		t.Fatalf("self: status %d local %q", status, local)
	}
	if status, _ := view("node:gone", "models"); status != 502 {
		t.Fatalf("unreachable node answered %d", status)
	}
	for _, bad := range [][2]string{{"node:nobody", "models"}, {"node:gb10", "settings"}, {"gb10", "models"}, {"other:gb10", "models"},
		{"backend:http://x:1@nobody", "routes"}, {"backend:http://x:1", "routes"}} {
		if status, _ := view(bad[0], bad[1]); status != 404 {
			t.Errorf("%v answered %d", bad, status)
		}
	}
}

// oldPeer answers as a node built before the supplier list: routes and proxy
// accounts, and 404 for anything under /suppliers.
func oldPeer(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/api/v1/computing/inference/") {
		case "routes":
			_, _ = w.Write([]byte(`{"window":"5m","links":[{"source":"hub","model":"q","backend":"http://localhost:30014","requests":3},
				{"source":"hub","model":"g","backend":"http://localhost:8317","requests":9}],
				"backends":[{"endpoint":"http://localhost:30014","models":["q"],"health":"up"},{"endpoint":"http://localhost:8317","models":["g"],"health":"down","error":"refused"}]}`))
		case "models":
			_, _ = w.Write([]byte(`{"models":[{"id":"q","endpoint":"http://localhost:30014/v1"},{"id":"g","endpoint":"http://localhost:8317"}]}`))
		case "status":
			_, _ = w.Write([]byte(`{"connected":true}`))
		case "proxy-accounts":
			_, _ = w.Write([]byte(`{"instances":[{"endpoint":"http://localhost:8317/","roles":["hub"],"models":["g"],"accounts":[]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestAnOlderPeerIsListedWithoutBackends(t *testing.T) {
	peer := oldPeer(t)
	defer peer.Close()
	peers := []conf.Peer{{Name: "gb10", URL: peer.URL}}
	if got, ok := peerBackendSuppliers(context.Background(), peers[0]); ok || len(got) != 0 {
		t.Fatalf("%v %+v", ok, got)
	}
	var node *computing.Supplier
	list := listSuppliers(context.Background(), nil, "me", peers)
	for i, s := range list.Suppliers {
		if s.Kind == computing.SupplierBackend && s.Machine == "gb10" {
			t.Errorf("backend listed for a peer that lists none: %+v", s)
		}
		if s.ID == "node:gb10" {
			node = &list.Suppliers[i]
		}
	}
	if node == nil || node.Note == "" {
		t.Fatalf("node %+v", node)
	}
	// Nothing is inferred for a backend the peer did not list.
	if status, _, _ := supplierView(context.Background(), nil, "me", peers, "backend:http://localhost:30014@gb10", "routes", computing.SupplierViewQuery{Window: "5m"}, "window=5m"); status != 502 {
		t.Errorf("routes of an unlisted backend: %d", status)
	}
}

func TestNodeOnlyViews(t *testing.T) {
	var asked string
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.EscapedPath()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer peer.Close()
	peers := []conf.Peer{{Name: "gb10", URL: peer.URL}}
	ctx := context.Background()
	for view, want := range map[string]string{"status": "status", "earnings": "earnings", "platform": "hub/models", "history": "metrics/history", "model": "models/org%2Fm/metrics"} {
		q := computing.SupplierViewQuery{Model: "org/m"}
		if status, _, _ := supplierView(ctx, nil, "me", peers, "node:gb10", view, q, ""); status != 200 || asked != peerAPI+want {
			t.Errorf("%s: %d, asked %q", view, status, asked)
		}
		if _, _, local := supplierView(ctx, nil, "me", peers, "node:me", view, q, ""); local != want {
			t.Errorf("%s of this node: %q", view, local)
		}
	}
	if status, _, _ := supplierView(ctx, nil, "me", peers, "node:gb10", "model", computing.SupplierViewQuery{}, ""); status != 404 {
		t.Errorf("model view without a model: %d", status)
	}
}

func TestPeerBackendsComeFromAPeerThatListsThem(t *testing.T) {
	var asked []string
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.EscapedPath())
		switch {
		case strings.HasSuffix(r.URL.Path, "/suppliers"):
			_ = json.NewEncoder(w).Encode(computing.SupplierList{Suppliers: []computing.Supplier{
				{ID: "node:gb10", Kind: computing.SupplierNode, Self: true},
				{ID: "backend:http://localhost:30014", Kind: computing.SupplierBackend, Engine: "llamacpp", Machine: "its-own-name", Views: computing.NoViews()},
				{ID: "backend:http://x:1@elsewhere", Kind: computing.SupplierBackend},
			}})
		default:
			_, _ = w.Write([]byte(`{"requests":[]}`))
		}
	}))
	defer peer.Close()
	peers := []conf.Peer{{Name: "gb10", URL: peer.URL}}
	got, ok := peerBackendSuppliers(context.Background(), peers[0])
	if !ok || len(got) != 1 || got[0].ID != "backend:http://localhost:30014@gb10" || got[0].Engine != "llamacpp" || got[0].Machine != "gb10" {
		t.Fatalf("%+v", got)
	}
	status, _, _ := supplierView(context.Background(), nil, "me", peers, got[0].ID, "requests", computing.SupplierViewQuery{}, "limit=5")
	want := "/api/v1/computing/inference/suppliers/backend:http:%2F%2Flocalhost:30014/requests"
	if status != 200 || asked[len(asked)-1] != want {
		t.Fatalf("status %d, asked %q", status, asked[len(asked)-1])
	}
}

func TestAPeersLogIsNotReadableThroughItsSuppliers(t *testing.T) {
	peers := []conf.Peer{{Name: "gb10", URL: "http://127.0.0.1:1"}}
	for _, path := range []string{"suppliers/node:gb10/logs", "suppliers/backend:http:%2F%2Fx/logs", "suppliers/x/settings", "suppliers/a/b/models"} {
		if _, ok, _ := fetchPeerRead(context.Background(), peers, "gb10", path, ""); ok {
			t.Errorf("%s is readable from a peer without the viewer check", path)
		}
	}
}
