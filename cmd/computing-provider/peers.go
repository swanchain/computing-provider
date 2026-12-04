package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/swanchain/computing-provider-v2/conf"
)

// maxPeerResponse bounds what one peer answer may hold. A status or model
// list is a few kilobytes; a peer is a machine the operator named, but a
// misconfigured URL must not be able to fill this node's memory.
const maxPeerResponse = 4 << 20

// getPeerJSON reads one read-only API path from a peer node into into.
func getPeerJSON(ctx context.Context, client *http.Client, p conf.Peer, path string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.URL, "/")+path, nil)
	if err != nil {
		return err
	}
	if p.Token != "" {
		req.Header.Set("Authorization", "Bearer "+p.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxPeerResponse)).Decode(into)
}

// peerModel is one model as a peer node reports it.
type peerModel struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	Health    string `json:"health"`
	Enabled   bool   `json:"enabled"`
	LocalOnly bool   `json:"local_only"`
}

// peerNode is what the dashboard shows for another of the provider's
// machines: whether it is connected to the hub and what it serves. A peer
// that cannot be read is reported with its error, never dropped.
type peerNode struct {
	Name                string      `json:"name"`
	Error               string      `json:"error,omitempty"`
	NodeName            string      `json:"node_name,omitempty"`
	Version             string      `json:"version,omitempty"`
	Connected           *bool       `json:"connected,omitempty"`
	RegisteredModels    []string    `json:"registered_models"`
	HubRegisteredModels []string    `json:"hub_registered_models"`
	Models              []peerModel `json:"models"`
}

// fetchPeerNodes reads each peer's status and models in parallel, in the
// order the peers are configured.
func fetchPeerNodes(ctx context.Context, peers []conf.Peer) []peerNode {
	client := &http.Client{Timeout: 10 * time.Second}
	out := make([]peerNode, len(peers))
	done := make(chan struct{}, len(peers))
	for i, p := range peers {
		go func(i int, p conf.Peer) {
			defer func() { done <- struct{}{} }()
			n := peerNode{Name: p.Name, RegisteredModels: []string{}, HubRegisteredModels: []string{}, Models: []peerModel{}}
			var status struct {
				Connected           *bool    `json:"connected"`
				NodeName            string   `json:"node_name"`
				Version             string   `json:"version"`
				RegisteredModels    []string `json:"registered_models"`
				HubRegisteredModels []string `json:"hub_registered_models"`
			}
			var models struct {
				Models []struct {
					ID          string `json:"id"`
					StateString string `json:"state_string"`
					Health      string `json:"health_string"`
					Enabled     bool   `json:"enabled"`
					LocalOnly   bool   `json:"local_only"`
				} `json:"models"`
			}
			if err := getPeerJSON(ctx, client, p, "/api/v1/computing/inference/status", &status); err != nil {
				n.Error = err.Error()
				out[i] = n
				return
			}
			n.Connected, n.NodeName, n.Version = status.Connected, status.NodeName, status.Version
			if status.RegisteredModels != nil {
				n.RegisteredModels = status.RegisteredModels
			}
			if status.HubRegisteredModels != nil {
				n.HubRegisteredModels = status.HubRegisteredModels
			}
			if err := getPeerJSON(ctx, client, p, "/api/v1/computing/inference/models", &models); err != nil {
				n.Error = "models: " + err.Error()
			}
			for _, m := range models.Models {
				n.Models = append(n.Models, peerModel{ID: m.ID, State: m.StateString, Health: m.Health, Enabled: m.Enabled, LocalOnly: m.LocalOnly})
			}
			out[i] = n
		}(i, p)
	}
	for range peers {
		<-done
	}
	return out
}

// peerRequestParams are the request-history filters forwarded to a peer;
// nothing else from the caller's query reaches it.
var peerRequestParams = []string{"limit", "offset", "model", "source"}

// fetchPeerRequests reads one page of a named peer's request history. Only a
// peer named in config.toml can be read, so the caller chooses a machine, never
// a URL. ok is false when no peer has that name.
func fetchPeerRequests(ctx context.Context, peers []conf.Peer, name string, query url.Values) (page json.RawMessage, ok bool, err error) {
	for _, p := range peers {
		if p.Name != name {
			continue
		}
		q := url.Values{}
		for _, k := range peerRequestParams {
			if v := query.Get(k); v != "" {
				q.Set(k, v)
			}
		}
		path := "/api/v1/computing/inference/requests"
		if enc := q.Encode(); enc != "" {
			path += "?" + enc
		}
		err = getPeerJSON(ctx, &http.Client{Timeout: 10 * time.Second}, p, path, &page)
		return page, true, err
	}
	return nil, false, nil
}

// peerReads are the read-only API paths the dashboard may read from a peer,
// relative to /api/v1/computing/inference/. A model ID is one escaped path
// segment. Nothing that changes a node is here, and nothing can be added by
// the caller: the path must match one of these exactly.
var peerReads = regexp.MustCompile(`^(status|metrics|metrics/history|models|models/[^/?#]+(/(health|metrics))?|health|` +
	`request-management|ratelimit|concurrency|retries|earnings|earnings/history|usage/history|hub/models|` +
	`proxy-accounts|routes|requests|logs|` +
	// A peer's supplier list and the views of its suppliers, except a log:
	// that needs the viewer role, which is checked for the plain logs read.
	`suppliers|suppliers/[^/?#]+/(models|requests|routes|usage|capacity|hardware|accounts))$`)

// peerReadNeedsViewer are the peer reads that need the viewer role on this
// node, as the same read of this node does.
var peerReadNeedsViewer = map[string]bool{"logs": true}

// fetchPeerRead reads one allowlisted path from a named peer. escapedPath is
// the path after /inference/ exactly as the caller escaped it. ok is false
// when no peer has that name or the path is not a permitted read.
func fetchPeerRead(ctx context.Context, peers []conf.Peer, name, escapedPath, rawQuery string) (body json.RawMessage, ok bool, err error) {
	if !peerReads.MatchString(escapedPath) || strings.Contains(escapedPath, "..") {
		return nil, false, nil
	}
	for _, p := range peers {
		if p.Name != name {
			continue
		}
		path := "/api/v1/computing/inference/" + escapedPath
		if rawQuery != "" {
			path += "?" + rawQuery
		}
		err = getPeerJSON(ctx, &http.Client{Timeout: 20 * time.Second}, p, path, &body)
		return body, true, err
	}
	return nil, false, nil
}
