package computing

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"

	"github.com/filswan/go-mcs-sdk/mcs/api/common/logs"
	"github.com/fsnotify/fsnotify"
)

// ModelState represents the current state of a model
type ModelState int

const (
	ModelStateUnknown ModelState = iota
	ModelStateLoading
	ModelStateReady
	ModelStateUnhealthy
	ModelStateDisabled
)

func (s ModelState) String() string {
	switch s {
	case ModelStateLoading:
		return "loading"
	case ModelStateReady:
		return "ready"
	case ModelStateUnhealthy:
		return "unhealthy"
	case ModelStateDisabled:
		return "disabled"
	default:
		return "unknown"
	}
}

// RegisteredModel represents a fully configured model in the registry
type RegisteredModel struct {
	ID            string  `json:"id"`
	Container     string  `json:"container"`
	Endpoint      string  `json:"endpoint"`
	GPUMemory     int     `json:"gpu_memory"`
	Category      string  `json:"category"`
	LocalModel    string  `json:"local_model,omitempty"`    // Actual model name for local inference server
	Format        string  `json:"format,omitempty"`         // Weight format: fp16, awq, gptq, gguf, etc.
	Quantization  string  `json:"quantization,omitempty"`   // Quantization detail: q4_k_m, q8_0, w4a16, etc.
	APIKey        string  `json:"-"`                        // API key for authenticated model endpoints; never expose through status APIs
	ContextLength int     `json:"context_length,omitempty"` // Manual override for the backend's real context window (tokens)
	LocalEndpoint string  `json:"local_endpoint,omitempty"` // Local gateway backend, when it differs from Endpoint
	LocalAPIKey   string  `json:"-"`                        // Never exposed, like APIKey
	LocalOnly     bool    `json:"local_only,omitempty"`     // Served to the local gateway only, never to the hub
	TLSInsecure   bool    `json:"tls_insecure,omitempty"`   // Accept any certificate from this model's backends
	MaxConcurrent int     `json:"max_concurrent,omitempty"` // Own in-flight limit, declared to the hub; 0 = global default
	RPM           float64 `json:"rpm,omitempty"`            // Own request rate per minute; 0 = global default
	// LocalHealth and LocalError report LocalEndpoint's last reachability
	// check. They are filled in when the model list is served, not kept here.
	LocalHealth  string      `json:"local_health,omitempty"`
	LocalError   string      `json:"local_error,omitempty"`
	State        ModelState  `json:"state"`
	StateString  string      `json:"state_string"`
	Health       ModelHealth `json:"health"`
	HealthString string      `json:"health_string"`
	LoadedAt     time.Time   `json:"loaded_at,omitempty"`
	UpdatedAt    time.Time   `json:"updated_at"`
	Enabled      bool        `json:"enabled"`
	// fileDisabled is models.json's "disabled" as last read. A reload applies
	// it only when it changes, so an API enable or disable survives a reload
	// of an unchanged file.
	fileDisabled bool
}

// ModelRegistry manages the lifecycle of model configurations
type ModelRegistry struct {
	mu            sync.RWMutex
	models        map[string]*RegisteredModel
	configPath    string
	healthChecker *ModelHealthChecker
	watcher       *fsnotify.Watcher
	stopCh        chan struct{}
	running       bool

	// Callbacks
	onModelAdded   func(model *RegisteredModel)
	onModelRemoved func(modelID string)
	onModelUpdated func(model *RegisteredModel)
	onHealthUpdate func(modelHealth map[string]string) // Called when any model health changes
}

// NewModelRegistry creates a new model registry
func NewModelRegistry(configPath string, healthChecker *ModelHealthChecker) *ModelRegistry {
	r := &ModelRegistry{
		models:        make(map[string]*RegisteredModel),
		configPath:    configPath,
		healthChecker: healthChecker,
		stopCh:        make(chan struct{}),
	}

	// Set up health status change callback
	if healthChecker != nil {
		healthChecker.SetStatusChangeCallback(r.onHealthStatusChange)
	}

	return r
}

// SetCallbacks sets callbacks for model lifecycle events
func (r *ModelRegistry) SetCallbacks(
	onAdded func(model *RegisteredModel),
	onRemoved func(modelID string),
	onUpdated func(model *RegisteredModel),
) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onModelAdded = onAdded
	r.onModelRemoved = onRemoved
	r.onModelUpdated = onUpdated
}

// SetHealthUpdateCallback sets the callback for model health updates
// The callback receives a map of modelID -> health status ("healthy", "degraded", "unhealthy")
func (r *ModelRegistry) SetHealthUpdateCallback(callback func(modelHealth map[string]string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onHealthUpdate = callback
}

// GetAllModelHealthMap returns a map of all model health statuses
// Returns modelID -> health status string ("healthy", "degraded", "unhealthy", "unknown")
func (r *ModelRegistry) GetAllModelHealthMap() map[string]string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	healthMap := make(map[string]string, len(r.models))
	for id, model := range r.models {
		if model.Enabled {
			healthMap[id] = model.HealthString
		}
	}
	return healthMap
}

// Start loads initial configuration and begins watching for changes
func (r *ModelRegistry) Start() error {
	// Load initial configuration
	if err := r.loadConfig(); err != nil {
		logs.GetLogger().Warnf("Failed to load initial model config: %v", err)
	}

	// Start file watcher for hot-reload
	if err := r.startWatcher(); err != nil {
		logs.GetLogger().Warnf("Failed to start config watcher: %v", err)
	}

	r.mu.Lock()
	r.running = true
	r.mu.Unlock()

	logs.GetLogger().Info("Model registry started")
	return nil
}

// Stop stops the registry and file watcher
func (r *ModelRegistry) Stop() {
	r.mu.Lock()
	if !r.running {
		r.mu.Unlock()
		return
	}
	r.running = false
	close(r.stopCh)
	r.mu.Unlock()

	if r.watcher != nil {
		r.watcher.Close()
	}

	logs.GetLogger().Info("Model registry stopped")
}

// loadConfig loads model configuration from models.json
func (r *ModelRegistry) loadConfig() error {
	modelsPath := filepath.Join(r.configPath, "models.json")
	data, err := os.ReadFile(modelsPath)
	if err != nil {
		if os.IsNotExist(err) {
			logs.GetLogger().Infof("No models.json found at %s", modelsPath)
			return nil
		}
		return err
	}

	var mappings map[string]ModelMapping
	if err := json.Unmarshal(data, &mappings); err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	// Track existing models for removal detection
	existingModels := make(map[string]bool)
	for id := range r.models {
		existingModels[id] = true
	}

	now := time.Now()

	// Process loaded models
	for modelID, mapping := range mappings {
		existingModel, exists := r.models[modelID]

		if exists {
			// Update existing model
			delete(existingModels, modelID)

			// Check if configuration changed
			if existingModel.Endpoint != mapping.Endpoint ||
				existingModel.Container != mapping.Container ||
				existingModel.GPUMemory != mapping.GPUMemory ||
				existingModel.Category != mapping.Category ||
				existingModel.LocalModel != mapping.LocalModel ||
				existingModel.Format != mapping.Format ||
				existingModel.Quantization != mapping.Quantization ||
				existingModel.APIKey != mapping.APIKey ||
				existingModel.ContextLength != mapping.ContextLength ||
				existingModel.LocalEndpoint != mapping.LocalEndpoint ||
				existingModel.LocalAPIKey != mapping.LocalAPIKey ||
				existingModel.LocalOnly != mapping.LocalOnly ||
				existingModel.TLSInsecure != mapping.TLSInsecure ||
				existingModel.MaxConcurrent != mapping.MaxConcurrent ||
				existingModel.RPM != mapping.RPM ||
				existingModel.fileDisabled != mapping.Disabled {

				existingModel.Endpoint = mapping.Endpoint
				existingModel.Container = mapping.Container
				existingModel.GPUMemory = mapping.GPUMemory
				existingModel.Category = mapping.Category
				existingModel.LocalModel = mapping.LocalModel
				existingModel.Format = mapping.Format
				existingModel.Quantization = mapping.Quantization
				existingModel.APIKey = mapping.APIKey
				existingModel.ContextLength = mapping.ContextLength
				existingModel.LocalEndpoint = mapping.LocalEndpoint
				existingModel.LocalAPIKey = mapping.LocalAPIKey
				existingModel.MaxConcurrent = mapping.MaxConcurrent
				existingModel.RPM = mapping.RPM
				existingModel.TLSInsecure = mapping.TLSInsecure
				localOnlyChanged := existingModel.LocalOnly != mapping.LocalOnly
				existingModel.LocalOnly = mapping.LocalOnly
				if localOnlyChanged && existingModel.State != ModelStateDisabled {
					existingModel.State = initialState(existingModel)
					existingModel.StateString = existingModel.State.String()
					if mapping.LocalOnly {
						existingModel.Health = ModelHealthUnknown
						existingModel.HealthString = ModelHealthUnknown.String()
					}
				}
				if existingModel.fileDisabled != mapping.Disabled {
					existingModel.fileDisabled = mapping.Disabled
					if mapping.Disabled {
						disableLocked(existingModel)
					} else {
						enableLocked(existingModel)
					}
				}
				existingModel.UpdatedAt = now

				// Update health checker with new endpoint
				r.syncHealthCheckLocked(existingModel)

				logs.GetLogger().Infof("Updated model configuration: %s", modelID)
				if r.onModelUpdated != nil {
					go func(m *RegisteredModel) {
						defer func() {
							if err := recover(); err != nil {
								logs.GetLogger().Errorf("[model_registry:onModelUpdated] panic recovered: %v", err)
							}
						}()
						r.onModelUpdated(m)
					}(existingModel)
				}
			}
		} else {
			// Add new model
			model := &RegisteredModel{
				ID:            modelID,
				Container:     mapping.Container,
				Endpoint:      mapping.Endpoint,
				GPUMemory:     mapping.GPUMemory,
				Category:      mapping.Category,
				LocalModel:    mapping.LocalModel,
				Format:        mapping.Format,
				Quantization:  mapping.Quantization,
				APIKey:        mapping.APIKey,
				ContextLength: mapping.ContextLength,
				LocalEndpoint: mapping.LocalEndpoint,
				LocalAPIKey:   mapping.LocalAPIKey,
				LocalOnly:     mapping.LocalOnly,
				TLSInsecure:   mapping.TLSInsecure,
				MaxConcurrent: mapping.MaxConcurrent,
				RPM:           mapping.RPM,
				Health:        ModelHealthUnknown,
				HealthString:  ModelHealthUnknown.String(),
				LoadedAt:      now,
				UpdatedAt:     now,
				Enabled:       true,
				fileDisabled:  mapping.Disabled,
			}
			model.State = initialState(model)
			model.StateString = model.State.String()
			if mapping.Disabled {
				disableLocked(model)
			}
			r.models[modelID] = model

			// Register with health checker
			r.syncHealthCheckLocked(model)

			logs.GetLogger().Infof("Registered new model: %s -> %s (local: %s)", modelID, mapping.Endpoint, mapping.LocalModel)
			if r.onModelAdded != nil {
				go func(m *RegisteredModel) {
					defer func() {
						if err := recover(); err != nil {
							logs.GetLogger().Errorf("[model_registry:onModelAdded] panic recovered: %v", err)
						}
					}()
					r.onModelAdded(m)
				}(model)
			}
		}
	}

	// Remove models that are no longer in config
	for modelID := range existingModels {
		if r.healthChecker != nil {
			r.healthChecker.UnregisterModel(modelID)
		}
		delete(r.models, modelID)
		logs.GetLogger().Infof("Removed model: %s", modelID)
		if r.onModelRemoved != nil {
			go func(id string) {
				defer func() {
					if err := recover(); err != nil {
						logs.GetLogger().Errorf("[model_registry:onModelRemoved] panic recovered: %v", err)
					}
				}()
				r.onModelRemoved(id)
			}(modelID)
		}
	}

	logs.GetLogger().Infof("Loaded %d models from configuration", len(r.models))
	return nil
}

// startWatcher starts the file system watcher for hot-reload
func (r *ModelRegistry) startWatcher() error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	r.watcher = watcher

	modelsPath := filepath.Join(r.configPath, "models.json")

	// Watch the config directory for changes
	if err := watcher.Add(r.configPath); err != nil {
		return err
	}

	go func() {
		defer func() {
			if err := recover(); err != nil {
				logs.GetLogger().Errorf("[model_registry:file_watcher] panic recovered: %v\n%s", err, debug.Stack())
			}
		}()

		debounceTimer := time.NewTimer(0)
		if !debounceTimer.Stop() {
			<-debounceTimer.C
		}

		for {
			select {
			case <-r.stopCh:
				return
			case event, ok := <-watcher.Events:
				if !ok {
					return
				}
				// Check if models.json was modified
				if filepath.Base(event.Name) == "models.json" {
					if event.Op&(fsnotify.Write|fsnotify.Create) != 0 {
						// Debounce rapid changes
						debounceTimer.Reset(500 * time.Millisecond)
					}
				}
			case <-debounceTimer.C:
				logs.GetLogger().Info("Detected models.json change, reloading configuration...")
				if err := r.loadConfig(); err != nil {
					logs.GetLogger().Errorf("Failed to reload model config: %v", err)
				}
			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				logs.GetLogger().Errorf("File watcher error: %v", err)
			}
		}
	}()

	logs.GetLogger().Infof("Watching for config changes at %s", modelsPath)
	return nil
}

// onHealthStatusChange handles health status changes from the health checker
func (r *ModelRegistry) onHealthStatusChange(modelID string, oldHealth, newHealth ModelHealth) {
	r.mu.Lock()

	model, exists := r.models[modelID]
	// A local-only model is not health-checked; a result can only be a check
	// that was in flight when it was made local-only.
	if !exists || model.LocalOnly {
		r.mu.Unlock()
		return
	}

	model.Health = newHealth
	model.HealthString = newHealth.String()
	model.UpdatedAt = time.Now()

	// Update model state based on health
	switch newHealth {
	case ModelHealthHealthy:
		if model.State == ModelStateLoading || model.State == ModelStateUnhealthy {
			model.State = ModelStateReady
			model.StateString = ModelStateReady.String()
		}
	case ModelHealthUnhealthy:
		model.State = ModelStateUnhealthy
		model.StateString = ModelStateUnhealthy.String()
	}

	logs.GetLogger().Infof("Model %s health changed: %s -> %s", modelID, oldHealth.String(), newHealth.String())

	// Copy callback references while holding lock
	onModelUpdated := r.onModelUpdated
	onHealthUpdate := r.onHealthUpdate

	// Build health map for callback while holding lock
	var healthMap map[string]string
	if onHealthUpdate != nil {
		healthMap = make(map[string]string, len(r.models))
		for id, m := range r.models {
			if m.Enabled {
				healthMap[id] = m.HealthString
			}
		}
	}

	modelCopy := *model
	r.mu.Unlock()

	// Call callbacks outside of lock to prevent deadlock
	if onModelUpdated != nil {
		go func(m *RegisteredModel) {
			defer func() {
				if err := recover(); err != nil {
					logs.GetLogger().Errorf("[model_registry:onModelUpdated] panic recovered: %v", err)
				}
			}()
			onModelUpdated(m)
		}(&modelCopy)
	}

	// Notify Swan Inference of health update
	if onHealthUpdate != nil && healthMap != nil {
		go func(hm map[string]string) {
			defer func() {
				if err := recover(); err != nil {
					logs.GetLogger().Errorf("[model_registry:onHealthUpdate] panic recovered: %v", err)
				}
			}()
			onHealthUpdate(hm)
		}(healthMap)
	}
}

// GetModel returns a registered model by ID
func (r *ModelRegistry) GetModel(modelID string) (*RegisteredModel, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	model, exists := r.models[modelID]
	if !exists {
		return nil, false
	}

	// Return a copy
	modelCopy := *model
	return &modelCopy, true
}

// GetAllModels returns all registered models
func (r *ModelRegistry) GetAllModels() []*RegisteredModel {
	r.mu.RLock()
	defer r.mu.RUnlock()

	models := make([]*RegisteredModel, 0, len(r.models))
	for _, model := range r.models {
		modelCopy := *model
		models = append(models, &modelCopy)
	}
	return models
}

// GetReadyModels returns models that are ready to serve requests
func (r *ModelRegistry) GetReadyModels() []*RegisteredModel {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var ready []*RegisteredModel
	for _, model := range r.models {
		if model.Enabled && (model.State == ModelStateReady || model.Health == ModelHealthHealthy || model.Health == ModelHealthDegraded) {
			modelCopy := *model
			ready = append(ready, &modelCopy)
		}
	}
	return ready
}

// GetReadyModelIDs returns IDs of models ready to serve requests
func (r *ModelRegistry) GetReadyModelIDs() []string {
	models := r.GetReadyModels()
	ids := make([]string, len(models))
	for i, m := range models {
		ids[i] = m.ID
	}
	return ids
}

// GetModelEndpoint returns the endpoint for a model if it's ready
func (r *ModelRegistry) GetModelEndpoint(modelID string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	model, exists := r.models[modelID]
	if !exists {
		return "", false
	}

	// Check if model is ready to serve
	if !model.Enabled {
		return "", false
	}

	// Allow degraded models to still serve (circuit breaker handles failures)
	if model.Health == ModelHealthUnhealthy && model.State == ModelStateUnhealthy {
		return "", false
	}

	return model.Endpoint, true
}

// GetLocalModelName returns the local model name for a model (e.g., Ollama model name)
// Returns empty string if not configured (use the model ID directly)
func (r *ModelRegistry) GetLocalModelName(modelID string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	model, exists := r.models[modelID]
	if !exists {
		return ""
	}

	return model.LocalModel
}

// GetModelAPIKey returns the API key for a model endpoint
// Returns empty string if not configured
func (r *ModelRegistry) GetModelAPIKey(modelID string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	model, exists := r.models[modelID]
	if !exists {
		return ""
	}

	return model.APIKey
}

// GetLocalBackend returns the backend the local gateway uses for a model,
// when models.json gives it one apart from the hub's.
func (r *ModelRegistry) GetLocalBackend(modelID string) (endpoint, apiKey string, ok bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	model, exists := r.models[modelID]
	if !exists || model.LocalEndpoint == "" {
		return "", "", false
	}
	return model.LocalEndpoint, model.LocalAPIKey, true
}

// EnableModel enables a model for serving
// SetModelLimits records limits set through the API, so the model's status
// shows them at once and the reload that follows the write to models.json
// finds nothing changed.
func (r *ModelRegistry) SetModelLimits(modelID string, limits ModelLimits) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	model, ok := r.models[modelID]
	if !ok {
		return false
	}
	model.MaxConcurrent = limits.MaxConcurrent
	model.RPM = limits.RPM
	model.UpdatedAt = time.Now()
	return true
}

func (r *ModelRegistry) EnableModel(modelID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	model, exists := r.models[modelID]
	if !exists {
		return ErrModelNotFound
	}

	enableLocked(model)
	model.UpdatedAt = time.Now()
	if r.healthChecker != nil {
		r.healthChecker.SetProbeExempt(modelID, probeExempt(model))
	}

	logs.GetLogger().Infof("Enabled model: %s", modelID)
	return nil
}

// enableLocked and disableLocked change a model's enabled state; the caller
// holds r.mu.
func enableLocked(model *RegisteredModel) {
	model.Enabled = true

	// DisableModel sets State as well as the flag, and nothing else clears it:
	// onHealthStatusChange only promotes Loading or Unhealthy to Ready, and
	// deliberately leaves a disabled model disabled so a health check cannot
	// silently undo an operator's decision. Without restoring State here, a
	// re-enabled model serves and registers normally while reporting
	// state "disabled" for the life of the process — which reads as an outage
	// that is not happening.
	//
	// The state is derived from health rather than assumed Ready, so enabling a
	// model whose backend is down does not claim otherwise. Unknown health
	// becomes Loading, which the next check resolves.
	if model.State == ModelStateDisabled && model.LocalOnly {
		model.State = ModelStateReady
		model.StateString = model.State.String()
	} else if model.State == ModelStateDisabled {
		switch model.Health {
		case ModelHealthHealthy, ModelHealthDegraded:
			model.State = ModelStateReady
		case ModelHealthUnhealthy:
			model.State = ModelStateUnhealthy
		default:
			model.State = ModelStateLoading
		}
		model.StateString = model.State.String()
	}
}

// probeExempt reports whether the health checker should spend no engine probe
// on a model. A local-only model's backend is reserved for the operator, and a
// disabled one is not offered to the hub, so a completion against either buys
// nothing. Recovery of a model the self-check disabled is the self-check's own
// probe, not this one.
func probeExempt(model *RegisteredModel) bool {
	return model.LocalOnly || !model.Enabled
}

// initialState is a newly configured model's state. A hub model starts
// Loading and becomes Ready once a health check passes. A local-only model is
// never health-checked — see local_backend.go — so it is Ready as soon as it is
// configured; the gateway's own requests report how its backend is doing.
func initialState(model *RegisteredModel) ModelState {
	if model.LocalOnly {
		return ModelStateReady
	}
	return ModelStateLoading
}

// syncHealthCheckLocked registers a model with the health checker, or removes
// it when it is local-only. The caller holds r.mu.
func (r *ModelRegistry) syncHealthCheckLocked(model *RegisteredModel) {
	if r.healthChecker == nil {
		return
	}
	if model.LocalOnly {
		r.healthChecker.UnregisterModel(model.ID)
		return
	}
	r.healthChecker.SetProbeExempt(model.ID, probeExempt(model))
	r.healthChecker.RegisterModel(model.ID, model.Endpoint, model.APIKey, model.LocalModel, model.Category)
}

func disableLocked(model *RegisteredModel) {
	model.Enabled = false
	model.State = ModelStateDisabled
	model.StateString = ModelStateDisabled.String()
}

// IsModelEnabled reports a model's enabled flag, and whether the registry knows
// the model at all — a caller acting on stale information must be able to tell
// "disabled" from "gone".
func (r *ModelRegistry) IsModelEnabled(modelID string) (enabled bool, known bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	model, exists := r.models[modelID]
	if !exists {
		return false, false
	}
	return model.Enabled, true
}

func (r *ModelRegistry) DisableModel(modelID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	model, exists := r.models[modelID]
	if !exists {
		return ErrModelNotFound
	}

	disableLocked(model)
	model.UpdatedAt = time.Now()
	if r.healthChecker != nil {
		r.healthChecker.SetProbeExempt(modelID, probeExempt(model))
	}

	logs.GetLogger().Infof("Disabled model: %s", modelID)
	return nil
}

// ReloadConfig manually triggers a configuration reload
func (r *ModelRegistry) ReloadConfig() error {
	logs.GetLogger().Info("Manual config reload requested")
	return r.loadConfig()
}

// GetStatusSummary returns a summary of model statuses
func (r *ModelRegistry) GetStatusSummary() map[string]interface{} {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var total, ready, unhealthy, disabled int
	for _, model := range r.models {
		total++
		switch {
		case !model.Enabled:
			disabled++
		case model.State == ModelStateReady || model.Health == ModelHealthHealthy:
			ready++
		case model.State == ModelStateUnhealthy || model.Health == ModelHealthUnhealthy:
			unhealthy++
		}
	}

	return map[string]interface{}{
		"total":     total,
		"ready":     ready,
		"unhealthy": unhealthy,
		"disabled":  disabled,
	}
}

// Custom errors
var (
	ErrModelNotFound = &ModelError{Message: "model not found"}
)

type ModelError struct {
	Message string
}

func (e *ModelError) Error() string {
	return e.Message
}
