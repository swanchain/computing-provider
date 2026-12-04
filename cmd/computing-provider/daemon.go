package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/filswan/go-mcs-sdk/mcs/api/common/logs"
	"github.com/gin-contrib/pprof"
	"github.com/gin-gonic/gin"
	"github.com/swanchain/computing-provider-v2/build"
	"github.com/swanchain/computing-provider-v2/conf"
	"github.com/swanchain/computing-provider-v2/internal/alerts"
	"github.com/swanchain/computing-provider-v2/internal/computing"
	"github.com/swanchain/computing-provider-v2/internal/dashboard"
	"github.com/swanchain/computing-provider-v2/internal/logging"
	"github.com/swanchain/computing-provider-v2/internal/logview"
	"github.com/swanchain/computing-provider-v2/util"
	"github.com/urfave/cli/v2"
)

var runCmd = &cli.Command{
	Name:  "run",
	Usage: "Start the computing provider",
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:  "host",
			Usage: "API listen address (use 0.0.0.0 only on a trusted network)",
			Value: "127.0.0.1",
		},
		&cli.BoolFlag{
			Name:  "pprof",
			Usage: "serve Go profiling at /debug/pprof (viewer or control token required)",
		},
		&cli.BoolFlag{
			Name:  "no-auth",
			Usage: "skip the dashboard control token; loopback --host only, and every local user can then control the node",
		},
	},
	Action: func(cctx *cli.Context) error {
		return runDaemon(cctx)
	},
}

// checkDockerAvailable checks if Docker is available and responding with a timeout
// Returns true if Docker is available, false otherwise
func checkDockerAvailable() bool {
	// Check if docker command exists
	if _, err := exec.LookPath("docker"); err != nil {
		return false
	}

	// Check if Docker daemon is responding with timeout
	cmd := exec.Command("docker", "info")
	if err := cmd.Start(); err != nil {
		return false
	}

	done := make(chan error)
	go func() { done <- cmd.Wait() }()

	select {
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		return false
	case err := <-done:
		if err != nil {
			return false
		}
	}

	return true
}

// runDaemon starts the computing provider daemon
func runDaemon(cctx *cli.Context) error {
	logs.GetLogger().Info("Starting computing provider...")
	cpRepoPath, _ := os.LookupEnv("CP_PATH")

	// Check Docker availability (optional for Inference-only mode)
	dockerAvailable := checkDockerAvailable()

	if !dockerAvailable {
		logs.GetLogger().Info("Docker not available - running in Inference-only mode (Ollama)")
	}

	if err := conf.InitConfig(cpRepoPath, true); err != nil {
		logs.GetLogger().Fatal(err)
	}
	if err := logging.Setup(conf.GetConfig().Log); err != nil {
		logs.GetLogger().Warnf("Failed to configure logging, continuing with defaults: %v", err)
	}
	controlToken, tokenPath, err := dashboard.EnsureAccessToken(cpRepoPath)
	if err != nil {
		return fmt.Errorf("initialize dashboard access token: %w", err)
	}
	if cctx.Bool("no-auth") {
		if !isLoopbackHost(cctx.String("host")) {
			return fmt.Errorf("--no-auth is only allowed with a loopback --host, not %q: without the token anyone who can reach the port can take models out of service", cctx.String("host"))
		}
		dashboard.SetAuthDisabled(true)
		logs.GetLogger().Warn("Dashboard control token disabled (--no-auth): any process on this machine can change the node")
	} else {
		logs.GetLogger().Infof("Dashboard control token: %s", tokenPath)
	}
	viewerToken, err := dashboard.LoadViewerToken(cpRepoPath)
	if err != nil {
		return fmt.Errorf("load viewer token: %w", err)
	}
	if viewerToken != "" {
		logs.GetLogger().Infof("Read-only viewer token: %s", filepath.Join(cpRepoPath, dashboard.ViewerTokenFile))
	}
	tokens := dashboard.Tokens{Operator: controlToken, Viewer: viewerToken}
	logs.GetLogger().Info("Your config file is:", filepath.Join(cpRepoPath, "config.toml"))
	logs.GetLogger().Infof("Logging to %s (rotate at %dMB, keep %d)",
		conf.GetConfig().Log.Dir, conf.GetConfig().Log.MaxSizeMB, conf.GetConfig().Log.MaxBackups)

	// Check if private_key was copied from another machine
	if err := computing.CheckMachineIdentity(cpRepoPath); err != nil {
		logs.GetLogger().Fatal(err)
	}

	// Start Inference mode (Swan Inference marketplace) if enabled
	nodeID := computing.GetNodeId(cpRepoPath)
	inferenceService := computing.NewInferenceService(nodeID, cpRepoPath)
	if err := inferenceService.Start(); err != nil {
		logs.GetLogger().Errorf("Failed to start Inference service: %v", err)
	}
	modelPrices := computing.NewModelPriceCatalog(conf.GetConfig().Inference.ServiceURL)
	// The platform's own account of what this provider served and earned. The
	// node's counters reset on restart, so they cannot answer "what have I
	// earned" — only "what has this process served".
	providerStats := computing.NewProviderStatsClient(
		conf.GetConfig().Inference.ServiceURL, conf.GetConfig().Inference.ApiKey)

	// The context window the hub assumes for each model, shown locally where
	// the backend reports none. Refreshed in the background so a status call
	// or a registration never waits on the platform.
	go func() {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			if models, err := providerStats.Models(ctx); err == nil {
				inferenceService.SetHubContexts(models)
			} else {
				logs.GetLogger().Debugf("hub context windows unavailable: %v", err)
			}
			cancel()
			time.Sleep(10 * time.Minute)
		}
	}()

	// Record the platform's lifetime earnings with every metrics snapshot, so
	// the earnings series can be differenced from the ledger that governs
	// rather than recomputed from token counts at published rates. The client
	// caches, so this costs one upstream call every couple of minutes at most.
	inferenceService.SetPlatformEarningsProvider(func() (float64, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		stats, err := providerStats.Stats(ctx)
		if err != nil || stats == nil {
			return 0, false
		}
		return stats.TotalEarningsUSDC, true
	})

	gin.SetMode(gin.ReleaseMode)
	r := gin.Default()
	configureEncodedPathParameters(r)
	// No CORS headers: the dashboard reaches the API through its own
	// same-origin proxy, and "Access-Control-Allow-Origin: *" let any web page
	// the operator visited read every monitoring route. The Host check stops a
	// DNS-rebinding page from posing as same-origin instead.
	r.Use(dashboard.AllowedHosts(cctx.String("host")), dashboard.SameOriginWrites(cctx.String("host")))
	if cctx.Bool("pprof") {
		// Off by default, and never open: goroutine dumps and the command
		// line describe the node to whoever can reach the port.
		pprof.RouteRegister(r.Group("", tokens.RequireRole(dashboard.RoleViewer)), "/debug/pprof")
	}

	router := r.Group("/api/v1/computing")
	router.Use(tokens.ProtectWrites())
	// Reads that carry account identifiers, log lines or upstream error
	// bodies. The API may listen on more than loopback, so these need at
	// least the viewer role; the plain monitoring routes stay open.
	sensitiveRouter := router.Group("/inference", tokens.RequireRole(dashboard.RoleViewer))
	settingsRouter := router.Group("/inference/settings")
	settingsRouter.Use(tokens.RequireRole(dashboard.RoleOperator))
	// The node's own log, for the dashboard's Logs tab. Behind the viewer
	// role even though it only reads: log lines carry request IDs, backend
	// endpoints and upstream error bodies, and the API may listen on more
	// than loopback.
	sensitiveRouter.GET("/logs", func(c *gin.Context) {
		q, err := logQuery(c)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		res, err := logview.Read(conf.GetConfig().Log.Dir, q)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, res)
	})
	settingsRouter.GET("", func(c *gin.Context) {
		settings, err := conf.LoadDashboardSettings(cpRepoPath)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, settings)
	})
	settingsRouter.PUT("/alerts", func(c *gin.Context) {
		var settings conf.AlertSettings
		if err := c.ShouldBindJSON(&settings); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid alert settings"})
			return
		}
		if err := conf.UpdateAlertSettings(cpRepoPath, settings); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "saved", "restart_required": true})
	})
	settingsRouter.PUT("/self-check", func(c *gin.Context) {
		var settings conf.SelfCheckSettings
		if err := c.ShouldBindJSON(&settings); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid self-check settings"})
			return
		}
		if err := conf.UpdateSelfCheckSettings(cpRepoPath, settings); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "saved", "restart_required": true})
	})
	settingsRouter.PUT("/logging", func(c *gin.Context) {
		var settings conf.LogSettings
		if err := c.ShouldBindJSON(&settings); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid logging settings"})
			return
		}
		if err := conf.UpdateLogSettings(cpRepoPath, settings); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "saved", "restart_required": true})
	})
	settingsRouter.PUT("/limits", func(c *gin.Context) {
		var settings conf.RequestLimitSettings
		if err := c.ShouldBindJSON(&settings); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request limits"})
			return
		}
		if err := conf.UpdateRequestLimitSettings(cpRepoPath, settings); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		inferenceService.SetGlobalRateLimit(settings.RequestsPerSecond)
		inferenceService.SetGlobalConcurrencyLimit(settings.MaxConcurrent)
		c.JSON(http.StatusOK, gin.H{"status": "saved", "restart_required": false})
	})
	settingsRouter.PUT("/models", func(c *gin.Context) {
		var request struct {
			Models []conf.DashboardModel `json:"models"`
		}
		if err := c.ShouldBindJSON(&request); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid model settings"})
			return
		}
		if err := conf.UpdateDashboardModels(cpRepoPath, request.Models); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if err := inferenceService.ReloadModels(); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "settings saved but model reload failed: " + err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "saved", "restart_required": false})
	})

	// Inference metrics endpoints
	router.GET("/inference/metrics", func(c *gin.Context) {
		metrics := inferenceService.GetMetrics()
		if metrics == nil {
			c.JSON(503, gin.H{"error": "Inference service not running"})
			return
		}
		c.JSON(200, metrics)
	})
	router.GET("/inference/metrics/prometheus", func(c *gin.Context) {
		prometheusMetrics := inferenceService.GetMetricsPrometheus()
		if prometheusMetrics == "" {
			c.String(503, "# Inference service not running\n")
			return
		}
		c.Header("Content-Type", "text/plain; charset=utf-8")
		c.String(200, prometheusMetrics)
	})
	router.GET("/inference/status", func(c *gin.Context) {
		c.JSON(200, gin.H{
			"connected":         inferenceService.IsConnected(),
			"active_models":     inferenceService.GetActiveModels(),
			"registered_models": inferenceService.GetRegisteredModels(),
			// The hub's own list, from the register ack. It can differ from
			// registered_models above, which is what this node sent; a model
			// in one and not the other receives no traffic. Null until a hub
			// new enough to report it has acked a registration.
			"hub_registered_models": inferenceService.GetHubRegisteredModels(),
			"auto_disabled_models":  inferenceService.AutoDisabledModels(),
			"upgrade_available":     inferenceService.GetUpgradeAvailable(),
			// How often each model has left the registered set since the
			// daemon started, and why it last did; a model that flaps is
			// unavailable to consumers for those minutes.
			"registration_drops": inferenceService.GetRegistrationDrops(),
			// The build actually serving requests, which is what the operator
			// needs to see. `update` replaces the binary without restarting, so
			// after an update this deliberately keeps reporting the old version
			// until the provider is restarted — the same version the platform
			// was told at registration.
			"version": build.BuildVersion,
			// The node's own name, so the dashboard can say which machine its
			// usage figures describe: earnings are provider-wide, usage is not.
			"node_name": conf.GetConfig().API.NodeName,
			"peers":     peerNames(conf.GetConfig().Peers),
			"build":     build.UserVersion(),
		})
	})

	// The provider's other machines, read from each peer's own read-only
	// status and model list, so the overview can show what they serve.
	router.GET("/inference/peers", func(c *gin.Context) {
		c.JSON(200, gin.H{"peers": fetchPeerNodes(c.Request.Context(), conf.GetConfig().Peers)})
	})
	// One page of a peer's request history, for the Transactions view's
	// machine selector. Read-only, like this node's own /requests.
	router.GET("/inference/peers/:name/requests", func(c *gin.Context) {
		page, ok, err := fetchPeerRequests(c.Request.Context(), conf.GetConfig().Peers, c.Param("name"), c.Request.URL.Query())
		switch {
		case !ok:
			c.JSON(404, gin.H{"error": "no peer named " + c.Param("name")})
		case err != nil:
			c.JSON(502, gin.H{"error": c.Param("name") + ": " + err.Error()})
		default:
			c.Data(200, "application/json; charset=utf-8", page)
		}
	})

	// Any read-only view of a peer, so every per-machine page of the
	// dashboard can show another machine. The path is matched against a fixed
	// list of reads; the peer's log needs the viewer role here as this node's
	// own log does.
	viewer := tokens.RequireRole(dashboard.RoleViewer)
	router.GET("/inference/peers/:name/read/*path", func(c *gin.Context) {
		prefix := "/read/"
		escaped := c.Request.URL.EscapedPath()
		i := strings.Index(escaped, prefix)
		if i < 0 {
			c.JSON(404, gin.H{"error": "not a peer read"})
			return
		}
		path := escaped[i+len(prefix):]
		if peerReadNeedsViewer[path] {
			if viewer(c); c.IsAborted() {
				return
			}
		}
		body, ok, err := fetchPeerRead(c.Request.Context(), conf.GetConfig().Peers, c.Param("name"), path, c.Request.URL.RawQuery)
		switch {
		case !ok:
			c.JSON(404, gin.H{"error": "no such peer or not a permitted read"})
		case err != nil:
			c.JSON(502, gin.H{"error": c.Param("name") + ": " + err.Error()})
		default:
			c.Data(200, "application/json; charset=utf-8", body)
		}
	})

	// Everything serving models that this node can show: its own backends,
	// whatever engine runs them, and the provider's other nodes. Each answers
	// the same views, so the dashboard reads one shape for all of them.
	router.GET("/inference/suppliers", func(c *gin.Context) {
		c.JSON(200, listSuppliers(c.Request.Context(), inferenceService, localMachineName(), conf.GetConfig().Peers))
	})
	// One view of one supplier. The ID holds a URL for a backend, so it is
	// sent as a single escaped path segment.
	router.GET("/inference/suppliers/:id/:view", func(c *gin.Context) {
		id, view := c.Param("id"), c.Param("view")
		self := localMachineName()
		// A peer's log needs the viewer role, as this node's own log does;
		// this node's own is checked where it is served.
		if view == "logs" && strings.HasPrefix(id, computing.SupplierNode+":") && id != computing.NodeSupplierID(self) {
			if viewer(c); c.IsAborted() {
				return
			}
		}
		limit, _ := strconv.Atoi(c.DefaultQuery("limit", "25"))
		offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
		status, body, localPath := supplierView(c.Request.Context(), inferenceService, self, conf.GetConfig().Peers, id, view, computing.SupplierViewQuery{
			Limit: limit, Offset: offset, Model: c.Query("model"), Source: c.Query("source"), Window: c.DefaultQuery("window", "15m"),
		}, c.Request.URL.RawQuery)
		if localPath != "" {
			// This node's own view is a read it already serves. The caller is
			// sent there rather than served from here, so that route's own
			// access rules decide: its log needs the viewer role.
			target := "/api/v1/computing/inference/" + localPath
			if c.Request.URL.RawQuery != "" {
				target += "?" + c.Request.URL.RawQuery
			}
			c.Redirect(http.StatusTemporaryRedirect, target)
			return
		}
		if raw, ok := body.(json.RawMessage); ok {
			c.Data(status, "application/json; charset=utf-8", raw)
			return
		}
		c.JSON(status, body)
	})

	// Model management endpoints
	router.GET("/inference/models", func(c *gin.Context) {
		models := inferenceService.GetAllModels()
		summary := inferenceService.GetModelsSummary()
		modelIDs := make([]string, 0, len(models))
		for _, model := range models {
			modelIDs = append(modelIDs, model.ID)
		}
		prices, err := modelPrices.Prices(c.Request.Context(), modelIDs)
		if err != nil {
			logs.GetLogger().Debugf("Model pricing is temporarily unavailable: %v", err)
		}
		// A short rolling health record per model, so each row can show whether
		// it has been steady or flapping rather than only its state right now.
		healthLog := make(map[string][]string, len(models))
		for _, model := range models {
			if log := inferenceService.ModelHealthLog(model.ID); len(log) > 0 {
				healthLog[model.ID] = log
			}
		}
		c.JSON(200, gin.H{
			"models":     models,
			"summary":    summary,
			"prices":     prices,
			"health_log": healthLog,
			// Which window is reported upstream for each model and where it came
			// from, so an operator can see an unreported window without reading
			// the log (#75).
			"contexts": inferenceService.ModelContexts(),
			// The concurrency each model is declared to the hub with: its own
			// max_concurrent, else the default, capped by the global limit.
			"capacity": inferenceService.ModelCapacities(),
		})
	})
	// A model's own limits, kept in its models.json entry. Zero returns a
	// field to the global default. Hub requests over either answer 429 at once,
	// never queue: the hub reassigns a refused request, while a queued one runs
	// into its first-chunk timeout and counts as a failure.
	router.POST("/inference/models/:model_id/limits", func(c *gin.Context) {
		modelID := c.Param("model_id")
		var req struct {
			MaxConcurrent *int     `json:"max_concurrent"`
			RPM           *float64 `json:"rpm"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(400, gin.H{"error": "invalid request body"})
			return
		}
		limits := inferenceService.ModelLimitsFor(modelID)
		if req.MaxConcurrent != nil {
			limits.MaxConcurrent = *req.MaxConcurrent
		}
		if req.RPM != nil {
			limits.RPM = *req.RPM
		}
		if err := inferenceService.SetModelLimits(modelID, limits); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"status": "model limits updated", "model_id": modelID, "limits": limits})
	})
	// Moving a model between the hub and the local gateway: local_only in
	// models.json. Operator only; it decides what this node offers.
	router.POST("/inference/models/:model_id/placement", tokens.RequireRole(dashboard.RoleOperator), func(c *gin.Context) {
		modelID := c.Param("model_id")
		var req struct {
			LocalOnly *bool `json:"local_only"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || req.LocalOnly == nil {
			c.JSON(400, gin.H{"error": "local_only is required"})
			return
		}
		if err := inferenceService.SetModelPlacement(modelID, *req.LocalOnly); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		logs.GetLogger().Infof("Model %s moved to %s by operator", modelID, map[bool]string{true: "local only", false: "the hub"}[*req.LocalOnly])
		c.JSON(200, gin.H{"status": "ok", "model_id": modelID, "local_only": *req.LocalOnly})
	})
	router.GET("/inference/models/:model_id", func(c *gin.Context) {
		modelID := c.Param("model_id")
		model, ok := inferenceService.GetModelStatus(modelID)
		if !ok {
			c.JSON(404, gin.H{"error": "model not found"})
			return
		}
		c.JSON(200, model)
	})
	router.GET("/inference/models/:model_id/health", func(c *gin.Context) {
		modelID := c.Param("model_id")
		health, ok := inferenceService.GetModelHealth(modelID)
		if !ok {
			c.JSON(404, gin.H{"error": "model not found"})
			return
		}
		c.JSON(200, health)
	})
	router.GET("/inference/health", func(c *gin.Context) {
		health := inferenceService.GetAllModelHealth()
		c.JSON(200, health)
	})
	router.POST("/inference/models/:model_id/enable", func(c *gin.Context) {
		modelID := c.Param("model_id")
		if err := inferenceService.EnableModel(modelID); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"status": "enabled", "model_id": modelID})
	})
	router.POST("/inference/models/:model_id/disable", func(c *gin.Context) {
		modelID := c.Param("model_id")
		if err := inferenceService.DisableModel(modelID); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"status": "disabled", "model_id": modelID})
	})
	router.POST("/inference/models/:model_id/healthcheck", func(c *gin.Context) {
		modelID := c.Param("model_id")
		inferenceService.ForceHealthCheck(modelID)
		c.JSON(200, gin.H{"status": "health check triggered", "model_id": modelID})
	})
	router.POST("/inference/models/reload", func(c *gin.Context) {
		if err := inferenceService.ReloadModels(); err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"status": "models reloaded"})
	})

	// Request management endpoints
	router.GET("/inference/ratelimit", func(c *gin.Context) {
		metrics := inferenceService.GetRateLimiterMetrics()
		if metrics == nil {
			c.JSON(503, gin.H{"error": "Rate limiter not available"})
			return
		}
		c.JSON(200, metrics)
	})
	router.GET("/inference/concurrency", func(c *gin.Context) {
		metrics := inferenceService.GetConcurrencyMetrics()
		if metrics == nil {
			c.JSON(503, gin.H{"error": "Concurrency limiter not available"})
			return
		}
		c.JSON(200, metrics)
	})
	router.GET("/inference/retries", func(c *gin.Context) {
		metrics := inferenceService.GetRetryMetrics()
		if metrics == nil {
			c.JSON(503, gin.H{"error": "Retry policy not available"})
			return
		}
		c.JSON(200, metrics)
	})
	router.GET("/inference/request-management", func(c *gin.Context) {
		status := inferenceService.GetRequestManagementStatus()
		c.JSON(200, status)
	})
	router.POST("/inference/ratelimit/global", func(c *gin.Context) {
		var req struct {
			Rate float64 `json:"rate"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(400, gin.H{"error": "invalid request body"})
			return
		}
		if req.Rate <= 0 {
			c.JSON(400, gin.H{"error": "rate must be positive"})
			return
		}
		inferenceService.SetGlobalRateLimit(req.Rate)
		c.JSON(200, gin.H{"status": "rate limit updated", "rate": req.Rate})
	})
	router.POST("/inference/ratelimit/model/:model_id", func(c *gin.Context) {
		modelID := c.Param("model_id")
		var req struct {
			Rate  float64  `json:"rate"`
			Burst int      `json:"burst"`
			RPM   *float64 `json:"rpm"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(400, gin.H{"error": "invalid request body"})
			return
		}
		if req.RPM != nil {
			// Per-minute form: saved to models.json and kept across restarts.
			limits := inferenceService.ModelLimitsFor(modelID)
			limits.RPM = *req.RPM
			if err := inferenceService.SetModelLimits(modelID, limits); err != nil {
				c.JSON(400, gin.H{"error": err.Error()})
				return
			}
			c.JSON(200, gin.H{"status": "model rate limit updated", "model_id": modelID, "rpm": *req.RPM})
			return
		}
		// Per-second form with an explicit burst: this process only.
		if req.Rate <= 0 || req.Burst <= 0 {
			c.JSON(400, gin.H{"error": "rate and burst must be positive, or send rpm"})
			return
		}
		inferenceService.SetModelRateLimit(modelID, req.Rate, req.Burst)
		c.JSON(200, gin.H{"status": "model rate limit updated", "model_id": modelID, "rate": req.Rate, "burst": req.Burst})
	})
	router.POST("/inference/concurrency/global", func(c *gin.Context) {
		var req struct {
			Max int `json:"max"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(400, gin.H{"error": "invalid request body"})
			return
		}
		if req.Max <= 0 {
			c.JSON(400, gin.H{"error": "max must be positive"})
			return
		}
		inferenceService.SetGlobalConcurrencyLimit(req.Max)
		c.JSON(200, gin.H{"status": "concurrency limit updated", "max": req.Max})
	})
	router.POST("/inference/concurrency/model/:model_id", func(c *gin.Context) {
		modelID := c.Param("model_id")
		var req struct {
			Max int `json:"max"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(400, gin.H{"error": "invalid request body"})
			return
		}
		// Saved to models.json and declared to the hub; 0 restores the default.
		limits := inferenceService.ModelLimitsFor(modelID)
		limits.MaxConcurrent = req.Max
		if err := inferenceService.SetModelLimits(modelID, limits); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"status": "model concurrency limit updated", "model_id": modelID, "max": req.Max})
	})

	// Traffic over a recent window as source -> model -> backend links, with
	// every configured backend's state, for the dashboard's Routing view.
	router.GET("/inference/routes", func(c *gin.Context) {
		routes := inferenceService.Routes(c.DefaultQuery("window", "15m"))
		// scope=all adds every peer's own route map, each link and backend
		// tagged with its machine.
		if c.Query("scope") == "all" {
			c.JSON(200, mergeRoutes(c.Request.Context(), routes, localMachineName(), conf.GetConfig().Peers))
			return
		}
		c.JSON(200, routes)
	})

	// Request history across this node and its peers, with any number of
	// machines, models and sources, merged newest first. Read-only, like
	// /requests; each machine is read with the single-value filters it knows.
	router.GET("/inference/requests/merged", func(c *gin.Context) {
		limit, _ := strconv.Atoi(c.DefaultQuery("limit", "25"))
		offset, _ := strconv.Atoi(c.DefaultQuery("offset", "0"))
		page, err := mergeRequests(c.Request.Context(), inferenceService.QueryRequestHistory, localMachineName(), conf.GetConfig().Peers, mergedQuery{
			Machines: c.QueryArray("machine"), Models: c.QueryArray("model"), Sources: c.QueryArray("source"),
			Limit: limit, Offset: offset,
		})
		if err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, page)
	})

	// Request history endpoint
	router.GET("/inference/requests", func(c *gin.Context) {
		limit, err := strconv.Atoi(c.DefaultQuery("limit", "100"))
		if err != nil || limit <= 0 {
			limit = 100
		}
		if limit > 1000 {
			limit = 1000
		}

		offset, err := strconv.Atoi(c.DefaultQuery("offset", "0"))
		if err != nil || offset < 0 {
			offset = 0
		}

		// An unrecognised source is rejected rather than quietly matching
		// nothing: an empty table is indistinguishable from "no such traffic",
		// and a typo would read as a working filter.
		source := c.Query("source")
		switch computing.RequestSource(source) {
		case "", computing.SourceHub, computing.SourceHealth, computing.SourceSelfCheck, computing.SourceLocal:
		default:
			c.JSON(400, gin.H{"error": "unknown source", "valid": []string{
				string(computing.SourceHub), string(computing.SourceHealth), string(computing.SourceSelfCheck), string(computing.SourceLocal),
			}})
			return
		}

		page := inferenceService.QueryRequestHistory(computing.RequestHistoryQuery{
			Limit:  limit,
			Offset: offset,
			Model:  c.Query("model"),
			Source: source,
		})
		c.JSON(200, page)
	})

	// Model detailed metrics endpoint
	router.GET("/inference/models/:model_id/metrics", func(c *gin.Context) {
		modelID := c.Param("model_id")
		metrics := inferenceService.GetModelDetailedMetrics(modelID)
		if metrics == nil || len(metrics) == 0 {
			c.JSON(404, gin.H{"error": "model not found"})
			return
		}
		if price, ok, err := modelPrices.Price(c.Request.Context(), modelID); err == nil && ok {
			metrics["price"] = price
		} else if err != nil {
			logs.GetLogger().Debugf("Model pricing is temporarily unavailable: %v", err)
		}
		c.JSON(200, metrics)
	})

	// Earnings, computed from this node's own served-token counters at the
	// provider payout rates. Probes never reach those counters, so the node
	// cannot bill itself for checking itself.
	router.GET("/inference/earnings", func(c *gin.Context) {
		earnings := computing.CalculateEarnings(c.Request.Context(), inferenceService.GetMetrics(), modelPrices, providerStats)
		c.JSON(200, earnings)
	})

	// Earnings over time. The platform's own earnings history is the figure
	// that is paid, split by model from its settlement records, so it is used
	// whenever it can be read. The node's estimate, priced from its own stored
	// history, is the fallback, and the response says which one it is and why.
	// Windows longer than the retained local history report what they cover.
	router.GET("/inference/earnings/history", func(c *gin.Context) {
		durationStr := c.DefaultQuery("duration", "24h")
		nodeOnly := c.Query("scope") == "node"
		var platformErr string
		if span, bucketSpan, ok := computing.PlatformSpans(durationStr); ok && !nodeOnly && c.Query("source") != computing.EarningsSourceLocal {
			h, err := providerStats.EarningsHistory(c.Request.Context(), span, bucketSpan)
			if err == nil {
				c.JSON(200, computing.PlatformSeries(h, durationStr))
				return
			}
			platformErr = err.Error()
		}
		duration, err := time.ParseDuration(durationStr)
		if err != nil {
			// 30d is not a Go duration, but it is the window an operator asks
			// for, so it is accepted rather than rejected as malformed.
			switch durationStr {
			case "7d":
				duration = 7 * 24 * time.Hour
			case "30d":
				duration = 30 * 24 * time.Hour
			default:
				c.JSON(400, gin.H{"error": "invalid duration"})
				return
			}
		}
		// Display bucket. The samples themselves are always fetched at the
		// finest resolution: the deltas have to be computed before any
		// down-sampling, or a restart inside a bucket swallows the traffic that
		// preceded it.
		// Anything past a day is bucketed by day. An hourly bucket over a week
		// is 168 bars in the width of 24, too thin to hover and too fine to
		// read a trend from, and it labels a multi-day window with times.
		bucket := time.Hour
		if duration > 24*time.Hour {
			bucket = 24 * time.Hour
		}
		points, err := inferenceService.GetMetricsHistory(duration, time.Minute)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		calculate := computing.CalculateEarningsHistory
		if nodeOnly {
			calculate = computing.CalculateNodeEarningsHistory
		}
		series := calculate(c.Request.Context(), points, inferenceService.GetMetrics(), modelPrices, durationStr, bucket)
		series.PlatformError = platformErr
		c.JSON(200, series)
	})

	// Usage over time by source: routed work, probes, local clients, and work
	// the model servers did that never passed through the node. Bucketed the
	// same way as earnings so the two charts line up.
	router.GET("/inference/usage/history", func(c *gin.Context) {
		durationStr := c.DefaultQuery("duration", "24h")
		var window, bucket time.Duration
		switch durationStr {
		case "24h":
			window, bucket = 24*time.Hour, time.Hour
		case "7d":
			window, bucket = 7*24*time.Hour, 24*time.Hour
		case "30d":
			window, bucket = 30*24*time.Hour, 24*time.Hour
		default:
			c.JSON(400, gin.H{"error": "duration must be 24h, 7d or 30d"})
			return
		}
		series, err := inferenceService.UsageHistory(durationStr, window, bucket)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		if port := conf.GetConfig().Inference.GatewayPort(); port > 0 {
			series.LocalGateway = fmt.Sprintf("http://127.0.0.1:%d/v1", port)
		}
		// scope=all adds the provider's other nodes, so usage covers the same
		// machines the account-wide earnings do. Peers are only read.
		if peers := conf.GetConfig().Peers; c.Query("scope") == "all" && len(peers) > 0 {
			got, errs := fetchPeerUsage(c.Request.Context(), peers, durationStr)
			series = computing.CombineUsage(conf.GetConfig().API.NodeName, series, got, errs)
		}
		c.JSON(200, series)
	})

	// The platform's per-model view of this provider beside the node's own
	// registered list. A model this node registers that the platform does not
	// hold as offered can still be sent requests, but is missing from the
	// platform's offerings and may not be credited; nothing else shows it.
	// The accounts behind each CLIProxyAPI instance: plan, usage windows,
	// cooldowns and credential expiry, read from the proxies themselves.
	// Open like the other monitoring reads: it carries no credentials (API
	// keys are masked to their last four characters), and an operator checking
	// whether a sign-in is cooling down should not have to unlock first. The
	// actions below still need the operator token.
	router.GET("/inference/proxy-accounts", func(c *gin.Context) {
		c.JSON(200, inferenceService.ProxyAccounts(c.Request.Context()))
	})

	// Disabling, re-enabling and removing a proxy login. Operator only: these
	// change which accounts serve the node's traffic. A removed login's auth
	// file is copied under $CP_PATH/proxy-removed first.
	proxyAdmin := router.Group("/inference/proxy-accounts", tokens.RequireRole(dashboard.RoleOperator))
	proxyAccountError := func(c *gin.Context, err error) {
		if errors.Is(err, computing.ErrProxyAccountNotFound) {
			c.JSON(404, gin.H{"error": err.Error()})
			return
		}
		c.JSON(502, gin.H{"error": err.Error()})
	}
	proxyAdmin.POST("/status", func(c *gin.Context) {
		var req struct {
			Endpoint string `json:"endpoint"`
			File     string `json:"file"`
			Disabled *bool  `json:"disabled"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || req.Disabled == nil {
			c.JSON(400, gin.H{"error": "endpoint, file and disabled are required"})
			return
		}
		if err := inferenceService.SetProxyAccountDisabled(c.Request.Context(), req.Endpoint, req.File, *req.Disabled); err != nil {
			proxyAccountError(c, err)
			return
		}
		logs.GetLogger().Infof("Proxy login %s on %s %s by operator", req.File, req.Endpoint, map[bool]string{true: "disabled", false: "enabled"}[*req.Disabled])
		c.JSON(200, gin.H{"status": "ok"})
	})
	proxyAdmin.POST("/remove", func(c *gin.Context) {
		var req struct {
			Endpoint string `json:"endpoint"`
			File     string `json:"file"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(400, gin.H{"error": "endpoint and file are required"})
			return
		}
		backup, err := inferenceService.RemoveProxyAccount(c.Request.Context(), req.Endpoint, req.File)
		if err != nil {
			proxyAccountError(c, err)
			return
		}
		logs.GetLogger().Infof("Proxy login %s removed from %s by operator; copy kept at %s", req.File, req.Endpoint, backup)
		c.JSON(200, gin.H{"status": "ok", "backup": backup})
	})

	router.GET("/inference/hub/models", func(c *gin.Context) {
		platform, err := providerStats.Models(c.Request.Context())
		if err != nil {
			c.JSON(200, computing.HubModelView{Models: []computing.HubModelRow{}, NotListed: []string{}, Error: err.Error()})
			return
		}
		c.JSON(200, computing.BuildHubModelView(platform, inferenceService.GetRegisteredModels()))
	})

	// Historical metrics endpoint
	router.GET("/inference/metrics/history", func(c *gin.Context) {
		durationStr := c.DefaultQuery("duration", "1h")
		resolutionStr := c.DefaultQuery("resolution", "1m")

		duration, err := time.ParseDuration(durationStr)
		if err != nil {
			c.JSON(400, gin.H{"error": "invalid duration format"})
			return
		}

		resolution, err := time.ParseDuration(resolutionStr)
		if err != nil {
			c.JSON(400, gin.H{"error": "invalid resolution format"})
			return
		}

		// Limit duration to 7 days max
		if duration > 7*24*time.Hour {
			duration = 7 * 24 * time.Hour
		}

		history, err := inferenceService.GetMetricsHistory(duration, resolution)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}

		c.JSON(200, gin.H{
			"data":       history,
			"duration":   durationStr,
			"resolution": resolutionStr,
		})
	})

	shutdownChan := make(chan struct{})
	listenAddress := net.JoinHostPort(cctx.String("host"), strconv.Itoa(conf.GetConfig().API.Port))
	httpStopper, err := util.ServeHttp(r, "cp-api", listenAddress, false)
	if err != nil {
		logs.GetLogger().Fatalf("failed to start cp-api endpoint: %s", err)
	}
	logs.GetLogger().Infof("Computing provider started successfully, listening on %s", listenAddress)

	// Started last, so that a cycle firing immediately finds a node that is
	// already serving and connected rather than one still coming up.
	autoSwitch := startAutoSwitch(context.Background(), cpRepoPath,
		conf.GetConfig(), alerts.New(conf.GetConfig().Alerts, nodeID, conf.GetConfig().API.NodeName))

	handlers := []util.ShutdownHandler{
		{Component: "cp-api", StopFunc: httpStopper},
	}

	// The local gateway records the operator's own clients, which otherwise
	// call the model servers directly and never appear anywhere. A failure to
	// bind is logged, not fatal: the node serves the hub either way.
	if port := conf.GetConfig().Inference.GatewayPort(); port > 0 {
		if gw, err := inferenceService.StartLocalGateway(port); err != nil {
			logs.GetLogger().Warnf("Local gateway not started: %v", err)
		} else {
			handlers = append(handlers, util.ShutdownHandler{Component: "local-gateway", StopFunc: gw.Shutdown})
		}
	}
	if autoSwitch != nil {
		// Stopped before the inference service: a cycle in flight is still
		// starting and stopping containers, and it needs the node intact to
		// finish and record what it did.
		handlers = append(handlers, util.ShutdownHandler{
			Component: "auto-switch",
			StopFunc: func(ctx context.Context) error {
				autoSwitch.Stop()
				return nil
			},
		})
	}
	handlers = append(handlers, util.ShutdownHandler{
		Component: "inference-service",
		StopFunc: func(ctx context.Context) error {
			inferenceService.Stop()
			return nil
		},
	})

	finishCh := util.MonitorShutdown(shutdownChan, handlers...)
	<-finishCh

	return nil
}

// configureEncodedPathParameters lets model IDs containing slashes travel as a
// single route parameter (for example, openai%2Fgpt-5.4). Gin otherwise treats
// the decoded slash as a path separator and returns 404 before the handler runs.
func configureEncodedPathParameters(engine *gin.Engine) {
	engine.UseRawPath = true
	engine.UnescapePathValues = true
}

// fetchPeerUsage reads each peer node's usage series in parallel. A peer that
// cannot be read is reported with its error, never dropped.
func fetchPeerUsage(ctx context.Context, peers []conf.Peer, duration string) (map[string]computing.UsageSeries, map[string]string) {
	type result struct {
		name   string
		series computing.UsageSeries
		err    error
	}
	ch := make(chan result, len(peers))
	client := &http.Client{Timeout: 10 * time.Second}
	for _, p := range peers {
		go func(p conf.Peer) {
			r := result{name: p.Name}
			r.err = getPeerJSON(ctx, client, p, "/api/v1/computing/inference/usage/history?duration="+url.QueryEscape(duration), &r.series)
			ch <- r
		}(p)
	}
	got, errs := map[string]computing.UsageSeries{}, map[string]string{}
	for range peers {
		r := <-ch
		if r.err != nil {
			errs[r.name] = r.err.Error()
		} else {
			got[r.name] = r.series
		}
	}
	return got, errs
}

// localMachineName is how this node appears among the machines: its
// NodeName, or "this node" when none is set.
func localMachineName() string {
	if n := conf.GetConfig().API.NodeName; n != "" {
		return n
	}
	return "this node"
}

func peerNames(peers []conf.Peer) []string {
	out := make([]string, 0, len(peers))
	for _, p := range peers {
		out = append(out, p.Name)
	}
	return out
}

// logQuery reads the /inference/logs parameters: levels (comma-separated),
// since and until (RFC 3339), q (text) and limit.
func logQuery(c *gin.Context) (logview.Query, error) {
	var q logview.Query
	levels, err := logview.ParseLevels(c.Query("levels"))
	if err != nil {
		return q, err
	}
	q.Levels = levels
	for name, dst := range map[string]*time.Time{"since": &q.Since, "until": &q.Until} {
		if v := c.Query(name); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				return q, fmt.Errorf("%s must be an RFC 3339 time: %w", name, err)
			}
			*dst = t
		}
	}
	q.Contains = c.Query("q")
	if v := c.Query("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return q, fmt.Errorf("limit must be a positive number")
		}
		q.Limit = n
	}
	return q, nil
}

// isLoopbackHost reports whether a --host value keeps the API on this machine.
// --no-auth is refused on anything else: a bare "" or "0.0.0.0" binds every
// interface, which is exactly the exposure the token was added for.
func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
