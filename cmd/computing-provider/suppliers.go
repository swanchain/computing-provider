package main

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/swanchain/computing-provider-v2/conf"
	"github.com/swanchain/computing-provider-v2/internal/computing"
)

const peerAPI = "/api/v1/computing/inference/"

// nodeViewPaths maps each supplier view to the read of a node that answers
// it. Every path is one fetchPeerRead permits.
var nodeViewPaths = map[string]string{
	"models":   "models",
	"requests": "requests",
	"routes":   "routes",
	"usage":    "usage/history",
	"capacity": "request-management",
	"hardware": "metrics",
	"accounts": "proxy-accounts",
	"logs":     "logs",
	"status":   "status",
	"earnings": "earnings",
	"platform": "hub/models",
	"history":  "metrics/history",
}

// nodeViewPath is the read that answers view on a node, or "" when the view
// needs a model and none was named.
func nodeViewPath(view, model string) string {
	if view == "model" {
		if model == "" {
			return ""
		}
		return "models/" + url.PathEscape(model) + "/metrics"
	}
	return nodeViewPaths[view]
}

// nodeSuppliers lists the peer nodes as suppliers, from each one's own
// status and model list.
func nodeSuppliers(nodes []peerNode) []computing.Supplier {
	out := make([]computing.Supplier, 0, len(nodes))
	for _, n := range nodes {
		s := computing.Supplier{
			ID: computing.NodeSupplierID(n.Name), Kind: computing.SupplierNode, Name: n.Name,
			Engine: "computing-provider", Machine: n.Name, Models: []string{},
			Health: "unknown", Error: n.Error, Views: computing.NodeViews(n.Connected != nil),
		}
		if n.Connected != nil {
			s.Health = "down"
			if *n.Connected {
				s.Health = "up"
			}
		}
		// What it offers: every model it has enabled for the hub, registered
		// or not yet, so a model that is failing is still listed.
		seen := map[string]bool{}
		for _, id := range n.HubRegisteredModels {
			seen[id] = true
		}
		for _, m := range n.Models {
			if m.Enabled && !m.LocalOnly {
				seen[m.ID] = true
			}
		}
		for id := range seen {
			s.Models = append(s.Models, id)
		}
		sort.Strings(s.Models)
		out = append(out, s)
	}
	return out
}

// peerBackendID is the ID, on this node, of a backend that belongs to a peer.
func peerBackendID(origin, peer string) string {
	return computing.BackendSupplierID(origin) + "@" + peer
}

// peerBackendSuppliers lists a peer's backends, as the peer itself lists
// them. ok is false when the peer could not be asked or runs a build without
// the supplier list.
func peerBackendSuppliers(ctx context.Context, p conf.Peer) (out []computing.Supplier, ok bool) {
	var list computing.SupplierList
	if getPeerJSON(ctx, &http.Client{Timeout: 10 * time.Second}, p, peerAPI+"suppliers", &list) != nil {
		return nil, false
	}
	for _, s := range list.Suppliers {
		// Only its own backends: a peer's view of its peers is not ours.
		if s.Kind != computing.SupplierBackend || strings.Contains(strings.TrimPrefix(s.ID, computing.SupplierBackend+":"), "@") {
			continue
		}
		s.ID, s.Machine, s.RoutedThrough = s.ID+"@"+p.Name, p.Name, p.Name
		out = append(out, s)
	}
	return out, true
}

// listSuppliers is everything serving models that this node can show: itself
// and its backends, then each peer node and that peer's backends.
func listSuppliers(ctx context.Context, svc *computing.InferenceService, self string, peers []conf.Peer) computing.SupplierList {
	out := []computing.Supplier{}
	if svc != nil {
		out = append(append(out, svc.SelfSupplier(self)), svc.BackendSuppliers(self)...)
	}

	backends := make([][]computing.Supplier, len(peers))
	listed := make([]bool, len(peers))
	var wg sync.WaitGroup
	for i, p := range peers {
		wg.Add(1)
		go func(i int, p conf.Peer) {
			defer wg.Done()
			backends[i], listed[i] = peerBackendSuppliers(ctx, p)
		}(i, p)
	}
	nodes := nodeSuppliers(fetchPeerNodes(ctx, peers))
	wg.Wait()
	for i, n := range nodes {
		// A peer configured under this node's own name cannot be told from
		// it by ID; this node keeps the name.
		if n.Name == self {
			continue
		}
		if !listed[i] && n.Error == "" {
			n.Note = n.Name + " did not list its backends; it may run a build without the supplier list."
		}
		out = append(out, n)
		out = append(out, backends[i]...)
	}
	return computing.SupplierList{Suppliers: out, Views: computing.SupplierViews}
}

var errNoSupplier = map[string]string{"error": "no such supplier or view"}

// supplierView reads one view of one supplier. status is the HTTP status to
// answer with: 404 for an unknown supplier or view, 200 with
// {"state":"not_provided"} for a view that kind of supplier does not have,
// 502 when a node could not be read. A non-empty localPath means the view is
// this node's own read at that path; the caller redirects there, so that the
// path's own access rules apply and no second way into it exists.
func supplierView(ctx context.Context, svc *computing.InferenceService, self string, peers []conf.Peer, id, view string, q computing.SupplierViewQuery, rawQuery string) (status int, body any, localPath string) {
	known := false
	for _, v := range computing.SupplierViews {
		known = known || v == view
	}
	kind, rest, found := strings.Cut(id, ":")
	if !known || !found {
		return 404, errNoSupplier, ""
	}
	notProvided := map[string]string{"state": computing.ViewNotProvided}
	switch kind {
	case computing.SupplierNode:
		path := nodeViewPath(view, q.Model)
		if path == "" {
			return 404, errNoSupplier, ""
		}
		if rest == self {
			return 0, nil, path
		}
		data, ok, err := fetchPeerRead(ctx, peers, rest, path, rawQuery)
		switch {
		case !ok:
			return 404, errNoSupplier, ""
		case err != nil:
			return 502, map[string]string{"state": computing.ViewError, "error": rest + ": " + err.Error()}, ""
		}
		return 200, data, ""
	case computing.SupplierBackend:
		if i := strings.LastIndex(rest, "@"); i >= 0 {
			return peerBackendView(ctx, peers, rest[:i], rest[i+1:], view, rawQuery)
		}
		if svc == nil {
			return 404, errNoSupplier, ""
		}
		data, ok, provided := svc.BackendSupplierView(ctx, rest, view, q)
		switch {
		case !ok:
			return 404, errNoSupplier, ""
		case !provided:
			return 200, notProvided, ""
		}
		return 200, data, ""
	}
	return 404, errNoSupplier, ""
}

// peerBackendView reads one view of a peer's backend from the peer's own
// supplier API.
func peerBackendView(ctx context.Context, peers []conf.Peer, origin, peer, view string, rawQuery string) (int, any, string) {
	// A peer's log is not read through one of its backends: a node's log
	// needs the viewer role and a backend has none to show.
	if view == "logs" {
		for _, p := range peers {
			if p.Name == peer {
				return 200, map[string]string{"state": computing.ViewNotProvided}, ""
			}
		}
		return 404, errNoSupplier, ""
	}
	path := "suppliers/" + url.PathEscape(computing.BackendSupplierID(origin)) + "/" + view
	data, ok, err := fetchPeerRead(ctx, peers, peer, path, rawQuery)
	switch {
	case !ok:
		return 404, errNoSupplier, ""
	case err != nil:
		return 502, map[string]string{"state": computing.ViewError, "error": peer + ": " + err.Error()}, ""
	}
	return 200, data, ""
}
