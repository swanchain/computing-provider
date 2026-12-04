package main

import (
	"context"
	"encoding/json"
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

// peerBackendSuppliers lists a peer's backends. A peer that has the supplier
// list is asked for it. One that does not is described from its route map,
// which names each backend with its models and health, and from its proxy
// accounts, which say which of those backends are proxies; the engine of the
// rest is not known from here, since they listen on the peer's own loopback.
func peerBackendSuppliers(ctx context.Context, p conf.Peer) []computing.Supplier {
	client := &http.Client{Timeout: 10 * time.Second}
	out := []computing.Supplier{}
	var list computing.SupplierList
	if getPeerJSON(ctx, client, p, peerAPI+"suppliers", &list) == nil {
		for _, s := range list.Suppliers {
			// Only its own backends: a peer's view of its peers is not ours.
			if s.Kind != computing.SupplierBackend || strings.Contains(strings.TrimPrefix(s.ID, computing.SupplierBackend+":"), "@") {
				continue
			}
			s.ID, s.Machine, s.RoutedThrough = s.ID+"@"+p.Name, p.Name, p.Name
			out = append(out, s)
		}
		return out
	}
	var routes computing.RouteMap
	if getPeerJSON(ctx, client, p, peerAPI+"routes?window=5m", &routes) != nil {
		return out
	}
	proxies := map[string]bool{}
	var accounts computing.ProxyAccountsReport
	if getPeerJSON(ctx, client, p, peerAPI+"proxy-accounts", &accounts) == nil {
		for _, inst := range accounts.Instances {
			proxies[computing.BackendOrigin(inst.Endpoint)] = true
		}
	}
	for _, b := range routes.Backends {
		s := computing.Supplier{
			ID: peerBackendID(b.Endpoint, p.Name), Kind: computing.SupplierBackend,
			Name:   strings.TrimPrefix(strings.TrimPrefix(b.Endpoint, "http://"), "https://"),
			Engine: "unknown", Machine: p.Name, RoutedThrough: p.Name, Roles: b.Roles,
			Models: append([]string{}, b.Models...), Health: b.Health, Error: b.Error, Views: computing.NoViews(),
			Note: p.Name + " runs a build without the supplier list, so only its " + map[bool]string{true: "models, routes and accounts", false: "models and routes"}[proxies[b.Endpoint]] + " are read for this backend.",
		}
		s.Views["models"], s.Views["routes"] = computing.ViewProvided, computing.ViewProvided
		if proxies[b.Endpoint] {
			s.Engine, s.Views["accounts"] = "cliproxy", computing.ViewProvided
		}
		sort.Strings(s.Models)
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// listSuppliers is everything serving models that this node can show: itself
// and its backends, then each peer node and that peer's backends.
func listSuppliers(ctx context.Context, svc *computing.InferenceService, self string, peers []conf.Peer) computing.SupplierList {
	out := []computing.Supplier{svc.SelfSupplier(self)}
	out = append(out, svc.BackendSuppliers(self)...)

	backends := make([][]computing.Supplier, len(peers))
	var wg sync.WaitGroup
	for i, p := range peers {
		wg.Add(1)
		go func(i int, p conf.Peer) {
			defer wg.Done()
			backends[i] = peerBackendSuppliers(ctx, p)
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
		if rest == self {
			return 0, nil, nodeViewPaths[view]
		}
		data, ok, err := fetchPeerRead(ctx, peers, rest, nodeViewPaths[view], rawQuery)
		switch {
		case !ok:
			return 404, errNoSupplier, ""
		case err != nil:
			return 502, map[string]string{"state": computing.ViewError, "error": rest + ": " + err.Error()}, ""
		}
		return 200, data, ""
	case computing.SupplierBackend:
		if i := strings.LastIndex(rest, "@"); i >= 0 {
			return peerBackendView(ctx, peers, rest[:i], rest[i+1:], view, q, rawQuery)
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

// peerBackendView reads one view of a peer's backend: from the peer's own
// supplier API when it has one, otherwise from what its route map and proxy
// accounts say about that backend.
func peerBackendView(ctx context.Context, peers []conf.Peer, origin, peer, view string, q computing.SupplierViewQuery, rawQuery string) (int, any, string) {
	var p *conf.Peer
	for i := range peers {
		if peers[i].Name == peer {
			p = &peers[i]
		}
	}
	// A peer's log is not read through one of its backends: a node's log
	// needs the viewer role and a backend has none to show.
	if p == nil {
		return 404, errNoSupplier, ""
	}
	notProvided := map[string]string{"state": computing.ViewNotProvided}
	if view == "logs" {
		return 200, notProvided, ""
	}
	path := "suppliers/" + url.PathEscape(computing.BackendSupplierID(origin)) + "/" + view
	if data, ok, err := fetchPeerRead(ctx, peers, peer, path, rawQuery); ok && err == nil {
		return 200, data, ""
	}
	failed := func(err error) (int, any, string) {
		return 502, map[string]string{"state": computing.ViewError, "error": peer + ": " + err.Error()}, ""
	}
	client := &http.Client{Timeout: 10 * time.Second}
	switch view {
	case "models":
		var all struct {
			Models []json.RawMessage `json:"models"`
		}
		if err := getPeerJSON(ctx, client, *p, peerAPI+"models", &all); err != nil {
			return failed(err)
		}
		out := []json.RawMessage{}
		for _, raw := range all.Models {
			var m struct {
				Endpoint      string `json:"endpoint"`
				LocalEndpoint string `json:"local_endpoint"`
			}
			if json.Unmarshal(raw, &m) == nil && (computing.BackendOrigin(m.Endpoint) == origin || (m.LocalEndpoint != "" && computing.BackendOrigin(m.LocalEndpoint) == origin)) {
				out = append(out, raw)
			}
		}
		return 200, map[string]any{"models": out}, ""
	case "routes":
		var m computing.RouteMap
		if err := getPeerJSON(ctx, client, *p, peerAPI+"routes?"+url.Values{"window": {q.Window}}.Encode(), &m); err != nil {
			return failed(err)
		}
		out := computing.RouteMap{Window: m.Window, Since: m.Since, Links: []computing.RouteLink{}, Backends: []computing.RouteBackend{}}
		for _, b := range m.Backends {
			if b.Endpoint == origin {
				out.Backends = append(out.Backends, b)
			}
		}
		if len(out.Backends) == 0 {
			return 404, errNoSupplier, ""
		}
		for _, l := range m.Links {
			if l.Backend == origin {
				out.Links = append(out.Links, l)
			}
		}
		return 200, out, ""
	case "accounts":
		var report computing.ProxyAccountsReport
		if err := getPeerJSON(ctx, client, *p, peerAPI+"proxy-accounts", &report); err != nil {
			return failed(err)
		}
		out := computing.ProxyAccountsReport{Instances: []computing.ProxyInstance{}}
		for _, inst := range report.Instances {
			if computing.BackendOrigin(inst.Endpoint) == origin {
				out.Instances = append(out.Instances, inst)
			}
		}
		if len(out.Instances) == 0 {
			return 200, notProvided, ""
		}
		return 200, out, ""
	}
	return 200, notProvided, ""
}
