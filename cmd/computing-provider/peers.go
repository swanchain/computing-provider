package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
