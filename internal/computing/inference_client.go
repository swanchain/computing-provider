package computing

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/filswan/go-mcs-sdk/mcs/api/common/logs"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/mitchellh/go-homedir"
	"github.com/swanchain/computing-provider-v2/build"
	"github.com/swanchain/computing-provider-v2/conf"
	"github.com/swanchain/computing-provider-v2/internal/keyproof"
	"github.com/swanchain/computing-provider-v2/internal/models"
)

// Inference WebSocket Protocol Types
type MessageType string

const (
	MsgTypeRegister          MessageType = "register"
	MsgTypeAuthChallenge     MessageType = "auth_challenge" // Ask for / receive a challenge to prove the API key against
	MsgTypeInference         MessageType = "inference"
	MsgTypeVerify            MessageType = "verify"
	MsgTypeHeartbeat         MessageType = "heartbeat"
	MsgTypeAck               MessageType = "ack"
	MsgTypeError             MessageType = "error"
	MsgTypeStreamChunk       MessageType = "stream_chunk"        // Streaming chunk to Swan Inference
	MsgTypeStreamEnd         MessageType = "stream_end"          // End of stream marker
	MsgTypeWarmup            MessageType = "warmup"              // Model warmup request
	MsgTypeModelHealthUpdate MessageType = "model_health_update" // Model health status update
	MsgTypeBenchmark         MessageType = "benchmark"           // Benchmark test request from server
	MsgTypeBenchmarkResponse MessageType = "benchmark_response"  // Benchmark test results to server
	MsgTypeNotice            MessageType = "notice"              // Operational notice from Swan Inference for the operator
	MsgTypeCancel            MessageType = "cancel"              // Swan Inference abandoned a request; stop serving it
	// MsgTypeStreamKeepalive tells Swan Inference a stream is still being
	// worked on while the backend sends SSE comments rather than chunks.
	MsgTypeStreamKeepalive MessageType = "stream_keepalive"
)

// streamKeepaliveInterval is the most often one stream sends a keepalive. The
// hub's inactivity window is tens of seconds; forwarding every comment line
// would add traffic and say nothing more.
const streamKeepaliveInterval = 5 * time.Second

// Message is the base WebSocket message structure
type Message struct {
	Type      MessageType     `json:"type"`
	RequestID string          `json:"request_id,omitempty"`
	Payload   json.RawMessage `json:"payload"`
}

// HardwareInfo contains GPU hardware specifications
type HardwareInfo struct {
	GPUType           string `json:"gpu_type"`
	GPUModel          string `json:"gpu_model"`
	VRAMGB            int    `json:"vram_gb"`
	GPUCount          int    `json:"gpu_count"`
	ComputeCapability string `json:"compute_capability"`
	DriverVersion     string `json:"driver_version"`
	CUDAVersion       string `json:"cuda_version"`
	ServingEngine     string `json:"serving_engine,omitempty"` // "vllm", "sglang", "llamacpp", "ollama", "tgi", "unknown"
}

// ModelInfo contains model identification and verification hash
type ModelInfo struct {
	ModelID       string `json:"model_id"`
	WeightHash    string `json:"weight_hash,omitempty"`    // Composite SHA256 of all weight files
	HashAlgo      string `json:"hash_algo,omitempty"`      // Hash algorithm, e.g. "sha256"
	Format        string `json:"format,omitempty"`         // Weight format: "fp16", "fp8", "awq", "gptq", "gguf"
	Quantization  string `json:"quantization,omitempty"`   // Quantization detail: "q4_k_m", "q8_0", "w4a16", etc.
	ContextLength int    `json:"context_length,omitempty"` // Backend's real context window in tokens (#61); 0 = unknown, server assumes catalog value
	// ContextSource says how ContextLength was arrived at: "detected" read
	// from the backend's own max_model_len, or "override" asserted in
	// models.json. Absent means unknown, so an agent that does not send it
	// reads exactly as it did before — no coordinated rollout required.
	//
	// The two are not equally trustworthy and a receiver cannot tell them
	// apart from the number alone. A detection is self-verifying: vLLM and
	// SGLang refuse to start when the window exceeds what the KV cache can
	// hold, so the value is backed by memory that demonstrably exists. An
	// override is an assertion nothing on this side can check.
	ContextSource string `json:"context_source,omitempty"`
}

// AuthChallengePayload is Swan Inference's answer to an auth_challenge request.
type AuthChallengePayload struct {
	Nonce     string `json:"nonce"`
	ExpiresIn int    `json:"expires_in"`
}

// VerifyResponsePayload is returned after processing a verification challenge
type VerifyResponsePayload struct {
	ChallengeID string          `json:"challenge_id"`
	Success     bool            `json:"success"`
	Response    json.RawMessage `json:"response"`
	Error       string          `json:"error,omitempty"`
}

// RegisterPayload is sent by provider on connection
type RegisterPayload struct {
	NodeID     string `json:"node_id"`               // Local node ID (not the DB provider ID)
	ProviderID string `json:"provider_id,omitempty"` // Deprecated: use NodeID
	NodeName   string `json:"node_name,omitempty"`   // Human-readable provider name from config
	WorkerAddr string `json:"worker_addr"`
	OwnerAddr  string `json:"owner_addr"`
	Token      string `json:"token,omitempty"` // API key for authentication (sk-prov-*)
	// The API key proved instead of sent: the key's public id and a proof
	// bound to this connection's challenge and this node id. Token is empty.
	KeyID       string      `json:"key_id,omitempty"`
	KeyProof    string      `json:"key_proof,omitempty"`
	Signature   string      `json:"signature,omitempty"`
	Models      []string    `json:"models"`
	ModelHashes []ModelInfo `json:"model_hashes,omitempty"` // DEPRECATED: superseded by ModelDeclarations
	// ModelDeclarations is the schema v1 per-model declaration. Sent alongside
	// ModelHashes during the migration window; the marketplace prefers it.
	ModelDeclarations []ModelDeclaration `json:"model_declarations,omitempty"`
	Capabilities      []string           `json:"capabilities"`
	Hardware          *HardwareInfo      `json:"hardware,omitempty"`
	// The agent's own build, so the platform can tell operators when a newer
	// release exists (#93). omitempty in both directions: an older agent simply
	// omits these, and the platform reads their absence as "pre-0.4.0" rather
	// than needing a flag day.
	CPVersion string `json:"cp_version,omitempty"` // build.BuildVersion, e.g. "0.4.0"
	Commit    string `json:"commit,omitempty"`     // build.CurrentCommit
}

// InferencePayload is sent to provider for inference request
type InferencePayload struct {
	EndpointID string          `json:"endpoint_id"`
	ModelID    string          `json:"model_id"`
	Request    json.RawMessage `json:"request"`
	Stream     bool            `json:"stream"` // Whether to stream the response
	// Operation is what the request asks for, as the OpenAI path after /v1/
	// ("chat/completions", "images/generations", "embeddings",
	// "audio/transcriptions"). Hubs that predate it leave it empty; see
	// resolveOperation.
	Operation string `json:"operation,omitempty"`
}

// InferenceResponse is returned by provider
type InferenceResponse struct {
	RequestID  string          `json:"request_id"`
	Response   json.RawMessage `json:"response"`
	Error      string          `json:"error,omitempty"`
	StatusCode int             `json:"status_code,omitempty"` // HTTP status code for Swan Inference to map to proper responses
	Latency    int64           `json:"latency_ms"`
}

// VerifyPayload is sent to provider for model verification
type VerifyPayload struct {
	ChallengeID   string          `json:"challenge_id"`
	ChallengeType string          `json:"challenge_type"`
	ModelID       string          `json:"model_id"`
	Challenge     json.RawMessage `json:"challenge"`
}

// HeartbeatPayload for liveness checks
type HeartbeatPayload struct {
	NodeID      string             `json:"node_id"`               // Local node ID (not the DB provider ID)
	ProviderID  string             `json:"provider_id,omitempty"` // Deprecated: use NodeID
	Timestamp   int64              `json:"timestamp"`
	Metrics     map[string]float64 `json:"metrics,omitempty"`
	Models      []string           `json:"models,omitempty"`       // Current model list (allows dynamic model updates without reconnect)
	ModelHealth map[string]string  `json:"model_health,omitempty"` // modelID -> health status (backup for health updates)
	Hardware    *HardwareInfo      `json:"hardware,omitempty"`     // GPU hardware info (periodically updated)
	// Per-model metadata refresh (context length, format, quantization) so a
	// backend restart with a different max_model_len propagates without a
	// reconnect (#61). Matches the server's HeartbeatPayload.ModelHashes.
	ModelHashes       []ModelInfo        `json:"model_hashes,omitempty"`
	ModelDeclarations []ModelDeclaration `json:"model_declarations,omitempty"`
}

// AckPayload for acknowledgments
type AckPayload struct {
	RequestID string `json:"request_id"`
	Success   bool   `json:"success"`
	Message   string `json:"message,omitempty"`
	// The two fields below arrive only on the register ack, and only from a
	// hub new enough to send them; heartbeat acks leave both empty.

	// UpgradeAvailable says a newer release exists. Advisory: nothing is
	// withheld from an older build.
	UpgradeAvailable *UpgradeAdvisory `json:"upgrade_available,omitempty"`
	// RegisteredModels is the list the hub actually holds for this connection
	// after processing the register, which can differ from what was sent: IDs
	// are canonicalised on arrival and an unknown model is dropped silently.
	RegisteredModels []string `json:"registered_models,omitempty"`
	// StreamKeepalive says the hub understands stream_keepalive. Without it
	// none are sent: an older hub would log each one as an unknown type.
	StreamKeepalive bool `json:"stream_keepalive,omitempty"`
}

// UpgradeAdvisory is the upgrade half of the register ack.
type UpgradeAdvisory struct {
	Running string `json:"running,omitempty"` // build this agent reported
	Latest  string `json:"latest"`            // newest release available
	Message string `json:"message,omitempty"` // ready-to-log sentence
}

// ErrorPayload for error responses
type ErrorPayload struct {
	RequestID string `json:"request_id,omitempty"`
	Code      int    `json:"code"`
	Message   string `json:"message"`
}

// StreamChunkPayload represents a streaming chunk sent to Swan Inference
type StreamChunkPayload struct {
	RequestID string          `json:"request_id"`
	Chunk     json.RawMessage `json:"chunk"`           // OpenAI-compatible SSE chunk data
	Done      bool            `json:"done"`            // True when stream is complete
	Error     string          `json:"error,omitempty"` // Why the stream failed, when it failed before any data
}

// StreamEndPayload signals end of stream with usage stats
type StreamEndPayload struct {
	RequestID    string `json:"request_id"`
	Latency      int64  `json:"latency_ms"`
	TokensInput  int64  `json:"tokens_input,omitempty"`
	TokensOutput int64  `json:"tokens_output,omitempty"`
	StatusCode   int    `json:"status_code,omitempty"` // HTTP status code for error responses
	Error        string `json:"error,omitempty"`
}

// WarmupPayload is sent from Swan Inference to pre-load a model
type WarmupPayload struct {
	ModelID    string `json:"model_id"`
	WarmupType string `json:"warmup_type"` // "load" or "inference"
}

// WarmupResponse is returned by provider after warmup
type WarmupResponse struct {
	RequestID  string `json:"request_id"`
	ModelID    string `json:"model_id"`
	Success    bool   `json:"success"`
	LoadTimeMs int64  `json:"load_time_ms,omitempty"`
	MemoryMB   int64  `json:"memory_mb,omitempty"`
	Error      string `json:"error,omitempty"`
}

// BenchmarkPayload is sent from Swan Inference to run benchmark tests
type BenchmarkPayload struct {
	BenchmarkID string            `json:"benchmark_id"`
	TestType    string            `json:"test_type"` // "math", "latency", "code", "reasoning"
	ModelID     string            `json:"model_id"`
	Prompts     []BenchmarkPrompt `json:"prompts"`
	TimeoutMs   int64             `json:"timeout_ms"`
}

// BenchmarkPrompt is a single prompt in a benchmark test
type BenchmarkPrompt struct {
	ID             string `json:"id"`
	Prompt         string `json:"prompt"`
	ExpectedAnswer string `json:"expected_answer,omitempty"`
}

// BenchmarkResponsePayload is returned after processing a benchmark
type BenchmarkResponsePayload struct {
	RequestID    string            `json:"request_id"`
	BenchmarkID  string            `json:"benchmark_id"`
	Results      []BenchmarkResult `json:"results"`
	TotalLatency int64             `json:"total_latency_ms"`
	Error        string            `json:"error,omitempty"`
}

// BenchmarkResult is the result of a single benchmark prompt
type BenchmarkResult struct {
	PromptID  string `json:"prompt_id"`
	Answer    string `json:"answer"`
	Correct   bool   `json:"correct"`
	LatencyMs int64  `json:"latency_ms"`
	TokensIn  int64  `json:"tokens_in,omitempty"`
	TokensOut int64  `json:"tokens_out,omitempty"`
	Error     string `json:"error,omitempty"`
}

// ModelHealthUpdatePayload is sent to Swan Inference when model health changes
type ModelHealthUpdatePayload struct {
	NodeID      string            `json:"node_id"`               // Local node ID (not the DB provider ID)
	ProviderID  string            `json:"provider_id,omitempty"` // Deprecated: use NodeID
	ModelHealth map[string]string `json:"model_health"`          // modelID -> health status ("healthy", "degraded", "unhealthy")
	Timestamp   int64             `json:"timestamp"`
}

const (
	// Time allowed to write a message to the peer
	writeWait = 10 * time.Second

	// Time allowed to read the next pong message from the peer
	pongWait = 60 * time.Second

	// Send pings to peer with this period
	pingPeriod = (pongWait * 9) / 10

	// Maximum message size allowed from peer. A transcription request carries
	// the whole audio upload, base64-encoded: up to 25 MB of audio is ~34 MB
	// on the wire. At the old 1 MB a single such request closed the
	// connection and took every model on this node off the hub with it.
	maxMessageSize = 64 << 20

	// Reconnection delay
	reconnectDelay = 5 * time.Second

	// Ceiling for the exponential reconnect backoff
	maxReconnectDelay = 30 * time.Second
)

// InferenceHandler handles non-streaming inference requests from Inference service
type InferenceHandler func(ctx context.Context, payload InferencePayload) (*InferenceResponse, error)

// StreamResult contains the final result of a streaming inference including token usage
type StreamResult struct {
	TokensInput  int64
	TokensOutput int64
	Error        error
}

// StreamingInferenceHandler handles streaming inference requests
// It receives a callback to send chunks back to Swan Inference and returns token usage
type StreamingInferenceHandler func(ctx context.Context, requestID string, payload InferencePayload, sendChunk func(chunk []byte, done bool) error) *StreamResult

// CancelPayload asks the provider to stop serving a request. Swan Inference
// sends it when it has given up on the attempt — the first chunk or the whole
// answer took longer than its budget, or the consumer disconnected — and has
// moved on. Nothing will read the rest of the answer, so generating it only
// holds a slot that paying work is queued behind.
type CancelPayload struct {
	RequestID string `json:"request_id"`
	Reason    string `json:"reason,omitempty"`
}

// WarmupHandler handles model warmup requests
type WarmupHandler func(payload WarmupPayload) (*WarmupResponse, error)

// NoticeHandler forwards an operational notice from Swan Inference to the
// operator's configured alert transports. It returns nothing: a notice is
// informational, and the hub does not wait on the operator's mail server.
type NoticeHandler func(payload NoticePayload)

// InferenceClient manages WebSocket connection to Swan Inference service
type InferenceClient struct {
	nodeID                    string // Local node ID (not the DB provider ID which is resolved via API key)
	workerAddr                string
	ownerAddr                 string
	apiKey                    string      // Provider API key for authentication (sk-prov-*)
	keyAuthMode               string      // keyproof.ModeProof (default) or keyproof.ModeSend
	authChallenge             chan string // challenge from Swan Inference for the register in progress
	models                    []string
	wsURL                     string
	serviceURL                string // HTTP API URL for status checks
	conn                      *websocket.Conn
	send                      chan []byte
	stopCh                    chan struct{}
	pumpDone                  chan struct{} // Signals current readPump/writePump to stop on reconnect
	registered                bool
	inferenceHandler          InferenceHandler
	streamingInferenceHandler StreamingInferenceHandler
	warmupHandler             WarmupHandler
	noticeHandler             NoticeHandler
	modelHealthProvider       func() map[string]string           // Returns current model health for heartbeat
	modelMappingsProvider     func() map[string]ModelMapping     // Returns current model mappings for format/quantization
	modelContextsProvider     func() map[string]ModelContextInfo // Per-model real context window and how it was determined (#61)
	modelCapacityProvider     func(modelID string) int           // Concurrent requests this agent will run for a model; 0 = unknown
	inflightMu                sync.Mutex
	inflight                  map[string]*inflightRequest // requests being served, by hub request ID
	mu                        sync.RWMutex
	writeMu                   sync.Mutex // Mutex for WebSocket writes to prevent concurrent writes

	// Cached hardware info (detected once at registration)
	hardware *HardwareInfo

	// Weight hashes from each model's manifest, keyed by model ID. Loaded at
	// registration and reused by every declaration after it: the hub reads
	// only model_declarations when they are present, so a hash that is not
	// in the declaration is never seen, and heartbeats should not re-read a
	// manifest from disk every interval. A model with no manifest is cached
	// too, as an empty entry.
	weightHashMu sync.Mutex
	weightHashes map[string]ModelInfo
	modelsRoot   string // overrides ~/.swan/models; tests only

	// The hub's side of the last register ack.
	hubMu            sync.RWMutex
	hubModels        []string         // what the hub says this connection serves
	upgradeAdvisory  *UpgradeAdvisory // newer release announced by the hub, if any
	upgradeLoggedFor string           // Latest already logged, so reconnects do not repeat it
	// hubStreamKeepalive: the hub's register ack said it accepts
	// stream_keepalive. Cleared on every register, so a reconnect to an older
	// hub stops them.
	hubStreamKeepalive atomic.Bool

	// Heartbeat ack tracking
	lastHeartbeatAck time.Time // Last time we received an ack for a heartbeat
	missedAcks       int       // Consecutive heartbeats without ack response

	// Send buffer saturation tracking
	sendFailures   int        // Consecutive send buffer full timeouts
	sendFailuresMu sync.Mutex // Protects sendFailures counter
	connGeneration uint64     // Incremented on each reconnect to invalidate stale forceReconnect calls

	// Reconnect guard
	reconnecting bool       // True while a reconnect is in progress
	reconnectMu  sync.Mutex // Protects reconnecting flag
	// A reconnect requested while one was already in progress, and the
	// connection generation it was requested for. Recorded rather than dropped:
	// dropping one is how computing-provider#73 left the client dark (#73).
	reconnectPending    bool
	reconnectPendingGen uint64
	// Heartbeat intervals spent with a connection but no registration ack
	// (guarded by mu). Drives the un-acked-registration watchdog.
	unregisteredTicks int

	// Metrics tracking
	metrics      *InferenceMetrics
	gpuCollector *GPUMetricsCollector
}

// NewInferenceClient creates a new Inference client
func NewInferenceClient(nodeID, workerAddr, ownerAddr string) *InferenceClient {
	config := conf.GetConfig()

	// Allow env var override for dev mode
	wsURL := config.Inference.WebSocketURL
	if envURL := os.Getenv("INFERENCE_WS_URL"); envURL != "" {
		wsURL = envURL
		logs.GetLogger().Infof("Using INFERENCE_WS_URL env override: %s", wsURL)
	}

	// Get service URL for HTTP API calls (status checks)
	serviceURL := config.Inference.ServiceURL
	if serviceURL == "" {
		// Derive from WebSocket URL if not configured
		// Derive HTTP URL from WebSocket URL (e.g., wss://host/ws -> https://host)
		serviceURL = wsURL
		serviceURL = strings.Replace(serviceURL, "wss://", "https://", 1)
		serviceURL = strings.Replace(serviceURL, "ws://", "http://", 1)
		serviceURL = strings.TrimSuffix(serviceURL, "/ws")
		serviceURL = strings.Replace(serviceURL, "-ws", "", 1) // Remove -ws from hostname
	}

	// Allow env var override for API key
	apiKey := config.Inference.ApiKey
	if envKey := os.Getenv("INFERENCE_API_KEY"); envKey != "" {
		apiKey = envKey
		logs.GetLogger().Infof("Using INFERENCE_API_KEY env override")
	}

	return &InferenceClient{
		nodeID:        nodeID,
		workerAddr:    workerAddr,
		ownerAddr:     ownerAddr,
		apiKey:        apiKey,
		keyAuthMode:   keyproof.ResolveMode(config.Inference.KeyAuthMode),
		authChallenge: make(chan string, 1),
		models:        config.Inference.Models,
		wsURL:         wsURL,
		serviceURL:    serviceURL,
		send:          make(chan []byte, 256),
		stopCh:        make(chan struct{}),
		pumpDone:      make(chan struct{}),
		metrics:       NewInferenceMetrics(),
		gpuCollector:  NewGPUMetricsCollector(),
	}
}

// SetInferenceHandler sets the handler for non-streaming inference requests
func (c *InferenceClient) SetInferenceHandler(handler InferenceHandler) {
	c.inferenceHandler = handler
}

// SetStreamingInferenceHandler sets the handler for streaming inference requests
func (c *InferenceClient) SetStreamingInferenceHandler(handler StreamingInferenceHandler) {
	c.streamingInferenceHandler = handler
}

// Metrics exposes the request metrics so other subsystems can record against
// the same history the dashboard reads.
func (c *InferenceClient) Metrics() *InferenceMetrics {
	return c.metrics
}

// SetNoticeHandler sets the handler for operational notices from Swan Inference.
func (c *InferenceClient) SetNoticeHandler(handler NoticeHandler) {
	c.noticeHandler = handler
}

// SetWarmupHandler sets the handler for model warmup requests
func (c *InferenceClient) SetWarmupHandler(handler WarmupHandler) {
	c.warmupHandler = handler
}

// SetModelHealthProvider sets the function that provides current model health for heartbeats
func (c *InferenceClient) SetModelHealthProvider(provider func() map[string]string) {
	c.modelHealthProvider = provider
}

// SetModelMappingsProvider sets the function that returns model mappings for format/quantization
func (c *InferenceClient) SetModelMappingsProvider(provider func() map[string]ModelMapping) {
	c.modelMappingsProvider = provider
}

// SetModelContextsProvider sets the function that returns each model's real
// context window (manual override or backend-detected) for register/heartbeat
func (c *InferenceClient) SetModelContextsProvider(provider func() map[string]ModelContextInfo) {
	c.modelContextsProvider = provider
}

// recordHubView keeps what the hub reported on a register ack and tells the
// operator where it disagrees with this node. Acks that carry neither field —
// every heartbeat ack, and every ack from an older hub — change nothing.
func (c *InferenceClient) recordHubView(ack AckPayload) {
	if ack.RegisteredModels != nil {
		local := c.ModelList()

		c.hubMu.Lock()
		c.hubModels = append([]string(nil), ack.RegisteredModels...)
		c.hubMu.Unlock()

		missing, extra := diffModelLists(local, ack.RegisteredModels)
		if len(missing) > 0 {
			logs.GetLogger().Warnf("Swan Inference did not register %d model(s) this node declared, so no requests will be routed for them: %s",
				len(missing), strings.Join(missing, ", "))
		}
		if len(extra) > 0 {
			logs.GetLogger().Warnf("Swan Inference holds %d model(s) for this node that it did not declare: %s",
				len(extra), strings.Join(extra, ", "))
		}
	}

	if adv := ack.UpgradeAvailable; adv != nil && adv.Latest != "" {
		c.hubMu.Lock()
		c.upgradeAdvisory = adv
		first := c.upgradeLoggedFor != adv.Latest
		c.upgradeLoggedFor = adv.Latest
		c.hubMu.Unlock()

		// Once per release, not once per reconnect.
		if first {
			msg := adv.Message
			if msg == "" {
				msg = fmt.Sprintf("computing-provider %s is available (running %s)", adv.Latest, adv.Running)
			}
			logs.GetLogger().Warnf("Upgrade available: %s", msg)
		}
	}
}

// diffModelLists reports models in local but not in hub, and in hub but not
// in local.
func diffModelLists(local, hub []string) (missing, extra []string) {
	inHub := make(map[string]bool, len(hub))
	for _, m := range hub {
		inHub[m] = true
	}
	inLocal := make(map[string]bool, len(local))
	for _, m := range local {
		inLocal[m] = true
		if !inHub[m] {
			missing = append(missing, m)
		}
	}
	for _, m := range hub {
		if !inLocal[m] {
			extra = append(extra, m)
		}
	}
	return missing, extra
}

// HubRegisteredModels is the model list the hub reported on the last register
// ack, or nil if it has not reported one.
func (c *InferenceClient) HubRegisteredModels() []string {
	c.hubMu.RLock()
	defer c.hubMu.RUnlock()
	if c.hubModels == nil {
		return nil
	}
	return append([]string(nil), c.hubModels...)
}

// UpgradeAvailable is the hub's last upgrade advisory, or nil.
func (c *InferenceClient) UpgradeAvailable() *UpgradeAdvisory {
	c.hubMu.RLock()
	defer c.hubMu.RUnlock()
	if c.upgradeAdvisory == nil {
		return nil
	}
	adv := *c.upgradeAdvisory
	return &adv
}

// SetModelCapacityProvider sets the function that returns how many requests
// for each model this agent will run at once, declared to the hub as the
// model's concurrency capacity.
func (c *InferenceClient) SetModelCapacityProvider(provider func(modelID string) int) {
	c.modelCapacityProvider = provider
}

// ProviderStatusResponse represents the status check response from Swan Inference
type ProviderStatusResponse struct {
	ProviderID      string   `json:"provider_id"`
	Name            string   `json:"name"`
	Status          string   `json:"status"`
	CanConnect      bool     `json:"can_connect"`
	APIKeyValid     bool     `json:"api_key_valid"`
	Message         string   `json:"message"`
	Warning         string   `json:"warning,omitempty"`
	NextSteps       []string `json:"next_steps,omitempty"`
	Step            int      `json:"step"`
	TotalSteps      int      `json:"total_steps"`
	StepLabel       string   `json:"step_label"`
	EarningsEnabled bool     `json:"earnings_enabled"`
}

// checkProviderStatus verifies the provider is approved before connecting
func (c *InferenceClient) checkProviderStatus() (*ProviderStatusResponse, error) {
	if c.apiKey == "" {
		return &ProviderStatusResponse{
			APIKeyValid: false,
			CanConnect:  false,
			Message:     "No API key configured",
			NextSteps: []string{
				"1. Sign up at " + build.DefaultInferenceDashboardURL + " or via API",
				"2. Add your API key to config.toml [Inference] section",
				"3. Or set INFERENCE_API_KEY environment variable",
			},
		}, nil
	}

	// Use serviceURL for HTTP API calls
	statusURL := c.serviceURL + "/api/v1/provider/status"

	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequest("GET", statusURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create status request: %w", err)
	}
	keyproof.Sign(req, c.authMode(), c.apiKey, nil)

	resp, err := client.Do(req)
	if err != nil {
		// If we can't reach the status endpoint, log a warning but allow connection attempt
		logs.GetLogger().Warnf("Could not check provider status (will attempt connection anyway): %v", err)
		return nil, nil
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read status response: %w", err)
	}

	var status ProviderStatusResponse
	if err := json.Unmarshal(body, &status); err != nil {
		return nil, fmt.Errorf("failed to parse status response: %w", err)
	}

	return &status, nil
}

// Start connects to Swan Inference and starts the client
// ErrProviderRefused marks a startup failure the hub decided — an invalid key
// or a provider that may not connect — as opposed to one the network did.
var ErrProviderRefused = errors.New("provider refused by Swan Inference")

func (c *InferenceClient) Start() error {
	logs.GetLogger().Infof("Connecting to Swan Inference at %s", c.wsURL)

	// Check provider status before connecting
	status, err := c.checkProviderStatus()
	if err != nil {
		logs.GetLogger().Warnf("Status check failed: %v (continuing anyway)", err)
	} else if status != nil {
		if !status.APIKeyValid {
			logs.GetLogger().Error("===========================================")
			logs.GetLogger().Error("PROVIDER AUTHENTICATION ERROR")
			logs.GetLogger().Error("===========================================")
			logs.GetLogger().Errorf("Message: %s", status.Message)
			if len(status.NextSteps) > 0 {
				logs.GetLogger().Error("Next steps:")
				for _, step := range status.NextSteps {
					logs.GetLogger().Errorf("  %s", step)
				}
			}
			logs.GetLogger().Error("===========================================")
			return fmt.Errorf("invalid API key: %s: %w", status.Message, ErrProviderRefused)
		}

		if !status.CanConnect {
			logs.GetLogger().Warn("===========================================")
			logs.GetLogger().Warn("PROVIDER CANNOT CONNECT")
			logs.GetLogger().Warn("===========================================")
			logs.GetLogger().Warnf("Status: %s", status.Status)
			logs.GetLogger().Warnf("Message: %s", status.Message)
			if len(status.NextSteps) > 0 {
				logs.GetLogger().Warn("Next steps:")
				for _, step := range status.NextSteps {
					logs.GetLogger().Warnf("  %s", step)
				}
			}
			logs.GetLogger().Warn("===========================================")
			logs.GetLogger().Warn("Run 'computing-provider inference status' to check approval status")
			return fmt.Errorf("provider cannot connect: %s (status: %s): %w", status.Message, status.Status, ErrProviderRefused)
		}

		// Display informational warning for non-active providers that can connect
		if status.Status != "active" && status.CanConnect {
			logs.GetLogger().Warn("===========================================")
			logs.GetLogger().Warnf("PROVIDER STATUS: %s", strings.ToUpper(status.Status))
			logs.GetLogger().Warn("Earnings are DISABLED until admin approval.")
			if status.Status == "pending" {
				logs.GetLogger().Warn("Run 'computing-provider inference request-approval' to request approval.")
			}
			logs.GetLogger().Warn("===========================================")
		}

		logs.GetLogger().Infof("Provider status: %s (can_connect: %v, earnings: %v)", status.Status, status.CanConnect, status.EarningsEnabled)
	}

	if err := c.connect(); err != nil {
		return err
	}

	// Start read/write pumps, bound to THIS connection and generation
	c.mu.RLock()
	done, conn, gen := c.pumpDone, c.conn, c.connGeneration
	c.mu.RUnlock()
	go c.readPumpWithDone(done, conn, gen)
	go c.writePumpWithDone(done, conn, gen)
	go c.heartbeatPump()

	// Send registration
	if err := c.register(); err != nil {
		return err
	}

	return nil
}

// Stop gracefully shuts down the client
func (c *InferenceClient) Stop() {
	close(c.stopCh)
	if c.conn != nil {
		c.conn.Close()
	}
}

func (c *InferenceClient) connect() error {
	c.metrics.RecordConnectionState("connecting")

	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
		TLSClientConfig: &tls.Config{
			NextProtos: []string{"http/1.1"}, // Force HTTP/1.1 to enable WebSocket upgrade through Cloudflare
		},
	}

	conn, _, err := dialer.Dial(c.wsURL+"/ws", nil)
	if err != nil {
		c.metrics.RecordConnectionState("disconnected")
		return fmt.Errorf("failed to connect to Swan Inference: %w", err)
	}

	c.mu.Lock()
	c.conn = conn
	c.registered = false
	c.unregisteredTicks = 0 // the un-acked watchdog counts from this connection, not the dial attempts before it
	c.mu.Unlock()

	c.metrics.RecordConnectionState("connected")
	logs.GetLogger().Info("Connected to Swan Inference")
	return nil
}

// requestReconnect is how a pump or watchdog asks for a reconnect. It never
// drops the request. If a reconnect is already in progress, the request is
// recorded together with the connection generation it was made for, and
// honoured once that reconnect finishes — but only if it was for the connection
// that reconnect produced. A request from the old, torn-down connection must
// not trigger a spurious second cycle.
//
// Before this, a request arriving during an in-flight reconnect returned
// immediately. computing-provider#73: the freshly established connection was
// closed while the reconnect was still inside register() (a ~200ms nvidia-smi
// call), the resulting request was dropped, and nothing ever reconnected again.
func (c *InferenceClient) requestReconnect(gen uint64) {
	c.reconnectMu.Lock()
	if c.reconnecting {
		c.reconnectPending = true
		c.reconnectPendingGen = gen
		c.reconnectMu.Unlock()
		return
	}
	c.reconnectMu.Unlock()
	go c.reconnect()
}

// takePendingReconnect reports whether a reconnect was requested during the
// last cycle FOR generation gen (the connection that cycle produced), and
// clears any pending request either way.
func (c *InferenceClient) takePendingReconnect(gen uint64) bool {
	c.reconnectMu.Lock()
	defer c.reconnectMu.Unlock()
	pending := c.reconnectPending && c.reconnectPendingGen == gen
	c.reconnectPending = false
	return pending
}

func (c *InferenceClient) isReconnecting() bool {
	c.reconnectMu.Lock()
	defer c.reconnectMu.Unlock()
	return c.reconnecting
}

// markDisconnected records the metrics state when a connection is lost — but
// only for the CURRENT generation. A stale pump reporting the loss of a
// connection that has already been replaced must not overwrite the live state,
// or /metrics would flap between the two.
func (c *InferenceClient) markDisconnected(gen uint64) {
	c.mu.RLock()
	current := c.connGeneration
	c.mu.RUnlock()
	if gen == current {
		c.metrics.RecordConnectionState("disconnected")
	}
}

func (c *InferenceClient) reconnect() {
	// Guard against concurrent reconnects from readPump and heartbeatPump
	c.reconnectMu.Lock()
	if c.reconnecting {
		c.reconnectMu.Unlock()
		return
	}
	c.reconnecting = true
	c.reconnectMu.Unlock()
	defer func() {
		c.reconnectMu.Lock()
		c.reconnecting = false
		c.reconnectMu.Unlock()
	}()

	for {
		gen, stopped := c.reconnectOnce()
		if stopped {
			return
		}
		// If the connection we just built was lost while we were still
		// registering it, go round again rather than returning with dead pumps.
		if !c.takePendingReconnect(gen) {
			return
		}
		logs.GetLogger().Warn("Connection was lost while reconnecting; reconnecting again")
	}
}

// reconnectOnce tears down the current connection and establishes a new,
// registered one, retrying with backoff until it succeeds or the client stops.
// Returns the generation of the connection it established.
func (c *InferenceClient) reconnectOnce() (gen uint64, stopped bool) {
	c.metrics.RecordConnectionState("reconnecting")
	c.metrics.RecordReconnect()

	// Stop old readPump/writePump goroutines by closing pumpDone, then create a new one
	c.mu.Lock()
	close(c.pumpDone)
	c.pumpDone = make(chan struct{})
	c.connGeneration++ // Invalidate stale forceReconnect calls from old goroutines
	gen = c.connGeneration
	if c.conn != nil {
		c.conn.Close()
	}
	c.mu.Unlock()

	// Reset send failure counter so reconnected state starts clean
	c.resetSendFailures()

	attempt := 0
	for {
		select {
		case <-c.stopCh:
			return gen, true
		default:
			// Immediate first attempt, then exponential backoff: 1s, 2s, 4s, 8s... capped at 30s.
			// The shift is clamped: 1<<63 overflows int64 and yields a 0s delay, which turns
			// a long outage into a zero-delay hot loop against the server.
			if attempt > 0 {
				delay := maxReconnectDelay
				if shift := attempt - 1; shift < 32 {
					if d := time.Duration(1<<uint(shift)) * time.Second; d < maxReconnectDelay {
						delay = d
					}
				}
				logs.GetLogger().Infof("Reconnect attempt %d, waiting %v...", attempt, delay)
				time.Sleep(delay)
			}
			attempt++

			logs.GetLogger().Info("Attempting to reconnect to Swan Inference...")
			if err := c.connect(); err != nil {
				logs.GetLogger().Errorf("Reconnection failed: %v", err)
				continue
			}

			// Drain any stale messages from send buffer before starting new pumps
			drainCount := 0
		drainLoop:
			for {
				select {
				case <-c.send:
					drainCount++
				default:
					break drainLoop
				}
			}
			if drainCount > 0 {
				logs.GetLogger().Infof("Drained %d stale messages from send buffer after reconnect", drainCount)
			}

			// Start pumps before registering so the writePump can send the
			// registration message. Bound to this connection and generation.
			c.mu.RLock()
			done, conn := c.pumpDone, c.conn
			c.mu.RUnlock()
			go c.readPumpWithDone(done, conn, gen)
			go c.writePumpWithDone(done, conn, gen)

			// Re-register after reconnection
			if err := c.register(); err != nil {
				logs.GetLogger().Errorf("Re-registration failed: %v", err)
				// Stop the pumps we just started before retrying. Bump the
				// generation so a request from those pumps cannot be mistaken
				// for one about the connection the next attempt produces.
				c.mu.Lock()
				close(c.pumpDone)
				c.pumpDone = make(chan struct{})
				c.connGeneration++
				gen = c.connGeneration
				if c.conn != nil {
					c.conn.Close()
				}
				c.mu.Unlock()
				continue
			}

			return gen, false
		}
	}
}

// forceReconnect closes the WebSocket connection to trigger readPump's reconnect path.
// It checks the connection generation to avoid closing a fresh connection from stale goroutines.
func (c *InferenceClient) forceReconnect(gen uint64) {
	c.mu.Lock()
	if c.connGeneration != gen {
		c.mu.Unlock()
		return // stale goroutine from a previous connection, ignore
	}
	conn := c.conn
	c.mu.Unlock()

	if conn != nil {
		logs.GetLogger().Warn("Forcing connection close due to send buffer saturation — readPump will trigger reconnect")
		conn.Close()
	}
}

// getConnGeneration returns the current connection generation for callers that
// need to pass it to forceReconnect later.
func (c *InferenceClient) getConnGeneration() uint64 {
	c.mu.RLock()
	gen := c.connGeneration
	c.mu.RUnlock()
	return gen
}

// trackSendFailure tracks consecutive send buffer full failures and triggers
// a forced reconnect after 3 consecutive failures.
func (c *InferenceClient) trackSendFailure() {
	gen := c.getConnGeneration()

	c.sendFailuresMu.Lock()
	c.sendFailures++
	failures := c.sendFailures
	c.sendFailuresMu.Unlock()

	if failures >= 3 {
		logs.GetLogger().Errorf("Send buffer full %d consecutive times — forcing reconnect", failures)
		c.forceReconnect(gen)
	}
}

// resetSendFailures resets the consecutive send failure counter on a successful send.
func (c *InferenceClient) resetSendFailures() {
	c.sendFailuresMu.Lock()
	c.sendFailures = 0
	c.sendFailuresMu.Unlock()
}

// DetectGPUHardware detects GPU hardware information
func DetectGPUHardware() *HardwareInfo {
	if runtime.GOOS == "darwin" {
		return detectAppleSiliconHardware()
	}
	return detectNvidiaHardware()
}

// detectNvidiaHardware detects NVIDIA GPU hardware using nvidia-smi
func detectNvidiaHardware() *HardwareInfo {
	cmd := exec.Command("nvidia-smi", "--query-gpu=name,memory.total,driver_version", "--format=csv,noheader,nounits")
	output, err := cmd.Output()
	if err != nil {
		logs.GetLogger().Warnf("Failed to detect GPU hardware: %v", err)
		return nil
	}

	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	if len(lines) == 0 {
		return nil
	}

	// Parse first GPU (primary)
	parts := strings.Split(lines[0], ", ")
	if len(parts) < 3 {
		logs.GetLogger().Warnf("Unexpected nvidia-smi output format: %s", lines[0])
		return nil
	}

	gpuModel := strings.TrimSpace(parts[0])
	vramStr := strings.TrimSpace(parts[1])
	driverVersion := strings.TrimSpace(parts[2])

	vramGB := parseNvidiaVRAMGB(vramStr, systemMemoryGB)

	// Convert GPU model to type (e.g., "NVIDIA GeForce RTX 3070" -> "RTX 3070")
	gpuType := gpuModel
	if strings.Contains(gpuModel, "GeForce") {
		gpuType = strings.Replace(gpuModel, "NVIDIA GeForce ", "", 1)
	} else if strings.Contains(gpuModel, "Tesla") {
		gpuType = strings.Replace(gpuModel, "NVIDIA ", "", 1)
		gpuType = strings.Replace(gpuType, "Tesla ", "", 1)
	} else if strings.Contains(gpuModel, "NVIDIA") {
		gpuType = strings.Replace(gpuModel, "NVIDIA ", "", 1)
	}

	// Get compute capability
	computeCap := ""
	cudaCmd := exec.Command("nvidia-smi", "--query-gpu=compute_cap", "--format=csv,noheader")
	if cudaOutput, err := cudaCmd.Output(); err == nil {
		computeCap = strings.TrimSpace(string(cudaOutput))
	}

	hardware := &HardwareInfo{
		GPUType:           gpuType,
		GPUModel:          gpuModel,
		VRAMGB:            vramGB,
		GPUCount:          len(lines),
		ComputeCapability: computeCap,
		DriverVersion:     driverVersion,
	}

	logs.GetLogger().Infof("Detected GPU hardware: %s (%dGB VRAM x%d)", gpuType, vramGB, len(lines))
	return hardware
}

// parseNvidiaVRAMGB turns nvidia-smi's memory.total (MiB) into whole GB.
//
// Unified-memory GPUs — DGX Spark's GB10, Jetson and Thor — have no memory of
// their own, so nvidia-smi reports "[N/A]". The GPU uses system RAM, so system
// RAM is the honest figure. The previous fallback reported 1 GB, which the hub
// reads as a card below its 8 GB minimum and answers with register_rejected,
// removing every model the machine serves from routing.
//
// 0 means unknown, which the hub treats as unknown rather than as too small.
func parseNvidiaVRAMGB(field string, systemGB func() int) int {
	if mib, err := strconv.Atoi(strings.TrimSpace(field)); err == nil && mib > 0 {
		if gb := mib / 1024; gb > 0 {
			return gb
		}
		return 1 // a real card under 1 GB
	}
	if systemGB != nil {
		return systemGB()
	}
	return 0
}

// systemMemoryGB reads total system memory from /proc/meminfo, or 0.
func systemMemoryGB() int {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.Atoi(fields[1]); err == nil {
					return kb / (1024 * 1024)
				}
			}
		}
	}
	return 0
}

// detectAppleSiliconHardware detects Apple Silicon GPU hardware
func detectAppleSiliconHardware() *HardwareInfo {
	// Detect chip model via sysctl
	gpuModel := "Apple Silicon"
	gpuType := "apple_silicon"

	chipCmd := exec.Command("sysctl", "-n", "machdep.cpu.brand_string")
	if chipOutput, err := chipCmd.Output(); err == nil {
		chip := strings.TrimSpace(string(chipOutput))
		if chip != "" {
			gpuModel = chip
			// Extract chip type for gpu_type (e.g., "Apple M3 Max" -> "m3_max")
			chipLower := strings.ToLower(chip)
			chipLower = strings.ReplaceAll(chipLower, "apple ", "")
			chipLower = strings.ReplaceAll(chipLower, " ", "_")
			gpuType = chipLower
		}
	}

	// Get total system memory (unified memory on Apple Silicon)
	vramGB := 0
	memCmd := exec.Command("sysctl", "-n", "hw.memsize")
	if memOutput, err := memCmd.Output(); err == nil {
		memBytes, _ := strconv.ParseInt(strings.TrimSpace(string(memOutput)), 10, 64)
		if memBytes > 0 {
			vramGB = int(memBytes / (1024 * 1024 * 1024))
		}
	}
	if vramGB == 0 {
		vramGB = 8 // Conservative fallback
	}

	hardware := &HardwareInfo{
		GPUType:  gpuType,
		GPUModel: gpuModel,
		VRAMGB:   vramGB,
		GPUCount: 1,
	}

	logs.GetLogger().Infof("Detected Apple Silicon hardware: %s (%dGB unified memory)", gpuModel, vramGB)
	return hardware
}

// detectServingEngine probes model endpoints to identify the inference engine.
// Returns one of: "sglang", "vllm", "ollama", "llamacpp", "tgi", "unknown".
func (c *InferenceClient) detectServingEngine() string {
	var mappings map[string]ModelMapping
	if c.modelMappingsProvider != nil {
		mappings = c.modelMappingsProvider()
	}
	if len(mappings) == 0 {
		return "unknown"
	}

	// Collect unique endpoints
	endpoints := make(map[string]bool)
	for _, m := range mappings {
		if m.Endpoint != "" {
			endpoints[m.Endpoint] = true
		}
	}

	httpClient := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			DialTLSContext: dialBackendTLS,
		},
	}

	// Count detected engine types across endpoints
	engineCounts := make(map[string]int)
	for endpoint := range endpoints {
		engine := probeEndpointEngine(httpClient, endpoint)
		engineCounts[engine]++
	}

	// Return the most common engine
	bestEngine := "unknown"
	bestCount := 0
	for engine, count := range engineCounts {
		if count > bestCount && engine != "unknown" {
			bestEngine = engine
			bestCount = count
		}
	}

	logs.GetLogger().Infof("Detected serving engine: %s", bestEngine)
	return bestEngine
}

// probeEndpointEngine detects the inference engine type for a given endpoint.
func probeEndpointEngine(client *http.Client, endpoint string) string {
	// Try SGLang-specific endpoints. Newer builds dropped /get_server_args
	// and answer Ollama's /api/tags as well, so they are asked first.
	for _, path := range []string{"/get_server_args", "/get_model_info"} {
		if resp, err := client.Get(endpoint + path); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return "sglang"
			}
		}
	}

	// Try vLLM version endpoint
	if resp, err := client.Get(endpoint + "/version"); err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			var version struct {
				Version string `json:"version"`
			}
			if json.NewDecoder(resp.Body).Decode(&version) == nil {
				if strings.Contains(strings.ToLower(version.Version), "vllm") {
					return "vllm"
				}
			}
		}
	}

	// Try Ollama API
	if resp, err := client.Get(endpoint + "/api/tags"); err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return "ollama"
		}
	}

	return "unknown"
}

// authChallengeTimeout is how long register waits for a challenge.
var authChallengeTimeout = 10 * time.Second

func (c *InferenceClient) authMode() string {
	if c.keyAuthMode == "" {
		return keyproof.ModeProof
	}
	return c.keyAuthMode
}

// requestAuthChallenge asks Swan Inference for a challenge on this connection
// and waits for it. There is deliberately no fallback to sending the key when
// none arrives: whoever can drop one message on the path could otherwise make
// the node hand the key over. The registration fails and the reconnect loop
// tries again; an operator who must talk to a service without proof support
// sets KeyAuthMode = "send" explicitly.
func (c *InferenceClient) requestAuthChallenge() (string, error) {
	// A challenge left over from an earlier connection is not for this one.
	select {
	case <-c.authChallenge:
	default:
	}

	msgBytes, err := json.Marshal(Message{Type: MsgTypeAuthChallenge, RequestID: uuid.New().String()})
	if err != nil {
		return "", fmt.Errorf("failed to marshal challenge request: %w", err)
	}
	select {
	case c.send <- msgBytes:
	case <-time.After(authChallengeTimeout):
		return "", fmt.Errorf("send buffer full: challenge request timed out")
	case <-c.stopCh:
		return "", fmt.Errorf("client stopped")
	}

	select {
	case nonce := <-c.authChallenge:
		if nonce == "" {
			return "", fmt.Errorf("Swan Inference sent an empty challenge")
		}
		return nonce, nil
	case <-time.After(authChallengeTimeout):
		return "", fmt.Errorf("no challenge from Swan Inference within %s; not registering, because the API key is never sent in proof mode (set [Inference] KeyAuthMode = \"send\" only if this service does not support key proofs)", authChallengeTimeout)
	case <-c.stopCh:
		return "", fmt.Errorf("client stopped")
	}
}

// applyKeyAuth puts the node's credentials into a register payload. By
// default the API key is proved against a challenge from Swan Inference and
// is not part of the register message at all.
func (c *InferenceClient) applyKeyAuth(payload *RegisterPayload) error {
	if c.apiKey == "" {
		return nil
	}
	if c.authMode() == keyproof.ModeSend {
		payload.Token = c.apiKey
		return nil
	}
	nonce, err := c.requestAuthChallenge()
	if err != nil {
		return err
	}
	payload.KeyID = keyproof.KeyID(c.apiKey)
	payload.KeyProof = keyproof.Seal(c.apiKey, keyproof.RegisterContext(nonce, payload.NodeID))
	return nil
}

func (c *InferenceClient) register() error {
	c.hubStreamKeepalive.Store(false)
	// Detect GPU hardware and cache it for heartbeat messages
	hardware := DetectGPUHardware()
	c.hardware = hardware

	// Detect serving engine from model endpoints
	if hardware != nil {
		hardware.ServingEngine = c.detectServingEngine()
	}

	// Load hash manifests for each model
	modelHashes := c.loadModelHashes()

	payload := RegisterPayload{
		NodeID:            c.nodeID, // Local node ID for routing
		ProviderID:        c.nodeID, // Deprecated: kept for backward compatibility
		NodeName:          conf.GetConfig().API.NodeName,
		WorkerAddr:        c.workerAddr,
		OwnerAddr:         c.ownerAddr,
		Models:            c.models,
		ModelHashes:       modelHashes,
		ModelDeclarations: c.buildModelDeclarations(),
		Capabilities:      []string{"inference", "verification"},
		Hardware:          hardware,
		CPVersion:         build.BuildVersion,
		Commit:            build.CurrentCommit,
	}

	if err := c.applyKeyAuth(&payload); err != nil {
		return err
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal register payload: %w", err)
	}

	msg := Message{
		Type:      MsgTypeRegister,
		RequestID: uuid.New().String(),
		Payload:   payloadBytes,
	}

	msgBytes, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("failed to marshal message: %w", err)
	}

	select {
	case c.send <- msgBytes:
		// sent successfully
	case <-time.After(10 * time.Second):
		return fmt.Errorf("send buffer full: registration timed out after 10s")
	case <-c.stopCh:
		return fmt.Errorf("client stopped")
	}

	if len(c.apiKey) > 0 {
		how := "API key proved, not sent"
		if payload.Token != "" {
			how = "API key sent (KeyAuthMode = \"send\")"
		}
		logs.GetLogger().Infof("Sent registration for provider %s (owner: %s) with models: %v; %s", c.nodeID, c.ownerAddr, c.models, how)
	} else {
		logs.GetLogger().Warnf("Sent registration for provider %s (owner: %s) with models: %v - NO TOKEN SET!", c.nodeID, c.ownerAddr, c.models)
	}
	return nil
}

func (c *InferenceClient) readPumpWithDone(done <-chan struct{}, conn *websocket.Conn, gen uint64) {
	// This pump owns exactly one connection and closes that one, never
	// whatever c.conn points at when it exits. A stale pump finishing late
	// used to close a freshly established connection that way (#73).
	defer conn.Close()

	conn.SetReadLimit(maxMessageSize)
	conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		select {
		case <-c.stopCh:
			return
		case <-done:
			return
		default:
			_, message, err := conn.ReadMessage()
			if err != nil {
				// If pumpDone was closed, a reconnect has already superseded this connection
				select {
				case <-done:
					return
				default:
				}
				if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
					logs.GetLogger().Errorf("WebSocket read error: %v", err)
				}
				c.markDisconnected(gen)
				c.requestReconnect(gen)
				return
			}

			var msg Message
			if err := json.Unmarshal(message, &msg); err != nil {
				logs.GetLogger().Errorf("Failed to parse message: %v", err)
				continue
			}

			c.handleMessage(msg)
		}
	}
}

func (c *InferenceClient) writePumpWithDone(done <-chan struct{}, conn *websocket.Conn, gen uint64) {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		// Close OUR connection so readPump also exits and triggers reconnect.
		// Without this, writePump dying on a write error leaves readPump blocked
		// on ReadMessage, and nobody drains the send channel. Ours only: closing
		// c.conn here closed the replacement connection when this pump was the
		// stale one (#73).
		conn.Close()
	}()

	for {
		select {
		case <-c.stopCh:
			return
		case <-done:
			return
		case message := <-c.send:
			c.writeMu.Lock()
			conn.SetWriteDeadline(time.Now().Add(writeWait))
			err := conn.WriteMessage(websocket.TextMessage, message)
			c.writeMu.Unlock()
			if err != nil {
				logs.GetLogger().Errorf("WebSocket write error: %v", err)
				return
			}
		case <-ticker.C:
			c.writeMu.Lock()
			conn.SetWriteDeadline(time.Now().Add(writeWait))
			err := conn.WriteMessage(websocket.PingMessage, nil)
			c.writeMu.Unlock()
			if err != nil {
				logs.GetLogger().Errorf("WebSocket ping error: %v", err)
				return
			}
		}
	}
}

func (c *InferenceClient) heartbeatPump() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			c.mu.RLock()
			registered := c.registered
			conn := c.conn
			gen := c.connGeneration
			c.mu.RUnlock()

			if !registered {
				// Connected but never acknowledged. Skipping heartbeats here
				// used to also disable the missed-ack watchdog — in exactly the
				// state a lost registration leaves behind (#73). Count instead,
				// and force a reconnect if the ack never comes. Not while a
				// reconnect is already running: that one is handling it.
				if conn == nil || c.isReconnecting() {
					continue
				}
				c.mu.Lock()
				c.unregisteredTicks++
				ticks := c.unregisteredTicks
				c.mu.Unlock()
				if ticks >= 3 {
					logs.GetLogger().Warnf("No registration ack for %d intervals, forcing reconnect", ticks)
					c.mu.Lock()
					c.unregisteredTicks = 0
					c.mu.Unlock()
					c.requestReconnect(gen)
				}
				continue
			}

			c.sendHeartbeat()

			c.mu.Lock()
			c.missedAcks++
			missed := c.missedAcks
			c.mu.Unlock()

			if missed >= 3 {
				logs.GetLogger().Warnf("No heartbeat ack received for %d intervals, forcing reconnect", missed)
				// Ask for the reconnect directly rather than only closing the
				// socket and hoping a pump notices: if the pumps are already
				// dead, nobody would.
				c.requestReconnect(gen)
			}
		}
	}
}

func (c *InferenceClient) sendHeartbeat() {
	payload := HeartbeatPayload{
		NodeID:     c.nodeID, // Local node ID for routing
		ProviderID: c.nodeID, // Deprecated: kept for backward compatibility
		Timestamp:  time.Now().Unix(),
		Metrics:    c.collectMetrics(),
		Models:     c.models,   // Include models so hub can rebuild routing map after restart
		Hardware:   c.hardware, // Include cached hardware info for periodic updates
	}

	// Include model health in heartbeat as backup for health update messages
	if c.modelHealthProvider != nil {
		payload.ModelHealth = c.modelHealthProvider()
	}

	// Include per-model metadata (real context window, format, quantization)
	// so the server picks up backend restarts with a different max_model_len
	// without waiting for a reconnect (#61)
	payload.ModelHashes = c.buildModelMetadata()
	payload.ModelDeclarations = c.buildModelDeclarations()

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		logs.GetLogger().Errorf("Failed to marshal heartbeat: %v", err)
		return
	}

	msg := Message{
		Type:      MsgTypeHeartbeat,
		RequestID: uuid.New().String(),
		Payload:   payloadBytes,
	}

	msgBytes, err := json.Marshal(msg)
	if err != nil {
		logs.GetLogger().Errorf("Failed to marshal message: %v", err)
		return
	}

	select {
	case c.send <- msgBytes:
		// sent successfully
	case <-time.After(5 * time.Second):
		logs.GetLogger().Warn("Send buffer full, heartbeat dropped — triggering reconnect")
		c.trackSendFailure()
	case <-c.stopCh:
		return
	}
}

// SendModelHealthUpdate sends a model health update to Swan Inference
// This is called when model health status changes (healthy/degraded/unhealthy)
func (c *InferenceClient) SendModelHealthUpdate(modelHealth map[string]string) {
	c.mu.RLock()
	registered := c.registered
	c.mu.RUnlock()

	if !registered {
		logs.GetLogger().Debug("Not sending health update: not registered")
		return
	}

	if len(modelHealth) == 0 {
		return
	}

	payload := ModelHealthUpdatePayload{
		NodeID:      c.nodeID, // Local node ID for routing
		ProviderID:  c.nodeID, // Deprecated: kept for backward compatibility
		ModelHealth: modelHealth,
		Timestamp:   time.Now().Unix(),
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		logs.GetLogger().Errorf("Failed to marshal health update: %v", err)
		return
	}

	msg := Message{
		Type:      MsgTypeModelHealthUpdate,
		RequestID: uuid.New().String(),
		Payload:   payloadBytes,
	}

	msgBytes, err := json.Marshal(msg)
	if err != nil {
		logs.GetLogger().Errorf("Failed to marshal message: %v", err)
		return
	}

	select {
	case c.send <- msgBytes:
		c.resetSendFailures()
		logs.GetLogger().Infof("Sent model health update: %v", modelHealth)
	default:
		logs.GetLogger().Warn("Send buffer full, dropping health update")
		c.trackSendFailure()
	}
}

func (c *InferenceClient) collectMetrics() map[string]float64 {
	metrics := make(map[string]float64)

	// Collect real GPU metrics
	gpuMetrics := c.gpuCollector.CollectGPUMetrics()
	if len(gpuMetrics) > 0 {
		// Calculate average GPU utilization across all GPUs
		var totalUtilization, totalMemoryUsage float64
		for _, gpu := range gpuMetrics {
			totalUtilization += gpu.UtilizationPct
			totalMemoryUsage += gpu.MemoryUsagePct
		}
		metrics["gpu_utilization"] = totalUtilization / float64(len(gpuMetrics))
		metrics["memory_utilization"] = totalMemoryUsage / float64(len(gpuMetrics))

		// Also include per-GPU metrics
		for _, gpu := range gpuMetrics {
			prefix := fmt.Sprintf("gpu_%d_", gpu.Index)
			metrics[prefix+"utilization"] = gpu.UtilizationPct
			metrics[prefix+"memory_used_mb"] = gpu.MemoryUsedMB
			metrics[prefix+"memory_total_mb"] = gpu.MemoryTotalMB
			metrics[prefix+"temperature_c"] = gpu.TemperatureC
			metrics[prefix+"power_draw_w"] = gpu.PowerDrawW
		}

		// Update the internal metrics tracker
		c.metrics.UpdateGPUMetrics(gpuMetrics)
	} else {
		metrics["gpu_utilization"] = 0.0
		metrics["memory_utilization"] = 0.0
	}

	// Add request-level metrics from internal tracker
	snapshot := c.metrics.GetSnapshot()
	metrics["active_requests"] = float64(snapshot.ActiveRequests)
	metrics["total_requests"] = float64(snapshot.TotalRequests)
	metrics["requests_per_minute"] = snapshot.RequestsPerMinute
	metrics["avg_latency_ms"] = snapshot.AvgLatencyMs
	metrics["tokens_per_second"] = snapshot.TokensPerSecond

	return metrics
}

func (c *InferenceClient) handleMessage(msg Message) {
	switch msg.Type {
	case MsgTypeAuthChallenge:
		var payload AuthChallengePayload
		if err := json.Unmarshal(msg.Payload, &payload); err != nil {
			logs.GetLogger().Errorf("Failed to parse auth challenge: %v", err)
			return
		}
		// Keep only the newest: a register waits for at most one.
		select {
		case <-c.authChallenge:
		default:
		}
		select {
		case c.authChallenge <- payload.Nonce:
		default:
		}

	case MsgTypeAck:
		var payload AckPayload
		if err := json.Unmarshal(msg.Payload, &payload); err != nil {
			logs.GetLogger().Errorf("Failed to parse ack payload: %v", err)
			return
		}
		if payload.Success {
			c.mu.Lock()
			wasRegistered := c.registered
			c.registered = true
			c.lastHeartbeatAck = time.Now()
			c.missedAcks = 0
			c.mu.Unlock()
			logs.GetLogger().Infof("Registration successful: %s", payload.Message)
			c.recordHubView(payload)
			if payload.StreamKeepalive {
				c.hubStreamKeepalive.Store(true)
			}

			// Send current model health immediately after first registration so the hub
			// has up-to-date health status. Without this, health updates that fired
			// while the WebSocket was disconnected are lost and the hub keeps stale state.
			if !wasRegistered && c.modelHealthProvider != nil {
				if health := c.modelHealthProvider(); len(health) > 0 {
					c.SendModelHealthUpdate(health)
					logs.GetLogger().Infof("Sent post-registration health update for %d models", len(health))
				}
			}
		} else {
			logs.GetLogger().Warnf("Received failed ack: %s", payload.Message)
		}

	case MsgTypeInference:
		var payload InferencePayload
		if err := json.Unmarshal(msg.Payload, &payload); err != nil {
			logs.GetLogger().Errorf("Failed to parse inference payload: %v", err)
			c.sendError(msg.RequestID, 400, "invalid inference payload")
			return
		}
		go c.handleInference(msg.RequestID, payload)

	case MsgTypeVerify:
		var payload VerifyPayload
		if err := json.Unmarshal(msg.Payload, &payload); err != nil {
			logs.GetLogger().Errorf("Failed to parse verify payload: %v", err)
			c.sendError(msg.RequestID, 400, "invalid verify payload")
			return
		}
		go c.handleVerification(msg.RequestID, payload)

	case MsgTypeError:
		var payload ErrorPayload
		if err := json.Unmarshal(msg.Payload, &payload); err != nil {
			logs.GetLogger().Errorf("Failed to parse error payload: %v", err)
			return
		}
		logs.GetLogger().Errorf("Received error from Swan Inference: [%d] %s", payload.Code, payload.Message)

	case MsgTypeWarmup:
		var payload WarmupPayload
		if err := json.Unmarshal(msg.Payload, &payload); err != nil {
			logs.GetLogger().Errorf("Failed to parse warmup payload: %v", err)
			c.sendError(msg.RequestID, 400, "invalid warmup payload")
			return
		}
		go c.handleWarmup(msg.RequestID, payload)

	case MsgTypeCancel:
		var payload CancelPayload
		if err := json.Unmarshal(msg.Payload, &payload); err != nil {
			logs.GetLogger().Errorf("Failed to parse cancel payload: %v", err)
			return
		}
		id := payload.RequestID
		if id == "" {
			id = msg.RequestID
		}
		if c.cancelRequest(id, payload.Reason) {
			logs.GetLogger().Infof("Swan Inference cancelled request %s (%s); stopping the backend", id, payload.Reason)
		}

	case MsgTypeNotice:
		var payload NoticePayload
		if err := json.Unmarshal(msg.Payload, &payload); err != nil {
			logs.GetLogger().Errorf("Failed to parse notice payload: %v", err)
			return
		}
		if c.noticeHandler != nil {
			// Delivery can block on an SMTP server, which must never stall the
			// read loop that also carries inference requests.
			go c.noticeHandler(payload)
		}

	case MsgTypeBenchmark:
		var payload BenchmarkPayload
		if err := json.Unmarshal(msg.Payload, &payload); err != nil {
			logs.GetLogger().Errorf("Failed to parse benchmark payload: %v", err)
			c.sendError(msg.RequestID, 400, "invalid benchmark payload")
			return
		}
		go c.handleBenchmark(msg.RequestID, payload)

	default:
		logs.GetLogger().Warnf("Unknown message type: %s", msg.Type)
	}
}

func (c *InferenceClient) handleInference(requestID string, payload InferencePayload) {
	startTime := time.Now()
	logs.GetLogger().Infof("Processing inference request %s for model %s (stream=%v)", requestID, payload.ModelID, payload.Stream)

	// Record request start for metrics
	c.metrics.RecordRequestStart(payload.ModelID, payload.Stream)

	// Registered so a cancel from Swan Inference can stop the backend call.
	ctx, done := c.beginRequest(requestID)
	defer done()
	ctx, route := withRequestRoute(ctx)

	// Handle streaming inference
	if payload.Stream {
		c.handleStreamingInference(ctx, requestID, payload, startTime, route)
		return
	}

	// Handle non-streaming inference
	var response *InferenceResponse
	var err error

	if c.inferenceHandler != nil {
		response, err = c.inferenceHandler(ctx, payload)
	} else {
		err = fmt.Errorf("no inference handler configured")
	}

	latency := time.Since(startTime).Milliseconds()
	latencyFloat := float64(latency)

	if reason := c.cancelReason(requestID); reason != "" {
		// Swan Inference gave up on this request and is no longer waiting, so
		// nothing is sent back. Recorded so the history shows why it stopped.
		logs.GetLogger().Infof("Inference request %s for model %s cancelled by Swan Inference after %dms (%s)", requestID, payload.ModelID, latency, reason)
		rec := RequestMetric{
			Source:      SourceHub,
			RequestID:   requestID,
			Model:       payload.ModelID,
			StartTime:   startTime,
			EndTime:     time.Now(),
			LatencyMs:   latencyFloat,
			Success:     false,
			ErrorReason: cancelledError(reason),
		}
		route.apply(&rec)
		c.metrics.RecordRequestEnd(rec)
		return
	}

	if err != nil {
		// Extract HTTP status code from ModelServerError if available
		statusCode := 502 // Default to Bad Gateway
		var modelErr *ModelServerError
		if errors.As(err, &modelErr) {
			statusCode = modelErr.StatusCode
		} else if strings.Contains(err.Error(), "not deployed") {
			statusCode = 404
		}

		// Record failed request
		logs.GetLogger().Errorf("Inference request %s for model %s failed after %dms (status %d): %v", requestID, payload.ModelID, latency, statusCode, err)
		rec := RequestMetric{
			Source:      SourceHub,
			RequestID:   requestID,
			Model:       payload.ModelID,
			StartTime:   startTime,
			EndTime:     time.Now(),
			LatencyMs:   latencyFloat,
			Success:     false,
			ErrorReason: err.Error(),
			StatusCode:  statusCode,
		}
		route.apply(&rec)
		c.metrics.RecordRequestEnd(rec)
		response = &InferenceResponse{
			RequestID:  requestID,
			Error:      err.Error(),
			StatusCode: statusCode,
			Latency:    latency,
		}
	} else {
		// Extract token counts from response if available
		tokensIn, tokensOut := extractTokenCounts(response.Response)
		rec := RequestMetric{
			Source:     SourceHub,
			RequestID:  requestID,
			Model:      payload.ModelID,
			StartTime:  startTime,
			EndTime:    time.Now(),
			LatencyMs:  latencyFloat,
			TokensIn:   tokensIn,
			TokensOut:  tokensOut,
			Success:    true,
			StatusCode: 200,
		}
		route.apply(&rec)
		c.metrics.RecordRequestEnd(rec)
		response.RequestID = requestID
		response.Latency = latency
	}

	c.sendInferenceResponse(response)
}

func (c *InferenceClient) handleStreamingInference(ctx context.Context, requestID string, payload InferencePayload, startTime time.Time, route *requestRoute) {
	if c.streamingInferenceHandler == nil {
		logs.GetLogger().Errorf("No streaming inference handler configured")
		rec := RequestMetric{
			Source:      SourceHub,
			RequestID:   requestID,
			Model:       payload.ModelID,
			StartTime:   startTime,
			EndTime:     time.Now(),
			Streaming:   true,
			Success:     false,
			ErrorReason: "streaming not supported",
		}
		route.apply(&rec)
		c.metrics.RecordRequestEnd(rec)
		c.sendError(requestID, 501, "streaming not supported")
		return
	}

	// Create a callback for sending chunks, noting whether any data went out.
	var sentData bool
	sendChunk := func(chunk []byte, done bool) error {
		if len(chunk) > 0 {
			sentData = true
		}
		return c.sendStreamChunk(requestID, chunk, done)
	}

	// Execute streaming inference. While the backend is still prefilling or
	// reasoning, an upstream proxy sends SSE comments rather than chunks; the
	// hub sees none of those, so they are passed on as keepalives, or the hub
	// would cancel a stream that is still being worked on.
	// A backend that has answered and then sends nothing at all, as one does
	// while it buffers a tool call, is covered by a timer that checks the
	// engine is generating. The keepalive is therefore called from two
	// goroutines.
	var keepaliveMu sync.Mutex
	var lastKeepalive time.Time
	ctx = withStreamKeepalive(ctx, func() {
		if !c.hubStreamKeepalive.Load() {
			return
		}
		keepaliveMu.Lock()
		due := time.Since(lastKeepalive) >= streamKeepaliveInterval
		if due {
			lastKeepalive = time.Now()
		}
		keepaliveMu.Unlock()
		if due {
			c.sendStreamKeepalive(requestID)
		}
	})
	result := c.streamingInferenceHandler(ctx, requestID, payload, sendChunk)

	latency := time.Since(startTime).Milliseconds()
	latencyFloat := float64(latency)

	// Send stream end message with token usage
	var tokensIn, tokensOut int64
	var err error
	if result != nil {
		tokensIn = result.TokensInput
		tokensOut = result.TokensOutput
		err = result.Error
	}

	// Extract HTTP status code from ModelServerError if available
	statusCode := 0
	if err != nil {
		statusCode = 502 // Default to Bad Gateway for errors
		var modelErr *ModelServerError
		if errors.As(err, &modelErr) {
			statusCode = modelErr.StatusCode
		} else if strings.Contains(err.Error(), "not deployed") {
			statusCode = 404
		}
	}

	// Record metrics for streaming request
	streamReq := RequestMetric{
		RequestID:  requestID,
		Model:      payload.ModelID,
		StartTime:  startTime,
		EndTime:    time.Now(),
		LatencyMs:  latencyFloat,
		TokensIn:   int(tokensIn),
		TokensOut:  int(tokensOut),
		Streaming:  true,
		Success:    err == nil,
		StatusCode: statusCode,
	}
	streamReq.Source = SourceHub
	route.apply(&streamReq)
	if reason := c.cancelReason(requestID); reason != "" {
		// Swan Inference stopped reading this stream; no stream_end is owed.
		streamReq.Success = false
		streamReq.ErrorReason = cancelledError(reason)
		logs.GetLogger().Infof("Streaming inference request %s for model %s cancelled by Swan Inference after %dms (%s)", requestID, payload.ModelID, latency, reason)
		c.metrics.RecordRequestEnd(streamReq)
		return
	}
	if err != nil {
		streamReq.ErrorReason = err.Error()
		logs.GetLogger().Errorf("Streaming inference request %s for model %s failed after %dms (status %d, tokens in/out %d/%d): %v", requestID, payload.ModelID, latency, statusCode, tokensIn, tokensOut, err)
		if !sentData {
			// Swan Inference classifies a stream's failure from its first
			// chunk: "prompt too long" becomes a 400 for the consumer and a
			// learned context bound for this offering. The same text in
			// stream_end alone is dropped, so the stream reads as "closed
			// before any chunk" — a provider failure — and the hub resends
			// the identical oversized prompt. Deliver it where it is read.
			if serr := c.sendStreamError(requestID, err.Error()); serr != nil {
				logs.GetLogger().Warnf("Failed to send stream error for %s: %v", requestID, serr)
			}
		}
	}
	c.metrics.RecordRequestEnd(streamReq)

	c.sendStreamEnd(requestID, latency, tokensIn, tokensOut, statusCode, err)
}

// sendStreamError reports a stream that failed before sending any data, as a
// final stream_chunk carrying the error.
func (c *InferenceClient) sendStreamError(requestID, errText string) error {
	payloadBytes, err := json.Marshal(StreamChunkPayload{RequestID: requestID, Done: true, Error: errText})
	if err != nil {
		return err
	}
	msgBytes, err := json.Marshal(Message{Type: MsgTypeStreamChunk, RequestID: requestID, Payload: payloadBytes})
	if err != nil {
		return err
	}
	select {
	case c.send <- msgBytes:
		return nil
	case <-time.After(5 * time.Second):
		return fmt.Errorf("send buffer full")
	}
}

// sendStreamChunk sends a streaming chunk to Swan Inference
func (c *InferenceClient) sendStreamChunk(requestID string, chunk []byte, done bool) error {
	payload := StreamChunkPayload{
		RequestID: requestID,
		Chunk:     chunk,
		Done:      done,
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal stream chunk: %w", err)
	}

	msg := Message{
		Type:      MsgTypeStreamChunk,
		RequestID: requestID,
		Payload:   payloadBytes,
	}

	msgBytes, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("failed to marshal message: %w", err)
	}

	// Grab the current pumpDone so stale streaming goroutines from a previous
	// connection abort immediately on reconnect instead of blocking for 5s each.
	c.mu.RLock()
	pumpDone := c.pumpDone
	c.mu.RUnlock()

	select {
	case c.send <- msgBytes:
		c.resetSendFailures()
		return nil
	case <-pumpDone:
		return fmt.Errorf("connection closed, stream aborted")
	case <-time.After(5 * time.Second):
		c.trackSendFailure()
		return fmt.Errorf("send buffer full: timed out after 5s")
	case <-c.stopCh:
		return fmt.Errorf("client stopped")
	}
}

// sendStreamKeepalive queues a keepalive if there is room. It never waits: a
// keepalive that cannot be sent at once is worth nothing, and the stream it
// belongs to must not stall behind it.
func (c *InferenceClient) sendStreamKeepalive(requestID string) {
	payloadBytes, err := json.Marshal(struct {
		RequestID string `json:"request_id"`
	}{requestID})
	if err != nil {
		return
	}
	msgBytes, err := json.Marshal(Message{Type: MsgTypeStreamKeepalive, RequestID: requestID, Payload: payloadBytes})
	if err != nil {
		return
	}
	select {
	case c.send <- msgBytes:
	default:
	}
}

// sendStreamEnd sends the end of stream message with token usage
func (c *InferenceClient) sendStreamEnd(requestID string, latencyMs int64, tokensIn, tokensOut int64, statusCode int, err error) {
	payload := StreamEndPayload{
		RequestID:    requestID,
		Latency:      latencyMs,
		TokensInput:  tokensIn,
		TokensOutput: tokensOut,
		StatusCode:   statusCode,
	}
	if err != nil {
		payload.Error = err.Error()
	}

	payloadBytes, _ := json.Marshal(payload)
	msg := Message{
		Type:      MsgTypeStreamEnd,
		RequestID: requestID,
		Payload:   payloadBytes,
	}

	msgBytes, _ := json.Marshal(msg)

	c.mu.RLock()
	done := c.pumpDone
	c.mu.RUnlock()

	select {
	case c.send <- msgBytes:
		c.resetSendFailures()
	case <-done:
		logs.GetLogger().Warnf("Connection closed while sending stream_end for %s", requestID)
	case <-time.After(10 * time.Second):
		logs.GetLogger().Errorf("Failed to send stream_end for %s: timed out after 10s", requestID)
		c.trackSendFailure()
	case <-c.stopCh:
		logs.GetLogger().Warnf("Client stopped while sending stream_end for %s", requestID)
	}
}

func (c *InferenceClient) handleVerification(requestID string, payload VerifyPayload) {
	logs.GetLogger().Infof("Processing verification request %s for model %s (type: %s)", requestID, payload.ModelID, payload.ChallengeType)

	switch payload.ChallengeType {
	case "fingerprint":
		c.handleFingerprintChallenge(requestID, payload)
	case "deterministic":
		c.handleDeterministicChallenge(requestID, payload)
	default:
		logs.GetLogger().Warnf("Unsupported challenge type: %s", payload.ChallengeType)
		c.sendVerifyResponse(requestID, payload.ChallengeID, false, nil, "unsupported challenge type: "+payload.ChallengeType)
	}
}

// FingerprintChallengeData represents the fingerprint challenge from the server
type FingerprintChallengeData struct {
	Files []FingerprintChallengeFile `json:"files"`
}

// FingerprintChallengeFile is a single file in a fingerprint challenge
type FingerprintChallengeFile struct {
	Filename     string `json:"filename"`
	ExpectedHash string `json:"expected_hash"`
}

// FingerprintResponseData is the response sent back for a fingerprint challenge
type FingerprintResponseData struct {
	Files []FingerprintResponseFile `json:"files"`
}

// FingerprintResponseFile is a single file result in a fingerprint response
type FingerprintResponseFile struct {
	Filename string `json:"filename"`
	Hash     string `json:"hash"`
	Status   string `json:"status"` // "pass", "fail", "missing"
}

// DeterministicChallengeData represents a deterministic inference challenge from the server
type DeterministicChallengeData struct {
	Prompt    string `json:"prompt"`
	Seed      int    `json:"seed"`
	MaxTokens int    `json:"max_tokens"`
}

// DeterministicResponseData is the response sent back for a deterministic challenge
type DeterministicResponseData struct {
	Tokens []string `json:"tokens"`
	Text   string   `json:"text"`
}

func (c *InferenceClient) handleFingerprintChallenge(requestID string, payload VerifyPayload) {
	// Parse the challenge
	var challenge FingerprintChallengeData
	if err := json.Unmarshal(payload.Challenge, &challenge); err != nil {
		logs.GetLogger().Errorf("Failed to parse fingerprint challenge: %v", err)
		c.sendVerifyResponse(requestID, payload.ChallengeID, false, nil, "failed to parse challenge")
		return
	}

	// Determine the local model directory
	modelDir := c.getModelDir(payload.ModelID)

	// Try to load existing hash manifest
	manifest, err := models.LoadHashManifest(modelDir)
	if err != nil {
		logs.GetLogger().Warnf("Failed to load hash manifest for %s: %v", payload.ModelID, err)
	}

	// Build a hash lookup from manifest
	manifestHashes := make(map[string]string)
	if manifest != nil {
		for _, f := range manifest.Files {
			manifestHashes[f.Filename] = f.Hash
		}
	}

	// Verify each challenged file
	response := FingerprintResponseData{
		Files: make([]FingerprintResponseFile, 0, len(challenge.Files)),
	}

	for _, cf := range challenge.Files {
		result := FingerprintResponseFile{
			Filename: cf.Filename,
		}

		// First try manifest lookup (fast)
		if hash, ok := manifestHashes[cf.Filename]; ok {
			result.Hash = hash
			if hash == cf.ExpectedHash {
				result.Status = "pass"
			} else {
				result.Status = "fail"
			}
		} else {
			// No manifest entry — file may not be locally accessible
			result.Status = "missing"
		}

		response.Files = append(response.Files, result)
	}

	// Determine overall success
	allPass := true
	for _, f := range response.Files {
		if f.Status != "pass" {
			allPass = false
			break
		}
	}

	responseData, _ := json.Marshal(response)
	c.sendVerifyResponse(requestID, payload.ChallengeID, allPass, responseData, "")
	logs.GetLogger().Infof("Fingerprint verification %s completed: success=%v", requestID, allPass)
}

// deterministicChallengeTimeout bounds one verification completion. The
// challenge is a short deterministic prompt; a backend that has not answered
// it in this long is not going to.
const deterministicChallengeTimeout = 5 * time.Minute

func (c *InferenceClient) handleDeterministicChallenge(requestID string, payload VerifyPayload) {
	// Parse the challenge
	var challenge DeterministicChallengeData
	if err := json.Unmarshal(payload.Challenge, &challenge); err != nil {
		logs.GetLogger().Errorf("Failed to parse deterministic challenge: %v", err)
		c.sendVerifyResponse(requestID, payload.ChallengeID, false, nil, "failed to parse challenge")
		return
	}

	if c.inferenceHandler == nil {
		logs.GetLogger().Errorf("No inference handler configured for deterministic challenge %s", requestID)
		c.sendVerifyResponse(requestID, payload.ChallengeID, false, nil, "no inference handler configured")
		return
	}

	// Build OpenAI-compatible chat completion request with deterministic settings
	reqBody := map[string]interface{}{
		"model": payload.ModelID,
		"messages": []map[string]string{
			{"role": "user", "content": challenge.Prompt},
		},
		"temperature":  0,
		"seed":         challenge.Seed,
		"max_tokens":   challenge.MaxTokens,
		"logprobs":     true,
		"top_logprobs": 1,
		"stream":       false,
	}

	requestJSON, err := json.Marshal(reqBody)
	if err != nil {
		logs.GetLogger().Errorf("Failed to marshal deterministic request: %v", err)
		c.sendVerifyResponse(requestID, payload.ChallengeID, false, nil, "failed to build request")
		return
	}

	// Reuse the existing inference path
	inferPayload := InferencePayload{
		ModelID: payload.ModelID,
		Request: json.RawMessage(requestJSON),
		Stream:  false,
	}

	// Bounded, and cancelled on return: the call holds one of the model's
	// concurrency slots, and a backend that hangs would otherwise hold it
	// for as long as the daemon runs.
	ctx, cancel := context.WithTimeout(context.Background(), deterministicChallengeTimeout)
	defer cancel()
	resp, err := c.inferenceHandler(ctx, inferPayload)
	if err != nil {
		logs.GetLogger().Errorf("Deterministic inference failed for %s: %v", requestID, err)
		c.sendVerifyResponse(requestID, payload.ChallengeID, false, nil, "inference failed: "+err.Error())
		return
	}

	// Parse the OpenAI response to extract tokens and text
	var openAIResp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			Logprobs *struct {
				Content []struct {
					Token string `json:"token"`
				} `json:"content"`
			} `json:"logprobs"`
		} `json:"choices"`
	}

	if err := json.Unmarshal(resp.Response, &openAIResp); err != nil {
		logs.GetLogger().Errorf("Failed to parse inference response for deterministic challenge %s: %v", requestID, err)
		c.sendVerifyResponse(requestID, payload.ChallengeID, false, nil, "failed to parse inference response")
		return
	}

	if len(openAIResp.Choices) == 0 {
		logs.GetLogger().Errorf("No choices in inference response for deterministic challenge %s", requestID)
		c.sendVerifyResponse(requestID, payload.ChallengeID, false, nil, "no choices in inference response")
		return
	}

	text := openAIResp.Choices[0].Message.Content

	// Extract tokens: prefer logprobs for exact token boundaries, fall back to word-split
	var tokens []string
	if openAIResp.Choices[0].Logprobs != nil && len(openAIResp.Choices[0].Logprobs.Content) > 0 {
		for _, lp := range openAIResp.Choices[0].Logprobs.Content {
			tokens = append(tokens, lp.Token)
		}
	} else {
		tokens = strings.Fields(text)
	}

	result := DeterministicResponseData{
		Tokens: tokens,
		Text:   text,
	}

	responseData, _ := json.Marshal(result)
	c.sendVerifyResponse(requestID, payload.ChallengeID, true, responseData, "")
	logs.GetLogger().Infof("Deterministic verification %s completed: %d tokens extracted", requestID, len(tokens))
}

func (c *InferenceClient) sendVerifyResponse(requestID, challengeID string, success bool, responseData json.RawMessage, errMsg string) {
	payload := VerifyResponsePayload{
		ChallengeID: challengeID,
		Success:     success,
		Response:    responseData,
		Error:       errMsg,
	}

	payloadBytes, _ := json.Marshal(payload)
	msg := Message{
		Type:      MsgTypeVerify,
		RequestID: requestID,
		Payload:   payloadBytes,
	}

	msgBytes, _ := json.Marshal(msg)
	select {
	case c.send <- msgBytes:
		c.resetSendFailures()
	default:
		logs.GetLogger().Warn("Send buffer full, dropping verify response")
		c.trackSendFailure()
	}
}

// handleBenchmark processes a benchmark request by running each prompt through the local model server
func (c *InferenceClient) handleBenchmark(requestID string, payload BenchmarkPayload) {
	logs.GetLogger().Infof("Processing benchmark %s for model %s (type: %s, prompts: %d)",
		payload.BenchmarkID, payload.ModelID, payload.TestType, len(payload.Prompts))

	if c.inferenceHandler == nil {
		logs.GetLogger().Errorf("No inference handler configured for benchmark %s", payload.BenchmarkID)
		c.sendBenchmarkResponse(requestID, payload.BenchmarkID, nil, 0, "no inference handler configured")
		return
	}

	// Set per-prompt timeout from overall timeout divided by prompt count, with a minimum of 30s
	promptTimeout := time.Duration(payload.TimeoutMs) * time.Millisecond
	if len(payload.Prompts) > 0 {
		perPrompt := promptTimeout / time.Duration(len(payload.Prompts))
		if perPrompt < 30*time.Second {
			perPrompt = 30 * time.Second
		}
		promptTimeout = perPrompt
	}

	var results []BenchmarkResult
	var totalLatency int64

	for _, prompt := range payload.Prompts {
		result := c.runBenchmarkPrompt(payload.ModelID, prompt, promptTimeout)
		totalLatency += result.LatencyMs
		results = append(results, result)
	}

	c.sendBenchmarkResponse(requestID, payload.BenchmarkID, results, totalLatency, "")
	logs.GetLogger().Infof("Benchmark %s completed: %d prompts, total latency %dms", payload.BenchmarkID, len(results), totalLatency)
}

// runBenchmarkPrompt executes a single benchmark prompt against the local model server
func (c *InferenceClient) runBenchmarkPrompt(modelID string, prompt BenchmarkPrompt, timeout time.Duration) BenchmarkResult {
	startTime := time.Now()

	// Build OpenAI-compatible chat completion request
	reqBody := map[string]interface{}{
		"model": modelID,
		"messages": []map[string]string{
			{"role": "user", "content": prompt.Prompt},
		},
		"temperature": 0,
		"max_tokens":  500,
		"stream":      false,
	}

	requestJSON, err := json.Marshal(reqBody)
	if err != nil {
		return BenchmarkResult{
			PromptID: prompt.ID,
			Error:    "failed to build request: " + err.Error(),
		}
	}

	inferPayload := InferencePayload{
		ModelID: modelID,
		Request: json.RawMessage(requestJSON),
		Stream:  false,
	}

	// Execute with timeout
	type inferResult struct {
		resp *InferenceResponse
		err  error
	}
	// The deadline is on the request itself, not only on this wait: giving
	// up without cancelling left the backend call running, and with it the
	// model's concurrency slot, for as long as the backend hung. Enough of
	// those and every routed request for the model was refused with 429.
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ch := make(chan inferResult, 1)
	go func() {
		resp, err := c.inferenceHandler(ctx, inferPayload)
		ch <- inferResult{resp, err}
	}()

	var resp *InferenceResponse
	select {
	case r := <-ch:
		resp = r.resp
		err = r.err
	case <-ctx.Done():
		err = fmt.Errorf("prompt timed out after %v", timeout)
	}

	latency := time.Since(startTime).Milliseconds()

	if err != nil {
		return BenchmarkResult{
			PromptID:  prompt.ID,
			LatencyMs: latency,
			Error:     err.Error(),
		}
	}

	// Parse the OpenAI response to extract the answer and token counts
	var openAIResp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}

	answer := ""
	var tokensIn, tokensOut int64

	if resp.Response != nil {
		if parseErr := json.Unmarshal(resp.Response, &openAIResp); parseErr == nil {
			if len(openAIResp.Choices) > 0 {
				answer = openAIResp.Choices[0].Message.Content
			}
			tokensIn = openAIResp.Usage.PromptTokens
			tokensOut = openAIResp.Usage.CompletionTokens
		}
	}

	// Determine correctness by checking if the expected answer appears in the response
	correct := true
	if prompt.ExpectedAnswer != "" {
		correct = strings.Contains(
			strings.ToLower(answer),
			strings.ToLower(prompt.ExpectedAnswer),
		)
	}

	return BenchmarkResult{
		PromptID:  prompt.ID,
		Answer:    answer,
		Correct:   correct,
		LatencyMs: latency,
		TokensIn:  tokensIn,
		TokensOut: tokensOut,
	}
}

// sendBenchmarkResponse sends benchmark results back to Swan Inference
func (c *InferenceClient) sendBenchmarkResponse(requestID, benchmarkID string, results []BenchmarkResult, totalLatency int64, errMsg string) {
	payload := BenchmarkResponsePayload{
		RequestID:    requestID,
		BenchmarkID:  benchmarkID,
		Results:      results,
		TotalLatency: totalLatency,
		Error:        errMsg,
	}

	payloadBytes, _ := json.Marshal(payload)
	msg := Message{
		Type:      MsgTypeBenchmarkResponse,
		RequestID: requestID,
		Payload:   payloadBytes,
	}

	msgBytes, _ := json.Marshal(msg)
	select {
	case c.send <- msgBytes:
		c.resetSendFailures()
	case <-time.After(10 * time.Second):
		logs.GetLogger().Errorf("Failed to send benchmark_response for %s: timed out after 10s", requestID)
		c.trackSendFailure()
	case <-c.stopCh:
		logs.GetLogger().Warnf("Client stopped while sending benchmark_response for %s", requestID)
	}
}

// declaredContextSource is the provenance to put on the wire for a context
// window, or "" to leave the field off.
//
// Only a window that was actually determined carries one: with no length there
// is nothing whose provenance could matter, and "unknown" and "pending" are
// what an absent field already means. Sending them explicitly would add a value
// every receiver has to special-case for no gain.
func declaredContextSource(info ModelContextInfo) string {
	if info.Length <= 0 {
		return ""
	}
	switch info.Source {
	case ContextSourceOverride, ContextSourceDetected:
		return info.Source
	default:
		return ""
	}
}

func declaredContextLength(info ModelContextInfo) int {
	if declaredContextSource(info) == "" {
		return 0
	}
	return info.Length
}

// buildModelMetadata builds the lightweight per-model metadata list for
// heartbeats: context window (manual or backend-detected), format, and
// quantization — without touching hash manifests on disk (#61).
func (c *InferenceClient) buildModelMetadata() []ModelInfo {
	var contexts map[string]ModelContextInfo
	if c.modelContextsProvider != nil {
		contexts = c.modelContextsProvider()
	}
	var mappings map[string]ModelMapping
	if c.modelMappingsProvider != nil {
		mappings = c.modelMappingsProvider()
	}

	var infos []ModelInfo
	for _, modelID := range c.models {
		info := ModelInfo{
			ModelID:       modelID,
			ContextLength: declaredContextLength(contexts[modelID]),
			ContextSource: declaredContextSource(contexts[modelID]),
		}
		if mapping, ok := mappings[modelID]; ok {
			info.Format = mapping.Format
			info.Quantization = mapping.Quantization
		}
		if info.ContextLength > 0 || info.Format != "" || info.Quantization != "" {
			infos = append(infos, info)
		}
	}
	return infos
}

// loadModelHashes loads hash manifests for all configured models
func (c *InferenceClient) loadModelHashes() []ModelInfo {
	hashes := make([]ModelInfo, 0, len(c.models))
	cache := make(map[string]ModelInfo, len(c.models))

	// Get model mappings for format/quantization
	var mappings map[string]ModelMapping
	if c.modelMappingsProvider != nil {
		mappings = c.modelMappingsProvider()
	}

	// Get real per-model context windows (manual override or backend-detected)
	var contexts map[string]ModelContextInfo
	if c.modelContextsProvider != nil {
		contexts = c.modelContextsProvider()
	}

	for _, modelID := range c.models {
		info := ModelInfo{
			ModelID: modelID,
		}

		// Populate format/quantization from model mappings
		if mapping, ok := mappings[modelID]; ok {
			info.Format = mapping.Format
			info.Quantization = mapping.Quantization
		}
		info.ContextLength = declaredContextLength(contexts[modelID])
		info.ContextSource = declaredContextSource(contexts[modelID])

		h := c.readWeightHash(modelID, true)
		info.WeightHash, info.HashAlgo = h.WeightHash, h.HashAlgo
		cache[modelID] = h

		hashes = append(hashes, info)
	}

	c.weightHashMu.Lock()
	c.weightHashes = cache
	c.weightHashMu.Unlock()

	return hashes
}

// readWeightHash reads a model's hash manifest. The result carries only the
// hash fields; it is empty when there is no manifest or it cannot be read.
func (c *InferenceClient) readWeightHash(modelID string, verbose bool) ModelInfo {
	manifest, err := models.LoadHashManifest(c.getModelDir(modelID))
	if err != nil {
		logs.GetLogger().Warnf("Failed to load hash manifest for %s: %v", modelID, err)
		return ModelInfo{}
	}
	if manifest == nil || manifest.CompositeHash == "" {
		return ModelInfo{}
	}
	if verbose {
		short := manifest.CompositeHash
		if len(short) > 16 {
			short = short[:16] + "..."
		}
		logs.GetLogger().Infof("Loaded hash manifest for %s: %s", modelID, short)
	}
	return ModelInfo{WeightHash: manifest.CompositeHash, HashAlgo: manifest.Algorithm}
}

// weightHashFor returns a model's cached weight hash, reading the manifest
// once for a model added since registration.
func (c *InferenceClient) weightHashFor(modelID string) ModelInfo {
	c.weightHashMu.Lock()
	defer c.weightHashMu.Unlock()
	if h, ok := c.weightHashes[modelID]; ok {
		return h
	}
	h := c.readWeightHash(modelID, true)
	if c.weightHashes == nil {
		c.weightHashes = make(map[string]ModelInfo)
	}
	c.weightHashes[modelID] = h
	return h
}

// getModelDir returns the local directory for a model's weight files
func (c *InferenceClient) getModelDir(modelID string) string {
	if c.modelsRoot != "" {
		return filepath.Join(c.modelsRoot, modelID)
	}
	home, err := homedir.Dir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".swan", "models", modelID)
}

func (c *InferenceClient) handleWarmup(requestID string, payload WarmupPayload) {
	startTime := time.Now()
	logs.GetLogger().Infof("Processing warmup request %s for model %s (type: %s)", requestID, payload.ModelID, payload.WarmupType)

	var response *WarmupResponse
	var err error

	if c.warmupHandler != nil {
		response, err = c.warmupHandler(payload)
	} else {
		err = fmt.Errorf("no warmup handler configured")
	}

	loadTime := time.Since(startTime).Milliseconds()

	if err != nil {
		logs.GetLogger().Warnf("Warmup failed for model %s: %v", payload.ModelID, err)
		response = &WarmupResponse{
			RequestID:  requestID,
			ModelID:    payload.ModelID,
			Success:    false,
			Error:      err.Error(),
			LoadTimeMs: loadTime,
		}
	} else {
		response.RequestID = requestID
		response.LoadTimeMs = loadTime
		logs.GetLogger().Infof("Warmup successful for model %s in %dms", payload.ModelID, loadTime)
	}

	c.sendWarmupResponse(response)
}

func (c *InferenceClient) sendWarmupResponse(response *WarmupResponse) {
	payloadBytes, err := json.Marshal(response)
	if err != nil {
		logs.GetLogger().Errorf("Failed to marshal warmup response: %v", err)
		return
	}

	msg := Message{
		Type:      MsgTypeAck,
		RequestID: response.RequestID,
		Payload:   payloadBytes,
	}

	msgBytes, _ := json.Marshal(msg)
	c.send <- msgBytes
}

func (c *InferenceClient) sendError(requestID string, code int, message string) {
	payload := ErrorPayload{
		RequestID: requestID,
		Code:      code,
		Message:   message,
	}

	payloadBytes, _ := json.Marshal(payload)
	msg := Message{
		Type:      MsgTypeError,
		RequestID: requestID,
		Payload:   payloadBytes,
	}

	msgBytes, _ := json.Marshal(msg)
	select {
	case c.send <- msgBytes:
		// sent
	case <-time.After(5 * time.Second):
		logs.GetLogger().Warnf("Send buffer full, dropping error response for %s", requestID)
	case <-c.stopCh:
	}
}

func (c *InferenceClient) sendInferenceResponse(response *InferenceResponse) {
	payloadBytes, err := json.Marshal(response)
	if err != nil {
		logs.GetLogger().Errorf("Failed to marshal inference response: %v", err)
		return
	}

	msg := Message{
		Type:      MsgTypeAck,
		RequestID: response.RequestID,
		Payload:   payloadBytes,
	}

	msgBytes, _ := json.Marshal(msg)
	select {
	case c.send <- msgBytes:
		// sent
	case <-time.After(10 * time.Second):
		logs.GetLogger().Warnf("Send buffer full, dropping inference response for %s", response.RequestID)
	case <-c.stopCh:
	}
}

// IsConnected returns whether the client is connected, registered, and healthy.
// A connection is considered unhealthy if 3+ consecutive heartbeats went unacknowledged.
// ModelList returns the models most recently registered with Swan Inference.
// The result is always non-nil: an empty list means "connected, nothing
// registered", which callers must be able to distinguish from "unknown".
func (c *InferenceClient) ModelList() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]string, len(c.models))
	copy(out, c.models)
	return out
}

// SetModelList replaces the registered model list. Writers come from registry
// callbacks, each dispatched on its own goroutine, while the HTTP status
// handler reads concurrently — so this field must not be touched directly.
func (c *InferenceClient) SetModelList(models []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.models = models
}

func (c *InferenceClient) IsConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.conn == nil || !c.registered {
		return false
	}
	return c.missedAcks < 3
}

// GetMetrics returns a snapshot of the current metrics
func (c *InferenceClient) GetMetrics() InferenceMetricsData {
	return c.metrics.GetSnapshot()
}

// GetMetricsPrometheus returns metrics in Prometheus text format
func (c *InferenceClient) GetMetricsPrometheus() string {
	return c.metrics.GetPrometheusMetrics()
}

// extractTokenCounts attempts to extract token usage from inference response
// Returns (tokensIn, tokensOut) - defaults to 0 if not found
func extractTokenCounts(response json.RawMessage) (int, int) {
	if len(response) == 0 {
		return 0, 0
	}

	// Try to extract from OpenAI-compatible response format
	var openAIResponse struct {
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}

	if err := json.Unmarshal(response, &openAIResponse); err == nil {
		if openAIResponse.Usage.PromptTokens > 0 || openAIResponse.Usage.CompletionTokens > 0 {
			return openAIResponse.Usage.PromptTokens, openAIResponse.Usage.CompletionTokens
		}
	}

	// Try vLLM/SGLang format
	var vllmResponse struct {
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}

	if err := json.Unmarshal(response, &vllmResponse); err == nil {
		if vllmResponse.Usage.PromptTokens > 0 || vllmResponse.Usage.CompletionTokens > 0 {
			return vllmResponse.Usage.PromptTokens, vllmResponse.Usage.CompletionTokens
		}
	}

	return 0, 0
}

// ---------------------------------------------------------------------------
// Model capability declaration, schema v1
//
// Field shapes borrow OpenRouter's model-document schema 2.4 vocabulary so the
// marketplace can republish them with minimal translation. Three deliberate
// departures, all decided upstream: the version is Swan's (not OpenRouter's, so
// their releases cannot break deployed providers), there is NO pricing (Swan
// sets consumer and payout prices centrally), and every field is a CLAIM that
// the marketplace verifies by measurement.
// ---------------------------------------------------------------------------

// ModelDeclarationSchemaVersion is the declaration format this client emits.
const ModelDeclarationSchemaVersion = "1"

type DeclaredQuantity struct {
	Value int64  `json:"value"`
	Unit  string `json:"unit"`
}

type DeclaredModality struct {
	Type                string            `json:"type"`
	MaxContextLength    *DeclaredQuantity `json:"max_context_length,omitempty"`
	MaxLength           *DeclaredQuantity `json:"max_length,omitempty"`
	SupportedParameters []string          `json:"supported_parameters,omitempty"`
	Streaming           *bool             `json:"streaming,omitempty"`
}

type DeclaredCapacity struct {
	Type  string `json:"type"`
	Unit  string `json:"unit"`
	Per   string `json:"per,omitempty"`
	Value int64  `json:"value"`
}

type ModelDeclaration struct {
	SchemaVersion string `json:"schema_version"`
	ModelID       string `json:"model_id"`
	// ContextSource is the provenance of max_context_length below: "detected"
	// or "override". Absent means unknown.
	ContextSource    string             `json:"context_source,omitempty"`
	WeightHash       string             `json:"weight_hash,omitempty"`
	HashAlgo         string             `json:"hash_algo,omitempty"`
	Quantization     string             `json:"quantization,omitempty"`
	Engine           string             `json:"engine,omitempty"`
	InputModalities  []DeclaredModality `json:"input_modalities,omitempty"`
	OutputModalities []DeclaredModality `json:"output_modalities,omitempty"`
	Capacity         []DeclaredCapacity `json:"capacity,omitempty"`
}

// declaredQuantizations is the closed enum the marketplace accepts.
var declaredQuantizations = map[string]bool{
	"int4": true, "int8": true, "fp4": true, "mxfp4": true, "nvfp4": true,
	"fp6": true, "fp8": true, "mxfp8": true, "fp16": true, "bf16": true, "fp32": true,
}

// normalizeQuantization maps our free-text models.json format/quantization onto
// the closed enum. An unrecognised value yields "" — declaring nothing is better
// than declaring something wrong, because this feeds the marketplace's
// fingerprint baseline and its public listing.
func normalizeQuantization(format, quantization string) string {
	for _, raw := range []string{quantization, format} {
		v := strings.ToLower(strings.TrimSpace(raw))
		if v == "" {
			continue
		}
		if declaredQuantizations[v] {
			return v
		}
		switch {
		case strings.Contains(v, "fp32"), strings.Contains(v, "float32"):
			return "fp32"
		case strings.Contains(v, "bf16"), strings.Contains(v, "bfloat16"):
			return "bf16"
		case strings.Contains(v, "fp16"), strings.Contains(v, "float16"):
			return "fp16"
		case strings.Contains(v, "fp8"):
			return "fp8"
		case strings.Contains(v, "int8"), strings.Contains(v, "q8"), strings.Contains(v, "8bit"):
			return "int8"
		case strings.Contains(v, "int4"), strings.Contains(v, "q4"), strings.Contains(v, "4bit"),
			strings.Contains(v, "awq"), strings.Contains(v, "gptq"), strings.Contains(v, "w4a16"):
			return "int4"
		}
	}
	return ""
}

// declaredModalitiesFor maps a models.json category onto input/output modality
// lists. Unknown categories fall back to text->text, which is what the gateway
// assumed before this schema existed.
func declaredModalitiesFor(category string, contextLen int) ([]DeclaredModality, []DeclaredModality) {
	streaming := true
	in := DeclaredModality{Type: "text"}
	if contextLen > 0 {
		in.MaxContextLength = &DeclaredQuantity{Value: int64(contextLen), Unit: "token"}
	}
	textOut := DeclaredModality{
		Type:      "text",
		Streaming: &streaming,
		// Only what an OpenAI-compatible backend reliably accepts. Claiming a
		// parameter the engine ignores would be a false capability claim.
		SupportedParameters: []string{
			"max_tokens", "temperature", "top_p", "stop",
			"frequency_penalty", "presence_penalty", "seed", "logprobs",
		},
	}

	switch strings.ToLower(strings.TrimSpace(category)) {
	case "embedding", "embeddings", "text-embedding":
		return []DeclaredModality{in}, []DeclaredModality{{Type: "embeddings"}}
	case "reranking", "rerank":
		return []DeclaredModality{in}, []DeclaredModality{{Type: "rerank"}}
	case "image", "text-to-image", "image-generation":
		return []DeclaredModality{in}, []DeclaredModality{{Type: "image"}}
	case "audio", "speech-to-text", "transcription":
		return []DeclaredModality{{Type: "audio"}}, []DeclaredModality{{Type: "transcription"}}
	case "multimodal", "vision", "image-text-to-text":
		return []DeclaredModality{in, {Type: "image"}}, []DeclaredModality{textOut}
	default:
		return []DeclaredModality{in}, []DeclaredModality{textOut}
	}
}

// buildModelDeclarations produces the schema v1 declaration for every model this
// node serves. Sent alongside the legacy ModelHashes during
// the migration window; the marketplace prefers this when present.
//
// Everything here is a claim the marketplace will verify by measurement, so it
// must be conservative: an unmappable quantization is omitted rather than
// guessed, and only parameters an OpenAI-compatible backend reliably accepts are
// declared. Over-claiming is what the verification programme is designed to
// catch, and there is nothing to gain by it.
func (c *InferenceClient) buildModelDeclarations() []ModelDeclaration {
	var contexts map[string]ModelContextInfo
	if c.modelContextsProvider != nil {
		contexts = c.modelContextsProvider()
	}
	var mappings map[string]ModelMapping
	if c.modelMappingsProvider != nil {
		mappings = c.modelMappingsProvider()
	}
	decls := make([]ModelDeclaration, 0, len(c.models))
	for _, modelID := range c.models {
		mapping := mappings[modelID]
		in, out := declaredModalitiesFor(mapping.Category, declaredContextLength(contexts[modelID]))

		d := ModelDeclaration{
			SchemaVersion:    ModelDeclarationSchemaVersion,
			ModelID:          modelID,
			ContextSource:    declaredContextSource(contexts[modelID]),
			Quantization:     normalizeQuantization(mapping.Format, mapping.Quantization),
			Engine:           detectEngineName(mapping),
			InputModalities:  in,
			OutputModalities: out,
		}
		h := c.weightHashFor(modelID)
		d.WeightHash, d.HashAlgo = h.WeightHash, h.HashAlgo
		if n := c.declaredCapacity(modelID); n > 0 {
			d.Capacity = []DeclaredCapacity{{Type: "concurrency", Unit: "request", Value: int64(n)}}
		}
		decls = append(decls, d)
	}
	return decls
}

// declaredCapacity is how many requests for a model this agent runs at once.
// The hub cannot see the agent's queue, so without this it assumes the
// built-in default and keeps routing to a node whose operator lowered the
// limit, where the excess waits in a queue it reads as a slow first token.
func (c *InferenceClient) declaredCapacity(modelID string) int {
	if c.modelCapacityProvider == nil {
		return 0
	}
	return c.modelCapacityProvider(modelID)
}

// detectEngineName reports the serving runtime when models.json makes it
// evident. Left empty when unknown — the marketplace pairs engine with
// precision to build a fingerprint baseline, and a wrong engine would poison it.
func detectEngineName(m ModelMapping) string {
	hay := strings.ToLower(m.Container + " " + m.Endpoint + " " + m.Format)
	switch {
	case strings.Contains(hay, "vllm"):
		return "vllm"
	case strings.Contains(hay, "sglang"):
		return "sglang"
	case strings.Contains(hay, "llama.cpp"), strings.Contains(hay, "llama-server"),
		strings.Contains(hay, "llamacpp"), strings.Contains(hay, "gguf"):
		return "llama.cpp"
	case strings.Contains(hay, "ollama"):
		return "ollama"
	case strings.Contains(hay, "tgi"):
		return "tgi"
	}
	return ""
}

// beginRequest registers an in-flight request and returns the context its
// backend call runs under. A cancel message for requestID cancels it; done
// must be called when the request finishes, cancelled or not.
func (c *InferenceClient) beginRequest(requestID string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	c.inflightMu.Lock()
	if c.inflight == nil {
		c.inflight = make(map[string]*inflightRequest)
	}
	c.inflight[requestID] = &inflightRequest{cancel: cancel}
	c.inflightMu.Unlock()
	return ctx, func() {
		c.inflightMu.Lock()
		delete(c.inflight, requestID)
		c.inflightMu.Unlock()
		cancel()
	}
}

// cancelRequest stops an in-flight request. It reports whether one was found:
// a cancel can race the request finishing, which is not an error.
func (c *InferenceClient) cancelRequest(requestID, reason string) bool {
	c.inflightMu.Lock()
	r, ok := c.inflight[requestID]
	if ok {
		r.reason = reason
	}
	c.inflightMu.Unlock()
	if ok {
		r.cancel()
	}
	return ok
}

// cancelReason is why requestID was cancelled, or "" if it was not.
func (c *InferenceClient) cancelReason(requestID string) string {
	c.inflightMu.Lock()
	defer c.inflightMu.Unlock()
	if r, ok := c.inflight[requestID]; ok {
		return r.reason
	}
	return ""
}

// inflightRequest is a request being served, and why it was cancelled if it was.
type inflightRequest struct {
	cancel context.CancelFunc
	reason string
}

// cancelledError describes a request Swan Inference cancelled, for the history.
func cancelledError(reason string) string {
	if reason == "" {
		reason = "unspecified"
	}
	return cancelledByHubPrefix + reason
}

// cancelledByHubPrefix opens the error reason of a request the hub stopped
// waiting for. It is how later readers of the history, the breaker among
// them, tell a hub-side cancel from a backend failure.
const cancelledByHubPrefix = "cancelled by Swan Inference: "
