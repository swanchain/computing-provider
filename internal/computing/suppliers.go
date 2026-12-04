package computing

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// A supplier is anything this node can show serving models: a backend named
// in models.json, whatever engine runs it, or another of the provider's nodes.
// Every supplier answers the same set of views, so a page written against
// them covers all of them; a view a kind of supplier cannot answer is marked
// as such rather than left out.

// Supplier kinds.
const (
	SupplierBackend = "backend" // a models.json endpoint; requests pass through this node
	SupplierNode    = "node"    // another node, with its own connection to the hub
)

// View states.
const (
	ViewProvided    = "provided"
	ViewNotProvided = "not_provided" // this kind of supplier has no such thing
	ViewError       = "error"        // it should, and could not be read
)

// SupplierViews are the views every supplier is asked for. The last five
// are a node's own: its connection status, earnings, the platform's view of
// it, its metrics history, and the detailed metrics of one of its models
// (named by the model query parameter).
var SupplierViews = []string{"models", "requests", "routes", "usage", "capacity", "hardware", "accounts", "logs",
	"status", "earnings", "platform", "history", "model"}

// Supplier is one entry of GET /inference/suppliers.
type Supplier struct {
	// ID is "node:<name>" for a node, "backend:<origin>" for one of this
	// node's backends and "backend:<origin>@<node>" for a peer's.
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Self marks the node answering.
	Self bool `json:"self,omitempty"`
	// Engine is what serves the models: sglang, vllm, llamacpp, ollama,
	// cliproxy, computing-provider, or unknown.
	Engine string `json:"engine"`
	// Machine is the node the supplier belongs to.
	Machine string `json:"machine"`
	// RoutedThrough names the node its requests pass through: this node for a
	// backend, empty for a node, which keeps serving when this one stops.
	RoutedThrough string   `json:"routed_through"`
	Roles         []string `json:"roles,omitempty"`
	Models        []string `json:"models"`
	// Health is "up", "down" or "unknown".
	Health string `json:"health"`
	Error  string `json:"error,omitempty"`
	// Note says why less is known about this supplier than about others.
	Note  string            `json:"note,omitempty"`
	Views map[string]string `json:"views"`
}

// SupplierList is the body of GET /inference/suppliers.
type SupplierList struct {
	Suppliers []Supplier `json:"suppliers"`
	Views     []string   `json:"views"`
}

// SelfSupplier is this node as a supplier.
func (s *InferenceService) SelfSupplier(nodeName string) Supplier {
	out := Supplier{
		ID: NodeSupplierID(nodeName), Kind: SupplierNode, Name: nodeName, Self: true,
		Engine: "computing-provider", Machine: nodeName, Models: []string{}, Health: "down", Views: NodeViews(true),
	}
	if s.client != nil && s.client.IsConnected() {
		out.Health = "up"
	}
	if s.registry != nil {
		for _, m := range s.registry.GetAllModels() {
			if m.Enabled && !m.LocalOnly {
				out.Models = append(out.Models, m.ID)
			}
		}
	}
	sort.Strings(out.Models)
	return out
}

// NoViews marks every view as not provided.
func NoViews() map[string]string {
	v := map[string]string{}
	for _, name := range SupplierViews {
		v[name] = ViewNotProvided
	}
	return v
}

// BackendSupplierID is the supplier ID of a backend origin.
func BackendSupplierID(origin string) string { return SupplierBackend + ":" + origin }

// NodeSupplierID is the supplier ID of a peer node.
func NodeSupplierID(name string) string { return SupplierNode + ":" + name }

// backendViews are the views a backend answers. Usage, capacity and hardware
// are kept by the node for the whole machine, not per backend, and a model
// server's log is not read by the node; only a CLIProxyAPI has accounts.
func backendViews(engine string) map[string]string {
	v := map[string]string{}
	for _, name := range SupplierViews {
		v[name] = ViewNotProvided
	}
	v["models"], v["requests"], v["routes"] = ViewProvided, ViewProvided, ViewProvided
	if engine == "cliproxy" {
		v["accounts"] = ViewProvided
	}
	return v
}

// NodeViews are the views a node answers: all of them, or none it could be
// read for when the node itself cannot be reached.
func NodeViews(reachable bool) map[string]string {
	state := ViewProvided
	if !reachable {
		state = ViewError
	}
	v := map[string]string{}
	for _, name := range SupplierViews {
		v[name] = state
	}
	return v
}

// supplierEngines remembers what each backend origin was last identified as.
// An identified engine does not change under a running node; an unidentified
// one is asked again after supplierEngineRetry, since the server may not have
// been up yet.
type supplierEngines struct {
	mu    sync.Mutex
	known map[string]supplierEngine
}

type supplierEngine struct {
	engine string
	at     time.Time
}

const supplierEngineRetry = 10 * time.Minute

var backendEngines = supplierEngines{known: map[string]supplierEngine{}}

func (c *supplierEngines) get(origin string, probe func(string) string) string {
	c.mu.Lock()
	e, ok := c.known[origin]
	c.mu.Unlock()
	if ok && (e.engine != "unknown" || time.Since(e.at) < supplierEngineRetry) {
		return e.engine
	}
	engine := probe(origin)
	c.mu.Lock()
	c.known[origin] = supplierEngine{engine: engine, at: time.Now()}
	c.mu.Unlock()
	return engine
}

// probeSupplierEngine identifies a backend for the supplier list. It extends
// probeEndpointEngine, whose answer is declared to the hub and is left as it
// is, with the two engines that one does not tell apart.
func probeSupplierEngine(origin string) string {
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DialTLSContext: dialBackendTLS}}
	if engine := probeEndpointEngine(client, origin); engine != "unknown" {
		return engine
	}
	// llama.cpp's server describes itself at /props.
	if resp, err := client.Get(origin + "/props"); err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return "llamacpp"
		}
	}
	// CLIProxyAPI names itself at its root.
	if resp, err := client.Get(origin + "/"); err == nil {
		defer resp.Body.Close()
		var root struct {
			Message string `json:"message"`
		}
		if resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&root) == nil &&
			strings.Contains(root.Message, "CLI Proxy API") {
			return "cliproxy"
		}
	}
	return "unknown"
}

// backends is every backend origin the configured models name, with its
// roles, models and health, as the route map lists them.
func (s *InferenceService) backends() []RouteBackend {
	if s.registry == nil {
		return nil
	}
	return buildRouteMap(nil, nil, s.withLocalHealth(s.registry.GetAllModels()), nil).Backends
}

// BackendSuppliers lists this node's backends as suppliers. Engines are
// identified in parallel and remembered.
func (s *InferenceService) BackendSuppliers(nodeName string) []Supplier {
	return backendSuppliers(s.backends(), nodeName, probeSupplierEngine)
}

func backendSuppliers(backends []RouteBackend, nodeName string, probe func(string) string) []Supplier {
	out := make([]Supplier, len(backends))
	var wg sync.WaitGroup
	for i, b := range backends {
		wg.Add(1)
		go func(i int, b RouteBackend) {
			defer wg.Done()
			engine := backendEngines.get(b.Endpoint, probe)
			models := append([]string{}, b.Models...)
			sort.Strings(models)
			out[i] = Supplier{
				ID: BackendSupplierID(b.Endpoint), Kind: SupplierBackend, Name: strings.TrimPrefix(strings.TrimPrefix(b.Endpoint, "http://"), "https://"),
				Engine: engine, Machine: nodeName, RoutedThrough: nodeName,
				Roles: b.Roles, Models: models, Health: b.Health, Error: b.Error, Views: backendViews(engine),
			}
		}(i, b)
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// BackendSupplierView answers one view of a backend. ok is false when no
// configured backend has that origin, provided is false when a backend of its
// kind has no such view.
func (s *InferenceService) BackendSupplierView(ctx context.Context, origin, view string, q SupplierViewQuery) (body any, ok, provided bool) {
	var backend *RouteBackend
	for _, b := range s.backends() {
		if b.Endpoint == origin {
			b := b
			backend = &b
		}
	}
	if backend == nil {
		return nil, false, false
	}
	switch view {
	case "models":
		models := []*RegisteredModel{}
		for _, m := range s.withLocalHealth(s.registry.GetAllModels()) {
			if safeRouteEndpoint(m.Endpoint) == origin || (m.LocalEndpoint != "" && safeRouteEndpoint(m.LocalEndpoint) == origin) {
				models = append(models, m)
			}
		}
		return map[string]any{"models": models}, true, true
	case "requests":
		return s.QueryRequestHistory(RequestHistoryQuery{Limit: q.Limit, Offset: q.Offset, Model: q.Model, Source: q.Source, Backend: origin}), true, true
	case "routes":
		m := s.Routes(q.Window)
		out := RouteMap{Window: m.Window, Since: m.Since, Links: []RouteLink{}, Backends: []RouteBackend{*backend}}
		for _, l := range m.Links {
			if l.Backend == origin {
				out.Links = append(out.Links, l)
			}
		}
		return out, true, true
	case "accounts":
		if backendEngines.get(origin, probeSupplierEngine) != "cliproxy" {
			return nil, true, false
		}
		report := s.ProxyAccounts(ctx)
		out := ProxyAccountsReport{Instances: []ProxyInstance{}, Note: report.Note}
		for _, inst := range report.Instances {
			if safeRouteEndpoint(inst.Endpoint) == origin {
				out.Instances = append(out.Instances, inst)
			}
		}
		return out, true, true
	}
	return nil, true, false
}

// SupplierViewQuery carries the filters a view takes; each view reads the
// ones it knows.
type SupplierViewQuery struct {
	Limit, Offset int
	Model, Source string
	Window        string
}

// BackendOrigin is the origin a backend endpoint is listed under.
func BackendOrigin(endpoint string) string { return safeRouteEndpoint(endpoint) }
