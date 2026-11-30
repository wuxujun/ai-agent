# AI Agent — Go Runtime Engine

### Brain read-only operations

Brain is disabled by default. When enabled, operate it only through
`brain-compile` with explicit `--tenant` and `--project` values. Review and
verify staging before CAS `publish`; `publish` and `rollback` require the
expected CURRENT value. Exit codes are 0 for success, 1 for controlled
validation/provider failures, and 2 for usage/configuration errors. `/ready`
and `/api/metrics` expose only bounded lifecycle metadata; no page content,
credentials, or tenant/project/task/snapshot identifiers are emitted.

`brain.root` is a restart-required setting. Retraction is a logical read block,
not physical erasure, and Brain has no HTTP write route. Compiler credentials
must come from the configured secret environment (normally `GEMINI_API_KEY`).

Typical review flow:

```text
brain-compile inspect --tenant tenant-a --project atlas --snapshot snap-1
brain-compile verify --tenant tenant-a --project atlas --snapshot snap-1
brain-compile publish --tenant tenant-a --project atlas --snapshot snap-1 --expected-current snap-0
brain-compile rollback --tenant tenant-a --project atlas --snapshot snap-0 --expected-current snap-1
```

Alert on sustained Brain provider errors, revoked projects, or unexpected
readiness loss; an empty CURRENT alone is an expected pre-publication state.

> A multi-LLM AI Agent execution runtime built in Go. It orchestrates research, code analysis, and task execution with workspace access policies, approval gates, Multi-Agent workflows, and an answer quality pipeline.

[![Go 1.26.9](https://img.shields.io/badge/Go-1.26.9-blue)](https://go.dev/)

Current implementation and verification status: [documentation index](docs/README.md) and [project assessment](docs/项目功能完成度与优化分析报告_2026-10-11.md). The Web console and Brain read-only MVP are implemented; Brain is disabled by default. The checked-in Multi-Agent defaults are Legacy with 0% DAG canary. Full HA validation and DAG rollout remain incomplete and are deferred from the current work.

---

## ✨ Highlights

- **Dual Multi-Agent Workflows** — `planner_researcher_writer` for open research tasks; `planner_critic_executor_verifier` for high-risk, correctness-critical execution with mandatory plan review and result verification.
- **Adaptive Routing** — Automatically routes tasks to the reviewed topology based on complexity, intent, plan size, or the presence of high-risk tools — no extra LLM call required.
- **Multi-Provider LLM** — OpenAI (Responses API & Chat), Gemini, Ollama, LiteLLM gateway, Google ADK. Per-scene model overrides, circuit breaker, retry budget, and cost tracking.
- **Answer Quality Pipeline** — Parallel audits: fact freshness, numeric consistency, uncertainty calibration, and safety guard — all configurable per tenant.
- **RAG / Memory** — JIT or prefetch retrieval via MCP or REST; vector search (in-process cosine or pgvector); long-term task memory with conflict resolution.
- **Multi-MCP Tools** — Discover tools from multiple MCP Streamable HTTP services, namespace them per server, and isolate optional-service failures.
- **Structured Workspace Tools** — Read-only SQLite/JSON queries plus approval-gated patch application and constrained Go test execution, all routed through the shared policy/middleware layer.
- **Full Observability** — OpenTelemetry traces + metrics (OTLP or stdout), structured JSON logs with daily rotation, local metrics endpoint.
- **Security** — Workspace boundary enforcement, high-risk tool approval flow, prompt-injection detection, secret sanitization, URL allowlist.
- **Personal approval identities** — Optional verified subject requirements and local per-tenant approval allowlists; [strict configuration and compatibility scope](docs/生产认证与审批权限说明_2026-10-11.md).
- **Web Console** — `/console` provides task management, Trace inspection, workflow graph views, and approval operations with encrypted sessions and CSRF checks. Configure `AI_AGENT_CONSOLE_SESSION_KEY` and use an identity-provider Bearer Token; see [API and console documentation](docs/task-api.md).
- **Hot Reload** — Config and API keys reload without restart via `POST /api/config/reload`.

To sync a new or edited LiteLLM model JSON once, run
`./deploy/litellm/sync-models.sh path/to/models.json` from the repository root.
The command creates or updates models and verifies the saved configuration.
See the [LiteLLM gateway guide](deploy/litellm/README.md#sync-any-json-manifest-once)
for prerequisites, JSON format, and multi-file usage.

---

## 🏗️ Architecture

```
┌─────────────┐   POST /api/tasks   ┌──────────────────────────────────────────────────┐
│   Client    │ ──────────────────▶ │                  API Layer (Gin)                  │
└─────────────┘                     │  tasks · run · run-all · stream · approve · SSE   │
                                    └────────────────────┬─────────────────────────────┘
                                                         │
                                    ┌────────────────────▼─────────────────────────────┐
                                    │              Orchestrator Engine                  │
                                    │  Eino Chain · Legacy · ADK · Multi-Agent modes   │
                                    └──┬──────────────────────────────────────┬─────────┘
                                       │ Plan                                 │ Execute
                               ┌───────▼──────┐                      ┌───────▼──────────┐
                               │   Planner    │                      │  Researcher /    │
                               │  LLM · Mock  │                      │  Executor Agent  │
                               │  Fallback    │                      └───────┬──────────┘
                               └───────┬──────┘                             │
                                       │ (Reviewed workflow)        ┌───────▼──────────┐
                               ┌───────▼──────┐                    │  Security Policy  │
                               │    Critic    │                    │  Tool Registry    │
                               │  Plan Review │                    │  Approval Gate    │
                               └───────┬──────┘                    └───────┬──────────┘
                                       │                           ┌───────▼──────────┐
                               ┌───────▼──────┐                   │  Answer Pipeline  │
                               │   Verifier   │                   │  Fact · Numeric   │
                               │ Dual-call    │                   │  Safety · Uncert. │
                               └──────────────┘                   └──────────────────┘
                                                         │
                               ┌─────────────────────────▼────────────────────────────┐
                               │          Store (SQLite / Postgres / Redis / Memory)   │
                               │          OTel Telemetry · Local Metrics · JSON Logs   │
                               └──────────────────────────────────────────────────────┘
```

### Core Packages

| Package | Role |
|:---|:---|
| `internal/api` | Gin-based REST routes: task CRUD, SSE streaming, approval, memory, metrics, config reload |
| `internal/orchestrator` | Task run loop (Eino Chain / legacy / ADK / multi-agent); budget, planner, executor, answer pipeline |
| `internal/multiagent` | Coordinator + dual-workflow engine: Planner, Critic, Researcher/Executor, Writer/Verifier |
| `internal/planner` | LLM / Mock / Fallback planners; JIT retrieval router; tool-argument repairer |
| `internal/executor` | Single-agent action dispatcher |
| `internal/tools` | Tool registry: `find_files`, `search_text`, `read_file`, `write_file`, `execute_code`, `git_diff`, `http_fetch`, `web_search`, `rag_search`, `analyze_image`, … |
| `internal/policy` | Workspace boundary, URL allowlist, risk levels, approval gate |
| `internal/answerpipeline` | Parallel answer audits: citation, fact freshness, numeric consistency, uncertainty, safety |
| `internal/plancritic` | Structured plan review: completeness, ordering, risk, feasibility |
| `internal/llm` | Provider abstraction (OpenAI · Gemini · Ollama · LiteLLM · ADK), circuit breaker, retry, cost tracking |
| `internal/memory` | Long-term memory store with embedding-based retrieval and conflict resolution |
| `internal/store` | SQLite / Postgres / Redis / in-memory backend; pgvector support |
| `internal/telemetry` | OTel SDK init, OTLP or stdout export |
| `internal/promptmanager` | Langfuse prompt fetching with 3-tier fallback (Langfuse → system_prompt → code default) |
| `internal/evidencefilter` | LLM-based evidence relevance filtering |
| `internal/evidenceconflict` | Evidence conflict detection and resolution |
| `internal/sourcecredibility` | Source credibility scoring |
| `internal/promptguard` | Prompt injection detection |
| `internal/vision` | Image analysis via multimodal LLM |
| `internal/skills` | File-based skill discovery (`skills/<name>/SKILL.md`) |
| `internal/wiki` | Local-directory BM25 + graph Wiki retrieval; MCP remote mode; byte-budget candidate cache |
| `internal/wikieval` | Offline Wiki retrieval quality evaluation (Recall@K, NDCG, No-Answer FP) |
| `internal/brain` | LLM-compiled claim/evidence knowledge base; snapshot, retraction, and cross-platform safe-read |
| `internal/approvalcrypto` | AES-GCM durable approval payload encryption with versioned key rotation |
| `internal/review` | Git diff–based code change summarisation and LLM code review |
| `internal/testgen` | LLM-driven Go test generation from code reviews |
| `internal/sanitize` | Secret scrubbing from LLM observations before storage |
| `internal/canarygate` | DAG/Legacy canary rollout bucketing and gating |
| `internal/diagnostics` | Runtime health and dependency diagnostics endpoint |

---

## 📂 Project Layout

```text
├── cmd/
│   ├── server/                 # Production server entry point (main.go, build.go, runtime.go)
│   ├── brain-compile/          # CLI: inspect / verify / publish / rollback Brain snapshots
│   ├── brain-eval/             # Brain knowledge-base offline evaluation
│   ├── wiki-eval/              # Wiki retrieval quality gate (Recall@K, NDCG, No-Answer FP)
│   ├── multiagent-eval/        # DAG vs Legacy runtime comparative evaluation
│   ├── llm-eval/               # LLM provider latency / correctness evaluation
│   ├── critic-eval/            # Plan-critic quality evaluation
│   ├── rag-eval-stub/          # Local loopback RAG fixture for deterministic eval
│   └── canary-gate/            # Canary rollout gate CLI
├── internal/
│   ├── api/                    # Gin routes split by concern:
│   │   ├── handler.go          #   router wiring & shared deps
│   │   ├── task_handler.go     #   task create / run / run-all
│   │   ├── task_execution.go   #   run-loop helpers
│   │   ├── task_lifecycle.go   #   cancel / delete / status
│   │   ├── task_approval_handler.go  # approve / reject
│   │   ├── session.go          #   session CRUD & archive
│   │   ├── memory_handler.go   #   memory CRUD
│   │   ├── metrics_handler.go  #   /api/metrics
│   │   ├── team_handler.go     #   /api/teams
│   │   ├── config_handler.go   #   hot-reload endpoint
│   │   ├── semaphore.go        #   resizable concurrency semaphore
│   │   ├── sse.go              #   SSE event stream
│   │   ├── middleware.go       #   access log, auth, recovery, tracing
│   │   ├── jwt.go              #   JWT / JWKS / introspection auth
│   │   ├── audit.go            #   request audit logging
│   │   └── wiki.go             #   wiki health handler
│   ├── orchestrator/           # Task run loop split by concern:
│   │   ├── engine.go           #   Engine definition & package state
│   │   ├── engine_lifecycle.go #   start / stop / graceful drain
│   │   ├── engine_approvals.go #   approval bus & durable recovery
│   │   ├── engine_gates.go     #   answer quality gates
│   │   └── engine_legacy_steps.go  # legacy step execution
│   ├── multiagent/             # Coordinator split by concern:
│   │   ├── coordinator.go      #   main orchestration flow
│   │   ├── dag_scheduler.go    #   batch decomposition & bounded scheduling
│   │   ├── agent_dispatch.go   #   role routing
│   │   ├── coordinator_audit.go  # audit & validation
│   │   ├── coordinator_plan.go #   planning helpers
│   │   ├── coordinator_retrieval.go  # JIT retrieval
│   │   ├── planner_agent.go    #   Planner role
│   │   ├── critic_agent.go     #   Critic (plan review) role
│   │   ├── researcher_agent.go #   Researcher / Executor role
│   │   ├── writer_agent.go     #   Writer role
│   │   ├── verifier_agent.go   #   Verifier (dual-call) role
│   │   ├── research_workflow_runtime.go   # Research workflow
│   │   ├── reviewed_workflow_runtime.go   # Reviewed workflow
│   │   ├── adaptive_workflow_runtime.go   # Adaptive routing
│   │   ├── runtime_canary.go   #   DAG / Legacy canary bucketing
│   │   ├── teams.go            #   team registry & config
│   │   └── team_lifecycle_audit.go  # team lifecycle audit log
│   ├── planner/                # LLM / Mock / Fallback planners; JIT retrieval router
│   ├── executor/               # Single-agent action dispatcher
│   ├── tools/                  # Tool registry and implementations:
│   │   ├── wiki.go             #   wiki_search / wiki_fetch / wiki_graph / wiki_suggest
│   │   ├── wiki_cache_budget.go  # byte-budget LRU candidate cache
│   │   ├── wiki_resilience.go  #   circuit breaker & resilience
│   │   ├── apply_patch.go      #   os.Root–confined SEARCH/REPLACE & unified diff
│   │   ├── execute.go          #   execute_code (approval-gated)
│   │   ├── write.go            #   write_file (approval-gated)
│   │   ├── read.go             #   read_file
│   │   ├── find.go             #   find_files
│   │   ├── rg.go               #   search_text (ripgrep)
│   │   ├── http_fetch.go       #   http_fetch (URL allowlist)
│   │   ├── web_search.go       #   web_search
│   │   ├── web_browser.go      #   web_browser
│   │   ├── git_diff.go         #   git_diff
│   │   ├── sql_query.go        #   sql_query (read-only SQLite)
│   │   ├── json_query.go       #   json_query
│   │   ├── analyze_image.go    #   analyze_image (multimodal)
│   │   ├── retrieval.go        #   rag_search
│   │   ├── use_skill.go        #   use_skill
│   │   └── mcp.go              #   MCP tool discovery & proxy
│   ├── policy/                 # Workspace boundary, URL allowlist, risk levels, approval gate
│   ├── answerpipeline/         # Parallel answer audits: citation, fact freshness, numeric, uncertainty, safety
│   ├── plancritic/             # Structured plan review: completeness, ordering, risk, feasibility
│   ├── llm/                    # Provider abstraction (OpenAI · Gemini · Ollama · LiteLLM · ADK)
│   ├── llmprovider/            # Provider-specific clients
│   ├── memory/                 # Long-term memory with embedding-based retrieval & conflict resolution
│   ├── store/                  # SQLite / Postgres (pgvector) / Redis / in-memory backends
│   ├── brain/                  # LLM-compiled knowledge base (claims, evidence, snapshot, retraction)
│   ├── braineval/              # Brain knowledge-base offline evaluation helpers
│   ├── approvalcrypto/         # AES-GCM durable approval encryption with key rotation
│   ├── wiki/                   # Local BM25 + graph Wiki retrieval; MCP remote mode
│   ├── wikieval/               # Wiki retrieval eval metrics (Recall@K, NDCG, No-Answer FP)
│   ├── review/                 # Git diff–based code change analysis and LLM code review
│   ├── testgen/                # LLM-driven Go test generation
│   ├── canarygate/             # DAG/Legacy canary rollout bucketing and gating
│   ├── diagnostics/            # Runtime health and dependency diagnostics
│   ├── telemetry/              # OpenTelemetry SDK init (OTLP / stdout)
│   ├── promptmanager/          # Langfuse prompt fetching (3-tier fallback)
│   ├── evidencefilter/         # LLM-based evidence relevance filtering
│   ├── evidenceconflict/       # Evidence conflict detection and resolution
│   ├── sourcecredibility/      # Source credibility scoring
│   ├── promptguard/            # Prompt injection detection
│   ├── sanitize/               # Secret scrubbing from LLM observations
│   ├── vision/                 # Multimodal image analysis
│   ├── skills/                 # Skill discovery and loading
│   ├── config/                 # Hot-reloadable config (Viper + fsnotify)
│   ├── logger/                 # Structured JSON logger with daily rotation
│   ├── metrics/                # Local metrics collector
│   ├── types/                  # Shared types (Task, StepTrace, Evidence, TerminationKind, …)
│   └── workspace/              # Workspace management and path validation
├── evals/                      # Evaluation datasets (YAML / JSONL)
│   ├── multiagent_runtime.yaml #   DAG vs Legacy comparative eval cases
│   ├── multiagent_rag.yaml     #   RAG retrieval eval cases
│   ├── plan_critic.yaml        #   Plan critic quality eval cases
│   └── brain/dataset.yaml      #   Brain knowledge-base eval dataset
├── deploy/
│   ├── systemd/                # systemd unit, environment template, operating checklist
│   ├── litellm/                # LiteLLM gateway Docker Compose config
│   ├── opentelemetry/          # OTel Collector, Prometheus, Tempo, Jaeger configs
│   ├── ha/README.md            # Dual-instance HA deployment & canary runbook
│   └── e2e/                    # End-to-end integration config
├── skills/                     # Built-in skills (code-review, local-rag-file-search)
├── docs/                       # Design notes, implementation plans, bug reports
├── config.yaml                 # Main configuration (hot-reloadable)
├── config.wiki.yaml            # Standalone Wiki/Brain configuration
├── teams.yaml                  # Multi-agent team and workflow configuration
├── teams_zh.yml                # teams.yaml — Chinese-annotated version
├── Sample/agent-api.http       # JetBrains HTTP request examples
├── records/                    # Design changelogs
└── go.mod
```


---

## ⚡ Quick Start

### Prerequisites

- Go 1.26.9+ (local, CI, and release builds use the minimum version in `go.mod`)
- Optional: `ripgrep` (`rg`) and `find` for local file tools
- Optional: OTel Collector / Jaeger on `127.0.0.1:4318` for traces

### Set API Keys

```bash
# At least one of:
export OPENAI_API_KEY="sk-..."
export GEMINI_API_KEY="..."
export GOOGLE_API_KEY="..."
```

### Run

```bash
go run ./cmd/server
# Server listens on http://127.0.0.1:8088 (configurable via AI_AGENT_API_ADDR)
```

### Build

```bash
go build -o server ./cmd/server
./server
```

### Test

```bash
go test ./...
go test -race ./internal/multiagent/... ./internal/orchestrator/...
```

---

## ⚙️ Configuration

All settings live in [`config.yaml`](config.yaml) and can be overridden by
`AI_AGENT_*` environment variables. Set `AI_AGENT_CONFIG_FILE` to select an
alternate local YAML file such as [`config.wiki.yaml`](config.wiki.yaml);
the selected file is also used by hot reload and filesystem watching. An
explicitly selected file that is missing or unreadable fails startup/reload
instead of silently falling back to defaults. Runtime dependencies marked
“restart required” must be reinitialized by restarting the service.

| Section | Key settings |
|:---|:---|
| `api` | `addr`, authentication, tenant workspace roots, budgets and pipeline enforcement |
| `orchestrator` | `mode` (`eino` / `legacy` / `adk` / `step` / `multiagent`), `max_concurrent_tasks` |
| `llm` | `provider`, `model`, per-scene overrides, circuit breaker, retry budget, cost caps |
| `store` | `type`, `dsn`, `vector_search`, `pgvector_dimensions`, ParadeDB ranking/slow-query settings, memory candidate/decay settings |
| `rag` | `search_url`, `search_method` (`MCP` / `POST`), `context_mode` (`jit` / `prefetch`) |
| `mcp` | `servers[]` with URL, credential environment variable, tool prefix, risk level, and failure policy (restart required) |
| `wiki` | read-only LLM Wiki MCP endpoint or local directory, tenant space, search/fetch limits, and startup failure policy (restart required) |
| `embedding` | `model` (used for memory vector search) |
| `answer_pipeline` | `enabled`, `enforcement`, required audit stages |
| `langfuse` | credentials, runtime fetching, and optional startup prompt bootstrap |
| `telemetry` | `enabled`, `endpoint`, `exporter` (`otlp` / `stdout`) |
| `log` | `level`, `console`, `file_enabled`, `access_enabled`, `directory`, `retention_days` |
| `approval` | `ttl_seconds` (default 86400), `retention_days` (default 30); `0` disables the corresponding maintenance action |
| `search` | `url`, `api_key` (Firecrawl or compatible) |
| `tool` | `timeout_seconds` |
| `skill` | `root` (skill discovery directory), `enforce_allowed_tools` (default `true`, hot-reloadable) |

### Read-only LLM Wiki

Local-directory mode reads an llm-wiki checkout directly.
`AI_AGENT_WIKI_DIRECTORY` may point either to the checkout root containing
`AGENTS.md`, `raw/`, and `wiki/`, or directly to its `wiki/` directory:

```bash
export AI_AGENT_WIKI_DIRECTORY=/srv/knowledge
export AI_AGENT_WIKI_DEFAULT_SPACE=local
# BM25 is the default; set legacy for immediate rollback after restart.
export AI_AGENT_WIKI_LOCAL_SEARCH_MODE=bm25
export AI_AGENT_WIKI_LOCAL_REFRESH_INTERVAL_SECONDS=30
export AI_AGENT_WIKI_LOCAL_GRAPH_MAX_NODES=12
export AI_AGENT_WIKI_CANDIDATE_CACHE_MAX_TASKS=1024
export AI_AGENT_WIKI_CANDIDATE_CACHE_TTL_SECONDS=1800
export AI_AGENT_MULTIAGENT_TEAM=wiki
```

Remote mode uses a Streamable HTTP MCP endpoint. Loopback or private endpoints
must also be explicitly allowed:

```bash
export AI_AGENT_WIKI_URL=http://127.0.0.1:8088/mcp
export AI_AGENT_WIKI_ALLOW_PRIVATE_NETWORK=true
export AI_AGENT_WIKI_DEFAULT_SPACE=local
export AI_AGENT_MULTIAGENT_TEAM=wiki
```

`wiki.directory` and `wiki.url` are mutually exclusive and changes require a
service restart. The `wiki` team exposes only `wiki_search` to the Planner; the
coordinator automatically runs the internal `wiki_fetch` operation for selected
candidates. For multi-tenant deployments, configure
`api.tenants.<tenant>.wiki_space`; use `wiki.default_space` only for a shared or
single-tenant Wiki. The error `has no api.tenants.<id>.wiki_space and
wiki.default_space is empty` means neither space setting is present.
Set `api.auth.require_tenant_wiki_space: true` (environment:
`AI_AGENT_API_REQUIRE_TENANT_WIKI_SPACE`) to reject ordinary Wiki access for
named tenants without an explicit `wiki_space`, including page API reads.
The reloadable switch defaults to `false`; empty/default tenant IDs retain
legacy behavior. Authorized Brain-only access remains available; `corpus=all`
requires both ordinary Wiki and Brain authorization.

Wiki candidate IDs are scoped to tenant and task. Their cache is actively
released when a task becomes terminal; the maximum-task and TTL settings bound
state retained for interrupted tasks. `/api/metrics` exposes current entries
and cumulative terminal-release, expiry, and capacity-eviction counts under
`wiki.candidate_cache_*`.

Authenticated clients can resolve a citation without treating `wiki://` as a
network protocol:

```http
GET /api/wiki/pages/local/concepts/pbl-historical-travel-guide-new-york
X-API-Key: <tenant credential>
```

The endpoint returns structured JSON containing the canonical `wiki://` URI
and Markdown content. The requested Space must equal the tenant's configured
`wiki_space` (or the shared `wiki.default_space` fallback). Slugs are restricted
to clean relative Markdown paths; traversal, hidden paths, non-Markdown files,
and cross-Space reads are rejected. Responses use `private, no-store` and are
not rendered as HTML.

Task creation may override the process default with `team` when `mode` is
`multiagent`. To restrict non-admin tenants, set
`api.tenants.<tenant>.allowed_multiagent_teams`; an empty or omitted list keeps
access to all configured Teams for backward compatibility. The allowlist also
applies when `team` is omitted and the current default Team is resolved.
Set `api.tenants.<tenant>.default_multiagent_team` to give a tenant its own
default; it must be configured in `teams.yaml` and, when an allowlist is
present, included in that allowlist. Resolution order is request Team, tenant
default, then process default. Task responses persist this decision as
`team_selection_source` (`explicit`, `tenant_default`, or `global_default`),
and `GET /api/teams` reports the effective `default_source`.
The server also validates the default Team and every tenant allowlist against
`teams.yaml` during startup; invalid references are fatal instead of allowing a
partially ready process to accept traffic.

Each Team may set `lifecycle: active` (the default), `lifecycle: draining`, or
`lifecycle: retired`. Draining Teams reject new tasks with HTTP 409 but remain
available to pinned historical tasks. Retired Teams reject new tasks and pause
existing tasks with the `team_retired` unresolved reason until the Team is
reactivated. Process and tenant defaults must always
reference an active Team. Lifecycle does not change the execution configuration
digest. Rejections are emitted as `outcome=draining` or `outcome=retired` and
counted by their corresponding lifecycle metric.

`GET /api/teams` also returns `config_revision`. An administrator can update a
non-default Team with `PATCH /api/teams/:name/lifecycle`, supplying both
`lifecycle` and that value as `expected_revision`. A stale revision returns
HTTP 409, and attempts to drain or retire a process or tenant default return
HTTP 422. Successful and no-op changes emit a structured audit log containing
the actor tenant, old/new lifecycle, old/new revision, and `changed` flag. The
write atomically replaces only `teams.yaml`; deployment-managed translated
examples such as `teams_zh.yml` are not runtime state.
Lifecycle changes, stale-revision conflicts, and default-Team protection are
reported as `multiagent_team_lifecycle_changes`,
`multiagent_team_lifecycle_conflicts`, and
`multiagent_team_default_protections`, with matching bounded OTel events.
Successful and no-op lifecycle requests are also appended to a durable JSONL
audit at `data/team-lifecycle-audit.jsonl` (override with
`AI_AGENT_TEAM_LIFECYCLE_AUDIT_FILE`). Administrators can query newest-first
records through `GET /api/teams/lifecycle-audits?limit=50&offset=0`. The audit
query also accepts exact `team` and boolean `changed` filters. The audit file is
created with mode 0600 and each append is fsynced.
New records are protected by a SHA-256 chain over their canonical JSON and the
previous protected-record hash. Existing pre-chain records remain readable and
are reported as legacy. Administrators can call
`GET /api/teams/lifecycle-audits/integrity`; a healthy chain returns HTTP 200,
while malformed JSON, a changed record, or a broken link returns HTTP 409.
Append refuses to extend an invalid protected chain.
The audit has a non-destructive hard capacity limit of 64 MiB by default,
overridable with `AI_AGENT_TEAM_LIFECYCLE_AUDIT_MAX_BYTES`. Integrity responses
report `max_bytes`, `usage_percent`, and `capacity_status` (`ok`, `warning` at
80%, or `full`). An append that would exceed the limit is rejected with HTTP
507 and never truncates or overwrites the audit file.
To free current-file capacity explicitly, an administrator may POST
`/api/teams/lifecycle-audits/archive` with `expected_file_digest` from the
integrity response. The current file is atomically moved into a private archive
directory and replaced by an empty 0600 file; stale digests return HTTP 409.
Normal audit queries merge current and archived records by timestamp, so
rotation never removes history from the API. Archive directories that are
symlinks are rejected, and no archive is automatically deleted.
`GET /api/teams/lifecycle-audits/archives` returns a newest-first administrator
inventory with each archive's name, creation time, digest, record and
protected/legacy counts, and size. It exposes no filesystem path or record
content and provides no delete operation.
Archive success, archive CAS conflicts, capacity rejections, and integrity
failures are exposed through `multiagent_team_audit_archives`,
`multiagent_team_audit_archive_conflicts`,
`multiagent_team_audit_capacity_rejections`, and
`multiagent_team_audit_integrity_failures`, plus bounded OTel events and
Prometheus alerts for the failure conditions.

Operational checks:

- `GET /ready` reports Wiki health and `teams.configured`, `healthy`, `active_team`, `team_count`, and invalid reference count. An invalid active Team or tenant Team allowlist reference causes a 503.
- `GET /api/metrics` reports `wiki.backend_calls`, `backend_errors`, average latency, and circuit-breaker counters to administrators.
- Multi-Agent logs should show `team=wiki`, then `action=wiki_search`, followed by `action=wiki_fetch` for a successful retrieval.
- The answer audit includes a deterministic `wiki_citation_integrity` stage. It
  warns when a Wiki-backed answer has no `wiki://` citation or cites an invalid,
  cross-space, search-only, or otherwise unfetched URI; it makes no LLM call and
  remains non-blocking while pipeline enforcement is `observe`. The stage is
  required by default: under `advisory` the same finding makes the task partial
  while retaining the answer, and under `strict` it also sets
  `publishable=false`. Valid fetched citations continue to publish in all modes.

If `wiki_search` is not selected, verify that the service was restarted, the
Wiki directory/URL exists in the service process environment, the active team
is `wiki`, and `/ready` reports a healthy Wiki. Registering tools alone is not
enough: JIT routing uses the current `wiki.directory` or `wiki.url` setting to
decide whether Wiki is configured.

Run the offline quality gate against a real Wiki directory:

```bash
go run ./cmd/wiki-eval \
  -directory /srv/knowledge \
  -input evals/wiki_retrieval.jsonl \
  -space local
```

The default gates require Recall@K 0.80, first-hit rate 0.60, fetch success
0.95, keyword coverage 0.80, `wiki://` citation coverage 1.0, zero errors, and
local search-plus-fetch P95 latency no greater than 500 ms. Cases with
`expected_graph_uris` additionally require graph-path recall 0.80 and an
irrelevant-node rate no greater than 0.75; tune them with
`-min-graph-path-recall` and `-max-irrelevant-node-rate`. Exit code 0 passes,
1 indicates a quality regression, and 2 indicates invalid input or configuration.
Copy and adapt the JSONL expected URIs when the business Wiki uses different
titles or slugs; do not weaken thresholds merely to make a mismatched fixture pass.

When supported by the backend, the service also registers read-only
`wiki_graph` with outgoing, incoming, or bidirectional depth 1–2 traversal,
bounded to 100 nodes and 250 edges. No placeholder is registered when a remote
MCP server omits the operation. Graph URIs must belong to the current tenant's
Wiki space, and graph output goes through the same prompt-injection controls as
other Wiki evidence. The `wiki` team's Planner allowlist remains limited to
`wiki_search`, so ordinary Wiki Q&A keeps the search-to-fetch path. Select
`AI_AGENT_MULTIAGENT_TEAM=wiki_graph` for relationship-aware questions. That
team follows a bounded `wiki_search -> wiki_fetch -> wiki_graph ->
wiki_graph_fetch` chain: at most one graph traversal per task and at most three
neighbor pages, within the shared 12,000-byte fetch budget. The internal
neighbor fetch is not exposed to the Planner.

When supported, the service also registers read-only `wiki_suggest`. Select
`AI_AGENT_MULTIAGENT_TEAM=wiki_suggest` for curation analysis. The bounded
`wiki_search -> wiki_fetch -> wiki_suggest` chain reports direct related pages,
possible duplicates, and search-relevant pages that lack a direct link. It
never applies an edit, runs at most once per task, returns at most ten items,
and requires human review. Eval cases with `expected_suggestion_uris` use the
default suggestion recall gate 0.80 and noise-rate ceiling 0.60.

Multi-Agent tasks may select a configured team without restarting the service:

```json
{
  "goal": "Find linked evidence for the PBL course",
  "workspace": "workspace",
  "mode": "multiagent",
  "team": "wiki_graph"
}
```

The API validates the name against `teams.yaml` and persists both `team` and
`team_config_digest`. Omitting `team` resolves and pins the current process
default. Non-Multi-Agent modes reject a team override. Concurrent tasks keep
independent team snapshots, and resume follows the existing configuration-drift
policy.

Durable approval recovery is enabled when a 32-byte AES key is supplied as
base64. Keep the same key on every instance and in the secret manager; losing
it makes pending approval payloads unrecoverable.

```bash
export AI_AGENT_APPROVAL_ENCRYPTION_KEY="$(openssl rand -base64 32)"
```

To rotate keys, move the old primary into the comma-separated previous-key
list and install a new primary. New payloads use only the new key; v1 and v2
payloads written by previous keys remain readable. Keep previous keys until
all related approvals have been consumed/expired and passed retention cleanup.

```bash
export AI_AGENT_APPROVAL_ENCRYPTION_KEY="<new-base64-key>"
export AI_AGENT_APPROVAL_ENCRYPTION_PREVIOUS_KEYS="<old-base64-key>[,<older-base64-key>]"
```

Without this variable, approvals remain process-local and sensitive action
parameters are never written to durable storage.

For production multi-tenant deployments, set
`api.auth.require_tenant_workspace_root: true` and configure a distinct
`api.tenants.<tenant>.workspace_root` for every non-admin tenant. Task creation
is then rejected with `403` if the requested workspace is outside that root.
The compatibility default is `false`; a configured `workspace_root` is always
enforced even when strict mode is disabled.

Every structured log record includes `app_version`. Local `go run` and builds
without version injection use `dev`. Release builds should embed the version:

```bash
VERSION=v1.0.0
go build -ldflags="-X github.com/wuxujun/ai-agent/internal/buildinfo.Version=${VERSION}" -o server ./cmd/server
```


### DAG Runtime — What It Is and Why It Matters

**DAG** stands for **Directed Acyclic Graph** — the execution model used by the
newer Multi-Agent runtime to orchestrate agent roles.

#### Background: Legacy vs DAG

The codebase ships two Multi-Agent runtime implementations side-by-side,
selectable via `AI_AGENT_MULTIAGENT_RUNTIME`:

| | **Legacy** runtime | **DAG** runtime |
|---|---|---|
| **Topology** | Imperative Go code: each role calls the next one directly via `if/switch` logic | Declarative graph: roles are *nodes*; execution order derives from `DependsOn` edges |
| **Scheduling** | Fixed call sequence hard-coded per workflow | `TopologicalLevels()` — Kahn's algorithm groups independent nodes into concurrent batches |
| **Parallelism** | Sequential only | Nodes in the same level with no shared dependency run concurrently (bounded by `maxBatchConcurrency = 5`) |
| **Checkpoint / Resume** | Manual per-workflow save points | Unified `WorkflowRuntimeCheckpoint`: node states (`pending` / `succeeded` / `skipped` / `failed`) and results are persisted after every node; tasks resume from the last checkpoint without re-running completed nodes |
| **Graph validation** | None | `WorkflowGraph.Validate()` on startup: checks for duplicate nodes, unknown dependencies, cycles (`topologicalLevels`), and illegal root conditions |

#### The Workflow Graph

Every Multi-Agent workflow is a `WorkflowGraph` — a list of typed nodes with
`DependsOn` edges and activation `Condition`s:

```
Research workflow (planner_researcher_writer):

  [plan] ──▶ [research] ──▶ [write]

Reviewed workflow (planner_critic_executor_verifier):

  [plan] ──▶ [critique] ──▶ [execute] ──▶ [verify]
                              ↑ condition: approved (Critic must pass)

Adaptive workflow (auto-selects one branch at runtime):

  [plan] ──▶ [research] ──▶ [write]      ← research branch
          └▶ [critique] ──▶ [execute] ──▶ [verify]   ← reviewed branch
```

Each node maps to a dedicated agent role (`Planner`, `Critic`, `Researcher`,
`Executor`, `Writer`, `Verifier`). A node only runs when all its dependencies
have succeeded **and** its `Condition` is met (e.g. `approved` means the Critic
approved the plan; `route_research` means the Adaptive router selected the
research branch).

#### Canary Rollout (DAG vs Legacy)

The DAG runtime supports controlled rollout. The `multiagent.dag_canary_percent`
field in `config.yaml` (or `AI_AGENT_MULTIAGENT_DAG_CANARY_PERCENT`) determines
what percentage of new tasks use DAG when the resolved runtime is Legacy.
Teams can define runtime defaults in `teams.yaml`; the central Multi-Agent
configuration applies the canary percentage to the selected team.
The following 5% configuration is an example; the checked-in percentage is 0:

```yaml
multiagent:
  runtime: legacy          # server default
  dag_canary_percent: 5    # 5% of tasks are deterministically bucketed to DAG
```

Tasks are **deterministically bucketed** by team + task ID — the same task ID
always maps to the same runtime. The chosen runtime is recorded in the task
Trace and reused on resume, so a task never switches runtimes mid-execution.

Setting `runtime=dag` bypasses the canary and routes 100% of tasks to DAG.
Setting `dag_canary_percent=0` (the default) keeps all tasks on Legacy.

#### Current Status

The DAG runtime is implemented with checkpoints, bounded concurrency, and
canary routing; unit and race regressions pass. The checked-in configuration
remains `runtime=legacy` with `dag_canary_percent=0`. Full HA acceptance and DAG
rollout are incomplete and currently deferred. Historical verification evidence
and remaining gaps are distinguished in the [project assessment](docs/项目功能完成度与优化分析报告_2026-10-11.md).

---

### Multi-Agent Orchestration Mode


```bash
export AI_AGENT_ORCHESTRATOR_MODE=multiagent
```

Configure teams and workflows in [`teams.yaml`](teams.yaml):

```yaml
active_team: "software_reviewed"       # or "software" / "data"

teams:
  software_reviewed:
    workflow: "planner_critic_executor_verifier"   # Reviewed (high-rigor)
  software:
    workflow: "adaptive"                           # Auto-route by risk/complexity
  data:
    workflow: "planner_researcher_writer"          # Research (fast)
```

Override at runtime:
```bash
AI_AGENT_MULTIAGENT_TEAM=software_reviewed
AI_AGENT_MULTIAGENT_WORKFLOW=adaptive      # planner_researcher_writer | planner_critic_executor_verifier | adaptive
AI_AGENT_MULTIAGENT_RUNTIME=dag            # legacy | dag
```

### Langfuse Prompt Bootstrap

Each Langfuse-managed role in `teams.yaml` declares `prompt_name`, a label or
fixed version, and keeps `system_prompt` as its local fallback and first-version
seed:

```yaml
planner:
  prompt_name: "teams/software/planner"
  prompt_label: "production"
  system_prompt: |
    You are a software architect agent...
```

Enable startup synchronization explicitly:

```bash
LANGFUSE_ENABLED=true
LANGFUSE_BASE_URL=https://cloud.langfuse.com
LANGFUSE_PUBLIC_KEY=pk-lf-...
LANGFUSE_SECRET_KEY=sk-lf-...
LANGFUSE_BOOTSTRAP_MISSING_PROMPTS=true
LANGFUSE_BOOTSTRAP_FAILURE_POLICY=fail
LANGFUSE_BOOTSTRAP_TIMEOUT_SECONDS=15
```

At startup the server fetches every explicitly named team prompt. It creates a
text prompt from `system_prompt` only after both the requested label and
`latest` confirm that the prompt name is absent. Authentication errors,
timeouts, server errors, missing labels on existing prompts, and missing fixed
versions never trigger creation.

Keep bootstrap disabled on ordinary replicas in a multi-instance deployment;
run it on one designated instance or a deployment job to avoid concurrent
first-version creation. Runtime fetching and local fallback remain available
when bootstrap is disabled.

---

## 🔗 API Reference

### Sessions

Sessions group multiple tasks and their shared memories under the current tenant.

| Method | Path | Description |
|:---|:---|:---|
| `POST` | `/api/sessions` | Create a session |
| `GET` | `/api/sessions` | List sessions (`?status=active\|archived&limit=50&offset=0`) |
| `GET` | `/api/sessions/:id` | Get session detail |
| `PATCH` | `/api/sessions/:id` | Update the title or status |
| `POST` | `/api/sessions/:id/archive` | Archive a session |
| `GET` | `/api/sessions/:id/tasks` | List session tasks (`?status=&limit=50&offset=0`) |
| `GET` | `/api/sessions/:id/memories` | List session memories (`?limit=50&offset=0`) |

**Create a session:**

```http
POST /api/sessions
Content-Type: application/json

{
  "id": "session-demo-001",
  "title": "Agent file research"
}
```

The `id` is optional and is generated automatically when omitted. The `title`
defaults to `New session` and may contain at most 200 characters. New sessions
start with status `active`.

**Update a session:**

```http
PATCH /api/sessions/session-demo-001
Content-Type: application/json

{
  "title": "Updated research session",
  "status": "active"
}
```

To attach a task to the session, set `session_id` when creating the task:

```json
{
  "id": "task-001",
  "session_id": "session-demo-001",
  "mode": "multiagent",
  "team": "software",
  "goal": "Find all TODO comments in the codebase",
  "workspace": "./workspace",
  "max_steps": 8,
  "tool_budget": 10
}
```

`mode` is optional. Supported per-task values are `eino`, `legacy`, `adk`,
`step`, and `multiagent`; when omitted, the server-wide orchestrator mode is
used. Prefer `multiagent` for research/RAG workflows and `eino` or `legacy` for
simple generation and tool tasks.

Archived sessions remain queryable, but do not accept new tasks. Use
`PATCH /api/sessions/:id` with `{"status":"active"}` to reactivate one.

### Tasks

| Method | Path | Description |
|:---|:---|:---|
| `POST` | `/api/tasks` | Create a task |
| `POST` | `/api/tasks/:id/run` | Execute one Plan-Execute cycle (`?stream=true` for SSE) |
| `POST` | `/api/tasks/:id/run-all` | Run to completion async (`?stream=true` for sync SSE) |
| `GET` | `/api/tasks/:id` | Get task detail |
| `GET` | `/api/tasks` | List tasks (`?status=&limit=50&offset=0`) |
| `GET` | `/api/tasks/:id/stream` | SSE event stream |
| `POST` | `/api/tasks/:id/approve` | Approve high-risk action |
| `POST` | `/api/tasks/:id/reject` | Reject high-risk action |
| `DELETE` | `/api/tasks/:id/cancel` | Cancel running task |
| `DELETE` | `/api/tasks/:id` | Delete task (must cancel first if running) |
| `DELETE` | `/api/tasks?confirm=true` | Admin: delete all tasks |

`orchestrator.run_all_timeout_seconds` limits active execution time. Time spent
awaiting a human approval is excluded; explicit cancellation and graceful
shutdown still interrupt a paused task immediately.

SSE `token` events contain only incremental `final_answer` text. Structured
planner thoughts, action names, and tool parameters are intentionally filtered
and remain available only through the normal audited execution trace where applicable.
Multi-Agent buffers answer chunks until the draft is accepted (and, in reviewed
workflows, independently verified); rejected or low-confidence drafts are never streamed.

**Create task payload:**

```json
{
  "id": "task-001",
  "session_id": "session-demo-001",
  "mode": "multiagent",
  "goal": "Find all TODO comments in the codebase",
  "workspace": "./workspace",
  "max_steps": 8,
  "tool_budget": 10
}
```

### Memory

| Method | Path | Description |
|:---|:---|:---|
| `GET` | `/api/memories` | List memories (`?limit=50&offset=0&tenant_id=`) |
| `DELETE` | `/api/memories/:id` | Delete one memory |
| `DELETE` | `/api/memories?confirm=true` | Admin: clear all memories |

### System

| Method | Path | Description |
|:---|:---|:---|
| `GET` | `/api/teams` | List Teams available to the authenticated tenant (safe routing metadata only) |
| `GET` | `/api/metrics` | Local performance metrics, including Wiki, Team selection/rejection grouped by Team and source, durable approval, and DAG/Legacy rollout counters |
| `POST` | `/api/config/reload` | Transactionally hot-reload config after core and Team-reference validation; cross-config rejection returns 422 without changing revision |
| `POST` | `/api/prompt/init` | Admin: idempotently initialize missing `teams.yaml` prompts in Langfuse |
| `GET` | `/ping` | Health check → `{"message":"pong"}` |
| `GET` | `/ready` | LLM and required-Wiki readiness; returns 503 when a required dependency is unhealthy |

---

## 🔒 Security Notes

- **Workspace boundary**: all file operations are confined to the declared workspace path.
- **High-risk approval**: `write_file`, `execute_code`, and other high-risk tools suspend the task and require explicit `POST /api/tasks/:id/approve`.
- **Prompt injection**: incoming text processed by `internal/promptguard` before entering LLM context.
- **Secret sanitization**: `internal/sanitize` scrubs secrets from observations before storage.
- **URL allowlist**: `http_fetch` is blocked for private and loopback addresses.
- **API key security**: never commit API keys; use environment variables or a secret manager.

---


## 🗺️ Roadmap

### ✅ Implemented in the current source

- [x] **Brain knowledge base** — LLM-compiled claim/evidence store with cross-platform safe snapshot read, retraction ledger, and `brain-compile` CLI
- [x] **Durable approval encryption** — AES-GCM v1/v2 payload encryption with versioned key rotation (`internal/approvalcrypto`)
- [x] **Wiki BM25 absolute confidence floor** — `minDirectoryBM25RelevanceScore = 0.25` filters weak matches; `wiki-eval` defaults to zero no-answer false-positive tolerance on the evaluated dataset
- [x] **Wiki candidate cache byte budget** — 64 MiB global soft cap with LRU-by-task eviction and `candidate_cache_bytes` / `candidate_cache_evicted_bytes` metrics
- [x] **`apply_patch` TOCTOU defence** — `os.Root`-confined atomic rename prevents workspace escape on all platforms including Windows
- [x] **Resizable semaphore state machine** — waiter state machine eliminates capacity leak on context cancel; `Resize()` propagates hot-reload config changes
- [x] **Structured `TerminationKind`** — replaces `len(FinalAnswer) > 20` heuristic; shutdown rollback/client cancel/timeout are precise and non-destructive
- [x] **PostgreSQL connection pool bounds** — `SetMaxOpenConns(50)` / `SetMaxIdleConns(10)` / `SetConnMaxLifetime(30m)` with hot-reload rejection
- [x] **DAG batch concurrency cap** — at most 5 concurrent workers per batch; result order preserved
- [x] **Paused-task scan graceful shutdown** — `BackgroundRunner` interface; scan drains before store is closed
- [x] **Core file modularisation** — `coordinator.go`, `handler.go`, `engine.go` split into focused sub-files; sizes reduced to ≤600 / ≤250 / ≤120 lines
- [x] **Code review & test generation** — `internal/review` (git-diff change analysis) and `internal/testgen` (LLM-driven Go test scaffolding)
- [x] **Windows cross-compilation** — Brain retraction and snapshot platform abstractions; release matrix includes `windows/amd64`
- [x] **Web UI** — task management, Trace inspection, workflow graph views, approval operations and statistics; Chromium/Firefox/WebKit regressions are available, wider device/accessibility validation remains pending

### 🔜 Upcoming

- [ ] **HA acceptance and DAG full rollout (deferred)** — complete fault and canary validation before considering removal of Legacy fallback; current defaults are `runtime=legacy` and `dag_canary_percent=0`
- [x] **Web UI browser regressions** — 18 scenarios on Chromium, Firefox and WebKit (54 historical checks), including asynchronous form focus, task/approval UI, login/CSRF, Trace, keyboard and 320px/390px layouts; [scope and run instructions](tests/console/README.md)
- [ ] **Web UI broader validation** — real devices/other browser releases/zoom levels, screen readers, full accessibility, and performance baselines
- [ ] **Local dynamic plugins** — runtime loading and permission/lifecycle management; configuration-based remote MCP tool discovery is already implemented
- [ ] **Additional built-in skills** — data analysis, SQL agent, diagram generation


### Harness refinement

`harness-refine` snapshots team configuration and skill digests, proposes edits,
compares base and candidate teams, and records adopted lessons for an optional
online canary (disabled by default). Start with a proposal without model calls:

```bash
go run ./cmd/harness-refine propose --teams-yaml teams.yaml --skills-root skills \
  --team software --editor mock --k 1 --out workspace/harness/quickstart
```

See the [Harness usage guide](docs/harness.md) (Chinese) for candidate deployment,
paired evaluation, multiple rounds, LLM editors, lesson retraction, and limits.

### DAG/Legacy release evaluation

Run one service with the Legacy runtime and another with DAG, then execute the
same budgeted dataset against both:

```bash
AI_AGENT_API_KEY='<key>' go run ./cmd/multiagent-eval \
  -legacy-url http://127.0.0.1:8088 \
  -dag-url http://127.0.0.1:8089 \
  -repetitions 3 \
  -input evals/multiagent_runtime.yaml
```

The command reports per-case status, latency, budgets, verifier support and
fallbacks, then applies the dataset success-rate and P95 latency gates. It
creates uniquely named evaluation tasks and does not delete them automatically.
Repeated runs also report how many cases passed every repetition, making LLM
variance visible instead of treating one successful run as stable.
Use `-case <exact-name>` to rerun one failed or newly added case.

For the deterministic external-RAG gate, start the loopback-only fixture and
configure both services with `AI_AGENT_RAG_SEARCH_URL=http://127.0.0.1:18080/search`,
`AI_AGENT_RAG_SEARCH_METHOD=POST`, and `AI_AGENT_RAG_CONTEXT_MODE=jit`:

```bash
go run ./cmd/rag-eval-stub
go run ./cmd/multiagent-eval \
  -legacy-url http://127.0.0.1:8088 -dag-url http://127.0.0.1:8089 \
  -input evals/multiagent_rag.yaml
```

### Software-team DAG canary

After the release matrices pass, enable a stable task-level canary without
switching the whole team to DAG:

```bash
AI_AGENT_MULTIAGENT_TEAM=software
AI_AGENT_MULTIAGENT_RUNTIME=legacy
AI_AGENT_MULTIAGENT_DAG_CANARY_PERCENT=5
```

These environment variables are bound into the `multiagent` section of
`config.yaml` by the central Viper loader. Multi-agent code reads the current
`config.Get()` snapshot and does not access these environment variables
directly. The equivalent file configuration is:

```yaml
multiagent:
  team: software
  runtime: legacy
  dag_canary_percent: 5
```

The percentage is an integer from 0 to 100. Tasks are deterministically
bucketed by team and task ID; the selected runtime is recorded in the task
Trace and reused on resume. Keep `runtime=legacy` during a percentage rollout:
an explicit `runtime=dag` remains a 100% DAG override. Configuration validation
rejects percentages outside 0–100; rejected reloads preserve the prior snapshot.
Environment changes require a process restart. Valid changes to the file-backed
runtime/canary settings can be applied through configuration reload.

Use `GET /api/metrics` and the exported OpenTelemetry runtime histogram to
compare DAG/Legacy completion, failure, fallback, average latency, and P95.
Rollback by setting the percentage to 0 and restarting. Already-started tasks
retain their persisted runtime; new tasks use Legacy. A systemd environment
example and operating checklist are in `deploy/systemd/README.md`.

### Installed skills

Skills live in `<skill.root>/<directory>/SKILL.md`. For example:

```yaml
---
name: code-review
description: >
  Review local Go code for bugs and missing error handling.
allowed-tools: find_files, search_text, read_file, git_diff
---
```

In single-agent mode, `use_skill{name}` loads the instructions. With
`skill.enforce_allowed_tools: true` (the default), subsequent planner decisions
must use the active skill's `allowed-tools`; `use_skill` and `none` are exempt.
Loading another skill switches the active allowlist. An omitted allowlist adds
no restriction; an explicitly empty allowlist denies other tool actions. Workspace
policy and approvals always apply. Set the option to
`false` to disable this additional planner restriction.

In multi-agent mode the Coordinator matches the goal against installed names
and descriptions, loads matching bodies before Plan/Replan, and injects them
as a separate operator-installed instruction section. `use_skill` is excluded
from research actions, and skill instructions are excluded from Writer evidence.
The single-agent allowlist option does not add multi-agent restrictions.

Use `use_skill{name, resource}` to read one listed bundled resource, using its
relative filename. Reads stay within the skill directory and reject symlinks,
hidden paths and non-regular files; a resource may contain at most 64KB.
Skill names must match `^[a-z0-9][a-z0-9-]{0,63}$`; duplicate names keep the first
directory in sorted order and log a warning. SKILL.md files are limited to
256KB and instruction bodies to 32KB; oversized bodies fail without truncation.
Descriptions support `>` and `|` block scalars and are limited to 1024 Unicode
characters with a load warning on truncation. Resource listings omit hidden
files, symlinks, directories deeper than two levels, and files after the first 50.
