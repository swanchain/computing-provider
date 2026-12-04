package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/swanchain/computing-provider-v2/conf"
)

func TestFetchPeerReadAllowsOnlyListedReads(t *testing.T) {
	var gotPath, gotAuth string
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.EscapedPath()+"?"+r.URL.RawQuery, r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer peer.Close()
	peers := []conf.Peer{{Name: "gb10", URL: peer.URL, Token: "view"}}
	ctx := context.Background()

	body, ok, err := fetchPeerRead(ctx, peers, "gb10", "models/Qwen%2FQwen4-35B-A3B/metrics", "x=1")
	if !ok || err != nil || string(body) != `{"ok":true}` {
		t.Fatalf("ok %v err %v body %s", ok, err, body)
	}
	if gotPath != "/api/v1/computing/inference/models/Qwen%2FQwen4-35B-A3B/metrics?x=1" || gotAuth != "Bearer view" {
		t.Fatalf("peer saw %q auth %q", gotPath, gotAuth)
	}
	for _, good := range []string{"status", "metrics/history", "logs", "proxy-accounts", "hub/models", "models"} {
		if _, ok, _ := fetchPeerRead(ctx, peers, "gb10", good, ""); !ok {
			t.Errorf("%s should be readable", good)
		}
	}
	for _, bad := range []string{
		"settings", "models/x/enable", "models/x/placement", "proxy-accounts/remove", "peers/gb10/read/status",
		"../debug/pprof", "models/../settings", "status/../settings", "models/a/b/metrics", "", "status?x", "debug/pprof",
	} {
		gotPath = ""
		if _, ok, _ := fetchPeerRead(ctx, peers, "gb10", bad, ""); ok || gotPath != "" {
			t.Errorf("%q reached the peer", bad)
		}
	}
	if _, ok, _ := fetchPeerRead(ctx, peers, "nobody", "status", ""); ok {
		t.Error("an unnamed machine was read")
	}
}
