package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/swanchain/computing-provider-v2/internal/market"
	"github.com/swanchain/computing-provider-v2/internal/vram"
)

// The marketplace publishes no VRAM requirement, so recommend-models must size
// models itself the way `inference plan` does. It used to show every model as
// "unknown", and --compatible-only hid nothing.
func TestRecommendModelsSizesUnpublishedModels(t *testing.T) {
	marketSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":0,"data":{"models":[
			{"model_id":"small/7B","requests_24h":5},
			{"model_id":"big/70B","requests_24h":9},
			{"model_id":"known/Model","min_vram_gb":12,"vram_known":true},
			{"model_id":"gone/Model"}
		]}}`))
	}))
	defer marketSrv.Close()

	hfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "small/7B") && strings.HasPrefix(r.URL.Path, "/api/models/"):
			w.Write([]byte(`{"safetensors":{"total":7615616512,"parameters":{"BF16":7615616512}}}`))
		case strings.Contains(r.URL.Path, "big/70B") && strings.HasPrefix(r.URL.Path, "/api/models/"):
			w.Write([]byte(`{"safetensors":{"total":70553706496,"parameters":{"BF16":70553706496}}}`))
		case strings.HasSuffix(r.URL.Path, "config.json") && !strings.Contains(r.URL.Path, "gone/"):
			w.Write([]byte(`{"num_hidden_layers":28,"hidden_size":3584,"num_attention_heads":28,"num_key_value_heads":4,"max_position_embeddings":32768}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer hfSrv.Close()

	prev := newVRAMHub
	newVRAMHub = func() *vram.Hub { return &vram.Hub{BaseURL: hfSrv.URL} }
	defer func() { newVRAMHub = prev }()

	sizing := demandSizing{ctx: context.Background(), cpRepoPath: t.TempDir(), vramPerGPU: 24}
	entries, notes, err := fetchModelDemand(sizing, marketSrv.URL, "", 24, false)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]modelDemandEntry{}
	for _, e := range entries {
		got[e.ModelID] = e
	}

	if e := got["small/7B"]; e.VRAMFit != market.FitFits || !e.Compatible || e.EstimatedVRAMGiB <= 0 || e.VRAMSource != string(vram.SourceDerived) {
		t.Errorf("7B in 24 GB: %+v, want a derived fit", e)
	}
	if e := got["big/70B"]; e.VRAMFit != market.FitTooLarge || e.Compatible {
		t.Errorf("70B in 24 GB: %+v, want too large", e)
	}
	if e := got["known/Model"]; e.VRAMSource != vramFromMarketplace || e.vramLabel() != "12 GB" || e.VRAMFit != market.FitFits {
		t.Errorf("published requirement: %+v (%s), want the marketplace's figure", e, e.vramLabel())
	}
	if e := got["gone/Model"]; e.VRAMFit != market.FitUnknown || e.vramLabel() != "unknown" {
		t.Errorf("unsizeable model: %+v, want unknown", e)
	}
	if len(notes) == 0 {
		t.Error("no notes saying how the figures were arrived at")
	}

	// --compatible-only hides what is known not to fit, and keeps unknowns.
	entries, _, err = fetchModelDemand(sizing, marketSrv.URL, "", 24, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.ModelID == "big/70B" {
			t.Error("--compatible-only kept a model derived as too large")
		}
	}
	if len(entries) != 3 {
		t.Errorf("--compatible-only kept %d models, want 3", len(entries))
	}
}

// With no VRAM budget nothing is sized: every derived model would read "too
// large", which is worse than unknown.
func TestRecommendModelsWithoutHardwareLeavesUnknown(t *testing.T) {
	marketSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":0,"data":{"models":[{"model_id":"small/7B"}]}}`))
	}))
	defer marketSrv.Close()
	prev := newVRAMHub
	newVRAMHub = func() *vram.Hub {
		t.Error("model hub consulted with no budget")
		return &vram.Hub{BaseURL: "http://127.0.0.1:1"}
	}
	defer func() { newVRAMHub = prev }()

	entries, _, err := fetchModelDemand(demandSizing{cpRepoPath: t.TempDir()}, marketSrv.URL, "", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].VRAMFit != market.FitUnknown {
		t.Errorf("got %+v, want one unknown entry", entries)
	}
}
