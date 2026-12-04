package computing

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// InferenceMetricsData holds the exported metric values. It contains no
// locks, so it can be copied freely (e.g. returned as a snapshot).
type InferenceMetricsData struct {
	// Connection metrics
	ConnectionState    string    `json:"connection_state"`
	LastConnectedAt    time.Time `json:"last_connected_at,omitempty"`
	LastDisconnectedAt time.Time `json:"last_disconnected_at,omitempty"`
	ReconnectCount     int64     `json:"reconnect_count"`

	// Request metrics (aggregated)
	TotalRequests     int64   `json:"total_requests"`
	SuccessfulReqs    int64   `json:"successful_requests"`
	FailedReqs        int64   `json:"failed_requests"`
	StreamingReqs     int64   `json:"streaming_requests"`
	AvgLatencyMs      float64 `json:"avg_latency_ms"`
	P50LatencyMs      float64 `json:"p50_latency_ms"`
	P95LatencyMs      float64 `json:"p95_latency_ms"`
	P99LatencyMs      float64 `json:"p99_latency_ms"`
	TotalTokensIn     int64   `json:"total_tokens_in"`
	TotalTokensOut    int64   `json:"total_tokens_out"`
	TokensPerSecond   float64 `json:"tokens_per_second"`
	ActiveRequests    int64   `json:"active_requests"`
	RequestsPerMinute float64 `json:"requests_per_minute"`

	// Per-model metrics
	ModelMetrics map[string]*ModelMetrics `json:"model_metrics"`

	// GPU metrics
	GPUMetrics []GPUMetrics `json:"gpu_metrics"`

	// System metrics
	CPUUsagePercent    float64 `json:"cpu_usage_percent"`
	MemoryUsagePercent float64 `json:"memory_usage_percent"`
	MemoryUsedGB       float64 `json:"memory_used_gb"`
	MemoryTotalGB      float64 `json:"memory_total_gb"`
}

// InferenceMetrics tracks metrics for the inference service
type InferenceMetrics struct {
	mu sync.RWMutex

	InferenceMetricsData

	// Time tracking for rate calculations
	startTime        time.Time
	latencies        []float64 // Recent latencies for percentile calculation
	maxLatencySample int       // Max samples to keep for percentile calculation

	// Request history (circular buffer)
	requestHistory []RequestMetric
	// requestSink persists each request, when a store is attached.
	requestSink func(RequestMetric)
	// requestEndObservers see each routed request's outcome; see OnRequestEnd.
	requestEndObservers []func(RequestMetric)
	observersMu         sync.RWMutex
	historyMu           sync.RWMutex
	maxHistorySize      int
}

// ModelMetrics tracks metrics for a specific model
type ModelMetrics struct {
	ModelName       string  `json:"model_name"`
	TotalRequests   int64   `json:"total_requests"`
	SuccessfulReqs  int64   `json:"successful_requests"`
	FailedReqs      int64   `json:"failed_requests"`
	AvgLatencyMs    float64 `json:"avg_latency_ms"`
	TotalTokensIn   int64   `json:"total_tokens_in"`
	TotalTokensOut  int64   `json:"total_tokens_out"`
	TokensPerSecond float64 `json:"tokens_per_second"`
	ActiveRequests  int64   `json:"active_requests"`

	// Internal tracking
	latencySum float64
}

// GPUMetrics tracks metrics for a single GPU
type GPUMetrics struct {
	Index            int     `json:"index"`
	Name             string  `json:"name"`
	UUID             string  `json:"uuid,omitempty"`
	UtilizationPct   float64 `json:"utilization_percent"`
	MemoryUsedMB     float64 `json:"memory_used_mb"`
	MemoryTotalMB    float64 `json:"memory_total_mb"`
	MemoryUsagePct   float64 `json:"memory_usage_percent"`
	TemperatureC     float64 `json:"temperature_c"`
	PowerDrawW       float64 `json:"power_draw_w"`
	PowerLimitW      float64 `json:"power_limit_w"`
	FanSpeedPct      float64 `json:"fan_speed_percent,omitempty"`
	ComputeProcesses int     `json:"compute_processes"`
	// UnifiedMemory marks a GPU with no memory of its own (GB10, Jetson,
	// Thor): the memory figures are the system's, since that is what the
	// GPU allocates from.
	UnifiedMemory bool `json:"unified_memory,omitempty"`
}

// RequestMetric represents a single request's metrics
type RequestMetric struct {
	RequestID   string    `json:"request_id"`
	Model       string    `json:"model"`
	StartTime   time.Time `json:"start_time"`
	EndTime     time.Time `json:"end_time,omitempty"`
	LatencyMs   float64   `json:"latency_ms"`
	TokensIn    int       `json:"tokens_in"`
	TokensOut   int       `json:"tokens_out"`
	Streaming   bool      `json:"streaming"`
	Success     bool      `json:"success"`
	ErrorReason string    `json:"error_reason,omitempty"`
	// StatusCode is the HTTP status the backend answered with, or 0 when the
	// request never got that far. It is what separates a backend that is down
	// from a client that sent an over-long prompt, which the error text alone
	// does not reliably say.
	StatusCode int `json:"status_code,omitempty"`
	// Source is where the request entered this node, so an operator can tell
	// their own checking apart from work the marketplace sent. It deliberately
	// does not claim to say who *originated* a hub request: the payload carries
	// no such marker, and guessing which routed requests are verification
	// rather than customer traffic is not something a provider client should
	// try to infer or publish.
	Source RequestSource `json:"source,omitempty"`
	// Client describes who sent a local-gateway request: the calling process
	// and the User-Agent it sent. Empty for every other source.
	Client string `json:"client,omitempty"`
	// RouteRecorded distinguishes a new request rejected before forwarding
	// from an older history row written before route receipts existed.
	RouteRecorded   bool   `json:"route_recorded,omitempty"`
	BackendEndpoint string `json:"backend_endpoint,omitempty"`
	BackendModel    string `json:"backend_model,omitempty"`
	BackendAttempts int    `json:"backend_attempts,omitempty"`
}

// RequestSource identifies the entry point a request arrived through.
type RequestSource string

const (
	// SourceHub is an inference request routed over the WebSocket.
	SourceHub RequestSource = "hub"
	// SourceHealth is this node's own engine probe: a one-token completion
	// sent by the health checker to prove the backend can actually serve.
	SourceHealth RequestSource = "health"
	// SourceSelfCheck is the periodic audit's inference probe.
	SourceSelfCheck RequestSource = "selfcheck"
	// SourceLocal is a client on this machine using the local gateway: the
	// operator's own traffic, recorded so it is not invisible load.
	SourceLocal RequestSource = "local"
)

// NewInferenceMetrics creates a new InferenceMetrics instance
func NewInferenceMetrics() *InferenceMetrics {
	return &InferenceMetrics{
		InferenceMetricsData: InferenceMetricsData{
			ConnectionState: "disconnected",
			ModelMetrics:    make(map[string]*ModelMetrics),
			GPUMetrics:      make([]GPUMetrics, 0),
		},
		startTime:        time.Now(),
		latencies:        make([]float64, 0, 1000),
		maxLatencySample: 1000,
		requestHistory:   make([]RequestMetric, 0, 1000),
		maxHistorySize:   1000,
	}
}

// RecordConnectionState updates the connection state
func (m *InferenceMetrics) RecordConnectionState(state string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.ConnectionState = state
	if state == "connected" {
		m.LastConnectedAt = time.Now()
	} else if state == "disconnected" {
		m.LastDisconnectedAt = time.Now()
	}
}

// RecordReconnect increments the reconnect counter
func (m *InferenceMetrics) RecordReconnect() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ReconnectCount++
}

// RecordRequestStart records the start of a request
func (m *InferenceMetrics) RecordRequestStart(model string, streaming bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.TotalRequests++
	m.ActiveRequests++
	if streaming {
		m.StreamingReqs++
	}

	// Update model-specific metrics
	mm, exists := m.ModelMetrics[model]
	if !exists {
		mm = &ModelMetrics{ModelName: model}
		m.ModelMetrics[model] = mm
	}
	mm.TotalRequests++
	mm.ActiveRequests++
}

// OnRequestEnd registers fn to be called with every routed request's outcome.
// Only routed work reaches RecordRequestEnd — probes and the local gateway go
// through RecordRequest alone — so this is the one place a per-request policy
// such as the self-check's breaker can watch the traffic the hub is counting.
func (m *InferenceMetrics) OnRequestEnd(fn func(RequestMetric)) {
	if m == nil || fn == nil {
		return
	}
	m.observersMu.Lock()
	defer m.observersMu.Unlock()
	m.requestEndObservers = append(m.requestEndObservers, fn)
}

// notifyRequestEnd runs the observers outside m.mu, since one of them may read
// the metrics back.
func (m *InferenceMetrics) notifyRequestEnd(req RequestMetric) {
	m.observersMu.RLock()
	observers := append([]func(RequestMetric){}, m.requestEndObservers...)
	m.observersMu.RUnlock()
	for _, fn := range observers {
		fn(req)
	}
}

// RecordRequestEnd records the completion of a request and appends it to
// the request history buffer (served by the /inference/requests endpoint)
func (m *InferenceMetrics) RecordRequestEnd(req RequestMetric) {
	model := req.Model
	latencyMs := req.LatencyMs
	tokensIn := req.TokensIn
	tokensOut := req.TokensOut
	success := req.Success

	m.RecordRequest(req)
	m.notifyRequestEnd(req)

	m.mu.Lock()
	defer m.mu.Unlock()

	m.ActiveRequests--
	if m.ActiveRequests < 0 {
		m.ActiveRequests = 0
	}

	if success {
		m.SuccessfulReqs++
	} else {
		m.FailedReqs++
	}

	// Update tokens
	m.TotalTokensIn += int64(tokensIn)
	m.TotalTokensOut += int64(tokensOut)

	// Update latency tracking
	m.latencies = append(m.latencies, latencyMs)
	if len(m.latencies) > m.maxLatencySample {
		m.latencies = m.latencies[1:]
	}
	m.updateLatencyStats()

	// Calculate tokens per second
	elapsed := time.Since(m.startTime).Seconds()
	if elapsed > 0 {
		m.TokensPerSecond = float64(m.TotalTokensOut) / elapsed
		m.RequestsPerMinute = float64(m.TotalRequests) / (elapsed / 60)
	}

	// Update model-specific metrics
	if mm, exists := m.ModelMetrics[model]; exists {
		mm.ActiveRequests--
		if mm.ActiveRequests < 0 {
			mm.ActiveRequests = 0
		}
		if success {
			mm.SuccessfulReqs++
		} else {
			mm.FailedReqs++
		}
		mm.TotalTokensIn += int64(tokensIn)
		mm.TotalTokensOut += int64(tokensOut)
		mm.latencySum += latencyMs
		if mm.TotalRequests > 0 {
			mm.AvgLatencyMs = mm.latencySum / float64(mm.SuccessfulReqs+mm.FailedReqs)
		}
		if elapsed > 0 {
			mm.TokensPerSecond = float64(mm.TotalTokensOut) / elapsed
		}
	}
}

// updateLatencyStats calculates latency percentiles (must be called with lock held)
func (m *InferenceMetrics) updateLatencyStats() {
	if len(m.latencies) == 0 {
		return
	}

	// Calculate average
	var sum float64
	for _, l := range m.latencies {
		sum += l
	}
	m.AvgLatencyMs = sum / float64(len(m.latencies))

	// Sort latencies for percentile calculation
	sorted := make([]float64, len(m.latencies))
	copy(sorted, m.latencies)
	sortFloat64s(sorted)

	// Calculate percentiles
	m.P50LatencyMs = percentile(sorted, 50)
	m.P95LatencyMs = percentile(sorted, 95)
	m.P99LatencyMs = percentile(sorted, 99)
}

// UpdateGPUMetrics updates the GPU metrics
func (m *InferenceMetrics) UpdateGPUMetrics(gpuMetrics []GPUMetrics) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.GPUMetrics = gpuMetrics
}

// GetSnapshot returns a copy of the current metrics
func (m *InferenceMetrics) GetSnapshot() InferenceMetricsData {
	m.mu.RLock()
	defer m.mu.RUnlock()

	// Create a copy of the lock-free data
	snapshot := m.InferenceMetricsData

	// Deep copy model metrics
	snapshot.ModelMetrics = make(map[string]*ModelMetrics)
	for k, v := range m.ModelMetrics {
		mm := *v
		snapshot.ModelMetrics[k] = &mm
	}

	// Deep copy GPU metrics
	snapshot.GPUMetrics = make([]GPUMetrics, len(m.GPUMetrics))
	copy(snapshot.GPUMetrics, m.GPUMetrics)

	return snapshot
}

// GetPrometheusMetrics returns metrics in Prometheus text format
func (m *InferenceMetrics) GetPrometheusMetrics() string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var sb strings.Builder

	// Connection metrics
	sb.WriteString("# HELP inference_connection_state Current connection state (1=connected, 0=disconnected)\n")
	sb.WriteString("# TYPE inference_connection_state gauge\n")
	if m.ConnectionState == "connected" {
		sb.WriteString("inference_connection_state 1\n")
	} else {
		sb.WriteString("inference_connection_state 0\n")
	}

	sb.WriteString("# HELP inference_reconnect_total Total number of reconnections\n")
	sb.WriteString("# TYPE inference_reconnect_total counter\n")
	sb.WriteString(fmt.Sprintf("inference_reconnect_total %d\n", m.ReconnectCount))

	// Request metrics
	sb.WriteString("# HELP inference_requests_total Total number of inference requests\n")
	sb.WriteString("# TYPE inference_requests_total counter\n")
	sb.WriteString(fmt.Sprintf("inference_requests_total %d\n", m.TotalRequests))

	sb.WriteString("# HELP inference_requests_successful_total Total successful requests\n")
	sb.WriteString("# TYPE inference_requests_successful_total counter\n")
	sb.WriteString(fmt.Sprintf("inference_requests_successful_total %d\n", m.SuccessfulReqs))

	sb.WriteString("# HELP inference_requests_failed_total Total failed requests\n")
	sb.WriteString("# TYPE inference_requests_failed_total counter\n")
	sb.WriteString(fmt.Sprintf("inference_requests_failed_total %d\n", m.FailedReqs))

	sb.WriteString("# HELP inference_requests_active Current number of active requests\n")
	sb.WriteString("# TYPE inference_requests_active gauge\n")
	sb.WriteString(fmt.Sprintf("inference_requests_active %d\n", m.ActiveRequests))

	// Latency metrics
	sb.WriteString("# HELP inference_latency_ms Request latency in milliseconds\n")
	sb.WriteString("# TYPE inference_latency_ms summary\n")
	sb.WriteString(fmt.Sprintf("inference_latency_ms{quantile=\"0.5\"} %.2f\n", m.P50LatencyMs))
	sb.WriteString(fmt.Sprintf("inference_latency_ms{quantile=\"0.95\"} %.2f\n", m.P95LatencyMs))
	sb.WriteString(fmt.Sprintf("inference_latency_ms{quantile=\"0.99\"} %.2f\n", m.P99LatencyMs))

	// Token metrics
	sb.WriteString("# HELP inference_tokens_in_total Total input tokens processed\n")
	sb.WriteString("# TYPE inference_tokens_in_total counter\n")
	sb.WriteString(fmt.Sprintf("inference_tokens_in_total %d\n", m.TotalTokensIn))

	sb.WriteString("# HELP inference_tokens_out_total Total output tokens generated\n")
	sb.WriteString("# TYPE inference_tokens_out_total counter\n")
	sb.WriteString(fmt.Sprintf("inference_tokens_out_total %d\n", m.TotalTokensOut))

	sb.WriteString("# HELP inference_tokens_per_second Current tokens per second throughput\n")
	sb.WriteString("# TYPE inference_tokens_per_second gauge\n")
	sb.WriteString(fmt.Sprintf("inference_tokens_per_second %.2f\n", m.TokensPerSecond))

	// GPU metrics
	for _, gpu := range m.GPUMetrics {
		labels := fmt.Sprintf("gpu=\"%d\",name=\"%s\"", gpu.Index, gpu.Name)

		sb.WriteString("# HELP inference_gpu_utilization_percent GPU utilization percentage\n")
		sb.WriteString("# TYPE inference_gpu_utilization_percent gauge\n")
		sb.WriteString(fmt.Sprintf("inference_gpu_utilization_percent{%s} %.2f\n", labels, gpu.UtilizationPct))

		sb.WriteString("# HELP inference_gpu_memory_used_mb GPU memory used in MB\n")
		sb.WriteString("# TYPE inference_gpu_memory_used_mb gauge\n")
		sb.WriteString(fmt.Sprintf("inference_gpu_memory_used_mb{%s} %.2f\n", labels, gpu.MemoryUsedMB))

		sb.WriteString("# HELP inference_gpu_memory_total_mb GPU total memory in MB\n")
		sb.WriteString("# TYPE inference_gpu_memory_total_mb gauge\n")
		sb.WriteString(fmt.Sprintf("inference_gpu_memory_total_mb{%s} %.2f\n", labels, gpu.MemoryTotalMB))

		sb.WriteString("# HELP inference_gpu_temperature_celsius GPU temperature in Celsius\n")
		sb.WriteString("# TYPE inference_gpu_temperature_celsius gauge\n")
		sb.WriteString(fmt.Sprintf("inference_gpu_temperature_celsius{%s} %.2f\n", labels, gpu.TemperatureC))

		sb.WriteString("# HELP inference_gpu_power_draw_watts GPU power draw in watts\n")
		sb.WriteString("# TYPE inference_gpu_power_draw_watts gauge\n")
		sb.WriteString(fmt.Sprintf("inference_gpu_power_draw_watts{%s} %.2f\n", labels, gpu.PowerDrawW))
	}

	// Per-model metrics
	for model, mm := range m.ModelMetrics {
		labels := fmt.Sprintf("model=\"%s\"", model)

		sb.WriteString(fmt.Sprintf("inference_model_requests_total{%s} %d\n", labels, mm.TotalRequests))
		sb.WriteString(fmt.Sprintf("inference_model_requests_active{%s} %d\n", labels, mm.ActiveRequests))
		sb.WriteString(fmt.Sprintf("inference_model_latency_avg_ms{%s} %.2f\n", labels, mm.AvgLatencyMs))
		sb.WriteString(fmt.Sprintf("inference_model_tokens_out_total{%s} %d\n", labels, mm.TotalTokensOut))
	}

	// System metrics
	sb.WriteString("# HELP inference_cpu_usage_percent CPU usage percentage\n")
	sb.WriteString("# TYPE inference_cpu_usage_percent gauge\n")
	sb.WriteString(fmt.Sprintf("inference_cpu_usage_percent %.2f\n", m.CPUUsagePercent))

	sb.WriteString("# HELP inference_memory_usage_percent Memory usage percentage\n")
	sb.WriteString("# TYPE inference_memory_usage_percent gauge\n")
	sb.WriteString(fmt.Sprintf("inference_memory_usage_percent %.2f\n", m.MemoryUsagePercent))

	return sb.String()
}

// SetRequestSink installs a persistent store fed alongside the in-memory ring.
// The ring stays: it answers without touching the database, and it is what the
// model detail view reads.
func (m *InferenceMetrics) SetRequestSink(sink func(RequestMetric)) {
	m.historyMu.Lock()
	defer m.historyMu.Unlock()
	m.requestSink = sink
}

// RecordRequest adds a request to the history circular buffer
func (m *InferenceMetrics) RecordRequest(req RequestMetric) {
	m.historyMu.Lock()
	defer m.historyMu.Unlock()

	if m.requestSink != nil {
		// Never blocks — the sink queues and returns.
		m.requestSink(req)
	}

	if len(m.requestHistory) >= m.maxHistorySize {
		// Remove oldest entry (circular buffer)
		m.requestHistory = m.requestHistory[1:]
	}
	m.requestHistory = append(m.requestHistory, req)
}

// RequestHistoryQuery selects a page of request history. A zero value asks for
// the most recent 100 requests from every model and every source.
type RequestHistoryQuery struct {
	Limit  int    // page size; <= 0 means 100
	Offset int    // records to skip, most recent first
	Model  string // empty matches every model
	Source string // empty matches every source
	// Backend is a backend origin such as http://localhost:30000; empty
	// matches every request. Only requests recorded as sent to that backend
	// match, so probes and rows older than route recording do not.
	Backend string
}

// RequestHistoryPage is one page of history plus the size of the full result,
// so a caller can page without holding the whole history. Total counts what
// matched the filters, not what fits on the page.
type RequestHistoryPage struct {
	Requests []RequestMetric `json:"requests"`
	Total    int             `json:"total"`
	Limit    int             `json:"limit"`
	Offset   int             `json:"offset"`
}

// matchesSource reports whether a record belongs to the requested source.
//
// Records written before the Source field existed have none, and every one of
// them arrived over the WebSocket — that was the only path recording anything.
// Filtering for hub traffic therefore has to include them, or an operator
// filtering to "Hub" watches their older history disappear.
func matchesSource(req RequestMetric, source string) bool {
	if source == "" {
		return true
	}
	if req.Source == "" {
		return source == string(SourceHub)
	}
	return string(req.Source) == source
}

// GetRequestHistory returns recent requests, optionally filtered by model.
func (m *InferenceMetrics) GetRequestHistory(limit int, modelFilter string) []RequestMetric {
	return m.QueryRequestHistory(RequestHistoryQuery{Limit: limit, Model: modelFilter}).Requests
}

// QueryRequestHistory returns one page of request history, most recent first,
// along with the total number of records matching the filters.
func (m *InferenceMetrics) QueryRequestHistory(q RequestHistoryQuery) RequestHistoryPage {
	m.historyMu.RLock()
	defer m.historyMu.RUnlock()

	if q.Limit <= 0 {
		q.Limit = 100
	}
	if q.Offset < 0 {
		q.Offset = 0
	}

	page := RequestHistoryPage{Requests: []RequestMetric{}, Limit: q.Limit, Offset: q.Offset}

	// Reverse order gives most recent first. Every match is counted so the
	// caller learns the real total, but only the requested window is copied.
	for i := len(m.requestHistory) - 1; i >= 0; i-- {
		req := m.requestHistory[i]
		if q.Model != "" && req.Model != q.Model {
			continue
		}
		if !matchesSource(req, q.Source) {
			continue
		}
		if q.Backend != "" && req.BackendEndpoint != q.Backend {
			continue
		}
		if page.Total >= q.Offset && len(page.Requests) < q.Limit {
			page.Requests = append(page.Requests, req)
		}
		page.Total++
	}
	return page
}

// Helper functions

// sortFloat64s sorts a slice of float64 in ascending order
func sortFloat64s(a []float64) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}

// percentile calculates the p-th percentile of a sorted slice
func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	idx := (p / 100) * float64(len(sorted)-1)
	lower := int(idx)
	upper := lower + 1
	if upper >= len(sorted) {
		return sorted[len(sorted)-1]
	}
	weight := idx - float64(lower)
	return sorted[lower]*(1-weight) + sorted[upper]*weight
}
