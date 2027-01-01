package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fatih/color"
	"github.com/mitchellh/go-homedir"
	"github.com/olekukonko/tablewriter"
	"github.com/swanchain/computing-provider-v2/build"
	"github.com/swanchain/computing-provider-v2/conf"
	"github.com/swanchain/computing-provider-v2/internal/computing"
	"github.com/swanchain/computing-provider-v2/internal/keyproof"
	"github.com/swanchain/computing-provider-v2/internal/market"
	"github.com/swanchain/computing-provider-v2/internal/modelmem"
	"github.com/swanchain/computing-provider-v2/internal/setup"
	"github.com/swanchain/computing-provider-v2/internal/vram"
	"github.com/urfave/cli/v2"
)

var inferenceCmd = &cli.Command{
	Name:  "inference",
	Usage: "Swan Inference marketplace commands",
	Subcommands: []*cli.Command{
		inferenceStatusCmd,
		inferenceConfigCmd,
		inferenceKeygenCmd,
		inferenceRequestApprovalCmd,
		inferenceDepositCmd,
		inferenceSetBeneficiaryCmd,
		inferenceSetOwnerCmd,
		inferenceRecommendModelsCmd,
		inferenceSelectModelCmd,
		inferencePlanCmd,
	},
}

// ProviderStatusResponse mirrors the backend response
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

// ProviderAddresses are the wallet addresses the platform holds for this
// provider, from GET /api/v1/provider/me.
//
// Separate from ProviderStatusResponse because they come from a different
// endpoint: status reports connectivity and onboarding, this reports what the
// platform will pay and who controls the account.
type ProviderAddresses struct {
	OwnerAddress       string `json:"owner_address"`
	WorkerAddress      string `json:"worker_address"`
	BeneficiaryAddress string `json:"beneficiary_address"`
}

// fetchProviderAddresses reads the wallet addresses the platform holds.
func fetchProviderAddresses(serviceURL, apiKey string) (*ProviderAddresses, error) {
	req, err := http.NewRequest("GET", serviceURL+"/api/v1/provider/me", nil)
	if err != nil {
		return nil, err
	}
	signProviderRequest(req, apiKey, nil)

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var addresses ProviderAddresses
	if err := json.Unmarshal(body, &addresses); err != nil {
		return nil, err
	}
	return &addresses, nil
}

// printProviderAddresses writes the wallet addresses.
//
// Addresses are printed in full rather than abbreviated: the reason to read
// them back is to confirm the value is the one you intended, and a truncated
// form hides the middle where a transposed character would sit.
func printProviderAddresses(addr *ProviderAddresses) {
	show := func(label, value string) {
		if value == "" {
			fmt.Printf("%-13s %s\n", label, color.HiBlackString("not set"))
			return
		}
		fmt.Printf("%-13s %s\n", label, value)
	}
	show("Owner:", addr.OwnerAddress)
	show("Beneficiary:", addr.BeneficiaryAddress)
	if addr.WorkerAddress != "" {
		show("Worker:", addr.WorkerAddress)
	}
}

// ProviderSignupResponse mirrors the backend signup response
type ProviderSignupResponse struct {
	ProviderID string   `json:"provider_id"`
	APIKey     string   `json:"api_key"`
	KeyPrefix  string   `json:"key_prefix"`
	Status     string   `json:"status"`
	CanConnect bool     `json:"can_connect"`
	Message    string   `json:"message"`
	Warning    string   `json:"warning,omitempty"`
	NextSteps  []string `json:"next_steps"`
}

// ApprovalRequestResponse mirrors the backend approval response
type ApprovalRequestResponse struct {
	ProviderID  string `json:"provider_id"`
	Status      string `json:"status"`
	Message     string `json:"message"`
	RequestedAt string `json:"requested_at"`
}

// CollateralChainInfo mirrors the backend chain info response
type CollateralChainInfo struct {
	ChainID         int64   `json:"chain_id"`
	ChainName       string  `json:"chain_name"`
	ContractAddress string  `json:"contract_address"`
	TokenAddress    string  `json:"token_address"`
	TokenSymbol     string  `json:"token_symbol"`
	TokenDecimals   int     `json:"token_decimals"`
	MinCollateral   float64 `json:"min_collateral"`
	RPCURL          string  `json:"rpc_url"`
	ExplorerURL     string  `json:"explorer_url"`
	FaucetURL       string  `json:"faucet_url"`
}

// getServiceURL determines the HTTP API URL from config
func getServiceURL(cfg *conf.ComputeNode) string {
	serviceURL := cfg.Inference.ServiceURL
	if serviceURL == "" {
		wsURL := cfg.Inference.WebSocketURL
		if wsURL == "" {
			wsURL = build.DefaultInferenceWSURL
		}
		serviceURL = strings.Replace(wsURL, "wss://", "https://", 1)
		serviceURL = strings.Replace(serviceURL, "ws://", "http://", 1)
		serviceURL = strings.TrimSuffix(serviceURL, "/ws")
	}
	return serviceURL
}

// getAPIKey retrieves the API key from config or environment
// signProviderRequest authorizes a request to Swan Inference with the
// provider key: by proof unless the operator configured the key to be sent.
func signProviderRequest(req *http.Request, apiKey string, body []byte) {
	configured := ""
	if cfg := conf.GetConfig(); cfg != nil {
		configured = cfg.Inference.KeyAuthMode
	}
	keyproof.Sign(req, keyproof.ResolveMode(configured), apiKey, body)
}

func getAPIKey(cfg *conf.ComputeNode) string {
	apiKey := cfg.Inference.ApiKey
	if apiKey == "" {
		apiKey = os.Getenv("INFERENCE_API_KEY")
	}
	return apiKey
}

var inferenceKeygenCmd = &cli.Command{
	Name:  "keygen",
	Usage: "Generate a provider API key (login/signup with Swan Inference account)",
	Description: `Generate or retrieve a provider API key by logging in or creating a Swan Inference account.

This command links your provider to a user account, allowing you to:
  - Log into the Swan Inference dashboard
  - Manage API keys and provider settings
  - Track earnings and performance

Examples:
  # Interactive login/signup flow (recommended)
  computing-provider inference keygen

  # Provide an existing API key directly
  computing-provider inference keygen --api-key=sk-prov-xxx

  # Specify provider name
  computing-provider inference keygen --name "My GPU Provider"

  # Legacy standalone signup (deprecated)
  computing-provider inference keygen --standalone --name=test --owner-address=0x...`,
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:  "name",
			Usage: "Provider name (defaults to node name from config)",
		},
		&cli.StringFlag{
			Name:  "owner-address",
			Usage: "Owner wallet address (0x...), required for --standalone",
		},
		&cli.StringFlag{
			Name:  "api-key",
			Usage: "Provide an existing API key directly (skip authentication)",
		},
		&cli.BoolFlag{
			Name:  "standalone",
			Usage: "Use legacy standalone signup without user account (deprecated)",
		},
	},
	Action: func(cctx *cli.Context) error {
		cpRepoPath, err := homedir.Expand(cctx.String(FlagRepo.Name))
		if err != nil {
			return fmt.Errorf("failed to expand repo path: %v", err)
		}
		if err := conf.InitConfig(cpRepoPath, true); err != nil {
			return fmt.Errorf("failed to load config: %v", err)
		}

		// Legacy standalone mode
		if cctx.Bool("standalone") {
			return keygenStandalone(cctx, cpRepoPath)
		}

		// Determine node name from --name flag or config
		nodeName := cctx.String("name")
		if nodeName == "" {
			nodeName = getNodeNameFromConfig(cpRepoPath)
		}

		providedApiKey := cctx.String("api-key")

		// Use the account-based authentication flow
		setup.PrintHeader("Swan Inference - Provider Key Generation")

		prompter := setup.NewPrompter()
		apiKey, err := handleAuthentication(cpRepoPath, prompter, providedApiKey, nodeName)
		if err != nil {
			return err
		}

		// Save API key to config.toml
		if err := conf.UpdateInferenceConfig(cpRepoPath, apiKey, nil); err != nil {
			color.Yellow("Warning: Could not save API key to config: %v", err)
			fmt.Println("Please manually add to config.toml:")
			fmt.Printf("  [Inference]\n  ApiKey = \"%s\"\n", apiKey)
		} else {
			setup.PrintSuccess("API key saved to config.toml")
		}

		// Display success and next steps
		fmt.Println()
		setup.PrintHeader("Provider Key Generated!")
		fmt.Println("Your provider is now linked to your Swan Inference account.")
		fmt.Println()
		fmt.Println("Next steps:")
		setup.PrintBullet("Start the provider: computing-provider run")
		setup.PrintBullet("View dashboard: computing-provider dashboard")
		setup.PrintBullet("Check status: computing-provider inference status")
		fmt.Println()

		return nil
	},
}

// keygenStandalone runs the legacy standalone signup (POST /api/v1/provider/signup)
// without linking to a user account. This is deprecated.
func keygenStandalone(cctx *cli.Context, cpRepoPath string) error {
	color.Yellow("WARNING: --standalone is deprecated. Providers created without an account")
	color.Yellow("cannot log into the dashboard. Run 'inference keygen' without --standalone instead.")
	fmt.Println()

	name := cctx.String("name")
	if name == "" {
		return fmt.Errorf("--name is required for standalone signup")
	}

	ownerAddress := cctx.String("owner-address")
	if ownerAddress == "" {
		return fmt.Errorf("--owner-address is required for standalone signup")
	}

	// Validate owner address format
	if !strings.HasPrefix(ownerAddress, "0x") || len(ownerAddress) != 42 {
		return fmt.Errorf("invalid owner-address: must be a 42-character hex address starting with 0x")
	}

	cfg := conf.GetConfig()
	serviceURL := getServiceURL(cfg)

	signupURL := serviceURL + "/api/v1/provider/signup"
	signupData := map[string]string{
		"name":          name,
		"owner_address": ownerAddress,
	}
	reqBody, _ := json.Marshal(signupData)

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Post(signupURL, "application/json", bytes.NewReader(reqBody))
	if err != nil {
		return fmt.Errorf("failed to connect to Swan Inference: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read response: %v", err)
	}

	if resp.StatusCode == http.StatusConflict {
		return fmt.Errorf("a provider with this owner address already exists. Use 'inference status' to check your provider")
	}

	if resp.StatusCode != http.StatusCreated {
		var errResp struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &errResp) == nil && errResp.Error.Message != "" {
			return fmt.Errorf("signup failed: %s", errResp.Error.Message)
		}
		return fmt.Errorf("signup failed (HTTP %d): %s", resp.StatusCode, string(body))
	}

	var signup ProviderSignupResponse
	if err := json.Unmarshal(body, &signup); err != nil {
		return fmt.Errorf("failed to parse response: %v", err)
	}

	// Save API key to config
	if err := conf.UpdateInferenceConfig(cpRepoPath, signup.APIKey, nil); err != nil {
		color.Yellow("Warning: Could not save API key to config: %v", err)
		fmt.Println("Please manually add to config.toml:")
		fmt.Printf("  [Inference]\n  ApiKey = \"%s\"\n", signup.APIKey)
	} else {
		color.Green("API key saved to config.toml")
	}

	// Display results
	fmt.Println()
	fmt.Println("Swan Inference Provider Registration (Standalone)")
	fmt.Println(strings.Repeat("=", 50))
	color.Green("Registration successful!")
	fmt.Println()
	fmt.Printf("Provider ID: %s\n", signup.ProviderID)
	fmt.Printf("Status:      %s\n", signup.Status)
	fmt.Printf("Can Connect: %v\n", signup.CanConnect)
	fmt.Println()

	color.Yellow("YOUR API KEY (save this — it won't be shown again!):")
	fmt.Println(signup.APIKey)
	fmt.Println()

	if signup.Warning != "" {
		color.Yellow("Warning: %s", signup.Warning)
		fmt.Println()
	}

	fmt.Println(signup.Message)

	if len(signup.NextSteps) > 0 {
		fmt.Println()
		fmt.Println("Next Steps:")
		for _, step := range signup.NextSteps {
			fmt.Printf("  %s\n", step)
		}
	}

	fmt.Println()
	color.Yellow("TIP: Run 'computing-provider inference keygen' (without --standalone) to link")
	color.Yellow("your provider to a user account for dashboard access.")
	fmt.Println()
	return nil
}

var inferenceRequestApprovalCmd = &cli.Command{
	Name:  "request-approval",
	Usage: "Request admin approval to start earning rewards",
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:  "name",
			Usage: "Update provider name (optional)",
		},
		&cli.StringFlag{
			Name:     "hardware",
			Usage:    "Hardware description (e.g., '2x RTX 4090, 128GB RAM')",
			Required: true,
		},
		&cli.StringFlag{
			Name:     "email",
			Usage:    "Contact email for approval notifications",
			Required: true,
		},
	},
	Action: func(cctx *cli.Context) error {
		cpRepoPath, err := homedir.Expand(cctx.String(FlagRepo.Name))
		if err != nil {
			return fmt.Errorf("failed to expand repo path: %v", err)
		}
		if err := conf.InitConfig(cpRepoPath, true); err != nil {
			return fmt.Errorf("failed to load config: %v", err)
		}

		cfg := conf.GetConfig()
		serviceURL := getServiceURL(cfg)
		apiKey := getAPIKey(cfg)

		if apiKey == "" {
			return fmt.Errorf("no API key configured. Run 'computing-provider inference keygen' first")
		}

		reqBody, _ := json.Marshal(map[string]string{
			"provider_name":    cctx.String("name"),
			"hardware_summary": cctx.String("hardware"),
			"contact_email":    cctx.String("email"),
		})

		approvalURL := serviceURL + "/api/v1/provider/request-approval"
		client := &http.Client{Timeout: 15 * time.Second}
		req, err := http.NewRequest("POST", approvalURL, bytes.NewReader(reqBody))
		if err != nil {
			return fmt.Errorf("failed to create request: %v", err)
		}
		signProviderRequest(req, apiKey, reqBody)
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("failed to connect to Swan Inference: %v", err)
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("failed to read response: %v", err)
		}

		if resp.StatusCode == http.StatusConflict {
			var errResp struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(body, &errResp) == nil && errResp.Error.Message != "" {
				return fmt.Errorf("%s", errResp.Error.Message)
			}
			return fmt.Errorf("approval request conflict: %s", string(body))
		}

		if resp.StatusCode != http.StatusOK {
			var errResp struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(body, &errResp) == nil && errResp.Error.Message != "" {
				return fmt.Errorf("request failed: %s", errResp.Error.Message)
			}
			return fmt.Errorf("request failed (HTTP %d): %s", resp.StatusCode, string(body))
		}

		var approval ApprovalRequestResponse
		if err := json.Unmarshal(body, &approval); err != nil {
			return fmt.Errorf("failed to parse response: %v", err)
		}

		fmt.Println()
		fmt.Println("Swan Inference Approval Request")
		fmt.Println(strings.Repeat("=", 45))
		color.Green("Approval request submitted!")
		fmt.Println()
		fmt.Printf("Provider ID:  %s\n", approval.ProviderID)
		fmt.Printf("Status:       %s\n", approval.Status)
		fmt.Printf("Requested At: %s\n", approval.RequestedAt)
		fmt.Println()
		fmt.Println(approval.Message)
		fmt.Println()
		fmt.Println("Check your status anytime with:")
		fmt.Println("  computing-provider inference status")
		fmt.Println()
		return nil
	},
}

// printLocalContexts shows the context window this node reports for each model
// and where it came from. Detection only works on backends that expose
// max_model_len (vLLM, SGLang); anything else reports nothing and the platform
// silently assumes the catalog value, so an operator needs to see it (#75).
func printLocalContexts(apiPort int) {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://localhost:%d/api/v1/computing/inference/models", apiPort))
	if err != nil {
		return // The daemon is not running; the server-side status above still stands.
	}
	defer resp.Body.Close()

	var payload struct {
		Contexts map[string]struct {
			Length int    `json:"context_length"`
			Source string `json:"context_source"`
		} `json:"contexts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil || len(payload.Contexts) == 0 {
		return
	}

	ids := make([]string, 0, len(payload.Contexts))
	for id := range payload.Contexts {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	fmt.Println()
	fmt.Println("Reported context windows")
	fmt.Println(strings.Repeat("-", 40))
	var unknown int
	for _, id := range ids {
		info := payload.Contexts[id]
		switch info.Source {
		case "override", "detected":
			fmt.Printf("  %-40s %8d  (%s)\n", id, info.Length, info.Source)
		case "hub":
			unknown++
			fmt.Printf("  %-40s %8d  ", id, info.Length)
			color.Yellow("(assumed by Swan Inference; backend not verified)")
		case "pending":
			fmt.Printf("  %-40s %8s  (health check pending)\n", id, "-")
		default:
			unknown++
			fmt.Printf("  %-40s %8s  ", id, "-")
			color.Yellow("(not reported)")
		}
	}
	if unknown > 0 {
		fmt.Println()
		color.Yellow(fmt.Sprintf("%d model(s) have no backend-reported context window.", unknown))
		fmt.Println("Swan Inference assumes its catalog value for these, which may not match")
		fmt.Println("what the backend accepts. Only vLLM and SGLang expose max_model_len; for any")
		fmt.Println("other backend set the window explicitly in models.json:")
		fmt.Println()
		fmt.Println("      \"your/model-id\": { \"endpoint\": \"...\", \"context_length\": 128000 }")
	}
}

var inferenceStatusCmd = &cli.Command{
	Name:  "status",
	Usage: "Check provider status on Swan Inference",
	Flags: []cli.Flag{
		&cli.BoolFlag{
			Name:    "json",
			Usage:   "Output in JSON format",
			Aliases: []string{"j"},
		},
	},
	Action: func(cctx *cli.Context) error {
		cpRepoPath, err := homedir.Expand(cctx.String(FlagRepo.Name))
		if err != nil {
			return fmt.Errorf("failed to expand repo path: %v", err)
		}
		if err := conf.InitConfig(cpRepoPath, true); err != nil {
			return fmt.Errorf("failed to load config: %v", err)
		}

		cfg := conf.GetConfig()
		if !cfg.Inference.Enable {
			return fmt.Errorf("inference mode is not enabled in config.toml")
		}

		apiKey := getAPIKey(cfg)

		if apiKey == "" {
			fmt.Println()
			color.Red("No API key configured!")
			fmt.Println()
			fmt.Println("To use Swan Inference, you need a provider API key.")
			fmt.Println()
			fmt.Println("Quick start:")
			fmt.Println("  computing-provider inference keygen")
			fmt.Println()
			fmt.Println("Or manually:")
			fmt.Println("  1. Sign up at " + build.DefaultInferenceDashboardURL + " or via API")
			fmt.Println("  2. Add your API key to config.toml [Inference] section")
			fmt.Println("  3. Or set: export INFERENCE_API_KEY=sk-prov-xxxxxxxxxxxxxxxxxxxx")
			fmt.Println()
			return nil
		}

		serviceURL := getServiceURL(cfg)
		statusURL := serviceURL + "/api/v1/provider/status"

		client := &http.Client{Timeout: 10 * time.Second}
		req, err := http.NewRequest("GET", statusURL, nil)
		if err != nil {
			return fmt.Errorf("failed to create request: %v", err)
		}
		signProviderRequest(req, apiKey, nil)

		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("failed to connect to Swan Inference: %v\nURL: %s", err, statusURL)
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("failed to read response: %v", err)
		}

		var status ProviderStatusResponse
		if err := json.Unmarshal(body, &status); err != nil {
			return fmt.Errorf("failed to parse response: %v\nBody: %s", err, string(body))
		}

		// Addresses come from a different endpoint, and are advisory here: a
		// status report must not fail because one extra lookup did.
		addresses, addrErr := fetchProviderAddresses(serviceURL, apiKey)

		if cctx.Bool("json") {
			// Embedded, not nested: the existing keys stay exactly where they
			// were, so anything already parsing this output keeps working and
			// the addresses are simply additional fields.
			var output []byte
			if addrErr == nil {
				output, _ = json.MarshalIndent(struct {
					ProviderStatusResponse
					*ProviderAddresses
				}{status, addresses}, "", "  ")
			} else {
				output, _ = json.MarshalIndent(status, "", "  ")
			}
			fmt.Println(string(output))
			return nil
		}

		// Pretty print status
		fmt.Println()
		fmt.Println("Swan Inference Provider Status")
		fmt.Println(strings.Repeat("=", 40))

		if status.APIKeyValid {
			color.Green("API Key: Valid")
		} else {
			color.Red("API Key: Invalid or Revoked")
		}

		if status.ProviderID != "" {
			fmt.Printf("Provider ID: %s\n", status.ProviderID)
		}
		if status.Name != "" {
			fmt.Printf("Provider Name: %s\n", status.Name)
		}
		if addrErr == nil {
			printProviderAddresses(addresses)
		}

		fmt.Printf("Status: ")
		switch status.Status {
		case "active":
			color.Green(status.Status)
		case "pending":
			color.Yellow(status.Status)
		case "under_review":
			color.Cyan(status.Status)
		case "approved":
			color.Green(status.Status)
		case "activating":
			color.Cyan(status.Status)
		case "suspended":
			color.Red(status.Status)
		default:
			fmt.Println(status.Status)
		}

		// Display step progress
		if status.TotalSteps > 0 {
			fmt.Printf("Progress: Step %d/%d — %s\n", status.Step, status.TotalSteps, status.StepLabel)
		}

		fmt.Printf("Can Connect: ")
		if status.CanConnect {
			color.Green("Yes")
		} else {
			color.Red("No")
		}

		fmt.Printf("Earnings: ")
		if status.EarningsEnabled {
			color.Green("Enabled")
		} else {
			color.Yellow("Disabled (requires admin approval)")
		}

		printLocalContexts(cfg.API.Port)

		fmt.Println()
		fmt.Println(status.Message)

		if status.Warning != "" {
			fmt.Println()
			color.Yellow("Warning: %s", status.Warning)
		}

		if len(status.NextSteps) > 0 {
			fmt.Println()
			fmt.Println("Next Steps:")
			for _, step := range status.NextSteps {
				fmt.Printf("  %s\n", step)
			}
		}

		fmt.Println()
		return nil
	},
}

var inferenceDepositCmd = &cli.Command{
	Name:  "deposit",
	Usage: "Check deposit status or get instructions to deposit collateral",
	Flags: []cli.Flag{
		&cli.BoolFlag{
			Name:  "check",
			Usage: "Check current collateral status",
		},
	},
	Action: func(cctx *cli.Context) error {
		cpRepoPath, err := homedir.Expand(cctx.String(FlagRepo.Name))
		if err != nil {
			return fmt.Errorf("failed to expand repo path: %v", err)
		}
		if err := conf.InitConfig(cpRepoPath, true); err != nil {
			return fmt.Errorf("failed to load config: %v", err)
		}

		cfg := conf.GetConfig()
		serviceURL := getServiceURL(cfg)
		apiKey := getAPIKey(cfg)

		if apiKey == "" {
			return fmt.Errorf("no API key configured. Run 'computing-provider inference keygen' first")
		}

		// Step 1: Check provider status
		statusURL := serviceURL + "/api/v1/provider/status"
		client := &http.Client{Timeout: 15 * time.Second}
		req, err := http.NewRequest("GET", statusURL, nil)
		if err != nil {
			return fmt.Errorf("failed to create request: %v", err)
		}
		signProviderRequest(req, apiKey, nil)

		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("failed to connect to Swan Inference: %v", err)
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("failed to read response: %v", err)
		}

		var status ProviderStatusResponse
		if err := json.Unmarshal(body, &status); err != nil {
			return fmt.Errorf("failed to parse status: %v", err)
		}

		// Gate by status
		switch status.Status {
		case "pending":
			color.Yellow("Your provider is still pending.")
			fmt.Println("Run 'computing-provider inference request-approval' to request admin approval first.")
			return nil
		case "under_review":
			color.Yellow("Your provider is under review.")
			fmt.Println("Please wait for admin approval (typically 1-3 business days).")
			return nil
		case "active":
			color.Green("Your provider is already active and earning rewards!")
			fmt.Println("Collateral deposit has been confirmed. No further action needed.")
			return nil
		case "approved", "activating":
			// Proceed to show deposit info
		default:
			return fmt.Errorf("unexpected provider status: %s", status.Status)
		}

		if status.Status == "activating" {
			color.Cyan("Your collateral deposit is confirmed. Provider is activating.")
			fmt.Println("Your provider will be fully active within approximately 2 hours.")
			fmt.Println("No further action needed.")
			return nil
		}

		// Step 2: Get chain/contract info (public endpoint, no auth)
		contractURL := serviceURL + "/api/v1/provider/collateral/contract"
		contractResp, err := client.Get(contractURL)
		if err != nil {
			return fmt.Errorf("failed to get contract info: %v", err)
		}
		defer contractResp.Body.Close()

		contractBody, err := io.ReadAll(contractResp.Body)
		if err != nil {
			return fmt.Errorf("failed to read contract info: %v", err)
		}

		// The endpoint wraps its payload in a {code, msg, data} envelope
		var contractEnvelope struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				Chains []CollateralChainInfo `json:"chains"`
			} `json:"data"`
		}
		if err := json.Unmarshal(contractBody, &contractEnvelope); err != nil {
			return fmt.Errorf("failed to parse contract info: %v", err)
		}
		contractData := contractEnvelope.Data
		if len(contractData.Chains) == 0 {
			color.Yellow("No supported chains returned by the service — check the dashboard for deposit options.")
		}

		// Step 3: Display deposit instructions
		fmt.Println()
		fmt.Println("Swan Inference Collateral Deposit")
		fmt.Println(strings.Repeat("=", 45))
		color.Green("Your provider has been approved!")
		fmt.Println()
		fmt.Println("To start earning rewards, deposit collateral on one of the supported chains:")
		fmt.Println()

		for i, chain := range contractData.Chains {
			if i > 0 {
				fmt.Println(strings.Repeat("-", 40))
			}
			fmt.Printf("  Chain:            %s (ID: %d)\n", chain.ChainName, chain.ChainID)
			fmt.Printf("  Token:            %s\n", chain.TokenSymbol)
			fmt.Printf("  Min Collateral:   %.2f %s\n", chain.MinCollateral, chain.TokenSymbol)
			fmt.Printf("  Contract:         %s\n", chain.ContractAddress)
			if chain.ExplorerURL != "" {
				fmt.Printf("  Explorer:         %s\n", chain.ExplorerURL)
			}
			if chain.FaucetURL != "" {
				fmt.Printf("  Faucet (testnet): %s\n", chain.FaucetURL)
			}
		}

		fmt.Println()
		color.Yellow("How to deposit:")
		fmt.Println("  1. Visit your Provider Dashboard to complete the deposit via MetaMask")
		fmt.Printf("     %s/dashboard\n", serviceURL)
		fmt.Println("  2. Or deposit directly to the contract from your owner wallet")
		fmt.Println("  3. After deposit, your provider will activate within ~2 hours")
		fmt.Println()

		// Step 4: If --check, report collateral state derived from provider status.
		// (The /provider/collateral endpoint requires a dashboard session JWT and
		// rejects provider API keys, so it cannot be queried from the CLI. The
		// status endpoint already encodes deposit state: approved = no confirmed
		// deposit, activating = deposit confirmed, active = earning — the latter
		// two are handled and returned above.)
		if cctx.Bool("check") {
			fmt.Println("Collateral status: no confirmed deposit (provider status: approved)")
			fmt.Println()
			fmt.Println("Note: deposits that are initiated but not yet confirmed on-chain are")
			fmt.Printf("only visible on the Provider Dashboard: %s/dashboard\n", serviceURL)
			fmt.Println("Once your deposit confirms, this command will report status 'activating'.")
			fmt.Println()
		}

		return nil
	},
}

var inferenceConfigCmd = &cli.Command{
	Name:  "config",
	Usage: "Show current inference configuration",
	Action: func(cctx *cli.Context) error {
		cpRepoPath, err := homedir.Expand(cctx.String(FlagRepo.Name))
		if err != nil {
			return fmt.Errorf("failed to expand repo path: %v", err)
		}
		if err := conf.InitConfig(cpRepoPath, true); err != nil {
			return fmt.Errorf("failed to load config: %v", err)
		}

		cfg := conf.GetConfig()

		fmt.Println()
		fmt.Println("Swan Inference Configuration")
		fmt.Println(strings.Repeat("=", 40))

		fmt.Printf("Enabled: %v\n", cfg.Inference.Enable)
		fmt.Printf("Service URL: %s\n", cfg.Inference.ServiceURL)
		fmt.Printf("WebSocket URL: %s\n", cfg.Inference.WebSocketURL)

		// Mask API key
		apiKey := cfg.Inference.ApiKey
		if apiKey == "" {
			apiKey = os.Getenv("INFERENCE_API_KEY")
		}
		if apiKey != "" {
			if len(apiKey) > 16 {
				fmt.Printf("API Key: %s...\n", apiKey[:16])
			} else {
				fmt.Printf("API Key: %s\n", apiKey)
			}
		} else {
			color.Yellow("API Key: Not configured")
		}

		if len(cfg.Inference.Models) > 0 {
			fmt.Printf("Models: %s\n", strings.Join(cfg.Inference.Models, ", "))
		} else {
			fmt.Println("Models: None configured")
		}

		fmt.Println()
		return nil
	},
}

// --- recommend-models / select-model types ---

// modelDemandResponse is the response from GET /api/v1/stats/model-demand
// modelDemandEntry is the display/output struct for recommend-models and select-model
type modelDemandEntry struct {
	ModelID         string  `json:"model_id"`
	Name            string  `json:"name"`
	Category        string  `json:"category"`
	InputPrice      float64 `json:"input_price"`
	OutputPrice     float64 `json:"output_price"`
	OnlineProviders int     `json:"online_providers"`
	Requests24h     int     `json:"requests_24h"`
	Tokens24h       int64   `json:"tokens_24h"`
	Revenue24h      float64 `json:"revenue_24h"`
	AvgLatencyMs    float64 `json:"avg_latency_ms"`
	DemandTrend     string  `json:"demand_trend"`
	DemandChangePct float64 `json:"demand_change_pct"`
	MinVRAMGB       int     `json:"min_vram_gb"`
	// Compatible means *known* to fit. A model whose requirement is unknown
	// is not compatible, because nothing has established that it fits.
	Compatible bool `json:"compatible"`
	// VRAMFit carries the distinction Compatible cannot: fitFits,
	// fitTooLarge or fitUnknown.
	VRAMFit          string  `json:"vram_fit"`
	EstDailyEarnings float64 `json:"est_daily_earnings"`

	// The node's own figure for a model the marketplace published no
	// requirement for: measured here before, or derived from the model's
	// published metadata at VRAMPrecision. VRAMSource says which, and is
	// "marketplace" when MinVRAMGB came from the marketplace.
	EstimatedVRAMGiB float64 `json:"estimated_vram_gib,omitempty"`
	VRAMSource       string  `json:"vram_source,omitempty"`
	VRAMPrecision    string  `json:"vram_precision,omitempty"`
}

// vramFromMarketplace marks a requirement the marketplace published itself.
const vramFromMarketplace = "marketplace"

// vramGiB is the requirement this entry is judged by, or 0 when none is known.
func (e modelDemandEntry) vramGiB() float64 {
	if e.VRAMSource == vramFromMarketplace {
		return float64(e.MinVRAMGB)
	}
	return e.EstimatedVRAMGiB
}

// vramLabel renders the requirement and where it came from. A derived figure
// carries its precision, because "fits" for a 70B model means "fits at Q4",
// which is a claim about weights the operator still has to find.
func (e modelDemandEntry) vramLabel() string {
	switch {
	case e.VRAMSource == vramFromMarketplace:
		return fmt.Sprintf("%d GB", e.MinVRAMGB)
	case e.EstimatedVRAMGiB > 0:
		label := fmt.Sprintf("%.1f GiB", e.EstimatedVRAMGiB)
		if e.VRAMSource == string(vram.SourceMeasured) {
			return label + " measured"
		}
		switch e.VRAMPrecision {
		case "":
		case "published":
			// The repository's own precision, not a figure the
			// marketplace published.
			label += " native"
		default:
			label += " " + e.VRAMPrecision
		}
		return label
	}
	return "unknown"
}

// demandSizing is what recommend-models and select-model need to size the
// models the marketplace publishes no requirement for — which today is all of
// them. Without it every model read "unknown" and --compatible-only hid
// nothing, while `inference plan` was sizing the same models correctly.
type demandSizing struct {
	ctx        context.Context
	cpRepoPath string
	policy     conf.AutoSwitch
	hardware   *computing.HardwareInfo
	vramPerGPU int
}

// validateEthAddress checks the shape of an address before it is sent anywhere.
//
// Shared by set-owner and set-beneficiary so the two reject the same inputs for
// the same reasons — a caller who learns the rule from one command should not
// find the other applies a different one.
func validateEthAddress(address string) error {
	if !strings.HasPrefix(address, "0x") || len(address) != 42 {
		return fmt.Errorf("invalid Ethereum address: must be 42 characters starting with 0x")
	}
	for _, c := range address[2:] {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return fmt.Errorf("invalid Ethereum address: %q is not a hex character", c)
		}
	}
	return nil
}

var inferenceSetOwnerCmd = &cli.Command{
	Name:      "set-owner",
	Usage:     "Set the owner (identity) wallet address, once",
	ArgsUsage: "<0x-address>",
	Flags: []cli.Flag{
		&cli.BoolFlag{
			Name:  "yes",
			Usage: "skip the confirmation prompt",
		},
	},
	Action: func(cctx *cli.Context) error {
		address := cctx.Args().First()
		if address == "" {
			return fmt.Errorf("wallet address is required, e.g. computing-provider inference set-owner 0x...")
		}
		if err := validateEthAddress(address); err != nil {
			return err
		}

		cpRepoPath, err := homedir.Expand(cctx.String(FlagRepo.Name))
		if err != nil {
			return fmt.Errorf("failed to expand repo path: %v", err)
		}
		if err := conf.InitConfig(cpRepoPath, true); err != nil {
			return fmt.Errorf("failed to load config: %v", err)
		}

		cfg := conf.GetConfig()
		serviceURL := getServiceURL(cfg)
		apiKey := getAPIKey(cfg)
		if apiKey == "" {
			return fmt.Errorf("no API key configured. Run 'computing-provider inference keygen' first")
		}

		// Read the current value first. The platform accepts an owner address
		// only while it is empty, so a second call is refused server-side —
		// checking here turns that into an explanation instead of a rejection
		// the operator has to interpret, and costs one GET.
		existing, err := fetchProviderAddresses(serviceURL, apiKey)
		if err != nil {
			return fmt.Errorf("could not read the current addresses: %v", err)
		}
		if existing.OwnerAddress != "" {
			if strings.EqualFold(existing.OwnerAddress, address) {
				fmt.Println()
				color.Green("Owner address is already set to this address; nothing to do.")
				printProviderAddresses(existing)
				fmt.Println()
				return nil
			}
			return fmt.Errorf("owner address is already set to %s and cannot be changed to %s.\n"+
				"The address is fixed once written and there is no self-service path to change it — "+
				"contact Swan support with the provider ID from 'computing-provider inference status'",
				existing.OwnerAddress, address)
		}

		// The write cannot be undone, so make the operator look at the address
		// once more. set-beneficiary needs no such prompt: it can be corrected
		// by running it again, and this cannot.
		if !cctx.Bool("yes") {
			fmt.Println()
			color.Yellow("The owner address can be set only once and cannot be changed afterwards.")
			fmt.Printf("Setting owner to: %s\n", address)
			ok, err := setup.NewPrompter().AskYesNo("Is this address correct?", false)
			if err != nil {
				return err
			}
			if !ok {
				fmt.Println("Cancelled; nothing was changed.")
				return nil
			}
		}

		reqBody, _ := json.Marshal(map[string]string{"owner_address": address})
		req, err := http.NewRequest("PUT", serviceURL+"/api/v1/provider/me", bytes.NewReader(reqBody))
		if err != nil {
			return fmt.Errorf("failed to create request: %v", err)
		}
		signProviderRequest(req, apiKey, reqBody)
		req.Header.Set("Content-Type", "application/json")

		client := &http.Client{Timeout: 15 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("failed to connect to Swan Inference: %v", err)
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("failed to read response: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			var errResp struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if resp.StatusCode == http.StatusForbidden {
				color.Yellow("The payout and owner addresses are set by the account owner in the dashboard: %s (Settings).", build.DefaultInferenceDashboardURL)
			}
			if json.Unmarshal(body, &errResp) == nil && errResp.Error.Message != "" {
				return fmt.Errorf("failed to update: %s", errResp.Error.Message)
			}
			return fmt.Errorf("failed to update (HTTP %d): %s", resp.StatusCode, string(body))
		}

		fmt.Println()
		color.Green("Owner address set!")

		// Read back rather than echo the argument, for the same reason
		// set-beneficiary does: the value worth seeing is the stored one.
		if addresses, err := fetchProviderAddresses(serviceURL, apiKey); err != nil {
			fmt.Printf("Owner address sent: %s\n", address)
			fmt.Printf("%s\n", color.HiBlackString("Could not read the stored value back: %v", err))
		} else {
			printProviderAddresses(addresses)
			if !strings.EqualFold(addresses.OwnerAddress, address) {
				color.Yellow("Stored owner %s does not match the address just sent (%s).",
					addresses.OwnerAddress, address)
			}
		}
		fmt.Println()
		return nil
	},
}

var inferenceSetBeneficiaryCmd = &cli.Command{
	Name:      "set-beneficiary",
	Usage:     "Set the wallet address for receiving rewards",
	ArgsUsage: "<0x-address>",
	Action: func(cctx *cli.Context) error {
		address := cctx.Args().First()
		if address == "" {
			return fmt.Errorf("wallet address is required, e.g. computing-provider inference set-beneficiary 0x...")
		}

		if err := validateEthAddress(address); err != nil {
			return err
		}

		cpRepoPath, err := homedir.Expand(cctx.String(FlagRepo.Name))
		if err != nil {
			return fmt.Errorf("failed to expand repo path: %v", err)
		}
		if err := conf.InitConfig(cpRepoPath, true); err != nil {
			return fmt.Errorf("failed to load config: %v", err)
		}

		cfg := conf.GetConfig()
		serviceURL := getServiceURL(cfg)
		apiKey := getAPIKey(cfg)

		if apiKey == "" {
			return fmt.Errorf("no API key configured. Run 'computing-provider inference keygen' first")
		}

		reqBody, _ := json.Marshal(map[string]string{
			"beneficiary_address": address,
		})

		url := serviceURL + "/api/v1/provider/me"
		client := &http.Client{Timeout: 15 * time.Second}
		req, err := http.NewRequest("PUT", url, bytes.NewReader(reqBody))
		if err != nil {
			return fmt.Errorf("failed to create request: %v", err)
		}
		signProviderRequest(req, apiKey, reqBody)
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("failed to connect to Swan Inference: %v", err)
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("failed to read response: %v", err)
		}

		if resp.StatusCode != http.StatusOK {
			var errResp struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if resp.StatusCode == http.StatusForbidden {
				color.Yellow("The payout and owner addresses are set by the account owner in the dashboard: %s (Settings).", build.DefaultInferenceDashboardURL)
			}
			if json.Unmarshal(body, &errResp) == nil && errResp.Error.Message != "" {
				return fmt.Errorf("failed to update: %s", errResp.Error.Message)
			}
			return fmt.Errorf("failed to update (HTTP %d): %s", resp.StatusCode, string(body))
		}

		fmt.Println()
		color.Green("Beneficiary address updated!")

		// Read it back from the platform rather than echoing the argument.
		// Repeating what was typed confirms nothing: the point of showing it
		// is to see the value the platform now holds, on the same terminal,
		// without opening a browser.
		if addresses, err := fetchProviderAddresses(serviceURL, apiKey); err != nil {
			fmt.Printf("Rewards will be sent to: %s\n", address)
			fmt.Printf("%s\n", color.HiBlackString("Could not read the stored value back: %v", err))
		} else {
			printProviderAddresses(addresses)
			if !strings.EqualFold(addresses.BeneficiaryAddress, address) {
				color.Yellow("Stored beneficiary %s does not match the address just sent (%s).",
					addresses.BeneficiaryAddress, address)
			}
		}
		fmt.Println()

		return nil
	},
}

var inferenceRecommendModelsCmd = &cli.Command{
	Name:    "recommend-models",
	Usage:   "Show model recommendations based on demand and your hardware",
	Aliases: []string{"recommend"},
	Description: `Query the Swan Inference model marketplace to find the most profitable models
for your GPU hardware. Combines model pricing, demand data, and provider supply
to estimate daily earnings.

Examples:
  # Show top 10 recommended models
  computing-provider inference recommend-models

  # Show only models compatible with your GPU
  computing-provider inference recommend-models --compatible-only

  # Override detected VRAM (e.g., for planning)
  computing-provider inference recommend-models --vram 24

  # Filter by category
  computing-provider inference recommend-models --category text-generation

  # Output as JSON
  computing-provider inference recommend-models --json`,
	Flags: []cli.Flag{
		&cli.IntFlag{
			Name:  "vram",
			Usage: "Override auto-detected per-GPU VRAM in GB",
		},
		&cli.IntFlag{
			Name:  "top",
			Usage: "Number of models to show",
			Value: 10,
		},
		&cli.StringFlag{
			Name:  "category",
			Usage: "Filter by category (e.g., text-generation, image-generation, embedding)",
		},
		&cli.BoolFlag{
			Name:    "json",
			Usage:   "Output in JSON format",
			Aliases: []string{"j"},
		},
		&cli.BoolFlag{
			Name:  "compatible-only",
			Usage: "Show only models that fit your GPU VRAM",
		},
		&cli.StringFlag{
			Name:  "sort",
			Usage: "Sort by: earnings (default), requests, providers, vram",
			Value: "earnings",
		},
	},
	Action: func(cctx *cli.Context) error {
		cpRepoPath, err := homedir.Expand(cctx.String(FlagRepo.Name))
		if err != nil {
			return fmt.Errorf("failed to expand repo path: %v", err)
		}
		if err := conf.InitConfig(cpRepoPath, true); err != nil {
			return fmt.Errorf("failed to load config: %v", err)
		}

		cfg := conf.GetConfig()
		serviceURL := getServiceURL(cfg)

		// Detect GPU hardware
		hardware := computing.DetectGPUHardware()
		vramPerGPU := 0
		totalVRAM := 0
		if hardware != nil {
			vramPerGPU = hardware.VRAMGB
			totalVRAM = hardware.VRAMGB * hardware.GPUCount
		}
		if cctx.IsSet("vram") {
			vramPerGPU = cctx.Int("vram")
			if hardware != nil {
				totalVRAM = vramPerGPU * hardware.GPUCount
			} else {
				totalVRAM = vramPerGPU
			}
		}

		// Fetch model demand data
		sizing := demandSizing{ctx: cctx.Context, cpRepoPath: cpRepoPath, policy: cfg.Inference.AutoSwitch, hardware: hardware, vramPerGPU: vramPerGPU}
		entries, sizingNotes, err := fetchModelDemand(sizing, serviceURL, cctx.String("category"), totalVRAM, cctx.Bool("compatible-only"))
		if err != nil {
			return err
		}

		// Sort
		sortField := cctx.String("sort")
		sort.Slice(entries, func(i, j int) bool {
			switch sortField {
			case "requests":
				return entries[i].Requests24h > entries[j].Requests24h
			case "providers":
				return entries[i].OnlineProviders < entries[j].OnlineProviders
			case "vram":
				// Unknown requirements sort last, not first as a zero would.
				vi, vj := entries[i].vramGiB(), entries[j].vramGiB()
				if (vi == 0) != (vj == 0) {
					return vj == 0
				}
				return vi < vj
			default: // "earnings"
				return entries[i].EstDailyEarnings > entries[j].EstDailyEarnings
			}
		})

		// Limit results
		totalModels := len(entries)
		top := cctx.Int("top")
		if top > 0 && top < len(entries) {
			entries = entries[:top]
		}

		// JSON output
		if cctx.Bool("json") {
			output, _ := json.MarshalIndent(entries, "", "  ")
			fmt.Println(string(output))
			return nil
		}

		// Print header
		nodeName := cfg.API.NodeName
		if nodeName == "" {
			nodeName = "Unknown"
		}

		fmt.Println()
		fmt.Printf("Swan Inference \u2014 Model Recommendations for %s\n", nodeName)
		if hardware != nil {
			gpuLabel := hardware.GPUModel
			if hardware.GPUCount > 1 {
				fmt.Printf("Hardware: %dx %s (%d GB each, %d GB total)\n", hardware.GPUCount, gpuLabel, vramPerGPU, totalVRAM)
			} else {
				fmt.Printf("Hardware: %s (%d GB)\n", gpuLabel, vramPerGPU)
			}
		} else if vramPerGPU > 0 {
			fmt.Printf("Hardware: VRAM override %d GB\n", vramPerGPU)
		} else {
			color.Yellow("Hardware: Not detected (use --vram to specify)")
		}
		fmt.Println(strings.Repeat("\u2550", 70))
		fmt.Println()

		if len(entries) == 0 {
			color.Yellow("No models found matching your criteria.")
			if cctx.Bool("compatible-only") {
				fmt.Println("Try removing --compatible-only to see all models.")
			}
			return nil
		}

		// Table output
		table := tablewriter.NewWriter(os.Stdout)
		table.SetHeader([]string{"MODEL", "VRAM", "PRICE (IN/OUT)", "24H REQ", "PROVIDERS", "TREND", "EST $/DAY", "FIT"})
		table.SetAutoFormatHeaders(false)
		table.SetHeaderAlignment(tablewriter.ALIGN_LEFT)
		table.SetAlignment(tablewriter.ALIGN_LEFT)
		table.SetHeaderLine(false)
		table.SetBorder(false)
		table.SetCenterSeparator("")
		table.SetColumnSeparator("")
		table.SetRowSeparator("")
		table.SetTablePadding("  ")
		table.SetNoWhiteSpace(true)

		for _, e := range entries {
			// A glyph as well as a colour: colour means nothing to a
			// colour-blind reader and nothing at all when piped to a file.
			fit := "?"
			fitColor := tablewriter.FgYellowColor
			switch e.VRAMFit {
			case market.FitFits:
				fit, fitColor = "\u2713", tablewriter.FgGreenColor
			case market.FitTooLarge:
				fit, fitColor = "\u2717", tablewriter.FgRedColor
			}

			vramStr := e.vramLabel()

			priceStr := fmt.Sprintf("$%.2f/$%.2f", e.InputPrice, e.OutputPrice)
			reqStr := fmt.Sprintf("%d", e.Requests24h)
			provStr := fmt.Sprintf("%d", e.OnlineProviders)

			trendStr := demandTrendSymbol(e.DemandTrend)

			earningStr := "-"
			if e.EstDailyEarnings > 0 {
				earningStr = fmt.Sprintf("$%.2f", e.EstDailyEarnings)
			}

			// Truncate model ID for display
			modelDisplay := e.ModelID
			if len(modelDisplay) > 40 {
				modelDisplay = modelDisplay[:37] + "..."
			}

			colors := []tablewriter.Colors{{}, {}, {}, {}, {}, {}, {}, {fitColor}}

			table.Rich([]string{modelDisplay, vramStr, priceStr, reqStr, provStr, trendStr, earningStr, fit}, colors)
		}

		table.Render()

		fmt.Println()
		sortLabel := sortField
		if sortLabel == "" {
			sortLabel = "earnings"
		}
		fmt.Printf("Showing %d of %d models (sorted by %s)\n", len(entries), totalModels, sortLabel)

		// Say plainly how many requirements are unmeasured. Without this the
		// "?" column reads as a rendering quirk rather than the reason a
		// model will not be picked automatically.
		unknown := 0
		for _, e := range entries {
			if e.VRAMFit == market.FitUnknown {
				unknown++
			}
		}
		fmt.Println("FIT: \u2713 fits  \u2717 too large  ? requirement unknown")
		fmt.Println("VRAM: measured on this node, or derived from the model's own metadata at the precision shown")
		fmt.Println("      (\"native\" is the repository's own; any other assumes a build at that precision exists)")
		for _, n := range sizingNotes {
			fmt.Println("  - " + n)
		}
		if unknown > 0 {
			fmt.Printf("%d of %d could not be sized; a model with an unknown requirement is never selected automatically.\n", unknown, len(entries))
		}

		if !cctx.Bool("compatible-only") && vramPerGPU > 0 {
			fmt.Println("Tip: Use --compatible-only to hide models known not to fit your hardware")
		}
		fmt.Println("Tip: Use 'inference select-model' to interactively pick and configure a model")
		fmt.Println()

		return nil
	},
}

// fetchModelDemand fetches model demand data and returns display entries,
// with a requirement worked out for every model the marketplace did not
// publish one for, and notes saying how those were arrived at.
//
// The HTTP call and the response shape live in internal/market because the
// auto-switch planner reads the same table; two fetchers for one endpoint
// would eventually disagree about a model, and the disagreement would show up
// in the unattended path. The sizing is the planner's for the same reason.
func fetchModelDemand(sizing demandSizing, serviceURL, categoryFilter string, totalVRAM int, compatibleOnly bool) ([]modelDemandEntry, []string, error) {
	models, err := market.FetchDemand(serviceURL, categoryFilter)
	if err != nil {
		return nil, nil, err
	}

	var notes []string
	var estimates map[string]*vram.FitResult
	// With no budget there is nothing to fit against: every derived model
	// would read "too large", which is worse than unknown.
	if totalVRAM > 0 {
		memory, memErr := modelmem.Load(sizing.cpRepoPath)
		if memErr != nil {
			notes = append(notes, fmt.Sprintf("the node's model memory could not be read (%v), so measured figures are unavailable", memErr))
			memory = nil
		}
		hw := modelmem.Hardware{VRAMPerGPUGB: sizing.vramPerGPU}
		if sizing.hardware != nil {
			hw.GPUModel, hw.GPUCount = sizing.hardware.GPUModel, sizing.hardware.GPUCount
		}
		ctx := sizing.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		estimates = deriveMissingVRAM(ctx, models, plannerContext(sizing.policy), float64(totalVRAM), sizing.policy.MinPrecision, memory, hw, &notes)
	}

	var entries []modelDemandEntry
	for _, m := range models {
		entry := modelDemandEntry{
			ModelID:          m.ModelID,
			Name:             m.ModelName,
			Category:         m.Category,
			InputPrice:       m.InputPrice,
			OutputPrice:      m.OutputPrice,
			OnlineProviders:  m.OnlineProviders,
			Requests24h:      m.Requests24h,
			Tokens24h:        m.Tokens24h,
			Revenue24h:       m.Revenue24h,
			AvgLatencyMs:     m.AvgLatencyMs,
			DemandTrend:      m.DemandTrend,
			DemandChangePct:  m.DemandChangePct,
			MinVRAMGB:        m.MinVRAMGB,
			VRAMFit:          m.Fit(totalVRAM),
			EstDailyEarnings: m.EstDailyEarnings,
		}
		switch {
		case m.VRAMKnown && m.MinVRAMGB > 0:
			// A published requirement outranks anything derived here.
			entry.VRAMSource = vramFromMarketplace
		case estimates[m.ModelID] != nil && estimates[m.ModelID].Known():
			fit := estimates[m.ModelID]
			entry.EstimatedVRAMGiB = fit.TotalGiB
			entry.VRAMSource = string(fit.Source)
			entry.VRAMPrecision = fit.Precision
			if fit.Fits {
				entry.VRAMFit = market.FitFits
			} else {
				entry.VRAMFit = market.FitTooLarge
			}
		}
		entry.Compatible = entry.VRAMFit == market.FitFits

		// --compatible-only hides what is known not to fit. It does not hide
		// the unknowns: a model nothing could size would otherwise vanish
		// with no way to tell why.
		if compatibleOnly && entry.VRAMFit == market.FitTooLarge {
			continue
		}
		entries = append(entries, entry)
	}

	return entries, notes, nil
}

// demandTrendSymbol returns an arrow symbol for the demand trend.
func demandTrendSymbol(trend string) string {
	switch trend {
	case "up":
		return "\u2191"
	case "down":
		return "\u2193"
	default:
		return "\u2192"
	}
}

var inferenceSelectModelCmd = &cli.Command{
	Name:    "select-model",
	Usage:   "Interactively pick a model from the marketplace and add it to your config",
	Aliases: []string{"select"},
	Description: `Browse the Swan Inference model marketplace, pick a model that fits your
hardware, and automatically configure it in models.json and config.toml.
The running provider will hot-reload the new model via fsnotify.

With --auto, no prompts are shown: models are ranked by a competition-adjusted
earnings score (est_earnings / (online_providers + 1), boosted by rising demand),
matched against locally running model servers (SGLang/vLLM/Ollama, discovered
automatically), and the best servable model(s) are written to the config.

Examples:
  # Interactive model selection
  computing-provider inference select-model

  # Fully automatic: pick and configure the best model for this machine
  computing-provider inference select-model --auto

  # Automatically configure the 3 best models (e.g., an Ollama host)
  computing-provider inference select-model --auto --top 3

  # Pre-filter by category
  computing-provider inference select-model --category text-generation

  # Skip prompts with flags
  computing-provider inference select-model --endpoint http://localhost:30000

  # Override detected VRAM
  computing-provider inference select-model --vram 24`,
	Flags: []cli.Flag{
		&cli.IntFlag{
			Name:  "vram",
			Usage: "Override auto-detected per-GPU VRAM in GB",
		},
		&cli.StringFlag{
			Name:  "endpoint",
			Usage: "Model server endpoint URL (skip prompt; in --auto mode, fallback endpoint when no local server matches)",
		},
		&cli.StringFlag{
			Name:  "category",
			Usage: "Filter by category (e.g., text-generation, image-generation, embedding)",
		},
		&cli.BoolFlag{
			Name:  "auto",
			Usage: "Automatically select and configure the best model(s) without prompts",
		},
		&cli.IntFlag{
			Name:  "top",
			Usage: "Number of models to configure in --auto mode",
			Value: 1,
		},
		&cli.BoolFlag{
			Name:    "json",
			Usage:   "Output result as JSON (--auto mode only)",
			Aliases: []string{"j"},
		},
	},
	Action: func(cctx *cli.Context) error {
		cpRepoPath, err := homedir.Expand(cctx.String(FlagRepo.Name))
		if err != nil {
			return fmt.Errorf("failed to expand repo path: %v", err)
		}
		if err := conf.InitConfig(cpRepoPath, true); err != nil {
			return fmt.Errorf("failed to load config: %v", err)
		}

		cfg := conf.GetConfig()
		serviceURL := getServiceURL(cfg)

		// Detect GPU hardware
		hardware := computing.DetectGPUHardware()
		vramPerGPU := 0
		totalVRAM := 0
		if hardware != nil {
			vramPerGPU = hardware.VRAMGB
			totalVRAM = hardware.VRAMGB * hardware.GPUCount
		}
		if cctx.IsSet("vram") {
			vramPerGPU = cctx.Int("vram")
			if hardware != nil {
				totalVRAM = vramPerGPU * hardware.GPUCount
			} else {
				totalVRAM = vramPerGPU
			}
		}

		if cctx.Bool("auto") {
			return runAutoSelectModel(cctx, cfg, cpRepoPath, serviceURL, hardware, vramPerGPU, totalVRAM)
		}

		setup.PrintHeader("Swan Inference - Model Selection")

		if hardware != nil {
			gpuLabel := hardware.GPUModel
			if hardware.GPUCount > 1 {
				fmt.Printf("Hardware: %dx %s (%d GB each, %d GB total)\n", hardware.GPUCount, gpuLabel, vramPerGPU, totalVRAM)
			} else {
				fmt.Printf("Hardware: %s (%d GB)\n", gpuLabel, vramPerGPU)
			}
		} else if vramPerGPU > 0 {
			fmt.Printf("Hardware: VRAM override %d GB\n", vramPerGPU)
		} else {
			color.Yellow("Hardware: Not detected (use --vram to specify)")
		}
		fmt.Println()

		// Hide only what is known not to fit. Models whose requirement is
		// unpublished are still offered, but labelled, because this is an
		// interactive pick: the operator can judge a model this tool cannot.
		compatibleOnly := vramPerGPU > 0
		sizing := demandSizing{ctx: cctx.Context, cpRepoPath: cpRepoPath, policy: cfg.Inference.AutoSwitch, hardware: hardware, vramPerGPU: vramPerGPU}
		entries, _, err := fetchModelDemand(sizing, serviceURL, cctx.String("category"), totalVRAM, compatibleOnly)
		if err != nil {
			return err
		}

		if len(entries) == 0 {
			color.Yellow("No models found that fit this hardware.")
			if compatibleOnly {
				fmt.Println("Try using --vram with a higher value, or remove it to see all models.")
			}
			return nil
		}

		// Sort by estimated earnings (best first)
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].EstDailyEarnings > entries[j].EstDailyEarnings
		})

		// Build selection options
		options := make([]setup.SelectionOption, len(entries))
		for i, e := range entries {
			vramStr := e.vramLabel()
			earningStr := "-"
			if e.EstDailyEarnings > 0 {
				earningStr = fmt.Sprintf("$%.2f/day", e.EstDailyEarnings)
			}
			trendStr := demandTrendSymbol(e.DemandTrend)

			options[i] = setup.SelectionOption{
				Label:       e.ModelID,
				Description: fmt.Sprintf("VRAM: %s | %s (in/out): $%.2f/$%.2f | %d req/24h | %d providers | %s est | %s", vramStr, e.Category, e.InputPrice, e.OutputPrice, e.Requests24h, e.OnlineProviders, earningStr, trendStr),
			}
		}

		prompter := setup.NewPrompter()

		fmt.Printf("Found %d models (VRAM \"unknown\" means nothing could size it; check it fits before selecting):\n\n", len(entries))
		idx, err := prompter.AskSelection("Select a model to serve:", options)
		if err != nil {
			return fmt.Errorf("selection failed: %v", err)
		}

		selected := entries[idx]
		fmt.Println()
		setup.PrintSuccess(fmt.Sprintf("Selected: %s", selected.ModelID))

		// Ask for endpoint
		endpoint := cctx.String("endpoint")
		if endpoint == "" {
			endpoint, err = prompter.AskString("Model server endpoint URL", "http://localhost:30000")
			if err != nil {
				return fmt.Errorf("failed to read endpoint: %v", err)
			}
		}

		// Determine GPU memory in MB
		gpuMemoryMB := 0
		if v := selected.vramGiB(); v > 0 {
			gpuMemoryMB = int(v * 1024)
		} else if vramPerGPU > 0 {
			gpuMemoryMB = vramPerGPU * 1000
		}

		gpuMemStr, err := prompter.AskString("GPU memory for this model (MB)", strconv.Itoa(gpuMemoryMB))
		if err != nil {
			return fmt.Errorf("failed to read GPU memory: %v", err)
		}
		gpuMemoryMB, err = strconv.Atoi(gpuMemStr)
		if err != nil {
			return fmt.Errorf("invalid GPU memory value: %v", err)
		}

		// Load existing models.json
		models, err := conf.LoadModelsJson(cpRepoPath)
		if err != nil {
			return fmt.Errorf("failed to load models.json: %v", err)
		}

		// Check for duplicate
		if _, exists := models[selected.ModelID]; exists {
			overwrite, err := prompter.AskYesNo(fmt.Sprintf("Model %s already exists in models.json. Overwrite?", selected.ModelID), false)
			if err != nil {
				return fmt.Errorf("failed to read confirmation: %v", err)
			}
			if !overwrite {
				fmt.Println("Cancelled.")
				return nil
			}
		}

		// Add model entry
		category := selected.Category
		if category == "" {
			category = "text-generation"
		}
		models[selected.ModelID] = conf.ModelConfig{
			Endpoint:  endpoint,
			GPUMemory: gpuMemoryMB,
			Category:  category,
		}

		// Write models.json (atomic write triggers fsnotify hot-reload)
		if err := conf.WriteModelsJson(cpRepoPath, models); err != nil {
			return fmt.Errorf("failed to write models.json: %v", err)
		}
		setup.PrintSuccess("Updated models.json")

		// Update config.toml Models list
		existingModels := cfg.Inference.Models
		found := false
		for _, m := range existingModels {
			if m == selected.ModelID {
				found = true
				break
			}
		}
		if !found {
			updatedModels := append(existingModels, selected.ModelID)
			if err := conf.UpdateInferenceConfig(cpRepoPath, "", updatedModels); err != nil {
				color.Yellow("Warning: Could not update config.toml Models list: %v", err)
				fmt.Printf("Please manually add \"%s\" to the Models list in config.toml\n", selected.ModelID)
			} else {
				setup.PrintSuccess("Updated config.toml")
			}
		}

		// Success summary
		fmt.Println()
		setup.PrintHeader("Model Added Successfully")
		setup.PrintKeyValue("Model", selected.ModelID)
		setup.PrintKeyValue("Category", category)
		setup.PrintKeyValue("Endpoint", endpoint)
		setup.PrintKeyValue("GPU Memory", fmt.Sprintf("%d MB", gpuMemoryMB))
		if selected.EstDailyEarnings > 0 {
			setup.PrintKeyValue("Est. Earnings", fmt.Sprintf("$%.2f/day", selected.EstDailyEarnings))
		}
		fmt.Println()

		fmt.Println("Next steps:")
		setup.PrintBullet(fmt.Sprintf("Ensure your model server is running at %s", endpoint))
		setup.PrintBullet("If the provider is running, the model will be hot-reloaded automatically")
		setup.PrintBullet("Otherwise start it: computing-provider run")
		fmt.Println()

		return nil
	},
}

// --- select-model --auto ---

// autoSelectResult describes one model configured (or confirmed) by auto-selection.
type autoSelectResult struct {
	ModelID           string  `json:"model_id"`
	Endpoint          string  `json:"endpoint"`
	LocalModel        string  `json:"local_model,omitempty"`
	ServerType        string  `json:"server_type"`
	Category          string  `json:"category"`
	GPUMemoryMB       int     `json:"gpu_memory_mb"`
	Score             float64 `json:"score"`
	EstDailyEarnings  float64 `json:"est_daily_earnings"`
	MatchConfidence   float64 `json:"match_confidence"`
	AlreadyConfigured bool    `json:"already_configured,omitempty"`
}

// autoSelectScore ranks a marketplace model for auto-selection: estimated
// earnings divided by provider competition, boosted/penalized by demand trend.
func autoSelectScore(e modelDemandEntry) float64 {
	base := e.EstDailyEarnings
	if base == 0 {
		// No per-provider estimate; fall back to the model's network-wide revenue,
		// which the competition divisor below scales to an approximate share.
		base = e.Revenue24h
	}
	trend := 1.0
	switch e.DemandTrend {
	case "up":
		trend = 1.2
	case "down":
		trend = 0.8
	}
	return base / float64(e.OnlineProviders+1) * trend
}

// autoEndpointMatch is a resolved local server for a marketplace model.
type autoEndpointMatch struct {
	server     setup.DiscoveredServer
	localModel string
	confidence float64
}

// autoMatchConfidenceMin is the minimum name-match confidence required to wire
// a marketplace model to a locally served model without user confirmation.
const autoMatchConfidenceMin = 0.7

// matchEntryToServers finds the discovered server that serves the given
// marketplace model, if any, using the setup wizard's fuzzy name matching.
func matchEntryToServers(e modelDemandEntry, servers []setup.DiscoveredServer) *autoEndpointMatch {
	swan := []setup.SwanModel{{ID: e.ModelID, Name: e.Name, Category: e.Category, Active: true}}
	var best *autoEndpointMatch
	for _, srv := range servers {
		if !srv.Healthy || len(srv.Models) == 0 {
			continue
		}
		for _, m := range setup.MatchModels(srv.Models, swan) {
			if m.Confidence < autoMatchConfidenceMin {
				continue
			}
			if best == nil || m.Confidence > best.confidence {
				best = &autoEndpointMatch{server: srv, localModel: m.LocalModel, confidence: m.Confidence}
			}
		}
	}
	return best
}

// runAutoSelectModel implements `select-model --auto`: rank compatible models by
// score, resolve endpoints from running local servers, and write the config.
func runAutoSelectModel(cctx *cli.Context, cfg *conf.ComputeNode, cpRepoPath, serviceURL string, hardware *computing.HardwareInfo, vramPerGPU, totalVRAM int) error {
	jsonOut := cctx.Bool("json")
	topN := cctx.Int("top")
	if topN < 1 {
		topN = 1
	}

	sizing := demandSizing{ctx: cctx.Context, cpRepoPath: cpRepoPath, policy: cfg.Inference.AutoSwitch, hardware: hardware, vramPerGPU: vramPerGPU}
	entries, _, err := fetchModelDemand(sizing, serviceURL, cctx.String("category"), totalVRAM, vramPerGPU > 0)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return fmt.Errorf("no compatible models found (detected %d GB VRAM; use --vram to override)", vramPerGPU)
	}

	sort.Slice(entries, func(i, j int) bool {
		si, sj := autoSelectScore(entries[i]), autoSelectScore(entries[j])
		if si != sj {
			return si > sj
		}
		return entries[i].Requests24h > entries[j].Requests24h
	})

	servers := setup.NewModelDiscovery().DiscoverAll()

	models, err := conf.LoadModelsJson(cpRepoPath)
	if err != nil {
		return fmt.Errorf("failed to load models.json: %v", err)
	}
	configuredModels := make(map[string]bool)
	for _, m := range cfg.Inference.Models {
		configuredModels[m] = true
	}

	fallbackEndpoint := cctx.String("endpoint")
	var selected []autoSelectResult
	var unserved []modelDemandEntry

	for _, e := range entries {
		if len(selected) >= topN {
			break
		}

		// Best model already configured: confirm it, don't rewrite.
		if existing, ok := models[e.ModelID]; ok && configuredModels[e.ModelID] {
			selected = append(selected, autoSelectResult{
				ModelID:           e.ModelID,
				Endpoint:          existing.Endpoint,
				LocalModel:        existing.LocalModel,
				ServerType:        "configured",
				Category:          existing.Category,
				GPUMemoryMB:       existing.GPUMemory,
				Score:             autoSelectScore(e),
				EstDailyEarnings:  e.EstDailyEarnings,
				MatchConfidence:   1.0,
				AlreadyConfigured: true,
			})
			continue
		}

		match := matchEntryToServers(e, servers)
		endpoint := ""
		localModel := ""
		serverType := ""
		confidence := 0.0
		if match != nil {
			endpoint = match.server.Endpoint
			serverType = string(match.server.Type)
			confidence = match.confidence
			if !strings.EqualFold(match.localModel, e.ModelID) {
				localModel = match.localModel
			}
		} else if fallbackEndpoint != "" {
			endpoint = fallbackEndpoint
			serverType = "manual"
		} else {
			unserved = append(unserved, e)
			continue
		}

		gpuMemoryMB := int(e.vramGiB() * 1024)
		if gpuMemoryMB == 0 {
			name := localModel
			if name == "" {
				name = e.ModelID
			}
			gpuMemoryMB = setup.EstimateGPUMemory(name)
		}
		category := e.Category
		if category == "" {
			category = "text-generation"
		}

		models[e.ModelID] = conf.ModelConfig{
			Endpoint:   endpoint,
			GPUMemory:  gpuMemoryMB,
			Category:   category,
			LocalModel: localModel,
		}
		selected = append(selected, autoSelectResult{
			ModelID:          e.ModelID,
			Endpoint:         endpoint,
			LocalModel:       localModel,
			ServerType:       serverType,
			Category:         category,
			GPUMemoryMB:      gpuMemoryMB,
			Score:            autoSelectScore(e),
			EstDailyEarnings: e.EstDailyEarnings,
			MatchConfidence:  confidence,
		})
	}

	// Persist config only when something new was selected.
	newCount := 0
	for _, s := range selected {
		if !s.AlreadyConfigured {
			newCount++
		}
	}
	if newCount > 0 {
		if err := conf.WriteModelsJson(cpRepoPath, models); err != nil {
			return fmt.Errorf("failed to write models.json: %v", err)
		}
		updatedModels := cfg.Inference.Models
		for _, s := range selected {
			if !configuredModels[s.ModelID] {
				updatedModels = append(updatedModels, s.ModelID)
			}
		}
		if err := conf.UpdateInferenceConfig(cpRepoPath, "", updatedModels); err != nil {
			return fmt.Errorf("failed to update config.toml Models list: %v", err)
		}
	}

	if len(unserved) > 3 {
		unserved = unserved[:3]
	}

	if jsonOut {
		out := map[string]interface{}{
			"hardware": hardware,
			"selected": selected,
			"unserved": unserved,
		}
		data, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	setup.PrintHeader("Swan Inference - Auto Model Selection")
	if hardware != nil {
		if hardware.GPUCount > 1 {
			fmt.Printf("Hardware: %dx %s (%d GB each, %d GB total)\n", hardware.GPUCount, hardware.GPUModel, vramPerGPU, totalVRAM)
		} else {
			fmt.Printf("Hardware: %s (%d GB)\n", hardware.GPUModel, vramPerGPU)
		}
	} else if vramPerGPU > 0 {
		fmt.Printf("Hardware: VRAM override %d GB\n", vramPerGPU)
	} else {
		color.Yellow("Hardware: Not detected (use --vram to specify)")
	}

	if len(servers) == 0 {
		fmt.Println("Local model servers: none detected")
	} else {
		var labels []string
		for _, s := range servers {
			labels = append(labels, fmt.Sprintf("%s @ %s:%d (%d models)", s.Type, s.Host, s.Port, len(s.Models)))
		}
		fmt.Printf("Local model servers: %s\n", strings.Join(labels, ", "))
	}
	fmt.Println()

	if len(selected) > 0 {
		table := tablewriter.NewWriter(os.Stdout)
		table.SetHeader([]string{"MODEL", "ENDPOINT", "SERVER", "LOCAL NAME", "EST $/DAY", "STATUS"})
		table.SetAutoFormatHeaders(false)
		table.SetHeaderAlignment(tablewriter.ALIGN_LEFT)
		table.SetAlignment(tablewriter.ALIGN_LEFT)
		table.SetHeaderLine(false)
		table.SetBorder(false)
		table.SetCenterSeparator("")
		table.SetColumnSeparator("")
		table.SetRowSeparator("")
		table.SetTablePadding("  ")
		table.SetNoWhiteSpace(true)
		for _, s := range selected {
			earningStr := "-"
			if s.EstDailyEarnings > 0 {
				earningStr = fmt.Sprintf("$%.2f", s.EstDailyEarnings)
			}
			status := "added"
			if s.AlreadyConfigured {
				status = "already configured"
			}
			localName := s.LocalModel
			if localName == "" {
				localName = "-"
			}
			table.Append([]string{s.ModelID, s.Endpoint, s.ServerType, localName, earningStr, status})
		}
		table.Render()
		fmt.Println()
		if newCount > 0 {
			setup.PrintSuccess(fmt.Sprintf("Configured %d new model(s) — updated models.json and config.toml", newCount))
			setup.PrintBullet("If the provider is running, models are hot-reloaded automatically; otherwise: computing-provider run")
		} else {
			setup.PrintSuccess("Best model(s) already configured — nothing to change")
		}
	}

	if len(selected) < topN {
		fmt.Println()
		color.Yellow("%d of the top-scoring model(s) are not served by any running local server:", len(unserved))
		for _, e := range unserved {
			score := autoSelectScore(e)
			fmt.Printf("  %s (score %.2f, VRAM %s)\n", e.ModelID, score, e.vramLabel())
		}
		fmt.Println()
		fmt.Println("To serve one of them, start a local model server first, e.g.:")
		fmt.Println("  SGLang: docker run -d --gpus all -p 30000:30000 --shm-size 4g --ipc=host \\")
		fmt.Println("    lmsysorg/sglang:latest python3 -m sglang.launch_server \\")
		fmt.Println("    --model-path <MODEL_ID> --host 0.0.0.0 --port 30000 --served-model-name <MODEL_ID>")
		fmt.Println("  Ollama: ollama pull <model-tag>")
		fmt.Println("Then re-run: computing-provider inference select-model --auto")
	}
	fmt.Println()

	return nil
}
