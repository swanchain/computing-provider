package main

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/swanchain/computing-provider-v2/conf"
	"github.com/swanchain/computing-provider-v2/internal/computing"
)

// nodeViewPaths maps each supplier view to the read of a peer node that
// answers it. Every path is one fetchPeerRead permits.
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

// supplierView reads one view of one supplier. status is the HTTP status to
// answer with: 404 for an unknown supplier or view, 200 with
// {"state":"not_provided"} for a view that kind of supplier does not have,
// 502 when a node could not be read.
func supplierView(ctx context.Context, svc *computing.InferenceService, peers []conf.Peer, id, view string, q computing.SupplierViewQuery, rawQuery string) (status int, body any) {
	known := false
	for _, v := range computing.SupplierViews {
		known = known || v == view
	}
	kind, rest, found := strings.Cut(id, ":")
	if !known || !found {
		return 404, map[string]string{"error": "no such supplier or view"}
	}
	switch kind {
	case computing.SupplierBackend:
		data, ok, provided := svc.BackendSupplierView(ctx, rest, view, q)
		switch {
		case !ok:
			return 404, map[string]string{"error": "no such supplier or view"}
		case !provided:
			return 200, map[string]string{"state": computing.ViewNotProvided}
		}
		return 200, data
	case computing.SupplierNode:
		data, ok, err := fetchPeerRead(ctx, peers, rest, nodeViewPaths[view], rawQuery)
		switch {
		case !ok:
			return 404, map[string]string{"error": "no such supplier or view"}
		case err != nil:
			return 502, map[string]string{"state": computing.ViewError, "error": rest + ": " + err.Error()}
		}
		return 200, json.RawMessage(data)
	}
	return 404, map[string]string{"error": "no such supplier or view"}
}
