package main

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/swanchain/computing-provider-v2/conf"
	"github.com/swanchain/computing-provider-v2/internal/computing"
)

// mergedRoutes is the route map of this node and every peer, each link and
// backend tagged with the machine it belongs to.
type mergedRoutes struct {
	computing.RouteMap
	Machines []string          `json:"machines"`
	Errors   map[string]string `json:"errors,omitempty"`
}

// mergeRoutes reads every peer's own route map over the same window and puts
// it beside this node's. Each machine is read only from its own /routes, so a
// model served elsewhere appears with the backend that actually served it.
func mergeRoutes(ctx context.Context, local computing.RouteMap, nodeName string, peers []conf.Peer) mergedRoutes {
	self := nodeName
	known := map[string]bool{}
	for _, p := range peers {
		known[p.Name] = true
	}
	for known[self] {
		self += " (this node)"
	}
	out := mergedRoutes{RouteMap: computing.RouteMap{Window: local.Window, Since: local.Since}, Machines: append([]string{self}, peerNames(peers)...)}
	add := func(machine string, m computing.RouteMap) {
		for _, l := range m.Links {
			l.Machine = machine
			out.Links = append(out.Links, l)
		}
		for _, b := range m.Backends {
			b.Machine = machine
			out.Backends = append(out.Backends, b)
		}
	}
	add(self, local)

	type result struct {
		m   computing.RouteMap
		err error
	}
	results := make([]result, len(peers))
	done := make(chan struct{}, len(peers))
	client := &http.Client{Timeout: 10 * time.Second}
	for i, p := range peers {
		go func(i int, p conf.Peer) {
			defer func() { done <- struct{}{} }()
			path := "/api/v1/computing/inference/routes?" + url.Values{"window": {local.Window}}.Encode()
			results[i].err = getPeerJSON(ctx, client, p, path, &results[i].m)
		}(i, p)
	}
	for range peers {
		<-done
	}
	for i, r := range results {
		if r.err != nil {
			if out.Errors == nil {
				out.Errors = map[string]string{}
			}
			out.Errors[peers[i].Name] = r.err.Error()
			continue
		}
		add(peers[i].Name, r.m)
	}
	if out.Links == nil {
		out.Links = []computing.RouteLink{}
	}
	if out.Backends == nil {
		out.Backends = []computing.RouteBackend{}
	}
	return out
}
