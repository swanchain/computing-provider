# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## ⚠️ This repository is PUBLIC

Anything committed here is world-readable the moment it is pushed, and stays
reachable in git history and in forks even after it is deleted. A previous
commit put an internal competitive-strategy document here and it had to be
removed after the fact — deletion did not unpublish it.

**Do not commit to this repo:**

- Anything marked "Internal", "Confidential", or "not for external distribution"
- Marketplace economics: pool settlement figures, subscription revenue, payout
  ratios, margins, unit costs
- Competitor analysis or strategic positioning
- Verification internals: sampling rates, detection thresholds, which requests
  are probes, or how probe traffic is selected — publishing these tells a
  dishonest provider exactly how to stay under them
- Credentials, API keys, private keys, or customer data
- **Cross-repo issue links into the private repo** — `swanchain/swan-inference#NNN`
  or the bare `swan-inference#NNN` short form. This covers code comments, docs,
  commit messages, and issue and PR descriptions and comments alike. The link
  resolves for nobody outside the org, yet still discloses that the issue
  exists, its number, and by implication the work going on there. Say what was
  found instead: "the server stores a zero context length for most
  provider-model pairs" tells a reader everything useful without pointing at an
  internal tracker.

**Where that material belongs:** the private `swanchain/swan-inference`
repository. This repo is the provider *client*; if a document is about the
marketplace rather than about running a node, it almost certainly belongs there.

Naming the service in operational context is fine — a dev-setup guide may say
"confirm swan-inference is running on port 8081". The rule is about *links into
the private tracker*, not the word.

**What is fine here:** anything a provider operator needs in order to run a
node — protocol shapes, configuration, model setup, declared capability formats,
and the behavioural consequences of platform rules (for example, that failing
repeatedly removes you from routing).

CI enforces a keyword scan on changed files; see
`.github/workflows/internal-docs-guard.yaml`. It is a safety net for the obvious
cases, not a substitute for judgement.

## Git Commit Policy

- Do NOT include `Co-Authored-By` lines in commit messages
- Keep commit messages concise and descriptive

## Project Overview

Computing Provider v2 is a CLI tool that turns GPUs into AI inference endpoints on the Swan Chain network. It connects outbound to Swan Inference via WebSocket (no inbound ports needed), registers available models, and forwards inference requests to local model servers (SGLang/Ollama).

**Inference-only.** The legacy ZK-Proof/UBI-task mode, wallets, and smart-contract bindings were removed (see commit `677e37d`); that workload lives in the legacy [go-computing-provider](https://github.com/swanchain/go-computing-provider) repo. "UBI rewards" in this repo refers to the server-side inference rewards program (token throughput/uptime-based) — no client-side blockchain code is involved. No wallet is required (a beneficiary address is optional, for rewards).

## Prerequisites

**Build requirements:**
```bash
# Ubuntu/Debian
sudo apt-get update && sudo apt-get install -y git make

# Install Go 1.21+ (https://go.dev/dl/)
wget https://go.dev/dl/go1.22.0.linux-amd64.tar.gz
sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf go1.22.0.linux-amd64.tar.gz
echo 'export PATH=$PATH:/usr/local/go/bin' >> ~/.bashrc
source ~/.bashrc

# macOS (via Homebrew)
brew install go git make
```

**Runtime requirements (at least one):**
- Docker + NVIDIA Container Toolkit (Linux with NVIDIA GPU)
- Ollama (macOS or Linux)

## Build & Run

```bash
# Build for mainnet (or testnet)
make clean && make mainnet && make install
make clean && make testnet && make install

# Cross-platform builds
make darwin-arm64                # macOS Apple Silicon (mainnet)
make darwin-arm64-testnet        # macOS Apple Silicon (testnet)
make linux-arm64                 # Linux ARM64 (mainnet)
make linux-arm64-testnet         # Linux ARM64 (testnet)

# Setup (recommended - handles auth, config, and model discovery)
computing-provider setup

# Run
computing-provider run

# Development - always use go run to pick up code changes
go run ./cmd/computing-provider run

# If using binary, rebuild after changes
go build -o computing-provider ./cmd/computing-provider && ./computing-provider run
```

**Build injects via ldflags:** `build.NetWorkTag` (mainnet/testnet) and `build.CurrentCommit` (git hash).

## Inference Quick Reference

**Prerequisites:** Docker + NVIDIA Container Toolkit (Linux) or Ollama (macOS)

**Recommended: Use the Setup Wizard**
```bash
# Start your model server first (SGLang, vLLM, or Ollama)
# Then run the setup wizard:
computing-provider setup
```

The wizard handles:
- Prerequisites check
- Account creation/login
- Auto-discovery of running model servers
- Auto-matching local models to Swan Inference model IDs
- Config file generation

**Config files (generated by setup):**
- `$CP_PATH/config.toml` - Provider settings
- `$CP_PATH/models.json` - Model endpoints mapping

**Example models.json:**
```json
{
  "meta-llama/Llama-3.2-3B-Instruct": {
    "endpoint": "http://localhost:30000",
    "gpu_memory": 8000,
    "category": "text-generation"
  },
  "Qwen/Qwen2.5-7B-Instruct": {
    "endpoint": "http://localhost:11434",
    "gpu_memory": 14000,
    "category": "text-generation",
    "local_model": "qwen2.5:7b"
  }
}
```

> **Disabling:** `"disabled": true` keeps a model off across restarts; disabling through the API lasts only until the daemon restarts. A reload applies the file's value only when it changes, so it does not undo an API enable or disable.

> **Note:** Model IDs use HuggingFace repo IDs (e.g., `meta-llama/Llama-3.2-3B-Instruct`). `local_model` is used when your server uses different model names (e.g., Ollama's `qwen2.5:7b`)

**Start SGLang server:**
```bash
docker run -d --gpus all -p 30000:30000 --name sglang \
  --shm-size 4g --ipc=host \
  lmsysorg/sglang:latest \
  python3 -m sglang.launch_server \
    --model-path meta-llama/Llama-3.2-3B-Instruct \
    --host 0.0.0.0 --port 30000 \
    --served-model-name meta-llama/Llama-3.2-3B-Instruct
```

> **Performance:** See [SGLang Performance Tuning Best Practices](docs/sglang-best-practices.md) for GPU-specific configs, memory tuning, and multi-GPU TP settings.

## Testing

```bash
go test ./...                           # All tests
go test ./internal/setup/...            # Single package
go test -run TestFunctionName ./path/   # Single test
```

Test coverage is minimal (`internal/setup` wizard tests, `internal/computing` enforcement tests).

## Architecture

### Startup Flow

`main.go` → urfave/cli v2 app → `Before` hook runs `db.InitDb()` → `run` command → `runDaemon()` in `cmd/computing-provider/daemon.go`:
1. `conf.InitConfig()` — loads `$CP_PATH/config.toml` (default `~/.swan/computing`)
2. `computing.CheckMachineIdentity()` — detects private_key copied from another machine
3. `computing.NewInferenceService(nodeID, cpRepoPath).Start()` — connects WebSocket, registers models
4. gin HTTP API on `API.Port` — all `/api/v1/computing/inference/*` routes are registered inline in `runDaemon`
5. `util.MonitorShutdown` — graceful shutdown on SIGTERM/SIGINT (stops HTTP server, then `InferenceService.Stop()` which cascades to all subsystems)

### Core Package: `internal/computing/`

Key components and their relationships:

```
HTTP API (routes in cmd/computing-provider/daemon.go)
    ↕
InferenceService (inference_service.go)  ← orchestrates everything
    ├── ModelRegistry (model_registry.go)       ← tracks models from models.json, fsnotify hot-reload
    ├── ModelHealthChecker (model_health_checker.go) ← polls model endpoints
    ├── RateLimiter (rate_limiter.go)            ← GPU-aware token-bucket rate limiting
    ├── ConcurrencyLimiter (concurrency_limiter.go) ← global + per-model concurrency slots
    ├── RetryPolicy (retry_policy.go)            ← exponential backoff with jitter
    ├── InferenceMetrics (inference_metrics.go)  ← metrics tracking
    ├── MetricsHistory (metrics_history.go)      ← periodic metric snapshots to SQLite
    ├── GPUMetricsCollector (gpu_metrics_collector.go)
    └── InferenceClient (inference_client.go)    ← WebSocket protocol to Swan Inference
```

Rate limiting and concurrency limits are enforced in `handleInference`/`handleStreamingInference` (rejected requests return HTTP 429 to Swan Inference). Transient upstream failures (connection refused/reset, 502/503/504, timeouts) are retried with exponential backoff via RetryPolicy on the non-streaming path.

**ModelHealthChecker** runs two probes. The cheap one (`GET /v1/models`, falling
back to `/health`) runs every `Interval`; because most backends serve it from a
static registry, it stays 200 after the inference engine behind it has died. So
every `DeepCheckEvery`-th check also sends a real one-token completion, and only
that probe can tell a live HTTP server from a backend that can actually serve
(#70). Failures are classified: a 400/422/429 is the prompt or load, not the
backend, and never counts against health; a 5xx, a 401/403/404 or no response at
all does. Non-chat models (embeddings, image, audio) are skipped, since they
answer 404 at `/v1/chat/completions`. So are disabled models, whether
`"disabled": true` in models.json or disabled through the API: nothing is
routed to them, and on a metered proxy each probe spends quota to record a
failure the operator already knows about. The self-check leaves models
disabled in models.json out of every audit — probe, health, registration and
config agreement — but keeps probing the ones it disabled itself, since that
probe is what re-enables them.

```toml
[HealthCheck]
DeepCheckEvery = 10    # engine probe every Nth check (default 10; -1 disables)
DeepCheckTimeout = 30  # seconds to wait for that completion
```

The cadence is **per endpoint, not per model**, and models sharing an endpoint
are probed one at a time in rotation. A deep probe cannot be shared the way the
cheap `/v1/models` probe is — each model needs its own completion under its own
name — so probing them together would send a burst of N simultaneous requests to
a single host. Against a proxy fronting a metered upstream that is what earns
`server_is_overloaded`, and the burst is self-inflicted: those models are not
independent backends, they are one server.

So a proxy serving six models sees one engine probe per `DeepCheckEvery`
intervals, and each of its models is checked every sixth one. A dedicated
single-model backend is unaffected. The trade is slower detection on shared
endpoints, which is the same trade the cheap probe already makes by
deduplicating per endpoint.

Raise `DeepCheckEvery`, or set it to `-1`, when a model is backed by a metered
upstream rather than a local GPU.

A model the checker marked unhealthy returns to service only after
`HealthyThreshold` (default 2) probes pass in a row, and stays unhealthy — not
degraded, which is routable — while it gets them; one success used to restore
it, so a crash-looping backend flapped in and out of registration. A model that
was never unhealthy is ready on its first success.

**ModelRegistry** uses callback pattern (`onModelAdded`, `onModelRemoved`, `onHealthUpdate`) to notify InferenceService of changes.

**Dashboard:** `internal/dashboard/` — embedded React/Vite frontend served by Go (port 3060). Proxies API requests to the main provider.

**Other packages:** `internal/setup/` (setup wizard: auth, prerequisites, model discovery), `internal/models/` (HuggingFace catalog/download/verify helpers), `internal/db/` (SQLite), `conf/` (config parsing), `util/` (shutdown, HTTP serve).

### Model runtime: `internal/runtime/`

`models serve` / `models stop` / `models ps` start and stop the model servers a
node serves from. Until these existed the provider could fetch weights and read
a models.json somebody else had filled in, but could not bring a model up:
`setup` printed a docker command for the operator to run by hand.

Servers run as **Docker containers**, which is how they already run on provider
hardware — llama.cpp and vLLM both ship server images. The container is also
what gives an instance an identity that outlives the computing-provider process.
A pid does not: pids are recycled, so a state file naming one can come back
after a reboot pointing at an unrelated process.

**Ownership is decided by container labels and nothing else:**

```
io.swanchain.cp.managed  = true
io.swanchain.cp.model-id = <the Swan Inference model ID, verbatim>
io.swanchain.cp.backend  = llamacpp | vllm | sglang
```

`ps` lists only labelled containers and `stop` will only touch one, so a backend
the operator started themselves is invisible here and cannot be killed by this
tool. The container *name* (`swan-cp-<slug>`) is a lossy slug and is never
parsed back into a model ID — the label holds the ID verbatim.

Three refusals protect an operator's existing setup, and all three happen before
a container is created:

- a managed container already serving the model (`--replace` to restart it);
- a models.json entry for the model with no managed container behind it —
  something else is serving it, and repointing models.json would strand it;
- a name collision with a container this tool did not create.

Backends contribute only their image, entrypoint and argument list; the
container plumbing is shared. Each must serve the model under the Swan
Inference model ID — `--alias` for llama.cpp, `--served-model-name` for vLLM and
SGLang — or the hub routes requests the backend then rejects as unknown.

Other behaviours worth keeping:

- **Published on `127.0.0.1` only.** Model servers have no authentication of
  their own; `0.0.0.0` would put an unauthenticated GPU on every interface.
- **Readiness means the model is *listed*, not that the port answers.** Both
  llama.cpp and vLLM bind their port before the weights finish loading.
- **A failed load leaves the container in place.** Its logs are the only record
  of why, and the error points at `docker logs`.
- **models.json is merged, never rewritten from a struct.** It is
  operator-authored and has gained fields before; entries are kept as raw JSON
  so an `api_key` or a hand-set override survives a restart, and the write is
  atomic because the daemon watches the file with fsnotify.
- `--gpus none` omits `--gpus` entirely, for CPU-only models and hosts with no
  NVIDIA runtime.

Flags come before the model ID; anything after it is passed through to the
server, the way `docker run [options] IMAGE [command]` works:

```bash
computing-provider models serve --backend llamacpp \
  --weights /models/Qwen3.8-27B-UD-Q4_K_S.gguf --gpus 2,3 \
  --context-length 65536 --port 30001 \
  Qwen/Qwen3.8-27B --parallel 2 -fa on -ctk q8_0

computing-provider models ps
computing-provider models stop --rm Qwen/Qwen3.8-27B
```

`--dry-run` prints the docker command without running it, which is the fastest
way to compare against a command the operator runs by hand.

### Auto-switch planning: `internal/autoswitch/`

`inference plan` runs one cycle of the auto-switch decision and prints what
would happen. It changes nothing — no server is started or stopped and
models.json is untouched. The scheduler that would act on it is not built yet
(#143 step 3).

The package is split down one line and it matters: the **planner** is a language
model and holds the fuzzy judgement — a rising trend against a crowded model, a
subscription-heavy standard-tier model against a thinner premium one. The
**guardrails** are ordinary code and hold the operator's money. The planner
proposes; code decides whether the proposal is allowed.

The planner is a model the node already serves, so asking it costs nothing
marginal. It is called with `json_schema` constrained decoding, because the
reply is parsed by code that acts on it and a model drifting into prose would
otherwise become a refused cycle.

**Guardrails refuse a whole plan, never half of one.** Executing the half that
passed leaves the node in a state the planner never proposed, so any violation
yields `keep`:

| rule | why |
|---|---|
| `unparseable_decision` | a reply that cannot be read is a fault, not agreement |
| `unknown_action` | anything but keep/switch |
| `model_not_in_market` | a planner can invent a plausible model ID |
| `vram_not_known_to_fit` | see below — this is the one that fires today |
| `exceeds_vram_budget` | each model fits, the set does not |
| `model_on_deny_list` / `stops_a_pinned_model` | the operator's own limits |
| `stops_a_model_not_served` / `stops_an_unmanaged_model` | not executable |
| `gain_below_margin` | not worth the minutes of zero revenue |
| `current_earnings_unknown` | see below |

Two of those carry a distinction worth keeping:

- **`vram_not_known_to_fit`.** Fit is three states — fits, too-large, unknown —
  and the rule lives in `internal/market` because `recommend-models` and the
  guardrails must agree on it. The marketplace publishes `vram_known: false` for
  every model, so the node derives the requirement itself (`internal/vram`,
  below); a model it cannot size stays unknown and is refused. The previous rule
  read a missing requirement as "fits" and passed 600B models onto 10 GB cards.
- **`current_earnings_unknown`.** The margin is measured against what the node
  actually earned in the last 24 hours, read from the daemon's own earnings
  *history* rather than its lifetime counters, which reset on restart and cover
  an unbounded window. When that figure is unavailable the switch is refused
  outright, because substituting zero makes every proposal look profitable. A
  measured zero is a different answer and still allows a profitable switch.

The planner is always pinned, whatever the config says — a switch that unloads
the model making the decision leaves no planner for the next cycle.

`--decision '<json>'` evaluates a decision you supply against the live snapshot
instead of asking the planner, which is how to test a policy without waiting for
the planner to propose something interesting.

**Anything the planner is shown must be observed, never inferred.** `Healthy` is
a `*bool` and stays nil when the daemon cannot be reached: a planner shown
"healthy: false" for every model reasons about an outage that is not happening,
and says so in its decision.

### Deriving VRAM requirements: `internal/vram/`

The marketplace publishes no VRAM requirement for any model, so the node works
one out. No hosted service does this — every calculator found is a web UI with
no API — and `docs/model.md` records the research.

Three tiers, descending trust: **measured** (it has run here), **derived**
(computed from published metadata), **unknown** (refused). A lower tier's answer
is never promoted to a higher tier's confidence.

Validated, not asserted: against this node's Qwen3.8-27B at 65536 context with
q8_0 cache, derived 17.43 GiB against 17.42 measured by `nvidia-smi`.

That agreement rests entirely on corrections a generic formula does not make:

- **Hybrid attention.** Qwen3.8-27B declares 48 `linear_attention` layers
  against 16 `full_attention`; counting all 64 over-estimates the cache
  four-fold.
- **Multi-head latent attention.** DeepSeek V3 caches `kv_lora_rank +
  qk_rope_head_dim` per token per layer, roughly 25x below the ordinary formula.
- **Sliding windows, where enabled.** Qwen ships `sliding_window` alongside
  `use_sliding_window: false`; honouring it there halves an estimate that should
  not move.
- **Measured quantisation sizes.** Q4_K_S is 0.5528 bytes/param on a real file,
  not the 0.5 its name implies.

Two traps found only by running against the live hub:

- **Size at the precision the node would serve, not the published one.**
  Qwen3.8-27B is 60.2 GiB at bf16 and this node serves it in 17.4 at Q4. Sizing
  only the published precision reported 0 of 26 models as fitting while the node
  was running two of them. `FitWithin` walks down from published and stops at the
  first that fits, never below `q4_k_m`.
- **The hub's `total` field is not reliable.** Cydonia-24B reports a breakdown of
  23,572,403,200 parameters alongside a `total` of 414,720. Trusting it sized a
  24B model at 0.0 GiB and called it a comfortable fit. Sum the per-dtype
  breakdown instead.

Every unresolved question resolves towards more memory or towards unknown, and
derived figures carry a 10% margin. The asymmetry is the design: an
over-estimate declines a model that would have fitted; an under-estimate is an
OOM partway through a load on a node that was serving traffic.

### The agent: `internal/agent/`

`computing-provider agent "<goal>"` gives a goal in plain language to a model
this node already serves, along with `cp.md` and a fixed set of tools.

**Bounded by its tools, not by its judgement.** There is no shell and no way to
call anything outside the registry, so what a confused or manipulated model can
do is exactly what those tools allow — which is why they are few, named, and
individually reviewable. Tools that change the node carry `Acts: true`, are
refused unless the operator passed `--allow-actions`, and still hit every
guardrail a person running the same command would.

**The grounding rule is the important one.** Asked what the node was earning,
the planner wrote *"I need to check node_status"*, set `done` on the same turn,
and returned a formatted table reporting **$142.80/day** — against a true
**$0.0683**. It never called a tool. An operator would have acted on fiction.

Prose in the prompt does not fix that; a model that ignores one instruction
ignores another. So finishing with zero successful tool results is refused in
code: the attempt is surfaced to the operator (`Ungrounded`), the model is told
it has observed nothing and given the tool names again, and the run continues. A
run that never looks at anything returns no figures at all.

Three properties, each mutation-checked:

- **No answer without evidence.** Zero observations means the answer is refused.
- **Acting tools need permission**, decided per run by the operator, checked in
  the loop rather than by each tool remembering to.
- **Required arguments are verified before a tool runs.**

Tool failures are fed back rather than ending the run — a wrong tool name or a
missing argument is something a model can correct, and aborting would waste the
episode on a typo. `MaxSteps` bounds a model that loops.

Every step is printed, arguments included. An agent that changes a node while
printing only conclusions gives the operator no way to stop it part way and no
way to understand afterwards what it did.

### Model memory and `cp.md`: `internal/modelmem/`

What the node has actually run, and what it actually cost. Published metadata
says what a model *should* need; this says what it *did* need, here, with these
settings — and where the weights came from.

The two disagree often enough to matter. `TheDrummer/Cydonia-24B-v4.3` derives
to 30.7 GiB from its published bf16 parameters and runs on the reference node in
**18.7 GiB**, because it is served as a 4-bit AWQ build that nothing in the base
repository mentions. Without this memory, a model the operator has already made
work would be refused every cycle, forever.

**Measured beats derived beats published.** `vram.Measured` is the top tier and
carries no safety margin, because it is not a prediction.

Two files, one source of truth:

- `$CP_PATH/model-memory.json` — the records. Machine-written, machine-read.
- `$CP_PATH/cp.md` — **operating context for an agent**, regenerated from the
  store on every write and never parsed back, so the two cannot drift. It states
  the node's hardware and limits, the rules that are enforced in code, every
  model known to work with its measured cost, and — the part that matters most —
  **the exact `models serve` command that produced each record**. An agent
  re-serving a known-good model should run what worked rather than reconstruct
  it from fields and get one flag wrong.

Measurement is **per process, not per device**: `nvidia-smi
--query-compute-apps` gives usage by PID and `docker top` says which PIDs belong
to the container. A GPU shared between two models reports one total for both,
and charging all of it to whichever was measured last would make the memory
actively misleading. Measurement waits ~15s after the model answers, because
llama.cpp fills its KV cache lazily and vLLM's profiling run settles after the
server starts responding — measuring too early records a figure below what the
model will hold.

Rules the store enforces, each guarding against a way a memory becomes worse
than none:

- **A record is merged, never replaced.** A start that did not measure must not
  erase last week's measurement; one that did not know the quantisation must not
  blank a field set by hand.
- **A failure never erases a working record.** One failed start is most often
  transient, and discarding a configuration that took an afternoon to find over
  an upstream 502 is not acceptable. Only a model that has *never* worked here is
  marked failed.
- **`--pin` means the operator's record wins.** Automatic runs count the success
  and change nothing else.
- **A measurement does not transfer.** It is tied to the hardware, context
  length and concurrency it was taken at. Reuse is asymmetric: a record taken at
  32k answers a question about 8k, never the reverse.
- **A corrupt store is an error, not a reset.** This is the record of
  configurations that took real effort to find.

### The scheduler

`[Inference.AutoSwitch] Enable = true` starts a loop that re-plans every
`IntervalMin` and acts when the guardrails allow. Off by default, and it refuses
to start rather than starting degraded: no planner, no endpoint for it, or an
unreadable history each stop it with an error.

Three rules need memory, persisted to `$CP_PATH/autoswitch-history.json`:

| rule | what it stops |
|---|---|
| `within_min_dwell` | flapping between two models a few cents apart |
| `not_enough_agreeing_cycles` | acting on one cycle's noise |
| `daily_switch_limit_reached` | a planner bug costing a day of uptime |

`EvaluateWithHistory` is deliberately separate from `Evaluate`: `inference plan`
runs the stateless half and *names* what it has not checked, while the scheduler
runs all of it. One function that silently skipped the stateful rules when given
no history would make a dry run read as a green light it is not. A nil history is
itself a refusal (`scheduler_history_unavailable`) — without it dwell and the
daily cap cannot be honoured, so a crash loop would become a switch loop.

Load-bearing details:

- **A cycle records its proposal before the verdict**, so "two consecutive
  cycles agree" counts the current one. Recording afterwards satisfies the rule
  one cycle late — half an hour on the default interval, about an opportunity
  the node had already decided on twice.
- **Agreement is fingerprinted on the plan, not the prose.** The same switch
  with a reworded reason is the same plan; fingerprinting the text would mean a
  planner never agreed with itself.
- **A failed cycle records a keep.** Two proposals either side of an outage did
  not agree consecutively.
- **A failed execution is not recorded as a switch.** It changed nothing, and
  recording it would start a dwell period the node did not earn, blocking the
  retry.
- **Stops run before starts.** The models being stopped usually hold the VRAM
  the new ones need.
- **The scheduler never downloads.** Fetching 600 GB because a planner named a
  model would saturate the operator's connection on a decision that took thirty
  seconds. A model with no local weights is reported, not fetched.
- **Stop waits for an in-flight cycle**, and shuts down before the inference
  service — a cycle mid-switch needs the node intact to finish and record it.

### Switch notifications

Whenever the set of served models changes — `models serve`, `models stop`, or
the scheduler once it exists — the operator is mailed through the `[Alerts]`
transports they already configured, as `model_serving_started` /
`model_serving_stopped`. Each carries **who decided** (`operator` or
`auto-switch`) and **why**: whatever was passed to `--reason`, or the planner's
own stated reason carried through unchanged.

Two things this depends on:

- **Announce after the model is actually serving and declared**, not when the
  container is created. Mailing about a model that then failed to load sends the
  operator looking for something that is not there.
- **`Notifier.Flush` before a command exits.** `Fire` is asynchronous so
  alerting can never block inference, which makes a short-lived CLI command a
  hazard: it can raise an alert and exit before the delivery worker runs,
  sending nothing. The daemon never needs this; every CLI path does.

Severity is `info` — a switch that worked is not a fault — which means these
bypass the failure cooldown. `MaxSwitchesDay`, not the alerting, is what stops a
flapping planner filling an inbox.

### Database: `internal/db/`

SQLite with GORM, WAL mode, max 1 open connection (avoids lock contention). The only table is `metrics_history`, auto-migrated by `MetricsHistory.migrate()` on first use.

## Configuration

**Config files** (in `$CP_PATH`, default `~/.swan/computing`):
- `config.toml` — main config (parsed by `conf/config.go` using BurntSushi/toml)
- `models.json` — model-to-endpoint mapping (watched by fsnotify for hot-reload)

**config.toml example:**
```toml
[API]
Port = 8085
NodeName = "my-provider"

[Inference]
Enable = true
WebSocketURL = "wss://inference-ws.swanchain.io"
ApiKey = "sk-prov-xxxxxxxxxxxxxxxxxxxx"  # Your provider API key
Models = ["meta-llama/Llama-3.2-3B-Instruct"]
```

**Environment overrides:**
- `CP_PATH` — config directory
- `INFERENCE_API_KEY` — provider API key (overrides config)
- `INFERENCE_WS_URL` — WebSocket URL (useful for local dev)

## WebSocket Protocol

Provider communicates with Swan Inference using typed JSON messages:

| Message | Direction | Purpose |
|---------|-----------|---------|
| `register` | → Server | Register with model list and auth token |
| `inference` | ← Server | Incoming inference request |
| `stream_chunk` / `stream_end` | → Server | Streaming response |
| `stream_keepalive` | → Server | Stream still being worked on: the backend sent an SSE comment (`: keep-alive`) instead of a chunk, or has answered and then sent nothing for 5 s while its engine's metrics show it generating. At most one per 5 s per stream, and only to a hub whose register `ack` carries `stream_keepalive: true` |
| `warmup` | ← Server | Pre-load model (sends `max_tokens: 1` request) |
| `heartbeat` | → Server | Liveness with metrics |
| `notice` | ← Server | Operational notice, forwarded to the operator's configured `[Alerts]` transports |
| `ack` | Both | Acknowledgment |

**Keepalives.** A backend behind a proxy such as OpenRouter sends SSE comment
lines while it prefills a long prompt or reasons, and no chunk. Comments are
never forwarded as chunks (the hub would pass them on to the consumer), so
without `stream_keepalive` the hub saw a silent stream and cancelled it as
`inactivity_timeout` while the backend was still generating. A keepalive
extends only the hub's inactivity window after the first chunk; it does not
count as a first token. It is sent only when the hub's register ack says it
accepts one, so an older hub never sees the unknown type.

A local engine can be silent without sending comments. SGLang's tool-call
parser for some models buffers a whole call and emits it as one chunk, so
while the model writes a large file into a tool argument the stream carries
nothing at all, for longer than the hub's inactivity window. Once the backend
has answered and no line has arrived for 5 s, the node reads the engine's
`/metrics` every 5 s and sends the keepalive itself, but only while they show
the engine generating: at least one running request, and a held-token count
(`sglang:num_used_tokens`; for llama.cpp its decode-call count,
`llamacpp:n_decode_total`) that moved since the previous reading. An open
connection alone earns nothing, and neither does an engine whose metrics the
node cannot read; both are left to the hub's inactivity limit. The gauges are
the engine's, not one request's, so on an engine serving several streams work
on another request counts too. The node's own idle limit (`streamIdleTimeout`,
2 minutes) still ends a stream that stays silent.

**Request kinds.** One `inference` message carries chat, image, embedding and
transcription requests alike. A hub that says which sets `operation` to the
OpenAI path after `/v1/` (`chat/completions`, `images/generations`,
`embeddings`, `audio/transcriptions`); without it the node decides from the
model's models.json `category`, then from the request's shape
(`internal/computing/operations.go`). Image and transcription usage arrives as
`input_tokens`/`output_tokens` and is copied to the chat names billing reads —
otherwise an image is charged as zero tokens.

Transcription has no plain endpoint on a ChatGPT-subscription backend, so the
node answers it through a realtime session (`transcribe.go`): enable input
transcription, append the audio, commit, and take the transcript event —
without asking the model to reply, which roughly triples the tokens. WAV is
decoded in Go; other formats need `ffmpeg` on PATH and are refused, with that
reason, without it. Responses and uploads are large, so the WebSocket read
limit is 64 MB on both ends; at 1 MB one image response or upload dropped the
whole connection.

**Reasoning parameters.** A llama.cpp chat template answers a
`reasoning_effort` it does not define (often `medium`, the OpenAI default)
with a 400 that names the levels it does. The node retries once with the
nearest level (minimal→low, medium→high, max→xhigh for low/high/xhigh) and
remembers the levels per endpoint and model, so later requests are mapped
before they are sent. SGLang and vLLM refuse such a level with a pydantic
validation error listing the allowed values, read the same way; a value with
no nearest level (`auto`, `default`, empty) is dropped so the server default
applies, and `off`/`disabled` mean `none`. A Responses-style object sent as `reasoning_effort`
(`{"effort":"low","summary":"auto"}`) is unwrapped to its `effort`, or dropped
when it has none. Thinking blocks in assistant message content
(`{"type":"thinking"}`, as Anthropic-format clients send back) are refused by
SGLang and vLLM; the node moves their text to `reasoning_content` and drops
redacted ones. For backends that render the chat template themselves
(llama.cpp, vLLM, SGLang, from models.json), OpenRouter's
`reasoning: {"enabled": false}` becomes
`chat_template_kwargs.enable_thinking=false` and `reasoning.effort` becomes
`reasoning_effort`; those backends otherwise ignore `reasoning` and think at
length. On llama.cpp, thinking turned off without an effort also gets
`reasoning_effort: "none"`, since a server default effort
(`--reasoning-effort low`) plus `enable_thinking=false` is refused by
Qwen4's template as conflicting. A field the client set is never overwritten
(`internal/computing/reasoning_compat.go`).

The hub reads `model_declarations` in place of `model_hashes` whenever both
are present, so a field that is only in `model_hashes` never reaches it. Each
declaration carries the weight hash from the model's manifest and a
`concurrency` capacity taken from the concurrency limiter — without that the
hub assumes the built-in default of 10 and keeps routing to a node whose
operator lowered it. The register `ack` carries the hub's own
`registered_models` and an `upgrade_available` advisory; a mismatch between the
hub's list and this node's is logged, and both appear on `GET /inference/status`
as `hub_registered_models` and `upgrade_available`.

When the registered set changes, each model that leaves it is logged with the
reason (`Model X removed from registration: health check failed 3 time(s) in a
row: …`, `disabled`, `no longer in models.json`) and each that joins with its
state. Departures are counted per model since the daemon started and shown on
`GET /inference/status` as `registration_drops`, so a model that flaps stands
out.

### Alert email

Alerts are sent as `multipart/alternative`: a styled HTML part and a plain-text
part carrying the same information. Both, because alerts are read on phones, in
terminals, and by spam filters — the text part is the one that must always make
sense.

Audits pass structured rows (`alerts.CheckRow`, `alerts.ModelRow`) rather than
formatting results into the message, so the mail renders a table listing each
check and each model with its own status.

Two rules for anything added here:

- **Escape everything interpolated into the HTML part.** A `notice` from Swan
  Inference carries a message and details chosen remotely; rendering those
  unescaped puts attacker-chosen markup in the operator's mail client. The
  notice sanitiser is the first line of defence, this is the second.
- **Never signal with colour alone.** Every row carries a glyph as well —
  colour means nothing to a colour-blind reader and nothing at all in the text
  part.

The subject keeps its `[node] SEVERITY: event` form with a glyph prepended.
Operators filter on the severity word, so it must not be replaced.

### Earnings

`GET /inference/earnings` values served tokens at the provider payout rates from
`ModelPriceCatalog`, and the dashboard shows the total in **USD**.

It is computed from this node's own aggregate token counters, which cover routed
work only: probes go through `RecordRequest` (history) and never through
`RecordRequestEnd` (aggregates), so the node cannot bill itself for checking
itself. A model with traffic but no available rate is shown as **unpriced**
rather than `$0.00` — those are different statements, and rounding one into the
other makes a working model look idle.

This is the provider's own arithmetic and the UI says so. The platform's figure
is authoritative; the local one is worth showing beside it because the two can
disagree, and the disagreement is the useful part.

`GET /inference/earnings/history` reads the platform's own bucketed history
(`/provider/me/earnings/history`) for the 24h/7d/30d windows and falls back to
the local estimate only when that cannot be read; the response's `source` says
which, and `platform_error` says why. The platform splits each bucket into
pay-as-you-go and subscription work, and the UI keeps them apart: subscription
work is pro-rated when its billing period closes, so it is an upper bound until
then and must not be shown as settled money.

`GET /inference/hub/models` sets the platform's per-model view of this provider
beside the node's registered list. `not_listed` names models this node
registers that the platform does not hold as offered. Do not read that as "no
traffic": the hub can still route requests for such a model over the
connection and the node will serve them, but with no offering the work is
missing from the platform's per-model records and may not be credited. The
node sees only the requests, never the missing credit, so this is the one
place the gap shows.

Show the operator their own rates and totals. The marketplace-economics material
listed at the top of this file stays out of this repo.

### Request sources

Every recorded request carries a `source` saying where it entered the node, and
the dashboard shows it as a column:

| source | meaning |
|---|---|
| `hub` | an inference request routed over the WebSocket |
| `health` | this node's engine probe — a one-token completion per endpoint per `DeepCheckEvery` cycles |
| `selfcheck` | the periodic audit's inference probe |
| `local` | a client on this machine using the local gateway |
| `direct` | work a model server did that never passed through the node — derived, not recorded (see below) |

Probes are real completions and consume the same backend capacity as routed
work, so they belong in the history rather than being load the operator cannot
account for.

**The local gateway.** The operator's own clients — benchmarks, agents — used
to call the model servers directly, and the node never saw them: a benchmark
could hold a GPU for hours while the dashboard showed an idle model. The daemon
now serves an OpenAI-compatible endpoint on `127.0.0.1:9088/v1`
(`[Inference] LocalGatewayPort`, `-1` disables) that forwards to the same
backend and records each request as `local`. It bypasses the rate and
concurrency limiters, which exist to protect routed work, and it feeds the
request history only — never the aggregate counters earnings are priced from.
Loopback only, since neither it nor the servers behind it authenticate.

It also serves the Anthropic Messages API at `/v1/messages` and
`/v1/messages/count_tokens`, for clients such as Claude Code, and the OpenAI
Responses API at `/v1/responses`, for Codex. These pass through to the
backend's own routes, changing only the model name and the key, so they need a
backend that serves them (CLIProxyAPI does). A bare `claude-sonnet-5-5`
resolves to `anthropic/claude-sonnet-5-5`, a bare `gpt-5.6` to
`openai/gpt-5.6`. Point Claude Code at it with
`ANTHROPIC_BASE_URL=http://127.0.0.1:9088`, and Codex with a model provider
whose `base_url` is `http://127.0.0.1:9088/v1` and `wire_api = "responses"`.

A model can give the gateway its own backend with `local_endpoint` (and
`local_api_key`) in models.json — for example a second CLIProxyAPI on a
separate account, so the operator's own tools do not spend the quota that
routed work depends on. Hub requests and probes keep using `endpoint`. Its
counters are sampled for direct usage too, each compared only with the
recorded requests that went to it.

**Only models registered with Swan Inference are health-checked.** A check
exists to keep the hub from routing to a model that cannot serve; nothing
routes to a gateway backend but the operator's own clients, which see a
failure the moment it happens. Probing one anyway cost a request every 30
seconds — against a metered proxy or a third-party API — to learn what the
next real request would have said. So a gateway backend (a `local_endpoint`,
or a local-only model's `endpoint`) is shown as `local_health` from the last
request the gateway sent it: `healthy` if the backend answered (a 400 or 429
counts — that is the request, not the backend), `unreachable` if it did not,
`unknown` before the first. A request the client abandoned is not counted.

**Backend TLS is verified.** Every client facing a model backend checks its
certificate, because the model's `api_key` travels on that connection; they
all used to skip the check. `"tls_insecure": true` in a model's entry opts the
hosts of its `endpoint` and `local_endpoint` out, for a self-signed backend.
The decision is made in `dialBackendTLS`, where the dialled host is known — a
`tls.Config` callback does not see the server name for an IP address.

`"local_only": true` keeps a model to the gateway entirely: it is dropped from
every registration (the startup list from config.toml and the re-registration
after a models.json reload, which sends every ready model and ignores
config.toml), a hub inference or warmup request for it is refused with 404,
the health checker does not check it at all (it is `ready` once configured),
and the self-check ignores it. Leaving a model out of config.toml is not enough on its own — the
first hot reload registers it. The dashboard's "Hub or local only" board sets the flag and keeps config.toml in step;
`SyncConfigModels` (run by `models serve`/`stop`) leaves local-only models out of that list.

**Direct usage.** Anything that still calls a model server directly can only
be seen in the server's own counters, so the daemon samples each endpoint's
`/metrics` every minute (`backend_usage_samples`) and reports generated tokens
the node did not record as `direct` in `GET /inference/usage/history`. Only
generated tokens are compared: llama.cpp's prompt counter excludes prompt-cache
hits while a request's `prompt_tokens` does not, so subtracting prompts would
report cache hits as missing work. llama.cpp answers `/metrics` with 501 unless
started with `--metrics`, which `models serve` now always passes; an endpoint
that cannot be read is listed as unmeasured, never as zero. Only endpoints on
this machine (loopback) are sampled; a remote one is listed as not measured.
Its counters, if it has any, are not this node's, and a remote endpoint is most
often a third-party API that should not be polled every minute.

CLIProxyAPI has no `/metrics`. With `[Inference] CLIProxyManagementKey` set to
its management `secret-key`, the sampler drains its usage queue each minute into
a running total instead, which then reads like any other counter. The totals
are kept per model (from the name each record says the client asked for,
mapped back through `local_model`), so direct usage on a proxy is shown and
priced per model rather than as one sum for every model it fronts. The proxy
needs `usage-statistics-enabled: true` (checked: off would read as idle) and a
`redis-usage-queue-retention-seconds` of a few minutes, since the default 60 is
the sample interval.

**The management key never leaves this machine.** The sampler used to fall
back to the management API whenever an endpoint's `/metrics` answered 404, so
the key was sent to any such endpoint — a third-party API in models.json among
them. It is now sent only to loopback addresses, by the sampler and the
Proxies report alike, so a CLIProxyAPI on another host is not shown.

`source` says where a request *entered*, not who *originated* it. A hub request
carries no marker distinguishing customer traffic from the marketplace's own
verification — `InferencePayload` has only `endpoint_id`, `model_id`, `request`
and `stream` — and a provider client must not try to infer that. Guessing which
routed requests are probes is exactly the verification internal the top of this
file rules out publishing; it belongs server-side.

### Self-check alerting

The audit emails on a *change* of state, not on state, and a problem must
persist across `AlertAfterFailures` consecutive audits before it is announced:

```toml
[SelfCheck]
IntervalMinutes = 10
AlertAfterFailures = 2   # consecutive audits agreeing before an email
FailuresBeforeDisable = 2
```

A recovery is only sent when it closes a failure that was actually announced.
Without that gate a transient error — an upstream answering 502 once, ten
minutes before answering normally — sends no actionable failure mail but does
send an all-clear, so the operator receives "recovered" notices for alarms that
never arrived.

Keep `AlertAfterFailures` at or below `FailuresBeforeDisable`: alerting later
than the node acts means a model is deregistered before anyone is told why.

### Request breaker

The audit is paced in minutes; a backend that dies under load fails every
routed request until the next one. `selfcheck_breaker.go` watches routed
outcomes through `InferenceMetrics.OnRequestEnd` and deregisters a model after
`TripAfterRequestFailures` (default 3) consecutive backend-at-fault failures
within `TripWindowSeconds`. It reuses the audit's machinery on purpose: the same
`BackendAtFault` classification, the same `autoDisabled` claim, so the audit's
recovery returns it and an operator's own disable is never undone.

- **Only `source=hub` counts.** `OnRequestEnd` fires from `RecordRequestEnd`,
  which only routed work reaches; probes and the local gateway use
  `RecordRequest`. The operator's own benchmark against a rate-limited proxy
  must not take a model off the marketplace.
- **Cancels count neither way.** A hub cancel (`cancelledByHubPrefix`) or a
  `context canceled` from shutdown says nothing about the backend, and must not
  break up a real streak either.
- **Claim under the lock, disable off it.** Concurrent failures would otherwise
  each disable the model; and `DisableModel` re-registers over the WebSocket,
  which must not delay the response the request still owes the hub.
- **Recovery probes** (`RecoveryProbeSeconds`, default 60) re-probe held models
  with `selfcheck.ProbeModel`. A model that trips again within ten minutes of a
  breaker recovery is left to the full audit, or a backend that passes a
  one-token probe but fails real work would flap every minute.
- **Recovery backs off per model** (`recordProbeFailure`): each failed probe
  doubles the wait from `RecoveryProbeSeconds` up to the audit interval, and
  recovery, re-enable or `forget` clears it. A fixed 60s cadence against an
  overloaded or rate-limited upstream spent quota and could hold its limit
  window open while learning nothing.
- **`SkipCompletion`** sets `SkipServingCompletions` on the audit: serving
  models get no completion probe, held ones (`ExpectedProbeFailures`) still do,
  so recovery still works even with `RecoveryProbeSeconds = -1`.
### Hub notices

Swan Inference can see things a node cannot observe about itself — that its
reputation dropped, that traffic is being withheld, that a model declaration was
rejected. A `notice` message carries one of those down the existing WebSocket,
and the provider forwards it to whatever the operator configured under
`[Alerts]` (webhook, email, or both):

```json
{
  "type": "notice",
  "payload": {
    "event": "provider_suspended",
    "severity": "critical",
    "model_id": "Qwen/Qwen3.8-27B",
    "message": "Routing paused: three consecutive failed verifications.",
    "details": {"until": "2026-08-30T14:00:00Z"}
  }
}
```

Forwarding rather than having the server mail the operator directly keeps the
operator's address on their own machine, reuses the cooldown and ordering the
Notifier already applies, and reaches the webhook as well as email.

The server is a remote party, so `internal/computing/hub_notice.go` treats every
field as untrusted before it can reach a transport:

- `event` is whitelisted to `[a-z0-9_]`, max 64 chars. It is interpolated into
  an SMTP `Subject:` header, so an embedded CRLF would let a notice append
  headers of its own — this check is what closes that.
- `event` is always prefixed `hub_` on delivery, so a notice can never arrive
  impersonating a local event such as `model_auto_disabled`.
- `severity` is clamped to `info`/`warning`/`critical`; anything else becomes
  `warning`.
- `message` and `details` values have control characters stripped and are
  truncated visibly; `details` is capped at 16 entries.
- Delivery is rate-limited to 20 notices per hour, so a server-side bug cannot
  drain an operator's mail quota or bury a real local alert.

Notices are dropped with a log line when `[Alerts]` is unconfigured — nothing is
queued for later.

## CLI Structure (urfave/cli v2)

Commands are defined in `cmd/computing-provider/`:
- `daemon.go` — `run` command (`runDaemon`: starts InferenceService + HTTP API + graceful shutdown)
- `run.go` — `init`, `info`, `state` commands
- `setup.go` — `setup` wizard (recommended for new providers), subcommands: `discover`, `login`, `signup`
- `inference.go` — `inference` subcommands: `status`, `config`, `deposit`, `set-beneficiary`, `keygen`, `request-approval`, `recommend-models`, `select-model`
- `models.go` — `models` subcommands: `catalog`, `download`, `verify`, `list`, `rm`
- `models_serve.go` — `models` subcommands: `serve`, `stop`, `ps` (see Model runtime below)
- `research.go` — `research` subcommands: `hardware`, `gpu-info`, `gpu-benchmark`
- `dashboard.go` — web UI (port 3060)
- `auth.go` — shared auth/login helpers used by setup and inference commands
- `tablewriter.go` — CLI table output helpers

Global flags: `--repo` sets `CP_PATH` (default `~/.swan/computing`), `--help`/`-h` shows help for any command/subcommand, `--version` shows version info.

## REST API

Base: `/api/v1/computing/` (routes registered in `cmd/computing-provider/daemon.go` `runDaemon`)

**Access roles** (`internal/dashboard/auth.go`). Bearer tokens map to two roles:
the control token (`$CP_PATH/dashboard.token`) is **operator**, and an optional
`$CP_PATH/dashboard.viewer.token`, never created automatically, is **viewer**.
Plain monitoring reads (status, models, health, metrics, routes, and
`GET /proxy-accounts`, which carries no credentials — API keys are masked) need
no token. `GET /logs` and `/debug/pprof` (only with `run --pprof`) need viewer
or above, because they carry upstream error bodies and process details and the
API may listen beyond loopback. Settings and every write need operator. A viewer can never change the
node.

The API, the dashboard and the local gateway refuse a `Host` that is not an IP
literal, `localhost` or this machine's hostname (`internal/hostcheck`), which is
what a DNS-rebinding page sends. The API sends no CORS headers; the dashboard
reaches it through its own same-origin proxy. The gateway also refuses any
request carrying `Origin`: browsers add it to every cross-origin POST,
including the preflight-free `text/plain` ones a page could use to spend
subscription accounts, and SDKs, curl and agents never send it. The API and
the dashboard refuse a write (anything but GET/HEAD/OPTIONS) whose `Origin`
names a host that check would refuse, `null` included (`SameOriginWrites`),
whether or not a token is required — under `--no-auth` it is the only thing
between a page in the operator's browser and the node's settings. Requests with
no `Origin`, and the dashboard's own same-host calls, pass.

A dashboard bound to a network address will not proxy an API that answers
without a token to anyone but this machine. It refuses to start in front of
one, and because the daemon is a separate process that can come up later with
`--no-auth`, it asks again at most every 30 s while proxying
(`openAPIGuard`); while the API is open, network clients get 403.

**Inference endpoints** (`/inference/`):
- `GET /metrics` — JSON metrics summary
- `GET /metrics/prometheus` — Prometheus format
- `GET /metrics/history` — historical metrics (`duration`, `resolution` query params)
- `GET /status` — connection and active models status
- `GET /models` — list all models with status
- `GET /models/:model_id` — single model status
- `GET /models/:model_id/health` — model health details
- `GET /models/:model_id/metrics` — per-model detailed metrics
- `GET /health` — all models health
- `GET /peers` — each `[[Peers]]` machine as it reports itself (connected, version, registered and hub-acked models, each model's state, health and local-only flag), read from its own `/status` and `/models` in parallel; a peer that cannot be read is listed with its error. Feeds the overview's all-machines figures and model table
- `GET /requests/merged` — request history across this node and every `[[Peers]]` machine, newest first, each row tagged `machine`. `machine`, `model` and `source` each repeat for multi-select; empty means all. Each machine is read with one model and one source at a time (the filters every node understands), so peers need nothing new. With more than one combination only the newest 1000 rows can be paged through (`max_depth`); one of each pages through everything. A peer that cannot be read is named in `errors` and its rows are left out
- `GET /proxy-accounts` (no token; the actions below need the operator token) — each CLIProxyAPI instance among the models' endpoints and local_endpoints (needs `CLIProxyManagementKey`): its role (`hub` / `local`), accounts with plan, status, usage windows (percent used and reset, as the upstream last reported them), cooldowns and stored-token expiry, and 24h tokens from its usage counters. API keys in the proxy's config (`claude-api-key`, `codex-api-key`) are listed beside the sign-ins, masked to their last four characters, with each credential's routing priority and the requests counted for it from the usage queue by `auth_index` — the dashboard uses these to show whether one provider's credentials are balanced (same priority, round-robin) or overflow
- `POST /models/:model_id/placement` (`{"local_only": bool}`) — move a model between the hub and the local gateway, the Proxies view's "Hub or local only" board (drag, or each card's button). Operator token only. Sets or clears `local_only` in the model's models.json entry (merged, other fields kept), adds the model to or drops it from config.toml's `[Inference] Models`, then reloads models.json so registration follows as it would after a hand edit
- `POST /proxy-accounts/weights` (`{"endpoint","weights":{"<file>":<1..1000000>}}`) — set the share each sign-in takes, the Proxies view's "Set split" (whole percentages, sent as the weights). Operator token only, same limits as the actions below. Every name and weight is checked before anything changes; the weights are written first, then the proxy is switched to `weighted-round-robin` if it is not already. The strategy is the proxy's own and covers every provider on it; an unweighted credential counts as 1, so other pools keep rotating evenly. Weights apply within a priority tier, so the editor is offered only for a pool with one tier and no API key
- `POST /proxy-accounts/status` (`{"endpoint","file","disabled"}`) and `POST /proxy-accounts/remove` (`{"endpoint","file"}`) — disable, re-enable or remove one sign-in on a CLIProxyAPI instance, the Proxies view's buttons. Operator token only. Limited to proxies a configured model uses, on loopback, and to logins that proxy lists. Remove first copies the auth file to `$CP_PATH/proxy-removed/<host_port>/` (0600) and removes nothing if the copy fails; restore by uploading that copy back to the proxy or putting it in its auth dir
- `GET /routes?window=15m` — traffic over a window (`5m`, `15m`, `1h`, `6h`, `24h`) as source → model → backend links with request, failure, latency and token totals and the newest error, plus every configured backend's state; a backend with no traffic is still listed. Rows without a recorded backend (probes, older rows) are put on the model's configured endpoint, except hub requests for a local-only model and requests recorded as not forwarded. Links with source `direct` are work a backend's own counters show that never passed through the node (the same derivation as direct usage, per counter): output tokens and a lower-bound input figure, with no request count, latency or error, since none was observed. The dashboard's Routing view draws it, with direct links dotted. `scope=all` adds each peer's own route map, every link and backend tagged with its `machine` (the same endpoint on two machines is two servers), plus `machines` and per-peer `errors`.
- `GET /suppliers` — everything serving models that this node can show, in one shape: each node (`kind: node` — this one, marked `self`, and every `[[Peers]]` entry) followed by its backends (`kind: backend`, one per models.json endpoint origin, whatever engine runs it). Each has an `id` (`node:<name>`, `backend:<origin>`, or `backend:<origin>@<node>` for a peer's backend), `engine` (`sglang`, `vllm`, `llamacpp`, `ollama`, `cliproxy`, `computing-provider`, `unknown`), `machine`, `routed_through` (the node a backend's requests pass through; empty for a node, which keeps serving when another stops), `models`, `health`, and `views`: for each of `models`, `requests`, `routes`, `usage`, `capacity`, `hardware`, `accounts`, `logs`, one of `provided`, `not_provided` (that kind of supplier has no such thing — only a CLIProxyAPI has accounts) or `error`. A peer on a build without this route still has its backends listed, from its route map and proxy accounts, with a `note` saying less is read for them. The dashboard's Suppliers view draws this list
- `GET /suppliers/:id/:view` — one view of one supplier; the `id` is a single escaped path segment. A peer's views are its own API read through this node; a backend's are its node's records filtered to that backend (`requests` takes `limit`, `offset`, `model`, `source`; `routes` takes `window`). A view of this node itself answers with a redirect to the read that already serves it, so there is one way into each read and its own access rules apply — do not serve it in place. A view the supplier does not have answers `{"state":"not_provided"}`; an unknown supplier or view is 404; a node that cannot be read is 502. A node's `logs` needs the viewer role, and a peer's log is never readable through its supplier paths Beyond the eight common views a node answers `status`, `earnings`, `platform` (the platform's per-model view of it), `history` (metrics history) and `model` (one model's detailed metrics, `?model=<id>`); a backend reports those as not provided. The dashboard's per-machine pages (Diagnostics, Suppliers, Logs, model detail) read another machine only through these views, and each maps to one path of a fixed list on the peer, so nothing that changes a node can be reached. A peer's backends are listed and read from the peer's own supplier API; a peer on a build without it is listed as a node with a note and no backends.
- `POST /models/:model_id/enable` — enable a model
- `POST /models/:model_id/disable` — disable a model
- `POST /models/:model_id/healthcheck` — force health check
- `POST /models/reload` — hot-reload models.json
- `GET /logs` — this node's own log lines, newest first, filtered by `levels`, `since`/`until` (RFC 3339), `q` and `limit` (`internal/logview`). Read-only, but needs the viewer or control token: log lines carry request IDs, backend endpoints and upstream error bodies. The current file of each level group is read backwards and stops at `since`, so recent ranges are cheap; rotated `.gz` backups are only opened when the range reaches them

**Request management** (`/inference/`):
- `GET /ratelimit`, `GET /concurrency`, `GET /retries` — metrics
- `GET /request-management` — combined status
- `GET /requests` — request queue/inflight status
- `POST /ratelimit/global`, `POST /ratelimit/model/:model_id` — set rate limits (per model: `{"rpm": 30}` is saved to models.json; `{"rate","burst"}` per second is this process only)
- `POST /concurrency/global`, `POST /concurrency/model/:model_id` — set concurrency limits (per model: saved to models.json and re-declared to the hub; `0` restores the default)
- `POST /models/:model_id/limits` — both per-model limits at once (`max_concurrent`, `rpm`), the dashboard's call

> Rate-limit/concurrency settings are enforced on the inference request path; over-limit requests are rejected with HTTP 429.
> Per-model limits are `max_concurrent` and `rpm` in the model's models.json entry (see docs/configuration.md): applied at startup and on reload, `max_concurrent` declared to the hub, and pinned against the GPU-aware resize. They used to be runtime-only and were lost on every restart.

## Common Issues

| Error | Solution |
|-------|----------|
| `go: command not found` | Install Go 1.21+ (see Prerequisites section above) |
| `permission denied...docker.sock` | `sudo usermod -aG docker $USER` |
| `could not select device driver "nvidia"` | Install NVIDIA Container Toolkit |
| `authentication required` / `invalid provider API key` | Set valid `sk-prov-*` key in config.toml or `INFERENCE_API_KEY` |
| Config changes not taking effect | Rebuild binary or use `go run ./cmd/computing-provider run` |
