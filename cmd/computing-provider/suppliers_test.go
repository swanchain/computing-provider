package main

import (
	"context"
	"net/http"
	"net/http/httptest"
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

	if status, _ := supplierView(ctx, nil, peers, "node:gb10", "capacity", computing.SupplierViewQuery{}, "x=1"); status != 200 ||
		gotPath != "/api/v1/computing/inference/request-management?x=1" {
		t.Fatalf("status %d path %q", status, gotPath)
	}
	for view, path := range nodeViewPaths {
		if _, ok, _ := fetchPeerRead(ctx, peers, "gb10", path, ""); !ok {
			t.Errorf("view %s maps to %q, which a peer read does not permit", view, path)
		}
	}
	for _, v := range computing.SupplierViews {
		if nodeViewPaths[v] == "" {
			t.Errorf("a node has no read for view %s", v)
		}
	}
	if status, _ := supplierView(ctx, nil, peers, "node:gone", "models", computing.SupplierViewQuery{}, ""); status != 502 {
		t.Fatalf("unreachable node answered %d", status)
	}
	for _, bad := range [][2]string{{"node:nobody", "models"}, {"node:gb10", "settings"}, {"gb10", "models"}, {"other:gb10", "models"}} {
		if status, _ := supplierView(ctx, nil, peers, bad[0], bad[1], computing.SupplierViewQuery{}, ""); status != 404 {
			t.Errorf("%v answered %d", bad, status)
		}
	}
}
