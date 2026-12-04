package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swanchain/computing-provider-v2/conf"
	"github.com/swanchain/computing-provider-v2/internal/computing"
)

var t0 = time.Date(2026, 12, 4, 5, 0, 0, 0, time.UTC)

// fakeLocal holds rows newest first and answers single-value filters.
func fakeLocal(rows []computing.RequestMetric) localHistory {
	return func(q computing.RequestHistoryQuery) computing.RequestHistoryPage {
		var m []computing.RequestMetric
		for _, r := range rows {
			if (q.Model == "" || r.Model == q.Model) && (q.Source == "" || string(r.Source) == q.Source) {
				m = append(m, r)
			}
		}
		page := computing.RequestHistoryPage{Total: len(m), Limit: q.Limit, Offset: q.Offset, Requests: []computing.RequestMetric{}}
		for i := q.Offset; i < len(m) && i < q.Offset+q.Limit; i++ {
			page.Requests = append(page.Requests, m[i])
		}
		return page
	}
}

// fakePeer serves /requests the way a node does, single-value filters only;
// it records every query it was sent.
func fakePeer(t *testing.T, rows []map[string]any, seen *[]string) *httptest.Server {
	var mu sync.Mutex
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		*seen = append(*seen, r.URL.RawQuery)
		mu.Unlock()
		if len(q["model"]) > 1 || len(q["source"]) > 1 {
			t.Errorf("peer sent a multi-value filter: %s", r.URL.RawQuery)
		}
		var m []map[string]any
		for _, row := range rows {
			if (q.Get("model") == "" || row["model"] == q.Get("model")) && (q.Get("source") == "" || row["source"] == q.Get("source")) {
				m = append(m, row)
			}
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		page := []map[string]any{}
		for i := offset; i < len(m) && i < offset+limit; i++ {
			page = append(page, m[i])
		}
		json.NewEncoder(w).Encode(map[string]any{"requests": page, "total": len(m)})
	}))
}

func ids(p mergedPage) string {
	var out []string
	for _, r := range p.Requests {
		out = append(out, r["machine"].(string)+":"+r["request_id"].(string))
	}
	return strings.Join(out, ",")
}

func fixture(t *testing.T) (localHistory, []conf.Peer, *[]string, func()) {
	local := fakeLocal([]computing.RequestMetric{
		{RequestID: "l1", Model: "zai-org/GLM-4.7-Flash", Source: computing.SourceHub, StartTime: t0.Add(-1 * time.Minute)},
		{RequestID: "l2", Model: "zai-org/GLM-4.7-Flash", Source: computing.SourceLocal, StartTime: t0.Add(-3 * time.Minute)},
		{RequestID: "l3", Model: "openai/gpt-6-sol", Source: computing.SourceHub, StartTime: t0.Add(-5 * time.Minute)},
	})
	seen := &[]string{}
	peer := fakePeer(t, []map[string]any{
		{"request_id": "g1", "model": "Qwen/Qwen4-35B-A3B", "source": "hub", "start_time": t0.Add(-2 * time.Minute).Format(time.RFC3339Nano)},
		{"request_id": "g2", "model": "Qwen/Qwen4-35B-A3B", "source": "health", "start_time": t0.Add(-4 * time.Minute).Format(time.RFC3339Nano)},
	}, seen)
	return local, []conf.Peer{{Name: "nova-gb10", URL: peer.URL}}, seen, peer.Close
}

func TestMergedDefaultIsEveryMachineNewestFirst(t *testing.T) {
	local, peers, _, done := fixture(t)
	defer done()
	p, err := mergeRequests(context.Background(), local, "Nova Provider", peers, mergedQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(p); got != "Nova Provider:l1,nova-gb10:g1,Nova Provider:l2,nova-gb10:g2,Nova Provider:l3" {
		t.Fatalf("order %s", got)
	}
	if p.Total != 5 || p.MaxDepth != maxMergedDepth || strings.Join(p.Machines, ",") != "Nova Provider,nova-gb10" {
		t.Fatalf("total %d depth %d machines %v", p.Total, p.MaxDepth, p.Machines)
	}
}

func TestMergedMultiSelectUsesSingleValueReads(t *testing.T) {
	local, peers, seen, done := fixture(t)
	defer done()
	p, err := mergeRequests(context.Background(), local, "Nova Provider", peers, mergedQuery{
		Models: []string{"zai-org/GLM-4.7-Flash", "Qwen/Qwen4-35B-A3B"}, Sources: []string{"hub", "local"}, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(p); got != "Nova Provider:l1,nova-gb10:g1,Nova Provider:l2" {
		t.Fatalf("filtered %s", got)
	}
	if p.Total != 3 {
		t.Fatalf("total %d, want 3 (combinations are disjoint)", p.Total)
	}
	if len(*seen) != 4 {
		t.Fatalf("peer reads %v, want one per model x source", *seen)
	}
}

func TestMergedPagingAndDepth(t *testing.T) {
	local, peers, _, done := fixture(t)
	defer done()
	p, err := mergeRequests(context.Background(), local, "Nova Provider", peers, mergedQuery{Limit: 2, Offset: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(p); got != "Nova Provider:l2,nova-gb10:g2" {
		t.Fatalf("page 2 %s", got)
	}
	if _, err := mergeRequests(context.Background(), local, "Nova Provider", peers, mergedQuery{Limit: 25, Offset: maxMergedDepth}); err == nil {
		t.Fatal("merged page beyond the depth limit was served")
	}
	// One machine, one model, one source pages through its source directly.
	p, err = mergeRequests(context.Background(), local, "Nova Provider", peers, mergedQuery{Machines: []string{"Nova Provider"}, Limit: 1, Offset: 2})
	if err != nil || ids(p) != "Nova Provider:l3" || p.MaxDepth != 0 || p.Total != 3 {
		t.Fatalf("single stream: %s depth %d total %d err %v", ids(p), p.MaxDepth, p.Total, err)
	}
	if _, err := mergeRequests(context.Background(), local, "Nova Provider", peers, mergedQuery{Machines: []string{"Nova Provider"}, Limit: 25, Offset: 5000}); err != nil {
		t.Fatalf("single stream refused a deep page: %v", err)
	}
}

func TestMergedRejectsAndReportsFailures(t *testing.T) {
	local, peers, _, done := fixture(t)
	defer done()
	for _, q := range []mergedQuery{{Machines: []string{"elsewhere"}}, {Sources: []string{"customer"}}} {
		if _, err := mergeRequests(context.Background(), local, "Nova Provider", peers, q); err == nil {
			t.Fatalf("accepted %+v", q)
		}
	}
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	p, err := mergeRequests(context.Background(), local, "Nova Provider", append(peers, conf.Peer{Name: "down", URL: dead.URL}), mergedQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if p.Errors["down"] == "" || p.Total != 5 {
		t.Fatalf("an unreachable machine should be named and leave the rest: errors %v total %d", p.Errors, p.Total)
	}
}

func TestMergedPeerNamedLikeThisNodeDoesNotShadowIt(t *testing.T) {
	local, peers, _, done := fixture(t)
	defer done()
	peers[0].Name = "Nova Provider"
	p, err := mergeRequests(context.Background(), local, "Nova Provider", peers, mergedQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if p.Total != 5 || p.Machines[0] != "Nova Provider (this node)" {
		t.Fatalf("total %d machines %v: local history lost or peer read twice", p.Total, p.Machines)
	}
}

func TestMergedTiesPageWithoutRepeatsOrGaps(t *testing.T) {
	// Two rows at the same instant on this node, in the order its store pages
	// them, plus an empty peer stream so the merged path is taken.
	local := fakeLocal([]computing.RequestMetric{
		{RequestID: "b", Model: "m", Source: computing.SourceHub, StartTime: t0},
		{RequestID: "a", Model: "m", Source: computing.SourceHub, StartTime: t0},
	})
	seen := &[]string{}
	peer := fakePeer(t, nil, seen)
	defer peer.Close()
	peers := []conf.Peer{{Name: "p", URL: peer.URL}}
	var got []string
	for off := 0; off < 2; off++ {
		p, err := mergeRequests(context.Background(), local, "n", peers, mergedQuery{Limit: 1, Offset: off})
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, ids(p))
	}
	if strings.Join(got, ",") != "n:b,n:a" {
		t.Fatalf("pages %v, want each row once in the store's order", got)
	}
}

func TestMergedRepeatedAndBlankFiltersCountOnce(t *testing.T) {
	local, peers, _, done := fixture(t)
	defer done()
	p, err := mergeRequests(context.Background(), local, "Nova Provider", peers, mergedQuery{
		Machines: []string{"Nova Provider", "Nova Provider"},
		Models:   []string{"", "zai-org/GLM-4.7-Flash", "zai-org/GLM-4.7-Flash"},
		Limit:    10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.Total != 2 || ids(p) != "Nova Provider:l1,Nova Provider:l2" {
		t.Fatalf("total %d rows %s", p.Total, ids(p))
	}
}

func TestMergedHugeOffsetIsRefused(t *testing.T) {
	local, peers, _, done := fixture(t)
	defer done()
	if _, err := mergeRequests(context.Background(), local, "Nova Provider", peers, mergedQuery{Limit: 25, Offset: int(^uint(0) >> 1)}); err == nil {
		t.Fatal("an offset that overflows offset+limit passed the depth check")
	}
}
