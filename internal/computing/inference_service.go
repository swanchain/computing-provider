package computing

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/filswan/go-mcs-sdk/mcs/api/common/logs"
	"github.com/swanchain/computing-provider-v2/conf"
	"github.com/swanchain/computing-provider-v2/internal/alerts"
	"github.com/swanchain/computing-provider-v2/internal/selfcheck"
)

// streamResponseHeaderTimeout bounds how long a backend may take to start
// answering a streaming request, and streamIdleTimeout how long it may then go
// without sending anything. There is deliberately no limit on the stream as a
// whole: a long generation that keeps producing tokens is a healthy one, and a
// total deadline cuts it off mid-answer.
var (
	streamResponseHeaderTimeout = 5 * time.Minute
	streamIdleTimeout           = 2 * time.Minute
)

// streamingHttpClient is a shared HTTP client for streaming inference requests
// with connection pooling to avoid creating new connections for each request
var streamingHttpClient = &http.Client{
	Transport: &http.Transport{
		DialTLSContext: dialBackendTLS,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		// Disable compression to reduce latency for streaming
		DisableCompression: true,
	},
}

// mappingFor mirrors a registered model into the legacy mapping table.
//
// Every field the registry holds has to be copied. These callbacks fire after
// models.json is first read and again on every hot reload, so anything omitted
// here is not merely missing — it silently overwrites a value that was loaded
// correctly moments earlier. context_length was dropped this way: an operator
// setting it in models.json saw it read at startup and then erased, so the
// window went out as undetermined and the marketplace fell back to the catalog
// value for a backend that publishes no max_model_len of its own.
func mappingFor(model *RegisteredModel) ModelMapping {
	return ModelMapping{
		Container:     model.Container,
		Endpoint:      model.Endpoint,
		GPUMemory:     model.GPUMemory,
		Category:      model.Category,
		LocalModel:    model.LocalModel,
		Format:        model.Format,
		Quantization:  model.Quantization,
		APIKey:        model.APIKey,
		ContextLength: model.ContextLength,
		LocalEndpoint: model.LocalEndpoint,
		LocalAPIKey:   model.LocalAPIKey,
		LocalOnly:     model.LocalOnly,
		MaxConcurrent: model.MaxConcurrent,
		RPM:           model.RPM,
		TLSInsecure:   model.TLSInsecure,
	}
}

// ModelMapping represents a model-to-endpoint mapping from models.json
type ModelMapping struct {
	Container     string `json:"container"`
	Endpoint      string `json:"endpoint"`
	GPUMemory     int    `json:"gpu_memory"`
	Category      string `json:"category"`
	LocalModel    string `json:"local_model"`              // Actual model name for local inference server (e.g., Ollama model name)
	Format        string `json:"format,omitempty"`         // Weight format: "fp16", "fp8", "awq", "gptq", "gguf"
	Quantization  string `json:"quantization,omitempty"`   // Quantization detail: "q4_k_m", "q8_0", "w4a16", etc.
	APIKey        string `json:"api_key,omitempty"`        // API key for authenticated model endpoints (e.g., vLLM --api-key)
	ContextLength int    `json:"context_length,omitempty"` // Manual override for the backend's real context window (tokens); auto-detected from /v1/models when 0
	// LocalEndpoint, when set, is where the local gateway sends this model's
	// requests instead of Endpoint, with LocalAPIKey; hub traffic still goes
	// to Endpoint. It lets local clients use a separate backend — a second
	// proxy on its own account — without reconfiguring each client.
	LocalEndpoint string `json:"local_endpoint,omitempty"`
	LocalAPIKey   string `json:"local_api_key,omitempty"`
	// LocalOnly keeps a model to the local gateway: it is never registered
	// with Swan Inference, a hub request for it is refused, and no probe
	// completion is spent on it. For backends this node may use but must not
	// offer — a subscription licensed to the operator alone, say.
	LocalOnly bool `json:"local_only,omitempty"`
	// MaxConcurrent and RPM are this model's own admission limits, applied at
	// startup and on every reload, and declared to the hub (MaxConcurrent) at
	// registration. Zero leaves the global [RequestLimits] in charge. They
	// used to exist only as runtime API calls, lost on every restart.
	MaxConcurrent int     `json:"max_concurrent,omitempty"`
	RPM           float64 `json:"rpm,omitempty"`
	// Disabled keeps a model off across restarts. Disabling through the API
	// lasts only for the life of the process, so a model whose server was
	// stopped on purpose came back enabled after every restart.
	Disabled bool `json:"disabled,omitempty"`
	// TLSInsecure accepts any certificate from this model's endpoint and
	// local_endpoint hosts, for a backend with a self-signed one. Every other
	// HTTPS backend's certificate is verified.
	TLSInsecure bool `json:"tls_insecure,omitempty"`
}

// InferenceService manages the Inference client and inference handling
type InferenceService struct {
	client             *InferenceClient
	nodeID             string
	cpPath             string
	modelMappings      map[string]ModelMapping // mirrors models.json; guarded by mappingsMu
	registry           *ModelRegistry
	healthChecker      *ModelHealthChecker
	localChecker       *localBackendChecker
	rateLimiter        *RateLimiter
	concurrencyLimiter *ConcurrencyLimiter
	retryPolicy        *RetryPolicy
	gpuCollector       *GPUMetricsCollector
	gpuStop            chan struct{} // closes the GPU sampling loop
	metricsHistory     *MetricsHistory
	requestStore       *RequestStore
	usageSampler       *BackendUsageSampler // model servers' own token counters
	alertMonitor       *alertMonitor
	selfCheck          *selfCheckRunner
	noticeLimiter      *noticeLimiter

	contextWarnMu sync.Mutex
	contextWarned map[string]bool
	// hubContexts is the window Swan Inference assumes for each model this
	// provider offers, from the platform's per-model view. Shown locally as a
	// fallback; never declared back to the hub, which would launder its own
	// assumption into a backend measurement.
	hubContextMu sync.RWMutex
	hubContexts  map[string]int

	// directRouteCache holds the route map's direct links per window. They
	// are read from counter samples taken once a minute, so recomputing them
	// on every dashboard poll would only repeat the same work.
	directRouteMu    sync.Mutex
	directRouteCache map[string]directRouteEntry

	// registerMu serialises updateClientModels. Registry callbacks each run on
	// their own goroutine, so without it a call that read the ready set before
	// a model turned healthy can finish last and overwrite the newer list —
	// leaving that model unregistered until something else changes.
	registerMu sync.Mutex
	// mappingsMu guards modelMappings: the registry callbacks that write it
	// each run on their own goroutine, and the HTTP handlers and the hub client
	// read it from theirs. Use mapping, mappings, setMapping and deleteMapping.
	mappingsMu sync.RWMutex
	// registrationDrops counts, per model, how often it has left the
	// registered set since the daemon started, so a model that flaps stands
	// out. Guarded by registerMu.
	registrationDrops map[string]*RegistrationDrops
	// fromRegistry is set once a registration has been built from the
	// registry's ready set. The one before it is config.toml's list, which
	// can name models that are disabled or no longer configured; replacing
	// it is not a change worth reporting. Guarded by registerMu.
	fromRegistry bool
}

// RegistrationDrops is how often a model has left the set registered with
// Swan Inference since the daemon started, and why it last did.
type RegistrationDrops struct {
	Count      int       `json:"count"`
	LastAt     time.Time `json:"last_at"`
	LastReason string    `json:"last_reason"`
}

// NewInferenceService creates a new Inference service
func NewInferenceService(nodeID, cpPath string) *InferenceService {
	// Create GPU metrics collector
	gpuCollector := NewGPUMetricsCollector()

	// Create health checker with default config
	healthCheckCfg := DefaultHealthCheckConfig()
	if c := conf.GetConfig(); c != nil {
		healthCheckCfg.DeepCheckEvery = c.HealthCheck.DeepEvery(healthCheckCfg.DeepCheckEvery)
		healthCheckCfg.DeepCheckTimeout = c.HealthCheck.DeepTimeout(healthCheckCfg.DeepCheckTimeout)
	}
	healthChecker := NewModelHealthChecker(healthCheckCfg)

	// Create model registry with health checker
	registry := NewModelRegistry(cpPath, healthChecker)

	// Create rate limiter with GPU awareness and persisted operator settings.
	rateConfig := DefaultRateLimiterConfig()
	concurrencyConfig := DefaultConcurrencyConfig()
	if current := conf.GetConfig(); current != nil {
		if current.RequestLimits.RequestsPerSecond > 0 {
			rateConfig.TokensPerSecond = current.RequestLimits.RequestsPerSecond
		}
		if current.RequestLimits.MaxConcurrent > 0 {
			concurrencyConfig.GlobalMaxConcurrent = current.RequestLimits.MaxConcurrent
		}
	}
	rateLimiter := NewRateLimiter(rateConfig, gpuCollector)

	// Create concurrency limiter with GPU awareness
	concurrencyLimiter := NewConcurrencyLimiter(concurrencyConfig, gpuCollector)

	// Create retry policy
	retryPolicy := NewRetryPolicy(DefaultRetryConfig())

	// Create metrics history for persistence
	metricsHistory := NewMetricsHistory()

	// Per-request history, so the Transactions view survives a restart.
	// GetConfig is nil until InitConfig has run, which is not guaranteed for
	// callers that construct the service directly; the store's own defaults
	// cover that.
	var retentionDays int
	var maxRows int64
	if cfg := conf.GetConfig(); cfg != nil {
		retentionDays, maxRows = cfg.RequestLog.RetentionDays, cfg.RequestLog.MaxRows
	}
	requestStore := NewRequestStore(retentionDays, maxRows)

	s := &InferenceService{
		nodeID:             nodeID,
		cpPath:             cpPath,
		modelMappings:      make(map[string]ModelMapping),
		localChecker:       newLocalBackendChecker(),
		registry:           registry,
		healthChecker:      healthChecker,
		rateLimiter:        rateLimiter,
		concurrencyLimiter: concurrencyLimiter,
		retryPolicy:        retryPolicy,
		gpuCollector:       gpuCollector,
		metricsHistory:     metricsHistory,
		requestStore:       requestStore,
	}

	// Set up registry callbacks to update modelMappings for backward compatibility
	registry.SetCallbacks(
		func(model *RegisteredModel) {
			// On model added. Limits first: the registration that follows
			// declares the model's concurrency.
			s.setMapping(model.ID, mappingFor(model))
			s.applyModelLimits(model.ID, limitsOf(model))
			s.updateClientModels()
		},
		func(modelID string) {
			// On model removed
			s.deleteMapping(modelID)
			s.applyModelLimits(modelID, ModelLimits{})
			s.updateClientModels()
		},
		func(model *RegisteredModel) {
			// On model updated
			previous, _ := s.mapping(model.ID)
			prev := previous.Limits()
			s.setMapping(model.ID, mappingFor(model))
			if l := limitsOf(model); l != prev {
				s.applyModelLimits(model.ID, l)
				if l.MaxConcurrent != prev.MaxConcurrent {
					s.redeclareModels()
				}
			}
		},
	)

	s.loadModelMappings()
	return s
}

// testHookAfterReadyRead, when set by a test, runs between reading the ready
// set and publishing it — the window two concurrent calls used to race in.
var testHookAfterReadyRead func()

// updateClientModels updates the client's model list based on ready models
// and re-registers with Swan Inference if the ready set changed
func (s *InferenceService) updateClientModels() {
	if s.client == nil || s.registry == nil {
		return
	}
	s.registerMu.Lock()
	defer s.registerMu.Unlock()
	models := s.withoutLocalOnly(s.registry.GetReadyModelIDs())
	if testHookAfterReadyRead != nil {
		testHookAfterReadyRead()
	}
	previous := s.client.ModelList()
	if sameModelSet(previous, models) {
		return
	}
	s.logRegistrationChanges(previous, models)
	s.client.SetModelList(models)
	if s.client.IsConnected() {
		// The error was discarded before: a re-registration that timed out on a
		// full send buffer (pumps dead, #73) left no trace at all.
		if err := s.client.register(); err != nil {
			logs.GetLogger().Errorf("Re-registration after model set change failed: %v", err)
		}
	}
}

// logRegistrationChanges names each model that leaves or rejoins the
// registered set, with the reason, and counts the departures. The
// registration line itself lists only the new set, which leaves the operator
// diffing two long lists and then hunting for the failure behind it. The
// startup registration comes from config.toml, so the first registration
// built from the registry is not itemised. Called with registerMu held.
func (s *InferenceService) logRegistrationChanges(previous, current []string) {
	if !s.fromRegistry {
		s.fromRegistry = true
		return
	}
	was := make(map[string]bool, len(previous))
	for _, id := range previous {
		was[id] = true
	}
	now := make(map[string]bool, len(current))
	for _, id := range current {
		now[id] = true
		if !was[id] {
			logs.GetLogger().Infof("Model %s added to registration: %s", id, s.registrationChangeReason(id, false))
		}
	}
	for _, id := range previous {
		if now[id] {
			continue
		}
		reason := s.registrationChangeReason(id, true)
		logs.GetLogger().Warnf("Model %s removed from registration: %s", id, reason)
		if s.registrationDrops == nil {
			s.registrationDrops = map[string]*RegistrationDrops{}
		}
		d := s.registrationDrops[id]
		if d == nil {
			d = &RegistrationDrops{}
			s.registrationDrops[id] = d
		}
		d.Count++
		d.LastAt = time.Now()
		d.LastReason = reason
	}
}

// registrationChangeReason says why a model left (removed) or joined the
// registered set, from the registry and the health checker's last result.
func (s *InferenceService) registrationChangeReason(id string, removed bool) string {
	rm, ok := s.registry.GetModel(id)
	switch {
	case !ok:
		if removed {
			return "no longer in models.json"
		}
		return "added"
	case removed && !rm.Enabled:
		return "disabled"
	case removed && s.isLocalOnly(id):
		return "marked local_only"
	case !removed:
		return "ready, health " + rm.Health.String()
	}
	if s.healthChecker != nil {
		if st, ok := s.healthChecker.GetModelStatus(id); ok {
			msg := st.LastError
			if msg == "" {
				msg = st.LastDeepError
			}
			if msg != "" {
				return fmt.Sprintf("health check failed %d time(s) in a row: %s", st.ConsecutiveFails, msg)
			}
		}
	}
	return "state " + rm.State.String() + ", health " + rm.Health.String()
}

// GetRegistrationDrops returns a copy of the per-model drop counts.
func (s *InferenceService) GetRegistrationDrops() map[string]RegistrationDrops {
	s.registerMu.Lock()
	defer s.registerMu.Unlock()
	out := make(map[string]RegistrationDrops, len(s.registrationDrops))
	for id, d := range s.registrationDrops {
		out[id] = *d
	}
	return out
}

// sameModelSet reports whether two model ID lists contain the same IDs,
// ignoring order
func sameModelSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	as := append([]string(nil), a...)
	bs := append([]string(nil), b...)
	sort.Strings(as)
	sort.Strings(bs)
	for i := range as {
		if as[i] != bs[i] {
			return false
		}
	}
	return true
}

// loadModelMappings loads model-to-endpoint mappings from models.json
func (s *InferenceService) loadModelMappings() {
	modelsPath := filepath.Join(s.cpPath, "models.json")
	data, err := os.ReadFile(modelsPath)
	if err != nil {
		logs.GetLogger().Debugf("No models.json found at %s", modelsPath)
		return
	}

	loaded := make(map[string]ModelMapping)
	if err := json.Unmarshal(data, &loaded); err != nil {
		logs.GetLogger().Errorf("Failed to parse models.json: %v", err)
		return
	}
	s.mappingsMu.Lock()
	s.modelMappings = loaded
	setInsecureTLSHosts(s.modelMappings)
	s.mappingsMu.Unlock()

	logs.GetLogger().Infof("Loaded %d model mappings from models.json", len(loaded))
	for model, mapping := range loaded {
		logs.GetLogger().Infof("  - %s -> %s", model, mapping.Endpoint)
	}
}

// mapping is one model's models.json entry.
func (s *InferenceService) mapping(modelID string) (ModelMapping, bool) {
	s.mappingsMu.RLock()
	defer s.mappingsMu.RUnlock()
	m, ok := s.modelMappings[modelID]
	return m, ok
}

// mappings is a copy of every entry, safe to range over without the lock.
func (s *InferenceService) mappings() map[string]ModelMapping {
	s.mappingsMu.RLock()
	defer s.mappingsMu.RUnlock()
	out := make(map[string]ModelMapping, len(s.modelMappings))
	for id, m := range s.modelMappings {
		out[id] = m
	}
	return out
}

func (s *InferenceService) setMapping(modelID string, m ModelMapping) {
	s.mappingsMu.Lock()
	defer s.mappingsMu.Unlock()
	if s.modelMappings == nil {
		s.modelMappings = make(map[string]ModelMapping)
	}
	s.modelMappings[modelID] = m
	setInsecureTLSHosts(s.modelMappings)
}

func (s *InferenceService) deleteMapping(modelID string) {
	s.mappingsMu.Lock()
	defer s.mappingsMu.Unlock()
	delete(s.modelMappings, modelID)
	setInsecureTLSHosts(s.modelMappings)
}

// Start initializes and starts the Inference client
func (s *InferenceService) Start() error {
	config := conf.GetConfig()
	if !config.Inference.Enable {
		logs.GetLogger().Info("Inference mode is disabled")
		return nil
	}

	// Start model registry (loads models and starts file watcher)
	if err := s.registry.Start(); err != nil {
		logs.GetLogger().Warnf("Failed to start model registry: %v", err)
	}
	// The added callbacks run on their own goroutines; apply the file's limits
	// here as well so the first registration cannot race ahead of them.
	for _, model := range s.registry.GetAllModels() {
		s.applyModelLimits(model.ID, limitsOf(model))
	}

	// Start rate limiter (with adaptive GPU-aware adjustment)
	s.rateLimiter.Start()

	// Start concurrency limiter (with GPU memory awareness)
	s.concurrencyLimiter.Start()

	// Owner/worker addresses are no longer managed locally.
	// The node ID serves as the provider identity.
	ownerAddr := s.getDefaultWalletAddress()
	workerAddr := s.nodeID

	s.client = NewInferenceClient(s.nodeID, workerAddr, ownerAddr)
	// config.toml's Models list is what the first registration sends; a
	// local-only model in it must still never reach the hub, and neither
	// may one models.json marks disabled.
	s.client.SetModelList(s.startupModelList(s.client.ModelList()))
	s.client.SetInferenceHandler(s.handleInference)
	s.client.SetStreamingInferenceHandler(s.handleStreamingInference)
	s.client.SetWarmupHandler(s.handleWarmup)

	// Set up model mappings provider for format/quantization and engine detection
	s.client.SetModelMappingsProvider(s.mappings)

	// Set up model health provider for heartbeats (backup for health update messages)
	s.client.SetModelHealthProvider(func() map[string]string {
		if s.registry != nil {
			return s.hubModelHealth(s.registry.GetAllModelHealthMap())
		}
		return nil
	})

	// Report each model's real context window (models.json override wins,
	// else the backend-detected max_model_len) so the server can display and
	// route against actual capacity instead of the catalog value (#61)
	s.client.SetModelContextsProvider(s.resolveModelContexts)

	// Declare how many requests per model this agent runs at once, so the hub
	// routes against the operator's limit rather than the built-in default.
	if s.concurrencyLimiter != nil {
		s.client.SetModelCapacityProvider(s.concurrencyLimiter.ModelCapacity)
	}

	// Engine probes are real completions and consume the same capacity as
	// routed work, so they belong in the request history rather than being
	// invisible traffic against the operator's GPUs.
	if s.healthChecker != nil && s.client != nil {
		if m := s.client.Metrics(); m != nil {
			s.healthChecker.SetRequestRecorder(m.RecordRequest)
		}
	}

	// Started only once the recorder is attached. Start() runs an immediate
	// round of checks, and the first engine probe of each endpoint is the one
	// most likely to catch a misconfigured backend — starting earlier meant
	// exactly those probes were never recorded.
	s.healthChecker.Start()

	// Alerting: the operator only learns about a silently broken model if
	// something tells them, so wire the notifier before the client starts.
	notifier := alerts.New(config.Alerts, s.nodeID, config.API.NodeName)
	s.alertMonitor = newAlertMonitor(notifier, config.Alerts, s.GetMetrics,
		func() bool { return s.client != nil && s.client.IsConnected() },
		func() map[string]string {
			if s.registry == nil {
				return nil
			}
			return s.registry.GetAllModelHealthMap()
		})
	s.alertMonitor.localOnly = s.isLocalOnly
	if notifier.Enabled() {
		logs.GetLogger().Infof("Alerts enabled, posting to %s", alerts.RedactURL(config.Alerts.WebhookURL))
	}

	// Swan Inference can push notices about things this node cannot observe
	// about itself — suspension, withheld traffic, a rejected declaration. They
	// are forwarded to the operator's own transports so their address never has
	// to leave this machine.
	s.noticeLimiter = newNoticeLimiter(noticeRateLimit, noticeRateWindow)
	s.client.SetNoticeHandler(func(p NoticePayload) {
		s.handleHubNotice(notifier, p)
	})

	// The audit probes every model with a real completion; record those too.
	s.selfCheck = newSelfCheckRunner(notifier,
		func() selfcheck.Options { return selfCheckOptions(s.cpPath) },
		func() conf.SelfCheck {
			if c := conf.GetConfig(); c != nil {
				return c.SelfCheck
			}
			return conf.SelfCheck{}
		},
		s)
	if s.client != nil {
		if m := s.client.Metrics(); m != nil {
			s.selfCheck.SetRequestRecorder(m.RecordRequest)
			// The breaker watches routed outcomes as they happen, so a backend
			// that dies under load is pulled within seconds rather than at the
			// next audit.
			m.OnRequestEnd(s.selfCheck.ObserveRequest)
		}
	}

	// Set up health update callback to notify Swan Inference when model health changes
	s.registry.SetHealthUpdateCallback(func(modelHealth map[string]string) {
		if s.client != nil && s.client.IsConnected() {
			s.client.SendModelHealthUpdate(s.hubModelHealth(modelHealth))
		}
		// A health transition can change the ready set (e.g. a hot-added model
		// passing its first health check) — re-register so Swan Inference sees it
		s.updateClientModels()
		s.alertMonitor.onHealthChange(modelHealth)
	})

	// The local stores come up before the hub connection is attempted. They
	// used to follow it, behind an early return: a node whose first connection
	// failed — hub down at boot, a closed port in a test config — ran with no
	// request_history or metrics_history table at all, so every dashboard
	// read answered "no such table" until the next restart.
	s.startLocalStores()

	clientErr := s.client.Start()
	if clientErr != nil {
		logs.GetLogger().Errorf("Swan Inference connection failed at startup: %v", clientErr)
		if startupRetryable(clientErr) {
			// Nothing else would try again: the pumps that request a reconnect
			// were never started. The reconnect loop backs off up to 30s and
			// registers once it gets through.
			logs.GetLogger().Info("Retrying the Swan Inference connection in the background")
			s.client.requestReconnect(0)
		}
	}

	s.alertMonitor.Start()
	s.selfCheck.Start()

	logs.GetLogger().Infof("Inference service started with node ID: %s, owner: %s", s.nodeID, ownerAddr)
	if clientErr != nil {
		return fmt.Errorf("failed to start Inference client: %w", clientErr)
	}
	return nil
}

// startLocalStores starts what records this node's own activity: the request
// history, the backend usage sampler and the metrics history. None of them
// needs the hub, and the dashboard reads them whether or not it is connected.
func (s *InferenceService) startLocalStores() {
	// Start persistent request history, and feed it from the metrics recorder.
	if s.requestStore != nil {
		if err := s.requestStore.Start(); err != nil {
			logs.GetLogger().Warnf("Failed to start request history store: %v", err)
		} else if s.client != nil && s.client.metrics != nil {
			s.client.metrics.SetRequestSink(s.requestStore.Record)
		}
	}

	// Sample the model servers' token counters, the only record of work sent
	// to them directly rather than through this node.
	s.usageSampler = NewBackendUsageSampler(s.modelEndpoints)
	if cfg := conf.GetConfig(); cfg != nil {
		s.usageSampler.managementKey = cfg.Inference.CLIProxyManagementKey
	}
	if err := s.usageSampler.Start(); err != nil {
		logs.GetLogger().Warnf("Failed to start backend usage sampler: %v", err)
		s.usageSampler = nil
	}

	// Start metrics history recorder
	if s.metricsHistory != nil {
		if err := s.metricsHistory.Start(func() *InferenceMetricsData {
			return s.GetMetrics()
		}); err != nil {
			logs.GetLogger().Warnf("Failed to start metrics history: %v", err)
		}
	}

	s.startGPUSampling()
}

// gpuSampleInterval is how often the dashboard's GPU figures are refreshed.
var gpuSampleInterval = 15 * time.Second

// startGPUSampling keeps the GPU figures fresh on their own. They used to be
// refreshed only by the heartbeat, so a node that was not connected to the
// hub showed "No GPUs detected" however hard its cards were working.
func (s *InferenceService) startGPUSampling() {
	if s.gpuCollector == nil || s.client == nil || s.client.metrics == nil {
		return
	}
	stop := make(chan struct{})
	s.gpuStop = stop
	sample := func() {
		if m := s.gpuCollector.CollectGPUMetrics(); len(m) > 0 {
			s.client.metrics.UpdateGPUMetrics(m)
		}
	}
	go func() {
		sample()
		ticker := time.NewTicker(gpuSampleInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				sample()
			}
		}
	}()
}

// startupRetryable says whether a failed first connection is worth retrying
// on its own. A hub that refused the provider — bad key, not approved — needs
// the operator, and retrying would only repeat the refusal; anything else is
// the network, and the node should keep trying the way it does after a drop.
func startupRetryable(err error) bool {
	return err != nil && !errors.Is(err, ErrProviderRefused)
}

// getDefaultWalletAddress returns an empty string — wallet is no longer managed locally.
// Beneficiary address is set via the dashboard or `inference set-beneficiary`.
func (s *InferenceService) getDefaultWalletAddress() string {
	return ""
}

// Stop gracefully shuts down the Inference service
func (s *InferenceService) Stop() {
	if s.client != nil {
		s.client.Stop()
	}
	if s.healthChecker != nil {
		s.healthChecker.Stop()
	}
	if s.registry != nil {
		s.registry.Stop()
	}
	if s.rateLimiter != nil {
		s.rateLimiter.Stop()
	}
	if s.concurrencyLimiter != nil {
		s.concurrencyLimiter.Stop()
	}
	if s.metricsHistory != nil {
		s.metricsHistory.Stop()
	}
	if s.requestStore != nil {
		s.requestStore.Stop()
	}
	if s.gpuStop != nil {
		close(s.gpuStop)
		s.gpuStop = nil
	}
	if s.usageSampler != nil {
		s.usageSampler.Stop()
	}
	if s.alertMonitor != nil {
		s.alertMonitor.Stop()
	}
	if s.selfCheck != nil {
		s.selfCheck.Stop()
	}
}

// handleInference processes inference requests from Inference service
func (s *InferenceService) handleInference(ctx context.Context, payload InferencePayload) (*InferenceResponse, error) {
	logs.GetLogger().Infof("Handling inference for model: %s, endpoint: %s", payload.ModelID, payload.EndpointID)
	if mse := s.refuseLocalOnly(payload.ModelID); mse != nil {
		return nil, mse
	}

	// Enforce rate limit
	if s.rateLimiter != nil && !s.rateLimiter.AllowModel(payload.ModelID) {
		return nil, &ModelServerError{
			StatusCode: 429,
			Message:    fmt.Sprintf("provider rate limit exceeded for model %s", payload.ModelID),
		}
	}

	// Enforce concurrency limit (blocks up to AcquireTimeout for a free slot)
	if s.concurrencyLimiter != nil {
		token, err := s.concurrencyLimiter.Acquire(ctx, payload.ModelID)
		if err != nil {
			return nil, &ModelServerError{
				StatusCode: 429,
				Message:    fmt.Sprintf("provider concurrency limit for model %s: %v", payload.ModelID, err),
			}
		}
		defer token.Release()
	}

	// Try to get endpoint and local model name from registry first (preferred)
	var endpoint string
	var localModel string
	var apiKey string
	var category string

	if ep, ok := s.registry.GetModelEndpoint(payload.ModelID); ok {
		endpoint = ep
		localModel = s.registry.GetLocalModelName(payload.ModelID)
		apiKey = s.registry.GetModelAPIKey(payload.ModelID)
		if m, ok := s.registry.GetModel(payload.ModelID); ok {
			category = m.Category
		}
	} else if _, disabled := s.disabledInRegistry(payload.ModelID); disabled {
		// The registry knows this model and has taken it out of service. The
		// mapping below still exists, so without this check a disabled model
		// would keep being forwarded to the backend it was disabled for.
		return nil, &ModelServerError{
			StatusCode: 503,
			Message:    fmt.Sprintf("model %s is disabled on this provider", payload.ModelID),
		}
	} else {
		// Fall back to direct mapping lookup for backward compatibility
		mapping, mapOk := s.mapping(payload.ModelID)
		if !mapOk {
			return nil, &ModelServerError{
				StatusCode: 404,
				Message:    fmt.Sprintf("model %s not deployed on this provider", payload.ModelID),
			}
		}
		endpoint = mapping.Endpoint
		localModel = mapping.LocalModel
		apiKey = mapping.APIKey
		category = mapping.Category
	}

	// Check model health before forwarding
	if s.healthChecker != nil && !s.healthChecker.IsModelHealthy(payload.ModelID) {
		logs.GetLogger().Warnf("Model %s is unhealthy, but attempting request anyway", payload.ModelID)
	}

	logs.GetLogger().Infof("Using Docker endpoint for model %s: %s (local: %s)", payload.ModelID, endpoint, localModel)
	selectedRoute(ctx, endpoint, payload.ModelID, localModel)
	op := resolveOperation(payload.Operation, category, payload.Request)
	var response json.RawMessage
	forward := func() error {
		routeAttempt(ctx)
		var ferr error
		switch op {
		case OpTranscriptions:
			response, ferr = s.transcribe(ctx, endpoint, payload.Request, localModel, apiKey)
		case OpImagesGenerations, OpEmbeddings:
			response, ferr = s.forwardJSONOperation(ctx, op, endpoint, payload.Request, payload.ModelID, localModel, apiKey)
		default:
			response, ferr = s.forwardToDockerModelContext(ctx, endpoint, payload.Request, payload.ModelID, localModel, apiKey)
		}
		return ferr
	}
	var err error
	if s.retryPolicy != nil {
		// Retry transient failures (connection refused/reset, 502/503/504, timeouts)
		// with exponential backoff and jitter
		err = s.retryPolicy.Execute(ctx, forward)
	} else {
		err = forward()
	}
	if err != nil {
		// Preserve ModelServerError type for status code extraction
		var modelErr *ModelServerError
		if errors.As(err, &modelErr) {
			return nil, modelErr
		}
		return nil, fmt.Errorf("inference failed: %w", err)
	}
	return &InferenceResponse{
		Response: response,
	}, nil
}

// checkForOpenAIError detects error responses returned with HTTP 200 by some model servers.
// Some servers (e.g., certain Ollama versions) return errors in the response body with 200 status.
func checkForOpenAIError(response json.RawMessage) error {
	if len(response) == 0 {
		return &ModelServerError{
			StatusCode: 502,
			Message:    "empty response from model server",
		}
	}

	var errBody struct {
		Error struct {
			Message string      `json:"message"`
			Type    string      `json:"type"`
			Code    interface{} `json:"code"` // Can be string or int
		} `json:"error"`
	}
	if err := json.Unmarshal(response, &errBody); err == nil && errBody.Error.Message != "" {
		statusCode := 500
		// Try to extract numeric code
		switch v := errBody.Error.Code.(type) {
		case float64:
			statusCode = int(v)
		case string:
			if v == "model_not_found" {
				statusCode = 404
			}
		}
		return &ModelServerError{
			StatusCode: statusCode,
			Body:       response,
			Message:    errBody.Error.Message,
		}
	}

	return nil
}

// stripMarkdownJSONFences removes markdown code fences from JSON content.
// Models sometimes return ```json\n{...}\n``` instead of raw JSON when
// response_format.type == "json_object" is set.
func stripMarkdownJSONFences(content string) string {
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, "```") {
		return content
	}
	// Remove opening fence (```json or ```)
	idx := strings.Index(trimmed, "\n")
	if idx < 0 {
		return content
	}
	trimmed = trimmed[idx+1:]
	// Remove closing fence
	if strings.HasSuffix(strings.TrimSpace(trimmed), "```") {
		trimmed = strings.TrimSpace(trimmed)
		trimmed = strings.TrimSuffix(trimmed, "```")
		trimmed = strings.TrimRight(trimmed, "\n\r ")
	}
	return trimmed
}

// postProcessResponse applies provider-side fixes to model responses:
// 1. Strips markdown fences from json_object responses
// 2. Ensures prompt_tokens_details exists in usage (prevents nil dereference in clients)
func postProcessResponse(request json.RawMessage, response json.RawMessage) json.RawMessage {
	var reqMap map[string]interface{}
	if err := json.Unmarshal(request, &reqMap); err != nil {
		return response
	}

	// Check if response_format.type == "json_object"
	needsJSONFix := false
	if rf, ok := reqMap["response_format"].(map[string]interface{}); ok {
		if rfType, ok := rf["type"].(string); ok && (rfType == "json_object" || rfType == "json_schema") {
			needsJSONFix = true
		}
	}

	var respMap map[string]interface{}
	if err := json.Unmarshal(response, &respMap); err != nil {
		return response
	}

	modified := false

	// Fix 1: Strip markdown fences from json_object/json_schema responses
	if needsJSONFix {
		if choices, ok := respMap["choices"].([]interface{}); ok {
			for i, choice := range choices {
				choiceMap, ok := choice.(map[string]interface{})
				if !ok {
					continue
				}
				message, ok := choiceMap["message"].(map[string]interface{})
				if !ok {
					continue
				}
				content, ok := message["content"].(string)
				if !ok {
					continue
				}
				stripped := stripMarkdownJSONFences(content)
				if stripped != content {
					message["content"] = stripped
					choiceMap["message"] = message
					choices[i] = choiceMap
					modified = true
				}
			}
		}
	}

	// Fix 2: Ensure prompt_tokens_details exists in usage
	if usage, ok := respMap["usage"].(map[string]interface{}); ok {
		if _, exists := usage["prompt_tokens_details"]; !exists {
			usage["prompt_tokens_details"] = map[string]interface{}{
				"cached_tokens": 0,
			}
			respMap["usage"] = usage
			modified = true
		}
	}

	if !modified {
		return response
	}

	result, err := json.Marshal(respMap)
	if err != nil {
		return response
	}
	return result
}

// forwardToDockerModel forwards inference request to a Docker container endpoint
func (s *InferenceService) forwardToDockerModel(endpoint string, request json.RawMessage, modelID, localModel, apiKey string) (json.RawMessage, error) {
	return s.forwardToDockerModelContext(context.Background(), endpoint, request, modelID, localModel, apiKey)
}

// forwardToDockerModelContext is forwardToDockerModel bound to ctx, so a
// request Swan Inference has abandoned stops generating on the backend.
func (s *InferenceService) forwardToDockerModelContext(ctx context.Context, endpoint string, request json.RawMessage, modelID, localModel, apiKey string) (json.RawMessage, error) {
	// Substitute model name if local_model is configured
	modifiedRequest := s.substituteModelName(request, modelID, localModel)
	modifiedRequest = s.adaptReasoningRequest(endpoint, modelID, modifiedRequest)

	var headers http.Header
	if apiKey != "" {
		headers = http.Header{}
		headers.Set("Authorization", "Bearer "+apiKey)
	}
	httpClient := NewHttpClient(endpoint, headers)

	var response json.RawMessage
	err := httpClient.PostJSONContext(ctx, "/v1/chat/completions", modifiedRequest, &response)
	if err != nil {
		// A reasoning_effort the chat template does not define is answered
		// with a 400 naming the levels it does: retry once with the nearest.
		var reqMap map[string]interface{}
		if json.Unmarshal(modifiedRequest, &reqMap) == nil && remapRejectedEffort(err, endpoint, modelID, reqMap) {
			if retry, merr := json.Marshal(reqMap); merr == nil {
				logs.GetLogger().Infof("Retrying %s with reasoning_effort %v: %v", modelID, reqMap["reasoning_effort"], err)
				modifiedRequest = retry
				response = nil
				err = httpClient.PostJSONContext(ctx, "/v1/chat/completions", modifiedRequest, &response)
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("failed to forward request to Docker model: %w", err)
	}

	// Check for error responses returned with HTTP 200
	if err := checkForOpenAIError(response); err != nil {
		return nil, err
	}

	// Post-process: strip markdown fences from JSON responses, ensure prompt_tokens_details
	response = postProcessResponse(modifiedRequest, response)

	return response, nil
}

// adaptReasoningRequest maps the request's reasoning parameters onto ones the
// backend accepts (see reasoning_compat.go). The request is returned
// unchanged when there is nothing to map or it cannot be parsed.
func (s *InferenceService) adaptReasoningRequest(endpoint, modelID string, request json.RawMessage) json.RawMessage {
	var reqMap map[string]interface{}
	if err := json.Unmarshal(request, &reqMap); err != nil {
		return request
	}
	if !s.adaptReasoningMap(endpoint, modelID, reqMap) {
		return request
	}
	out, err := json.Marshal(reqMap)
	if err != nil {
		return request
	}
	return out
}

// adaptReasoningMap is adaptReasoningRequest on a parsed request. The
// backend's engine is only trusted for a model's own endpoint: a
// local_endpoint may be a proxy in front of something else.
func (s *InferenceService) adaptReasoningMap(endpoint, modelID string, reqMap map[string]interface{}) bool {
	var b reasoningBackend
	if m, ok := s.mapping(modelID); ok && m.Endpoint == endpoint {
		b = reasoningBackendOf(m)
	}
	return adaptReasoning(reqMap, b, reasoningEffortLevels.get(endpoint, modelID))
}

// substituteModelName replaces the model name in the request if local_model is configured
func (s *InferenceService) substituteModelName(request json.RawMessage, modelID, localModel string) json.RawMessage {
	if localModel == "" {
		return request
	}

	// Parse the request to modify the model field
	var reqMap map[string]interface{}
	if err := json.Unmarshal(request, &reqMap); err != nil {
		logs.GetLogger().Warnf("Failed to parse request for model substitution: %v", err)
		return request
	}

	// Replace the model field with the local model name
	if _, ok := reqMap["model"]; ok {
		logs.GetLogger().Debugf("Substituting model name: %s -> %s", modelID, localModel)
		reqMap["model"] = localModel
	}

	modifiedRequest, err := json.Marshal(reqMap)
	if err != nil {
		logs.GetLogger().Warnf("Failed to marshal modified request: %v", err)
		return request
	}

	return modifiedRequest
}

// IsConnected returns whether the Inference client is connected
func (s *InferenceService) IsConnected() bool {
	if s.client == nil {
		return false
	}
	return s.client.IsConnected()
}

// AutoDisabledModels lists the models the self-check holds out of routing,
// with the reason each was pulled. Empty when every model is serving.
func (s *InferenceService) AutoDisabledModels() map[string]string {
	if s.selfCheck == nil {
		return nil
	}
	return s.selfCheck.AutoDisabledModels()
}

// GetActiveModels returns the list of active model deployments
func (s *InferenceService) GetActiveModels() []string {
	var activeModels []string
	for modelName := range s.mappings() {
		activeModels = append(activeModels, modelName)
	}
	return activeModels
}

// IsModelEnabled reports a model's enabled flag and whether the registry knows
// it at all.
func (s *InferenceService) IsModelEnabled(modelID string) (enabled, known bool) {
	if s.registry == nil {
		return false, false
	}
	return s.registry.IsModelEnabled(modelID)
}

// disabledInRegistry reports whether the registry knows this model and has it
// disabled. A model it does not know at all is left to the legacy mapping path.
func (s *InferenceService) disabledInRegistry(modelID string) (known, disabled bool) {
	if s.registry == nil {
		return false, false
	}
	enabled, known := s.registry.IsModelEnabled(modelID)
	return known, known && !enabled
}

// GetRegisteredModels returns the model IDs most recently sent to Swan Inference.
// This can differ from GetActiveModels: a model present in models.json is only
// registered once it is enabled and passing health checks, and a stale
// config.toml Models list can leave a healthy model unregistered.
// An empty (non-nil) slice means "connected but nothing registered" — a real
// and serious state. nil is reserved for "no client yet", so a caller can tell
// the two apart.
func (s *InferenceService) GetRegisteredModels() []string {
	if s.client == nil {
		return nil
	}
	return s.client.ModelList()
}

// GetHubRegisteredModels returns the model list the hub reported holding for
// this node at the last registration, or nil if it has not reported one.
func (s *InferenceService) GetHubRegisteredModels() []string {
	if s.client == nil {
		return nil
	}
	return s.client.HubRegisteredModels()
}

// GetUpgradeAvailable returns the hub's upgrade advisory, or nil.
func (s *InferenceService) GetUpgradeAvailable() *UpgradeAdvisory {
	if s.client == nil {
		return nil
	}
	return s.client.UpgradeAvailable()
}

// GetMetrics returns a snapshot of the current inference metrics
func (s *InferenceService) GetMetrics() *InferenceMetricsData {
	if s.client == nil {
		return nil
	}
	metrics := s.client.GetMetrics()
	return &metrics
}

// GetMetricsPrometheus returns metrics in Prometheus text format
func (s *InferenceService) GetMetricsPrometheus() string {
	if s.client == nil {
		return ""
	}
	return s.client.GetMetricsPrometheus()
}

// handleStreamingInference processes streaming inference requests
func (s *InferenceService) handleStreamingInference(ctx context.Context, requestID string, payload InferencePayload, sendChunk func(chunk []byte, done bool) error) *StreamResult {
	logs.GetLogger().Infof("Handling streaming inference for model: %s, endpoint: %s", payload.ModelID, payload.EndpointID)
	if mse := s.refuseLocalOnly(payload.ModelID); mse != nil {
		return &StreamResult{Error: mse}
	}

	// Enforce rate limit
	if s.rateLimiter != nil && !s.rateLimiter.AllowModel(payload.ModelID) {
		return &StreamResult{Error: &ModelServerError{
			StatusCode: 429,
			Message:    fmt.Sprintf("provider rate limit exceeded for model %s", payload.ModelID),
		}}
	}

	// Enforce concurrency limit (blocks up to AcquireTimeout for a free slot)
	if s.concurrencyLimiter != nil {
		token, err := s.concurrencyLimiter.Acquire(ctx, payload.ModelID)
		if err != nil {
			return &StreamResult{Error: &ModelServerError{
				StatusCode: 429,
				Message:    fmt.Sprintf("provider concurrency limit for model %s: %v", payload.ModelID, err),
			}}
		}
		defer token.Release()
	}

	// Registry first; a model it has disabled is refused rather than falling
	// through to the models.json mapping that still names its backend.
	endpoint, localModel, apiKey, mse := s.resolveModelEndpoint(payload.ModelID)
	if mse != nil {
		return &StreamResult{Error: mse}
	}

	// Check model health before forwarding
	if s.healthChecker != nil && !s.healthChecker.IsModelHealthy(payload.ModelID) {
		logs.GetLogger().Warnf("Model %s is unhealthy, but attempting streaming request anyway", payload.ModelID)
	}

	logs.GetLogger().Infof("Using Docker endpoint for streaming model %s: %s (local: %s)", payload.ModelID, endpoint, localModel)
	selectedRoute(ctx, endpoint, payload.ModelID, localModel)
	routeAttempt(ctx)
	return s.streamFromDockerModelContext(ctx, endpoint, payload.Request, payload.ModelID, localModel, apiKey, sendChunk)
}

// resolveModelContexts returns backend-verified or manually asserted windows
// for hub registration. The hub's assumed window is deliberately omitted: it
// is the hub's own number, and sending it back would present it as a
// measurement of this particular backend's capacity.
//
// The provenance travels with the value because the two paths are not equally
// trustworthy, and the number alone does not say which one produced it.
func (s *InferenceService) resolveModelContexts() map[string]ModelContextInfo {
	contexts := make(map[string]ModelContextInfo)
	for modelID := range s.mappings() {
		info := s.ModelContext(modelID)
		switch {
		case info.Length > 0 && info.Source != ContextSourceHub:
			contexts[modelID] = info
		case info.Source == ContextSourceUnknown, info.Source == ContextSourceHub:
			s.warnUnknownContext(modelID, info)
		}
	}
	if len(contexts) == 0 {
		return nil
	}
	return contexts
}

// Where a model's reported context window came from.
const (
	ContextSourceOverride = "override" // context_length in models.json
	ContextSourceDetected = "detected" // max_model_len from the backend's /v1/models
	ContextSourceHub      = "hub"      // the window Swan Inference assumes; not backend-verified
	ContextSourceUnknown  = "unknown"  // the backend declares none and no override is set
	ContextSourcePending  = "pending"  // no health check has completed yet
)

// ModelContextInfo is a model's context window and how it was determined.
type ModelContextInfo struct {
	Length int    `json:"context_length"`
	Source string `json:"context_source"`
}

// ModelContext resolves one model's context window. A models.json override wins
// over backend detection, because an operator who sets it knows something the
// backend will not say.
func (s *InferenceService) ModelContext(modelID string) ModelContextInfo {
	mapping, ok := s.mapping(modelID)
	if ok && mapping.ContextLength > 0 {
		return ModelContextInfo{Length: mapping.ContextLength, Source: ContextSourceOverride}
	}
	if s.healthChecker != nil {
		if detected := s.healthChecker.GetDetectedContext(modelID); detected > 0 {
			return ModelContextInfo{Length: detected, Source: ContextSourceDetected}
		}
	}
	s.hubContextMu.RLock()
	assumed := s.hubContexts[modelID]
	s.hubContextMu.RUnlock()
	if assumed > 0 {
		return ModelContextInfo{Length: assumed, Source: ContextSourceHub}
	}
	if s.healthChecker != nil && s.healthChecker.ContextProbed(modelID) {
		return ModelContextInfo{Source: ContextSourceUnknown}
	}
	return ModelContextInfo{Source: ContextSourcePending}
}

// SetHubContexts records the window the platform assumes for each model it
// lists for this provider.
func (s *InferenceService) SetHubContexts(models []PlatformModel) {
	contexts := make(map[string]int, len(models))
	for _, m := range models {
		if m.ContextLength > 0 {
			contexts[m.ModelID] = m.ContextLength
		}
	}
	s.hubContextMu.Lock()
	s.hubContexts = contexts
	s.hubContextMu.Unlock()
}

// ModelContexts returns the context window and source for every mapped model.
func (s *InferenceService) ModelContexts() map[string]ModelContextInfo {
	all := s.mappings()
	out := make(map[string]ModelContextInfo, len(all))
	for modelID := range all {
		out[modelID] = s.ModelContext(modelID)
	}
	return out
}

// warnUnknownContext tells the operator once per model that nothing is being
// reported. max_model_len is a vLLM/SGLang convention; a proxy, Ollama or
// llama.cpp backend declares nothing, the platform falls back to the catalog's
// theoretical window, and until now the only log line was the success case — so
// this failed silently and indefinitely (#75).
func (s *InferenceService) warnUnknownContext(modelID string, info ModelContextInfo) {
	s.contextWarnMu.Lock()
	defer s.contextWarnMu.Unlock()
	if s.contextWarned == nil {
		s.contextWarned = make(map[string]bool)
	}
	if s.contextWarned[modelID] {
		return
	}
	s.contextWarned[modelID] = true
	backend, _ := s.mapping(modelID)
	if info.Source == ContextSourceHub {
		logs.GetLogger().Warnf("No context window reported for %s (backend %s does not expose max_model_len). "+
			"Swan Inference assumes %d tokens, which may not match what this backend accepts. "+
			"Set \"context_length\" for this model in models.json to report the real window.",
			modelID, backend.Endpoint, info.Length)
		return
	}
	logs.GetLogger().Warnf("No context window reported for %s (backend %s does not expose max_model_len). "+
		"Swan Inference will assume the catalog value, which may not match what this backend accepts. "+
		"Set \"context_length\" for this model in models.json to report the real window.",
		modelID, backend.Endpoint)
}

// handleWarmup processes model warmup requests from Swan Inference
// warmupTimeout bounds a warmup, which can include the backend loading the
// model's weights.
const warmupTimeout = 10 * time.Minute

func (s *InferenceService) handleWarmup(payload WarmupPayload) (*WarmupResponse, error) {
	logs.GetLogger().Infof("Handling warmup for model: %s (type: %s)", payload.ModelID, payload.WarmupType)
	if mse := s.refuseLocalOnly(payload.ModelID); mse != nil {
		return nil, mse
	}

	// Try to get endpoint and local model name from registry first (preferred)
	var endpoint string
	var localModel string
	var apiKey string

	if ep, ok := s.registry.GetModelEndpoint(payload.ModelID); ok {
		endpoint = ep
		localModel = s.registry.GetLocalModelName(payload.ModelID)
		apiKey = s.registry.GetModelAPIKey(payload.ModelID)
	} else if _, disabled := s.disabledInRegistry(payload.ModelID); disabled {
		// The registry knows this model and has taken it out of service. The
		// mapping below still exists, so without this check a disabled model
		// would keep being forwarded to the backend it was disabled for.
		return nil, &ModelServerError{
			StatusCode: 503,
			Message:    fmt.Sprintf("model %s is disabled on this provider", payload.ModelID),
		}
	} else {
		// Fall back to direct mapping lookup for backward compatibility
		mapping, mapOk := s.mapping(payload.ModelID)
		if !mapOk {
			return nil, fmt.Errorf("model %s not deployed on this provider", payload.ModelID)
		}
		endpoint = mapping.Endpoint
		localModel = mapping.LocalModel
		apiKey = mapping.APIKey
	}

	logs.GetLogger().Infof("Warming up model %s at endpoint %s (local: %s)", payload.ModelID, endpoint, localModel)

	// Use local model name if configured, otherwise use the Swan Inference model ID
	modelNameForRequest := payload.ModelID
	if localModel != "" {
		modelNameForRequest = localModel
	}

	// Send a simple warmup request to load the model into memory
	warmupRequest := map[string]interface{}{
		"model": modelNameForRequest,
		"messages": []map[string]string{
			{"role": "user", "content": "Hi"},
		},
		"max_tokens": warmupMaxTokens,
		"stream":     false,
	}

	// Pass the map directly to PostJSON which handles marshaling.
	// Previously we marshaled to []byte first, causing double-encoding
	// (json.Marshal encodes []byte as base64).
	var headers http.Header
	if apiKey != "" {
		headers = http.Header{}
		headers.Set("Authorization", "Bearer "+apiKey)
	}
	httpClient := NewHttpClient(endpoint, headers)
	// Generous, since a warmup may be the request that makes a backend load
	// the model, but bounded: one against a hung backend used to wait forever.
	ctx, cancel := context.WithTimeout(context.Background(), warmupTimeout)
	defer cancel()
	sendWarmup := func(maxTokens int) (json.RawMessage, error) {
		warmupRequest["max_tokens"] = maxTokens
		var response json.RawMessage
		err := httpClient.PostJSONContext(ctx, "/v1/chat/completions", warmupRequest, &response)
		return response, err
	}

	response, err := sendWarmup(warmupMaxTokens)
	if err != nil {
		return nil, fmt.Errorf("warmup request failed: %w", err)
	}
	validationErr := validateWarmupResponse(response)
	if errors.Is(validationErr, errWarmupTokenLimit) {
		logs.GetLogger().Warnf("Model %s warmup reached %d tokens; retrying with a %d-token budget", payload.ModelID, warmupMaxTokens, warmupRetryMaxTokens)
		response, err = sendWarmup(warmupRetryMaxTokens)
		if err != nil {
			return nil, fmt.Errorf("warmup retry failed: %w", err)
		}
		validationErr = validateWarmupResponse(response)
		if errors.Is(validationErr, errWarmupTokenLimit) {
			return nil, fmt.Errorf("warmup validation failed: model did not finish within %d tokens; check the backend chat template and stop tokens", warmupRetryMaxTokens)
		}
	}
	if validationErr != nil {
		return nil, fmt.Errorf("warmup validation failed: %w", validationErr)
	}

	logs.GetLogger().Infof("Model %s warmed up successfully", payload.ModelID)

	return &WarmupResponse{
		ModelID: payload.ModelID,
		Success: true,
	}, nil
}

// streamFromDockerModel streams inference response from a model endpoint
func (s *InferenceService) streamFromDockerModel(endpoint string, request json.RawMessage, modelID, localModel, apiKey string, sendChunk func(chunk []byte, done bool) error) *StreamResult {
	return s.streamFromDockerModelContext(context.Background(), endpoint, request, modelID, localModel, apiKey, sendChunk)
}

// streamFromDockerModelContext is streamFromDockerModel bound to ctx:
// cancelling it closes the connection, and the backend stops generating.
func (s *InferenceService) streamFromDockerModelContext(ctx context.Context, endpoint string, request json.RawMessage, modelID, localModel, apiKey string, sendChunk func(chunk []byte, done bool) error) *StreamResult {
	result := s.streamFromDockerModelOnce(ctx, endpoint, request, modelID, localModel, apiKey, sendChunk)
	// A reasoning_effort the chat template does not define is refused with a
	// 400 before anything streams. Recording the levels it names makes the
	// second attempt send the nearest one.
	if levels := unsupportedEffortLevels(result.Error); levels != nil && ctx.Err() == nil {
		reasoningEffortLevels.set(endpoint, modelID, levels)
		logs.GetLogger().Infof("Retrying stream for %s with a supported reasoning_effort (%v): %v", modelID, levels, result.Error)
		result = s.streamFromDockerModelOnce(ctx, endpoint, request, modelID, localModel, apiKey, sendChunk)
	}
	return result
}

// streamFromDockerModelOnce makes one streaming request to the backend.
func (s *InferenceService) streamFromDockerModelOnce(ctx context.Context, endpoint string, request json.RawMessage, modelID, localModel, apiKey string, sendChunk func(chunk []byte, done bool) error) *StreamResult {
	result := &StreamResult{}

	// Ensure stream is set to true in the request and request usage
	var reqMap map[string]interface{}
	if err := json.Unmarshal(request, &reqMap); err != nil {
		result.Error = fmt.Errorf("failed to parse request: %w", err)
		return result
	}
	reqMap["stream"] = true
	// Request usage stats in streaming response (OpenAI-compatible)
	reqMap["stream_options"] = map[string]interface{}{
		"include_usage": true,
	}
	// Substitute model name if local_model is configured
	if localModel != "" {
		logs.GetLogger().Debugf("Substituting model name in stream: %s -> %s", modelID, localModel)
		reqMap["model"] = localModel
	}
	s.adaptReasoningMap(endpoint, modelID, reqMap)
	modifiedRequest, err := json.Marshal(reqMap)
	if err != nil {
		result.Error = fmt.Errorf("failed to marshal modified request: %w", err)
		return result
	}

	// Make streaming request to model using shared HTTP client with connection pooling
	url := endpoint + "/v1/chat/completions"
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(modifiedRequest))
	if err != nil {
		result.Error = fmt.Errorf("failed to create request: %w", err)
		return result
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	// One timer covers both the wait for the first data and the gaps between
	// chunks. Proxies often send headers at once and the first token only after
	// prefill, so the idle limit takes over only once data starts flowing.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stalled atomic.Bool
	watchdog := time.AfterFunc(streamResponseHeaderTimeout, func() {
		stalled.Store(true)
		cancel()
	})
	defer watchdog.Stop()
	req = req.WithContext(ctx)

	resp, err := streamingHttpClient.Do(req)
	if err != nil {
		if stalled.Load() {
			err = fmt.Errorf("no response within %s", streamResponseHeaderTimeout)
		}
		result.Error = fmt.Errorf("failed to send request: %w", err)
		return result
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		result.Error = parseModelServerError(resp.StatusCode, body)
		return result
	}

	// The backend has answered. From here the node vouches for a silent
	// stream, but only while the engine's own gauges show it generating: see
	// keepaliveWhileIdle and generationWitness.
	var lastData atomic.Int64
	lastData.Store(time.Now().UnixNano())
	if hasStreamKeepalive(ctx) {
		witness := &generationWitness{read: func() (backendActivity, bool) {
			return readBackendActivity(ctx, endpoint, apiKey)
		}}
		// Counted so that the log can say afterwards that a stream was held
		// open on the engine's evidence, which nothing else records.
		var vouched atomic.Int32
		keepalive := streamKeepaliveFrom(ctx)
		stopKeepalive := keepaliveWhileIdle(ctx, streamIdleKeepaliveAfter, &lastData, witness.working, witness.reset, func() {
			vouched.Add(1)
			keepalive()
		})
		defer func() {
			stopKeepalive()
			if n := vouched.Load(); n > 0 {
				logs.GetLogger().Infof("Stream for model %s was silent while its engine was generating: %d keepalive(s) raised", modelID, n)
			}
		}()
	}

	// Parse SSE stream and forward chunks
	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				break
			}
			if stalled.Load() {
				err = fmt.Errorf("no data from backend in time (start limit %s, idle limit %s)", streamResponseHeaderTimeout, streamIdleTimeout)
			}
			result.Error = fmt.Errorf("failed to read stream: %w", err)
			return result
		}
		watchdog.Reset(streamIdleTimeout)
		lastData.Store(time.Now().UnixNano())

		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		// A comment line (": keep-alive", ": OPENROUTER PROCESSING") is the
		// backend saying it is still working; the caller may pass that on.
		if strings.HasPrefix(line, ":") {
			streamKeepaliveFrom(ctx)()
			continue
		}

		// Parse SSE format: "data: {...}" or "data: [DONE]"
		if !strings.HasPrefix(line, "data: ") {
			continue
		}

		data := strings.TrimPrefix(line, "data: ")

		// Check for end of stream
		if data == "[DONE]" {
			// Send final chunk with done=true
			if err := sendChunk(nil, true); err != nil {
				logs.GetLogger().Warnf("Failed to send final chunk: %v", err)
			}
			break
		}

		// Parse chunk for filtering and post-processing
		var chunkMap map[string]interface{}
		if err := json.Unmarshal([]byte(data), &chunkMap); err == nil {
			hasUsage := false

			// Extract usage information (OpenAI/SGLang sends usage in a chunk with empty choices)
			if usage, ok := chunkMap["usage"].(map[string]interface{}); ok && usage != nil {
				hasUsage = true
				if pt, ok := usage["prompt_tokens"].(float64); ok {
					result.TokensInput = int64(pt)
				}
				if ct, ok := usage["completion_tokens"].(float64); ok {
					result.TokensOutput = int64(ct)
				}
				// Fix: Ensure prompt_tokens_details exists in streaming usage
				if _, exists := usage["prompt_tokens_details"]; !exists {
					usage["prompt_tokens_details"] = map[string]interface{}{
						"cached_tokens": 0,
					}
					chunkMap["usage"] = usage
					if modified, err := json.Marshal(chunkMap); err == nil {
						data = string(modified)
					}
				}
			}

			// Fix: Skip chunks with empty choices array (causes "list index out of range" in clients)
			// But preserve usage-only chunks (SGLang sends usage with choices: [])
			if !hasUsage {
				if choices, ok := chunkMap["choices"].([]interface{}); ok && len(choices) == 0 {
					continue
				}
			}
		}

		// Forward the chunk data — abort immediately on send failure to avoid
		// flooding timeouts when the WebSocket send buffer is saturated
		if err := sendChunk([]byte(data), false); err != nil {
			logs.GetLogger().Warnf("Failed to send chunk for model %s, aborting stream: %v", modelID, err)
			result.Error = fmt.Errorf("send buffer full, stream aborted: %w", err)
			return result
		}
	}

	return result
}

// === Model Management API ===

// GetAllModels returns all registered models with their status
func (s *InferenceService) GetAllModels() []*RegisteredModel {
	if s.registry == nil {
		return nil
	}
	return s.withLocalHealth(s.registry.GetAllModels())
}

// GetModelStatus returns the status of a specific model
func (s *InferenceService) GetModelStatus(modelID string) (*RegisteredModel, bool) {
	if s.registry == nil {
		return nil, false
	}
	m, ok := s.registry.GetModel(modelID)
	if ok {
		s.withLocalHealth([]*RegisteredModel{m})
	}
	return m, ok
}

// ModelHealthLog returns the rolling health record for a model, oldest first.
func (s *InferenceService) ModelHealthLog(modelID string) []string {
	if s.healthChecker == nil {
		return nil
	}
	return s.healthChecker.HealthLog(modelID)
}

// GetModelHealth returns the health status of a specific model
func (s *InferenceService) GetModelHealth(modelID string) (*ModelStatus, bool) {
	if s.healthChecker == nil {
		return nil, false
	}
	return s.healthChecker.GetModelStatus(modelID)
}

// GetAllModelHealth returns health status of all models
func (s *InferenceService) GetAllModelHealth() map[string]*ModelStatus {
	if s.healthChecker == nil {
		return nil
	}
	return s.healthChecker.GetAllStatuses()
}

// EnableModel enables a model for serving requests
// EnableModel returns a model to service and re-registers it upstream.
func (s *InferenceService) EnableModel(modelID string) error {
	if s.registry == nil {
		return fmt.Errorf("registry not initialized")
	}
	if err := s.registry.EnableModel(modelID); err != nil {
		return err
	}
	s.updateClientModels()
	return nil
}

// DisableModel disables a model from serving requests
// DisableModel takes a model out of service and, crucially, out of the set
// registered with Swan Inference — otherwise the marketplace keeps routing to a
// model this node has decided it cannot serve.
func (s *InferenceService) DisableModel(modelID string) error {
	if s.registry == nil {
		return fmt.Errorf("registry not initialized")
	}
	if err := s.registry.DisableModel(modelID); err != nil {
		return err
	}
	s.updateClientModels()
	return nil
}

// ReloadModels manually triggers a reload of the models configuration
func (s *InferenceService) ReloadModels() error {
	if s.registry == nil {
		return fmt.Errorf("registry not initialized")
	}
	return s.registry.ReloadConfig()
}

// ForceHealthCheck triggers an immediate health check for a model
func (s *InferenceService) ForceHealthCheck(modelID string) {
	if s.healthChecker != nil {
		s.healthChecker.ForceCheck(modelID)
	}
}

// GetModelsSummary returns a summary of model statuses
func (s *InferenceService) GetModelsSummary() map[string]interface{} {
	if s.registry == nil {
		return map[string]interface{}{
			"total":     0,
			"ready":     0,
			"unhealthy": 0,
			"disabled":  0,
		}
	}
	return s.registry.GetStatusSummary()
}

// === Request Management API ===

// GetRateLimiterMetrics returns rate limiter metrics
func (s *InferenceService) GetRateLimiterMetrics() *RateLimiterMetrics {
	if s.rateLimiter == nil {
		return nil
	}
	metrics := s.rateLimiter.GetMetrics()
	return &metrics
}

// GetConcurrencyMetrics returns concurrency limiter metrics
func (s *InferenceService) GetConcurrencyMetrics() *ConcurrencyMetrics {
	if s.concurrencyLimiter == nil {
		return nil
	}
	metrics := s.concurrencyLimiter.GetMetrics()
	return &metrics
}

// GetRetryMetrics returns retry policy metrics
func (s *InferenceService) GetRetryMetrics() *RetryMetrics {
	if s.retryPolicy == nil {
		return nil
	}
	metrics := s.retryPolicy.GetMetrics()
	return &metrics
}

// SetGlobalRateLimit updates the global rate limit
func (s *InferenceService) SetGlobalRateLimit(tokensPerSecond float64) {
	if s.rateLimiter != nil {
		s.rateLimiter.globalBucket.SetRate(tokensPerSecond)
		logs.GetLogger().Infof("Updated global rate limit to %.2f req/s", tokensPerSecond)
	}
}

// SetModelRateLimit sets rate limit for a specific model
func (s *InferenceService) SetModelRateLimit(modelID string, tokensPerSecond float64, burstSize int) {
	if s.rateLimiter != nil {
		s.rateLimiter.SetModelLimit(modelID, tokensPerSecond, burstSize)
	}
}

// SetGlobalConcurrencyLimit updates the global concurrency limit
func (s *InferenceService) SetGlobalConcurrencyLimit(max int) {
	if s.concurrencyLimiter != nil {
		s.concurrencyLimiter.SetGlobalMax(max)
	}
}

// SetModelConcurrencyLimit sets concurrency limit for a specific model
func (s *InferenceService) SetModelConcurrencyLimit(modelID string, max int) {
	if s.concurrencyLimiter != nil {
		s.concurrencyLimiter.SetModelMax(modelID, max)
	}
}

// GetRequestManagementStatus returns combined status of all request management components
func (s *InferenceService) GetRequestManagementStatus() map[string]interface{} {
	status := make(map[string]interface{})

	if s.rateLimiter != nil {
		status["rate_limiter"] = s.rateLimiter.GetMetrics()
	}
	if s.concurrencyLimiter != nil {
		status["concurrency_limiter"] = s.concurrencyLimiter.GetMetrics()
	}
	if s.retryPolicy != nil {
		status["retry_policy"] = s.retryPolicy.GetMetrics()
	}

	return status
}

// GetRequestHistory returns recent request history, optionally filtered by model
func (s *InferenceService) GetRequestHistory(limit int, modelFilter string) []RequestMetric {
	if s.client == nil {
		return nil
	}
	return s.client.metrics.GetRequestHistory(limit, modelFilter)
}

// SetPlatformEarningsProvider installs the source of the platform's lifetime
// earnings figure, so each stored snapshot carries it and the earnings series
// can be differenced from the ledger rather than priced locally.
func (s *InferenceService) SetPlatformEarningsProvider(fn func() (float64, bool)) {
	if s.metricsHistory != nil {
		s.metricsHistory.SetPlatformEarningsProvider(fn)
	}
}

// QueryRequestHistory returns one page of request history along with the total
// matching the filters.
//
// Served from the persistent store when there is one, so the list reaches back
// past the last restart. The in-memory ring is the fallback: it is all that
// exists before the store has started, or if the database is unavailable.
func (s *InferenceService) QueryRequestHistory(q RequestHistoryQuery) RequestHistoryPage {
	if s.requestStore != nil {
		if page, err := s.requestStore.Query(q); err == nil {
			return page
		} else {
			logs.GetLogger().Warnf("Request history query failed, falling back to memory: %v", err)
		}
	}
	if s.client == nil {
		return RequestHistoryPage{Requests: []RequestMetric{}, Limit: q.Limit, Offset: q.Offset}
	}
	return s.client.metrics.QueryRequestHistory(q)
}

// GetModelDetailedMetrics returns detailed metrics for a specific model including recent requests
func (s *InferenceService) GetModelDetailedMetrics(modelID string) map[string]interface{} {
	result := make(map[string]interface{})

	// Get model info from registry
	if model, ok := s.registry.GetModel(modelID); ok {
		result["model"] = model
	}

	// Get model health
	if health, ok := s.healthChecker.GetModelStatus(modelID); ok {
		result["health"] = health
	}

	// Get model metrics from InferenceMetrics
	if s.client != nil {
		metrics := s.client.GetMetrics()
		if mm, ok := metrics.ModelMetrics[modelID]; ok {
			result["metrics"] = mm
		}
	}

	// Get recent requests for this model
	result["recent_requests"] = s.GetRequestHistory(20, modelID)

	return result
}

// GetMetricsHistory returns historical metrics for the specified duration and resolution
func (s *InferenceService) GetMetricsHistory(duration, resolution time.Duration) ([]HistoricalDataPoint, error) {
	if s.metricsHistory == nil {
		return nil, nil
	}
	return s.metricsHistory.GetHistory(duration, resolution)
}

// handleHubNotice forwards a validated notice from Swan Inference to the
// operator's alert transports.
//
// A malformed or abusive notice is dropped with a log line rather than being
// passed through: the operator's inbox is the thing being protected, and a hub
// that has been compromised or has simply shipped a bug must not be able to
// reach it unchecked.
func (s *InferenceService) handleHubNotice(notifier *alerts.Notifier, p NoticePayload) {
	if !notifier.Enabled() {
		return // Nothing configured to deliver to; the log below would be noise.
	}

	notice, err := p.sanitize()
	if err != nil {
		logs.GetLogger().Warnf("Rejected notice from Swan Inference: %v", err)
		return
	}

	allowed, dropped := s.noticeLimiter.allow(time.Now())
	if !allowed {
		logs.GetLogger().Warnf("Rate limit reached for notices from Swan Inference (%d/%s); dropped %s",
			noticeRateLimit, noticeRateWindow, notice.Event)
		return
	}
	if dropped > 0 {
		logs.GetLogger().Warnf("%d notice(s) from Swan Inference were dropped by the rate limit", dropped)
	}

	logs.GetLogger().Infof("Notice from Swan Inference [%s] %s: %s", notice.Severity, notice.Event, notice.Message)
	notifier.Fire(notice.Event, notice.ModelID, notice.Message, notice.Severity, notice.Details)
}
