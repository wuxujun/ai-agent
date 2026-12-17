# AI Agent — Go 运行时引擎

### Brain 只读运维

Brain 默认关闭。启用后，只能通过 `brain-compile` 操作，并显式指定
`--tenant` 和 `--project`。执行 CAS `publish` 前，应先检查并校验暂存快照；
`publish` 和 `rollback` 都需要提供预期的 CURRENT 值。退出码 0 表示成功，
1 表示受控的校验或提供商失败，2 表示用法或配置错误。`/ready` 和 `/api/metrics`
只暴露有界的生命周期元数据，不输出页面正文、凭据或租户、项目、任务、快照标识符。

`brain.root` 修改后需要重启。撤回只会在逻辑上阻止读取，不会物理擦除数据；
Brain 不提供 HTTP 写入路由。编译器凭据必须来自配置的密钥环境变量
（通常为 `GEMINI_API_KEY`）。

典型审核流程：

```text
brain-compile inspect --tenant tenant-a --project atlas --snapshot snap-1
brain-compile verify --tenant tenant-a --project atlas --snapshot snap-1
brain-compile publish --tenant tenant-a --project atlas --snapshot snap-1 --expected-current snap-0
brain-compile rollback --tenant tenant-a --project atlas --snapshot snap-0 --expected-current snap-1
```

应对持续的 Brain 提供商错误、项目撤销或意外失去就绪状态设置告警；
仅 CURRENT 为空属于发布前的正常状态。

> 基于 Go 语言构建的多 LLM AI Agent 执行运行时。通过工作区访问策略、审批、多智能体工作流和答案质量审查流水线，编排研究、代码分析与任务执行。

[![Go 1.26.9](https://img.shields.io/badge/Go-1.26.9-blue)](https://go.dev/)

当前实现与验证状态见 [文档索引](docs/README.md) 和 [项目分析报告](docs/项目功能完成度与优化分析报告_2026-10-11.md)。Web 操作台与 Brain 只读 MVP 已实现，Brain 默认关闭；仓库 Multi-Agent 默认使用 Legacy、DAG 灰度 0%。完整 HA 验收与 DAG 放量尚未完成，当前延后处理。

---

## ✨ 核心亮点

- **双 Multi-Agent 工作流** — `planner_researcher_writer`（开放研究任务）；`planner_critic_executor_verifier`（高风险执行，内置强制计划评审与结果验证）。
- **自适应路由** — 根据任务复杂度、意图、计划规模或高风险工具存在与否，自动路由至 Reviewed 拓扑，无需额外 LLM 调用。
- **多 LLM 提供商** — OpenAI（Responses API & Chat）、Gemini、Ollama、LiteLLM 网关、Google ADK。支持按 Scene 覆盖模型、熔断器、重试预算和成本追踪。
- **答案质量流水线** — 并行审计：事实时效性、数值一致性、不确定性校准、安全防护，均可按租户独立配置。
- **RAG / 长期记忆** — JIT 或预取检索，支持 MCP 或 REST；向量搜索（进程内余弦相似度或 pgvector）；带冲突解决的长期任务记忆。
- **多 MCP 工具** — 从多个 MCP Streamable HTTP 服务发现工具，按服务设置命名空间，并隔离可选服务故障。
- **Web 操作台** — `/console` 提供任务管理、Trace 阅读、工作流图及审批操作，支持加密会话与 CSRF 校验。需配置 `AI_AGENT_CONSOLE_SESSION_KEY`，使用身份服务签发的 Bearer Token 登录；详见 [API 与操作台文档](docs/task-api.md)。
- **结构化 Workspace 工具** — 支持只读 SQLite/JSON 查询、需审批的补丁应用和受限 Go 测试执行，统一经过策略与中间件层。
- **完整可观测性** — OpenTelemetry 链路追踪 + 指标（OTLP 或标准输出）、结构化 JSON 日志（每日轮转）、本地指标接口。
- **安全防护** — Workspace 边界强制校验、高风险工具人工审批、Prompt 注入检测、敏感信息脱敏、URL 访问白名单。
- **个人审批身份** — 可选可信个人主体要求与租户级服务端审批名单；[严格配置及兼容范围](docs/生产认证与审批权限说明_2026-10-11.md)。
- **热重载配置** — 通过 `POST /api/config/reload` 无需重启即可重新加载配置与 API Key。

新增或修改 LiteLLM 模型 JSON 后，可在仓库根目录运行
`./deploy/litellm/sync-models.sh path/to/models.json` 进行单次同步。
命令会创建或更新模型，并核对已保存的配置。前置条件、JSON 格式及多文件用法见
[LiteLLM 网关指南](deploy/litellm/README.md#sync-any-json-manifest-once)。

---

## 🏗️ 架构设计

```
┌─────────────┐   POST /api/tasks   ┌──────────────────────────────────────────────────┐
│   客户端     │ ──────────────────▶ │               API 层（Gin）                       │
└─────────────┘                     │  任务 · 运行 · 流式 · 审批 · SSE · 记忆 · 配置    │
                                    └────────────────────┬─────────────────────────────┘
                                                         │
                                    ┌────────────────────▼─────────────────────────────┐
                                    │              编排引擎（Orchestrator）              │
                                    │   Eino Chain · Legacy · ADK · Multi-Agent 模式   │
                                    └──┬──────────────────────────────────────┬─────────┘
                                       │ 规划                                 │ 执行
                               ┌───────▼──────┐                      ┌───────▼──────────┐
                               │   规划器      │                      │  研究员 /        │
                               │  LLM · Mock  │                      │  执行器 Agent    │
                               │  Fallback    │                      └───────┬──────────┘
                               └───────┬──────┘                             │
                                       │（Reviewed 工作流）         ┌───────▼──────────┐
                               ┌───────▼──────┐                    │  安全策略层       │
                               │   评审师      │                    │  工具注册表       │
                               │  计划评审     │                    │  审批门控         │
                               └───────┬──────┘                    └───────┬──────────┘
                                       │                           ┌───────▼──────────┐
                               ┌───────▼──────┐                   │  答案质量流水线   │
                               │   验证师      │                   │  事实·数值        │
                               │  双调用验证   │                   │  安全·不确定性    │
                               └──────────────┘                   └──────────────────┘
                                                         │
                               ┌─────────────────────────▼────────────────────────────┐
                               │   存储层（SQLite / Postgres / Redis / 内存）           │
                               │   OTel 遥测 · 本地指标 · JSON 结构化日志              │
                               └──────────────────────────────────────────────────────┘
```

### 核心包说明

| 包 | 职责 |
|:---|:---|
| `internal/api` | 基于 Gin 的 REST 路由：任务 CRUD、SSE 流式、审批、记忆、指标、配置热重载 |
| `internal/orchestrator` | 任务运行主循环（Eino Chain / Legacy / ADK / Multi-Agent）；预算、规划、执行、答案流水线 |
| `internal/multiagent` | 协调器 + 双工作流引擎：Planner、Critic、Researcher/Executor、Writer/Verifier |
| `internal/planner` | LLM / Mock / Fallback 规划器；JIT 检索路由；工具参数修复器 |
| `internal/executor` | 单 Agent 动作分发器 |
| `internal/tools` | 工具注册表：`find_files`、`search_text`、`read_file`、`write_file`、`execute_code`、`git_diff`、`http_fetch`、`web_search`、`rag_search`、`analyze_image` 等 |
| `internal/policy` | Workspace 边界、URL 白名单、风险等级、审批门控 |
| `internal/answerpipeline` | 并行答案审计：引用核查、事实时效性、数值一致性、不确定性、安全防护 |
| `internal/plancritic` | 结构化计划评审：完整性、步骤顺序、风险、可行性 |
| `internal/llm` | LLM 提供商抽象（OpenAI · Gemini · Ollama · LiteLLM · ADK），熔断器、重试、成本追踪 |
| `internal/memory` | 基于向量检索的长期记忆存储与冲突解决 |
| `internal/store` | SQLite / Postgres / Redis / 内存后端；pgvector 支持 |
| `internal/telemetry` | OTel SDK 初始化，OTLP 或标准输出导出 |
| `internal/promptmanager` | Langfuse Prompt 获取，三层降级（Langfuse → system_prompt → 代码默认） |
| `internal/evidencefilter` | 基于 LLM 的证据相关性过滤 |
| `internal/evidenceconflict` | 证据冲突检测与解决 |
| `internal/sourcecredibility` | 来源可信度评分 |
| `internal/promptguard` | Prompt 注入检测 |
| `internal/vision` | 多模态图像分析 |
| `internal/skills` | 基于文件的技能发现（`skills/<name>/SKILL.md`） |
| `internal/wiki` | 本地目录 BM25 + 图谱 Wiki 检索；MCP 远程模式；字节预算候选缓存 |
| `internal/wikieval` | 离线 Wiki 检索质量评测（Recall@K、NDCG、No-Answer FP） |
| `internal/brain` | LLM 编译知识库（Claim/Evidence）；跨平台安全快照读取与撤回账本 |
| `internal/approvalcrypto` | AES-GCM 持久化审批载荷加密，支持版本化密钥轮换 |
| `internal/review` | 基于 git diff 的代码变更分析与 LLM 代码评审 |
| `internal/testgen` | LLM 驱动的 Go 测试代码生成 |
| `internal/sanitize` | 写入存储前对 LLM 观测结果进行敏感信息脱敏 |
| `internal/canarygate` | DAG/Legacy 金丝雀灰度分桶与门禁 |
| `internal/diagnostics` | 运行时健康与依赖项诊断接口 |

---

## 📂 项目结构

```text
├── cmd/
│   ├── server/                 # 生产服务入口（main.go、build.go、runtime.go）
│   ├── brain-compile/          # CLI：检查 / 校验 / 发布 / 回滚 Brain 快照
│   ├── brain-eval/             # Brain 知识库离线评测
│   ├── wiki-eval/              # Wiki 检索质量门禁（Recall@K、NDCG、No-Answer FP）
│   ├── multiagent-eval/        # DAG vs Legacy 运行时对比评测
│   ├── llm-eval/               # LLM 提供商延迟 / 正确率评测
│   ├── critic-eval/            # 计划评审（Critic）质量评测
│   ├── rag-eval-stub/          # 本地 loopback RAG 夹具（确定性评测）
│   └── canary-gate/            # 金丝雀发布门禁 CLI
├── internal/
│   ├── api/                    # Gin 路由（按职责拆分）：
│   │   ├── handler.go          #   路由注册与共享依赖
│   │   ├── task_handler.go     #   任务创建 / run / run-all
│   │   ├── task_execution.go   #   运行循环辅助逻辑
│   │   ├── task_lifecycle.go   #   取消 / 删除 / 状态查询
│   │   ├── task_approval_handler.go  # 审批 / 拒绝
│   │   ├── session.go          #   会话 CRUD 与归档
│   │   ├── memory_handler.go   #   记忆 CRUD
│   │   ├── metrics_handler.go  #   /api/metrics
│   │   ├── team_handler.go     #   /api/teams
│   │   ├── config_handler.go   #   热重载接口
│   │   ├── semaphore.go        #   可调整大小的并发信号量
│   │   ├── sse.go              #   SSE 事件流
│   │   ├── middleware.go       #   访问日志、认证、恢复、链路追踪
│   │   ├── jwt.go              #   JWT / JWKS / Introspection 认证
│   │   ├── audit.go            #   请求审计日志
│   │   └── wiki.go             #   Wiki 健康检查接口
│   ├── orchestrator/           # 任务运行主循环（按职责拆分）：
│   │   ├── engine.go           #   Engine 定义与包级状态
│   │   ├── engine_lifecycle.go #   启动 / 停止 / 优雅排空
│   │   ├── engine_approvals.go #   审批总线与持久化恢复
│   │   ├── engine_gates.go     #   答案质量门禁
│   │   └── engine_legacy_steps.go  # Legacy 步骤执行
│   ├── multiagent/             # 协调器（按职责拆分）：
│   │   ├── coordinator.go      #   主编排流程
│   │   ├── dag_scheduler.go    #   批次拆解与有界调度
│   │   ├── agent_dispatch.go   #   角色路由分发
│   │   ├── coordinator_audit.go  # 审计与校验
│   │   ├── coordinator_plan.go #   规划辅助逻辑
│   │   ├── coordinator_retrieval.go  # JIT 检索
│   │   ├── planner_agent.go    #   规划器角色
│   │   ├── critic_agent.go     #   评审师（计划审查）角色
│   │   ├── researcher_agent.go #   研究员 / 执行器角色
│   │   ├── writer_agent.go     #   写作者角色
│   │   ├── verifier_agent.go   #   验证师（双调用）角色
│   │   ├── research_workflow_runtime.go   # Research 工作流
│   │   ├── reviewed_workflow_runtime.go   # Reviewed 工作流
│   │   ├── adaptive_workflow_runtime.go   # 自适应路由
│   │   ├── runtime_canary.go   #   DAG / Legacy 金丝雀分桶
│   │   ├── teams.go            #   团队注册表与配置
│   │   └── team_lifecycle_audit.go  # 团队生命周期审计日志
│   ├── planner/                # LLM / Mock / Fallback 规划器；JIT 检索路由
│   ├── executor/               # 单 Agent 动作分发器
│   ├── tools/                  # 工具注册表与具体实现：
│   │   ├── wiki.go             #   wiki_search / wiki_fetch / wiki_graph / wiki_suggest
│   │   ├── wiki_cache_budget.go  # 字节预算 LRU 候选缓存
│   │   ├── wiki_resilience.go  #   熔断器与弹性机制
│   │   ├── apply_patch.go      #   os.Root 限定的 SEARCH/REPLACE 与 Unified Diff（TOCTOU 防护）
│   │   ├── execute.go          #   execute_code（需审批）
│   │   ├── write.go            #   write_file（需审批）
│   │   ├── read.go             #   read_file
│   │   ├── find.go             #   find_files
│   │   ├── rg.go               #   search_text（ripgrep）
│   │   ├── http_fetch.go       #   http_fetch（URL 白名单）
│   │   ├── web_search.go       #   web_search
│   │   ├── web_browser.go      #   web_browser
│   │   ├── git_diff.go         #   git_diff
│   │   ├── sql_query.go        #   sql_query（只读 SQLite）
│   │   ├── json_query.go       #   json_query
│   │   ├── analyze_image.go    #   analyze_image（多模态）
│   │   ├── retrieval.go        #   rag_search
│   │   ├── use_skill.go        #   use_skill
│   │   └── mcp.go              #   MCP 工具发现与代理
│   ├── policy/                 # Workspace 边界、URL 白名单、风险等级、审批门控
│   ├── answerpipeline/         # 并行答案审计：引用、事实时效性、数值一致性、不确定性、安全
│   ├── plancritic/             # 结构化计划评审：完整性、步骤顺序、风险、可行性
│   ├── llm/                    # LLM 提供商抽象（OpenAI · Gemini · Ollama · LiteLLM · ADK）
│   ├── llmprovider/            # 各提供商专用客户端
│   ├── memory/                 # 基于向量检索的长期记忆存储与冲突解决
│   ├── store/                  # SQLite / Postgres（pgvector）/ Redis / 内存后端
│   ├── brain/                  # LLM 编译知识库（Claim、Evidence、快照、撤回账本）
│   ├── braineval/              # Brain 知识库离线评测辅助
│   ├── approvalcrypto/         # AES-GCM 持久化审批加密，支持密钥轮换
│   ├── wiki/                   # 本地 BM25 + 图谱 Wiki 检索；MCP 远程模式
│   ├── wikieval/               # Wiki 检索评测指标（Recall@K、NDCG、No-Answer FP）
│   ├── review/                 # 基于 git diff 的代码变更分析与 LLM 代码评审
│   ├── testgen/                # LLM 驱动的 Go 测试代码生成
│   ├── canarygate/             # DAG/Legacy 金丝雀灰度分桶与门禁
│   ├── diagnostics/            # 运行时健康与依赖项诊断
│   ├── telemetry/              # OpenTelemetry SDK 初始化（OTLP / 标准输出）
│   ├── promptmanager/          # Langfuse Prompt 获取（三层降级）
│   ├── evidencefilter/         # 基于 LLM 的证据相关性过滤
│   ├── evidenceconflict/       # 证据冲突检测与解决
│   ├── sourcecredibility/      # 来源可信度评分
│   ├── promptguard/            # Prompt 注入检测
│   ├── sanitize/               # LLM 观测结果敏感信息脱敏
│   ├── vision/                 # 多模态图像分析
│   ├── skills/                 # 技能发现与加载
│   ├── config/                 # 可热重载配置（Viper + fsnotify）
│   ├── logger/                 # 结构化 JSON 日志（每日轮转）
│   ├── metrics/                # 本地指标采集器
│   ├── types/                  # 共享类型（Task、StepTrace、Evidence、TerminationKind 等）
│   └── workspace/              # 工作区管理与路径校验
├── evals/                      # 评测数据集（YAML / JSONL）
│   ├── multiagent_runtime.yaml #   DAG vs Legacy 对比评测用例
│   ├── multiagent_rag.yaml     #   RAG 检索评测用例
│   ├── plan_critic.yaml        #   计划评审质量评测用例
│   └── brain/dataset.yaml      #   Brain 知识库评测数据集
├── deploy/
│   ├── systemd/                # systemd unit、环境变量模板、操作检查表
│   ├── litellm/                # LiteLLM 网关 Docker Compose 配置
│   ├── opentelemetry/          # OTel Collector、Prometheus、Tempo、Jaeger 配置
│   ├── ha/README.md            # 双实例 HA 部署与金丝雀操作手册
│   └── e2e/                    # 端到端集成测试配置
├── skills/                     # 内置技能（code-review、local-rag-file-search）
├── docs/                       # 设计笔记、实施计划、缺陷分析报告
├── config.yaml                 # 主配置文件（支持热重载）
├── config.wiki.yaml            # 独立 Wiki/Brain 配置
├── teams.yaml                  # Multi-Agent 团队与工作流配置
├── teams_zh.yml                # teams.yaml 中文注释版
├── Sample/agent-api.http       # JetBrains HTTP 请求示例
├── records/                    # 设计变更日志
└── go.mod
```


---

## ⚡ 快速开始

### 前置条件

- Go 版本以 [`go.mod`](go.mod) 为准
- 可选：`ripgrep`（`rg`）和 `find` 命令，用于本地文件工具
- 可选：本地运行 OTel Collector / Jaeger，监听 `127.0.0.1:4318`

### 配置 API Key

```bash
# 至少配置以下其中一个：
export OPENAI_API_KEY="sk-..."
export GEMINI_API_KEY="..."
export GOOGLE_API_KEY="..."
```

### 启动服务

```bash
go run ./cmd/server
# 服务默认监听 http://127.0.0.1:8088（可通过 AI_AGENT_API_ADDR 修改）
```

### 编译运行

```bash
go build -o server ./cmd/server
./server
```

五平台发布包、校验、Linux systemd 安装与升级步骤见 [打包与安装手册](docs/release-install-zh.md)。

### 运行测试

```bash
go test ./...
go test -race ./internal/multiagent/... ./internal/orchestrator/...
```

---

## ⚙️ 配置说明

所有配置项位于 [`config.yaml`](config.yaml)，可通过 `AI_AGENT_*` 环境变量覆盖。
设置 `AI_AGENT_CONFIG_FILE` 可选择其他本地 YAML 文件，例如
[`config.wiki.yaml`](config.wiki.yaml)；热重载和文件监听也使用所选文件。
显式选择的文件缺失或不可读时，启动或重载会失败，不会静默回退到默认配置。
标注为“修改后需重启”的运行时依赖需要重启服务才能重新初始化。

| 配置节 | 关键项 |
|:---|:---|
| `api` | `addr`、认证、租户 Workspace 根目录、预算与流水线执行模式 |
| `orchestrator` | `mode`（`eino` / `legacy` / `adk` / `step` / `multiagent`）、`max_concurrent_tasks` |
| `llm` | `provider`、`model`、按 Scene 覆盖、熔断器、重试预算、成本上限 |
| `store` | `type`、`dsn`、`vector_search`、`pgvector_dimensions`、ParadeDB 排名/慢查询设置、Memory 候选/衰减设置 |
| `rag` | `search_url`、`search_method`（`MCP` / `POST`）、`context_mode`（`jit` / `prefetch`） |
| `mcp` | `servers[]`，包含 URL、凭据环境变量、工具前缀、风险级别和故障策略（修改后需重启） |
| `wiki` | 只读 LLM Wiki MCP 端点或本地目录、租户空间、搜索/读取限制和启动失败策略（修改后需重启） |
| `embedding` | `model`（用于记忆向量搜索） |
| `answer_pipeline` | `enabled`、`enforcement`、必选审计阶段 |
| `langfuse` | 凭证、运行时获取及可选的启动 Prompt 初始化 |
| `telemetry` | `enabled`、`endpoint`、`exporter`（`otlp` / `stdout`） |
| `log` | `level`、`console`、`file_enabled`、`access_enabled`、`directory`、`retention_days` |
| `approval` | `ttl_seconds`（默认 86400）、`retention_days`（默认 30）；`0` 禁用对应维护动作 |
| `search` | `url`、`api_key`（Firecrawl 或兼容服务） |
| `tool` | `timeout_seconds` |
| `skill` | `root`（技能发现根目录） |

### 只读 LLM Wiki

本地目录模式可直接读取 llm-wiki 工作目录。`AI_AGENT_WIKI_DIRECTORY` 既可指向包含
`AGENTS.md`、`raw/`、`wiki/` 的仓库根目录，也可直接指向其中的 `wiki/` 目录：

```bash
export AI_AGENT_WIKI_DIRECTORY=/srv/knowledge
export AI_AGENT_WIKI_DEFAULT_SPACE=local
# 默认使用 BM25；设为 legacy 并重启可立即回退。
export AI_AGENT_WIKI_LOCAL_SEARCH_MODE=bm25
export AI_AGENT_WIKI_LOCAL_REFRESH_INTERVAL_SECONDS=30
export AI_AGENT_WIKI_LOCAL_GRAPH_MAX_NODES=12
export AI_AGENT_WIKI_CANDIDATE_CACHE_MAX_TASKS=1024
export AI_AGENT_WIKI_CANDIDATE_CACHE_TTL_SECONDS=1800
export AI_AGENT_MULTIAGENT_TEAM=wiki
```

远程模式使用 Streamable HTTP MCP 端点；本机或私网地址还需显式允许私网访问：

```bash
export AI_AGENT_WIKI_URL=http://127.0.0.1:8088/mcp
export AI_AGENT_WIKI_ALLOW_PRIVATE_NETWORK=true
export AI_AGENT_WIKI_DEFAULT_SPACE=local
export AI_AGENT_MULTIAGENT_TEAM=wiki
```

`wiki.directory` 与 `wiki.url` 互斥，修改后必须重启服务。`wiki` Team 只向 Planner
开放 `wiki_search`；命中候选后协调器会自动执行内部 `wiki_fetch` 获取全文。多租户部署应为
每个租户配置 `api.tenants.<tenant>.wiki_space`；单租户或共享知识库可使用
`wiki.default_space`。若日志出现 `has no api.tenants.<id>.wiki_space and
wiki.default_space is empty`，说明两处空间配置均为空。

Wiki 候选 ID 按租户和任务隔离。任务进入终态后会主动释放缓存；
最大任务数和 TTL 限制用于约束中断任务留下的状态。`/api/metrics` 通过
`wiki.candidate_cache_*` 暴露当前条目数，以及终态释放、过期和容量淘汰的累计计数。

已认证客户端可通过以下接口解析引用，无需将 `wiki://` 当作网络协议：

```http
GET /api/wiki/pages/local/concepts/pbl-historical-travel-guide-new-york
X-API-Key: <tenant credential>
```

接口返回结构化 JSON，包含规范的 `wiki://` URI 和 Markdown 正文。
请求的 Space 必须等于租户配置的 `wiki_space`，或共享的 `wiki.default_space` 回退值。
Slug 只能使用规范的相对 Markdown 路径；路径穿越、隐藏路径、非 Markdown 文件和
跨 Space 读取都会被拒绝。响应设置 `private, no-store`，不会渲染为 HTML。

创建任务时，可在 `mode=multiagent` 下通过 `team` 覆盖进程默认 Team。可使用
`api.tenants.<tenant>.allowed_multiagent_teams` 限制非管理员租户；留空或省略
时为兼容现有配置，仍可访问全部已配置 Team。省略 `team` 后解析得到的当前
默认 Team 同样受此白名单约束。
可通过 `api.tenants.<tenant>.default_multiagent_team` 设置租户自己的默认 Team；
该 Team 必须存在于 `teams.yaml`，配置白名单时还必须包含在白名单中。解析顺序为：
请求显式 Team、租户默认 Team、进程默认 Team。任务响应通过 `team_selection_source`
持久化 `explicit`、`tenant_default` 或 `global_default`，`GET /api/teams` 同时返回
当前有效的 `default_source`。
服务启动时还会根据 `teams.yaml` 校验默认 Team 和全部租户白名单；引用不存在时
直接拒绝启动，避免处于部分就绪状态的进程接收流量。

每个 Team 可设置 `lifecycle: active`（默认）、`lifecycle: draining` 或
`lifecycle: retired`。draining Team 创建新任务返回 HTTP 409，但允许已锁定的历史任务
恢复；retired Team 同时拒绝新任务并以 `team_retired` 未解决原因暂停存量任务，直到重新
激活 Team。进程和租户默认值必须指向 active Team。生命周期不改变执行配置
摘要；拒绝分别发送 `outcome=draining`、`outcome=retired` 并计入对应生命周期指标。

`GET /api/teams` 还会返回 `config_revision`。管理员可调用
`PATCH /api/teams/:name/lifecycle`，同时提交 `lifecycle` 和该修订号作为
`expected_revision`。过期修订号返回 HTTP 409；试图 drain 或 retire 进程/租户默认
Team 返回 HTTP 422。成功及无变化更新都会输出结构化审计日志，包含操作者租户、前后
生命周期、前后修订号及 `changed`。写入仅原子替换运行时 `teams.yaml`；部署管理的
`teams_zh.yml` 等翻译示例不属于运行时状态。
生命周期变更、过期 revision 冲突和默认 Team 保护分别通过
`multiagent_team_lifecycle_changes`、`multiagent_team_lifecycle_conflicts`、
`multiagent_team_default_protections` 及对应低基数 OTel 事件观测。
成功及 no-op 生命周期请求还会追加到持久化 JSONL 审计文件
`data/team-lifecycle-audit.jsonl`，可用 `AI_AGENT_TEAM_LIFECYCLE_AUDIT_FILE`
覆盖路径。管理员通过 `GET /api/teams/lifecycle-audits?limit=50&offset=0`
按时间倒序分页查询，并可使用精确 `team` 和布尔 `changed` 过滤；文件以 0600
创建，每条追加都会 fsync。
新记录使用 SHA-256 链保护，哈希覆盖规范 JSON 和上一条受保护记录哈希；链功能上线前
的记录继续可读，并明确计入 legacy。管理员可调用
`GET /api/teams/lifecycle-audits/integrity`，健康返回 HTTP 200，JSON 损坏、记录被改写
或链断裂返回 HTTP 409；受保护链无效时拒绝继续追加。
审计默认采用非破坏性的 64 MiB 硬上限，可通过
`AI_AGENT_TEAM_LIFECYCLE_AUDIT_MAX_BYTES` 覆盖。完整性响应返回 `max_bytes`、
`usage_percent` 和 `capacity_status`（ok、达到 80% 的 warning、full）；预计追加后
超过上限时返回 HTTP 507，且不会截断或覆盖审计文件。
管理员可显式调用 `POST /api/teams/lifecycle-audits/archive`，提交完整性响应中的
`expected_file_digest` 释放当前文件容量。服务将当前文件原子移动到私有归档目录，并
创建新的 0600 空文件；过期摘要返回 HTTP 409。普通审计查询按时间合并当前与归档记录，
因此轮转不会让历史从 API 消失；拒绝符号链接归档目录，也不会自动删除任何归档。
管理员可通过 `GET /api/teams/lifecycle-audits/archives` 按时间倒序查看归档清单，
包含名称、创建时间、摘要、总记录及 protected/legacy 数量和大小；不暴露文件系统路径、
记录正文或删除操作。
归档成功、归档 CAS 冲突、容量拒绝和完整性失败分别通过
`multiagent_team_audit_archives`、`multiagent_team_audit_archive_conflicts`、
`multiagent_team_audit_capacity_rejections`、`multiagent_team_audit_integrity_failures`
及低基数 OTel 事件观测；失败条件同时配置 Prometheus 告警。

可通过以下接口确认运行状态：

- `GET /ready`：查看 Wiki 状态及 `teams.configured`、`healthy`、`active_team`、`team_count` 和无效引用数；默认 Team 或租户 Team 白名单引用不存在时返回 503。
- `GET /api/metrics`：管理员查看 `wiki.backend_calls`、`backend_errors`、平均延迟及熔断计数。
- Multi-Agent 日志：应依次出现 `team=wiki`、`action=wiki_search` 和 `action=wiki_fetch`。
- 答案审计包含确定性的 `wiki_citation_integrity` 阶段。基于 Wiki 的答案若缺少
  `wiki://` 引用，或引用无效、跨空间、仅搜索命中但未读取，以及其他尚未获取正文的 URI，
  该阶段会发出警告。它不调用 LLM；流水线执行模式为 `observe` 时不阻断任务。
  默认情况下该阶段为必选阶段：`advisory` 模式下，同类问题会使任务成为部分完成状态，
  但保留答案；`strict` 模式下还会设置 `publishable=false`。
  引用有效且已读取正文的答案在所有模式下均可发布。

若未使用 `wiki_search`，依次检查服务是否已重启、`AI_AGENT_WIKI_DIRECTORY`/`URL` 是否在
服务进程环境中可见、Team 是否为 `wiki`，以及 `/ready` 中 Wiki 是否健康。配置了目录但仅
手工注册工具仍不够：JIT 路由以当前 `wiki.directory` 或 `wiki.url` 判断 Wiki 是否已配置。

使用真实 Wiki 目录运行离线质量门禁：

```bash
go run ./cmd/wiki-eval \
  -directory /srv/knowledge \
  -input evals/wiki_retrieval.jsonl \
  -space local
```

默认门槛为 Recall@K 0.80、首位命中率 0.60、全文读取成功率 0.95、关键词覆盖率
0.80、`wiki://` 引用覆盖率 1.0、错误率 0，以及本地搜索加读取 P95 500ms。
包含 `expected_graph_uris` 的用例还要求图谱路径召回率至少 0.80、无关节点率不超过
0.75，可通过 `-min-graph-path-recall` 和 `-max-irrelevant-node-rate` 调整。
门禁通过返回 0，质量不达标返回 1，参数或数据错误返回 2。业务 Wiki 的标题或 slug
不同于样例时，应复制 JSONL 并修改期望 URI，不能为了通过门禁降低到无意义阈值。

后端支持时还会注册只读 `wiki_graph`，提供 `outgoing`、`incoming` 或双向的 1–2 跳
页面关系，最多返回 100 个节点和 250 条边。远程 MCP 未声明该工具时不会注册占位工具。
图谱 URI 必须属于当前租户 Wiki Space，输出与其他 Wiki 内容一样经过 Prompt Injection
检测。为保持确定性检索，`wiki` Team 的 Planner allowlist 仍只有 `wiki_search`；
普通 Wiki 问答继续执行搜索到全文读取链路。关系型问题可设置
`AI_AGENT_MULTIAGENT_TEAM=wiki_graph`，受控执行 `wiki_search -> wiki_fetch ->
wiki_graph -> wiki_graph_fetch`：每个任务最多一次图遍历、最多读取三个邻居页面，并共享
12,000 字节读取预算；内部邻居读取工具不会暴露给 Planner。

后端支持时还会注册只读 `wiki_suggest`。设置
`AI_AGENT_MULTIAGENT_TEAM=wiki_suggest` 后，系统受控执行 `wiki_search ->
wiki_fetch -> wiki_suggest`，报告直接相关页面、可能重复概念，以及搜索相关但尚无直接链接的
页面。该流程每任务最多调用一次、最多返回 10 项，只生成需要人工审核的候选，绝不应用修改。
包含 `expected_suggestion_uris` 的评测用例默认要求建议召回率至少 0.80、噪声率不超过 0.60。

Multi-Agent 任务可直接选择 `teams.yaml` 中的 Team，无需修改环境变量并重启：

```json
{
  "goal": "查找 PBL 课程的关联证据",
  "workspace": "workspace",
  "mode": "multiagent",
  "team": "wiki_graph"
}
```

API 会校验 Team 名称，并持久化 `team` 与 `team_config_digest`。省略 `team` 时解析并锁定
当前进程默认 Team；非 Multi-Agent 模式拒绝 Team 覆盖。并发任务使用相互隔离的 Team
快照，恢复任务继续遵循既有配置漂移策略。

设置一个 base64 编码的 32 字节 AES 密钥后，会启用审批持久化恢复。所有实例必须从密钥管理服务
读取同一个密钥；密钥丢失后，尚未消费的审批载荷将无法恢复。

```bash
export AI_AGENT_APPROVAL_ENCRYPTION_KEY="$(openssl rand -base64 32)"
```

轮换时把旧主密钥移入逗号分隔的历史密钥列表，并设置新的主密钥。新载荷只使用新密钥，旧密钥写入的
v1/v2 载荷仍可读取。相关审批全部 consumed/expired 并超过保留期完成清理前，不应移除历史密钥。

```bash
export AI_AGENT_APPROVAL_ENCRYPTION_KEY="<新的-base64-密钥>"
export AI_AGENT_APPROVAL_ENCRYPTION_PREVIOUS_KEYS="<旧-base64-密钥>[,<更旧-base64-密钥>]"
```

未设置该变量时，审批继续使用进程内模式，敏感 action 参数不会写入持久化存储。

生产多租户部署应设置 `api.auth.require_tenant_workspace_root: true`，并为每个
非管理员租户配置独立的 `api.tenants.<tenant>.workspace_root`。创建任务时若请求的
Workspace 超出该根目录，服务会返回 `403`。兼容默认值为 `false`；即使未开启严格
模式，只要租户配置了 `workspace_root`，该边界也始终生效。

每条结构化日志都包含 `app_version`。本地 `go run` 或未注入版本的构建使用 `dev`。
发布构建应嵌入版本号：

```bash
VERSION=v1.0.0
go build -ldflags="-X github.com/wuxujun/ai-agent/internal/buildinfo.Version=${VERSION}" -o server ./cmd/server
```


### DAG 运行时 — 是什么，为什么重要

**DAG** 全称 **有向无环图（Directed Acyclic Graph）** — 是新版 Multi-Agent
运行时用于编排各 Agent 角色的执行模型。

#### 背景：Legacy 与 DAG 的区别

代码库中同时内置了两套 Multi-Agent 运行时实现，可通过
`AI_AGENT_MULTIAGENT_RUNTIME` 切换：

| | **Legacy** 运行时 | **DAG** 运行时 |
|---|---|---|
| **拓扑结构** | 命令式 Go 代码：每个角色通过 `if/switch` 硬编码调用下一个角色 | 声明式图：角色是*节点*，执行顺序由 `DependsOn` 边定义 |
| **调度方式** | 每个工作流固定的调用顺序 | `TopologicalLevels()` — Kahn 拓扑排序算法将无依赖的节点分组为可并发的批次 |
| **并发能力** | 纯串行 | 同层无依赖节点并发执行（上限 `maxBatchConcurrency = 5` 个 Worker）|
| **断点续跑** | 每个工作流手动设置保存点 | 统一 `WorkflowRuntimeCheckpoint`：每个节点完成后持久化节点状态（`pending` / `succeeded` / `skipped` / `failed`）与结果；任务恢复时从上一个检查点继续，已完成节点不重跑 |
| **图校验** | 无 | 启动时执行 `WorkflowGraph.Validate()`：检查重复节点、未知依赖、环路（`topologicalLevels`）及非法根节点条件 |

#### 工作流图结构

每个 Multi-Agent 工作流都是一个 `WorkflowGraph` — 由带 `DependsOn` 边和
激活 `Condition` 的类型化节点列表构成：

```
Research 工作流（planner_researcher_writer）：

  [plan] ──▶ [research] ──▶ [write]

Reviewed 工作流（planner_critic_executor_verifier）：

  [plan] ──▶ [critique] ──▶ [execute] ──▶ [verify]
                               ↑ 条件：approved（Critic 必须通过）

Adaptive 工作流（运行时自动选择分支）：

  [plan] ──▶ [research] ──▶ [write]                  ← research 分支
          └▶ [critique] ──▶ [execute] ──▶ [verify]   ← reviewed 分支
```

每个节点对应一个专用的 Agent 角色（`Planner`、`Critic`、`Researcher`、
`Executor`、`Writer`、`Verifier`）。节点只有在所有依赖节点成功完成**且**
自身 `Condition` 满足时才会执行（例如 `approved` 表示 Critic 已批准计划；
`route_research` 表示 Adaptive 路由器选择了 research 分支）。

#### 金丝雀灰度（DAG vs Legacy）

DAG 运行时支持受控灰度。`config.yaml` 中的 `multiagent.dag_canary_percent`
（或 `AI_AGENT_MULTIAGENT_DAG_CANARY_PERCENT`）决定了在解析后的运行时为
Legacy 时有多少比例的新任务走 DAG。团队可在 `teams.yaml` 定义 runtime 默认值，
中央 Multi-Agent 配置将灰度比例应用到所选团队。下面的 5% 是配置示例，仓库实际默认值为 0：

```yaml
multiagent:
  runtime: legacy          # 服务端默认
  dag_canary_percent: 5    # 5% 的任务被确定性分桶到 DAG
```

任务按**团队名 + 任务 ID 确定性分桶** — 相同的任务 ID 始终映射到同一
运行时。所选运行时写入任务 Trace 并在恢复时沿用，因此一个任务在整个
执行过程中不会切换运行时。

将 `runtime=dag` 时绕过金丝雀，100% 任务走 DAG。
将 `dag_canary_percent=0`（默认）时，所有任务走 Legacy。

#### 当前状态

DAG 的检查点、有界并发与灰度路由已实现，单元及竞态回归通过。仓库配置仍为
`runtime=legacy`、`dag_canary_percent=0`；完整 HA 验收和 DAG 放量尚未完成，
当前延后处理。历史验证范围与待验收项见 [项目分析报告](docs/项目功能完成度与优化分析报告_2026-10-11.md)。

---

### Multi-Agent 编排模式


```bash
export AI_AGENT_ORCHESTRATOR_MODE=multiagent
```

在 [`teams.yaml`](teams.yaml) 中配置团队与工作流：

```yaml
active_team: "software_reviewed"        # 也可选 "software" / "data"

teams:
  software_reviewed:
    workflow: "planner_critic_executor_verifier"  # Reviewed（高严谨度）
  software:
    workflow: "adaptive"                          # 按风险/复杂度自动路由
  data:
    workflow: "planner_researcher_writer"         # Research（高效率）
```

运行时覆盖：

```bash
AI_AGENT_MULTIAGENT_TEAM=software_reviewed
AI_AGENT_MULTIAGENT_WORKFLOW=adaptive      # planner_researcher_writer | planner_critic_executor_verifier | adaptive
AI_AGENT_MULTIAGENT_RUNTIME=dag            # legacy | dag
```

### Langfuse Prompt 启动同步

`teams.yaml` 中交给 Langfuse 管理的角色需要配置 `prompt_name`、label 或固定版本，并
保留 `system_prompt` 作为本地降级内容和首次创建种子：

```yaml
planner:
  prompt_name: "teams/software/planner"
  prompt_label: "production"
  system_prompt: |
    You are a software architect agent...
```

显式开启启动同步：

```bash
LANGFUSE_ENABLED=true
LANGFUSE_BASE_URL=https://cloud.langfuse.com
LANGFUSE_PUBLIC_KEY=pk-lf-...
LANGFUSE_SECRET_KEY=sk-lf-...
LANGFUSE_BOOTSTRAP_MISSING_PROMPTS=true
LANGFUSE_BOOTSTRAP_FAILURE_POLICY=fail
LANGFUSE_BOOTSTRAP_TIMEOUT_SECONDS=15
```

服务启动时会获取所有显式命名的团队 Prompt。只有目标 label 和 `latest` 都确认该
Prompt 名称不存在时，才使用 `system_prompt` 创建 text Prompt。鉴权失败、超时、
服务端错误、已有 Prompt 缺少目标 label，以及固定版本不存在都不会触发创建。

多实例部署中，普通副本应关闭 bootstrap，只允许一个指定实例或部署 Job 执行，避免
并发创建首个版本。关闭 bootstrap 不影响运行时获取和本地 fallback。

---

## 🔗 API 接口说明

### Session 会话接口

Session 用于在当前租户下组织多个任务，并让这些任务共享会话记忆。

| 方法 | 路径 | 说明 |
|:---|:---|:---|
| `POST` | `/api/sessions` | 创建会话 |
| `GET` | `/api/sessions` | 查询会话列表（`?status=active\|archived&limit=50&offset=0`） |
| `GET` | `/api/sessions/:id` | 获取会话详情 |
| `PATCH` | `/api/sessions/:id` | 更新会话标题或状态 |
| `POST` | `/api/sessions/:id/archive` | 归档会话 |
| `GET` | `/api/sessions/:id/tasks` | 查询会话任务（`?status=&limit=50&offset=0`） |
| `GET` | `/api/sessions/:id/memories` | 查询会话记忆（`?limit=50&offset=0`） |

**创建会话：**

```http
POST /api/sessions
Content-Type: application/json

{
  "id": "session-demo-001",
  "title": "Agent 文件调研"
}
```

`id` 可省略，省略时由服务自动生成。`title` 默认为 `New session`，最多
200 个字符。新建会话的状态为 `active`。

**更新会话：**

```http
PATCH /api/sessions/session-demo-001
Content-Type: application/json

{
  "title": "更新后的调研会话",
  "status": "active"
}
```

创建任务时设置 `session_id`，即可将任务关联到指定会话：

```json
{
  "id": "task-001",
  "session_id": "session-demo-001",
  "mode": "multiagent",
  "team": "software",
  "goal": "查找代码库中所有 TODO 注释",
  "workspace": "./workspace",
  "max_steps": 8,
  "tool_budget": 10
}
```

`mode` 为可选字段，任务级支持 `eino`、`legacy`、`adk`、`step` 和
`multiagent`；省略时使用服务的全局编排模式。研究及 RAG 任务推荐使用
`multiagent`，简单生成或工具任务推荐使用 `eino` 或 `legacy`。

已归档的会话仍可查询，但不能创建新任务。可通过
`PATCH /api/sessions/:id` 并提交 `{"status":"active"}` 重新激活。

### 任务接口

| 方法 | 路径 | 说明 |
|:---|:---|:---|
| `POST` | `/api/tasks` | 创建任务 |
| `POST` | `/api/tasks/:id/run` | 执行一次 Plan-Execute 闭环（`?stream=true` 开启 SSE） |
| `POST` | `/api/tasks/:id/run-all` | 运行至终态，异步（`?stream=true` 同步 SSE 流式输出） |
| `GET` | `/api/tasks/:id` | 获取任务详情 |
| `GET` | `/api/tasks` | 任务列表（`?status=&limit=50&offset=0`） |
| `GET` | `/api/tasks/:id/stream` | SSE 实时事件流 |
| `POST` | `/api/tasks/:id/approve` | 审批高风险动作 |
| `POST` | `/api/tasks/:id/reject` | 拒绝高风险动作 |
| `DELETE` | `/api/tasks/:id/cancel` | 取消运行中的任务 |
| `DELETE` | `/api/tasks/:id` | 删除任务（运行中须先取消） |
| `DELETE` | `/api/tasks?confirm=true` | 管理员：清空所有任务 |

`orchestrator.run_all_timeout_seconds` 限制活跃执行时间，等待人工审批的时间不计入；
显式取消和优雅关闭仍会立即中断处于审批等待状态的任务。

SSE `token` 事件只包含增量 `final_answer` 文本。Planner 的结构化思考、动作名称和
工具参数会被主动过滤；需要审计时仍通过正常执行 Trace 查看允许公开的内容。
Multi-Agent 会先缓冲答案 chunk，待草稿被接受（Reviewed 工作流还需独立验证通过）后
再发布；被拒绝或低置信度的草稿不会进入 SSE。

**创建任务请求体示例：**

```json
{
  "id": "task-001",
  "session_id": "session-demo-001",
  "mode": "multiagent",
  "goal": "查找代码库中所有 TODO 注释",
  "workspace": "./workspace",
  "max_steps": 8,
  "tool_budget": 10
}
```

### 记忆接口

| 方法 | 路径 | 说明 |
|:---|:---|:---|
| `GET` | `/api/memories` | 查询记忆列表（`?limit=50&offset=0&tenant_id=`） |
| `DELETE` | `/api/memories/:id` | 删除指定记忆 |
| `DELETE` | `/api/memories?confirm=true` | 管理员：清空所有记忆 |

### 系统接口

| 方法 | 路径 | 说明 |
|:---|:---|:---|
| `GET` | `/api/teams` | 查询当前租户可用 Team（仅返回安全的路由元数据） |
| `GET` | `/api/metrics` | 本地性能指标，包含 Wiki、按 Team/来源分组的选择与拒绝、持久化审批及 DAG/Legacy 灰度计数 |
| `POST` | `/api/config/reload` | 核心配置和 Team 引用校验通过后事务式热重载；跨配置校验拒绝返回 422 且 revision 不变 |
| `POST` | `/api/prompt/init` | 管理员：幂等初始化 Langfuse 中缺失的 `teams.yaml` Prompt |
| `GET` | `/ping` | 健康检查 → `{"message":"pong"}` |
| `GET` | `/ready` | LLM 与必需 Wiki 就绪检查；依赖异常时返回 503 |

---

## 🔒 安全说明

- **Workspace 边界**：所有文件操作严格限定在声明的 Workspace 路径内，防止目录穿越。
- **高风险审批**：`write_file`、`execute_code` 等高风险工具会挂起任务，等待 `POST /api/tasks/:id/approve` 显式放行。
- **Prompt 注入检测**：外部输入文本在进入 LLM 上下文前，由 `internal/promptguard` 进行扫描。
- **敏感信息脱敏**：`internal/sanitize` 在写入存储前对 Observation 中的敏感信息进行清除。
- **URL 访问白名单**：`http_fetch` 工具屏蔽私有地址和回环地址。
- **API Key 安全**：请勿将 API Key 提交至代码仓库，应通过环境变量或密钥管理服务注入。

---


## 🗺️ 路线图

### ✅ 当前源码已实现

- [x] **Brain 知识库** — LLM 编译 Claim/Evidence 知识库；跨平台安全快照读取、撤回账本及 `brain-compile` CLI
- [x] **持久化审批加密** — AES-GCM v1/v2 载荷加密，支持版本化密钥轮换（`internal/approvalcrypto`）
- [x] **Wiki BM25 绝对置信度下限** — `minDirectoryBM25RelevanceScore = 0.25` 过滤弱匹配；`wiki-eval` 默认对评测数据集采用无答案误召回零容忍门槛
- [x] **Wiki 候选缓存字节预算** — 64 MiB 全局软上限，按任务 LRU 淘汰；新增 `candidate_cache_bytes` / `candidate_cache_evicted_bytes` 指标
- [x] **`apply_patch` TOCTOU 防御** — `os.Root` 限定原子重命名，跨平台（含 Windows）防止工作区逃逸
- [x] **可调整大小信号量状态机** — Waiter 状态机消除 Context 取消时的容量泄漏；`Resize()` 传播热重载配置变更
- [x] **结构化 `TerminationKind`** — 取代 `len(FinalAnswer) > 20` 启发式判断；停机回滚、客户端取消、超时三者精确区分且互不干扰
- [x] **PostgreSQL 连接池上限** — `SetMaxOpenConns(50)` / `SetMaxIdleConns(10)` / `SetConnMaxLifetime(30m)`，热重载拒绝变更
- [x] **DAG 批次并发有界控制** — 每批最多 5 个 Worker；结果顺序保持不变
- [x] **暂停任务扫描优雅停机** — `BackgroundRunner` 接口；扫描退出后才关闭 Store
- [x] **核心文件模块化拆分** — `coordinator.go`、`handler.go`、`engine.go` 拆分为职责单一子文件；规模缩减至 ≤600 / ≤250 / ≤120 行
- [x] **代码评审与测试生成** — `internal/review`（git diff 变更分析）与 `internal/testgen`（LLM 驱动测试脚手架）
- [x] **Windows 交叉编译** — Brain 撤回账本与 snapshot 跨平台抽象；发布矩阵新增 `windows/amd64`
- [x] **Web UI** — 任务管理、Trace 阅读、工作流图、审批操作与统计；Chromium/Firefox/WebKit 回归已建立，更广的设备/可访问性验证待补

### 🔜 待上线

- [ ] **HA 验收与 DAG 全量放量（延后）** — 完成故障与灰度验收后再考虑移除 Legacy 回退；当前默认 `runtime=legacy`、`dag_canary_percent=0`
- [x] **Web UI 三浏览器回归** — Chromium、Firefox、WebKit 各 18 个场景，共 54 项历史通过记录，覆盖异步表单焦点、任务/审批 UI、登录/CSRF、Trace、键盘与 320px/390px 窄屏；[范围及运行说明](tests/console/README.md)
- [ ] **Web UI 扩展验证** — 真实设备/其他浏览器发行版本/缩放、读屏、完整可访问性与性能基线
- [ ] **本地动态插件** — 运行时装载及权限/生命周期管理；配置化远程 MCP 工具发现已实现
- [ ] **更多内置技能** — 数据分析、SQL Agent、图表生成


### Harness 配置改进

`harness-refine` 支持团队配置与技能摘要快照、候选编辑、基线/候选配对评测、
lesson 记录，以及默认关闭的线上灰度。先用不调用模型的提案验证本地流程：

```bash
go run ./cmd/harness-refine propose --teams-yaml teams.yaml --skills-root skills \
  --team software --editor mock --k 1 --out workspace/harness/quickstart
```

完整步骤见 [Harness 使用指南](docs/harness.md)，包括候选配置加载、分阶段评测、
多轮运行、LLM editor、lesson 撤回与当前限制。

### DAG/Legacy 发布评估

分别启动 Legacy 与 DAG 服务，再以相同预算执行同一数据集：

```bash
AI_AGENT_API_KEY='<key>' go run ./cmd/multiagent-eval \
  -legacy-url http://127.0.0.1:8088 \
  -dag-url http://127.0.0.1:8089 \
  -repetitions 3 \
  -input evals/multiagent_runtime.yaml
```

命令输出每个样本的状态、延迟、预算、Verifier 支持结果和 fallback 数量，并应用数据集中的
成功率与 P95 延迟门槛。评估任务使用唯一 ID 创建，工具不会自动删除任务。
重复运行还会报告每一轮都通过的稳定样本数，避免把单次 LLM 成功误判为稳定性结论。
可使用 `-case <精确名称>` 单独复跑失败或新增样本。

确定性外部 RAG 门禁需要先启动仅绑定 loopback 的 fixture，并为两个服务配置
`AI_AGENT_RAG_SEARCH_URL=http://127.0.0.1:18080/search`、
`AI_AGENT_RAG_SEARCH_METHOD=POST` 和 `AI_AGENT_RAG_CONTEXT_MODE=jit`：

```bash
go run ./cmd/rag-eval-stub
go run ./cmd/multiagent-eval \
  -legacy-url http://127.0.0.1:8088 -dag-url http://127.0.0.1:8089 \
  -input evals/multiagent_rag.yaml
```

### software 团队 DAG 小流量 Canary

发布矩阵通过后，可按任务稳定分桶开启 Canary，而不必把整个团队一次性切到 DAG：

```bash
AI_AGENT_MULTIAGENT_TEAM=software
AI_AGENT_MULTIAGENT_RUNTIME=legacy
AI_AGENT_MULTIAGENT_DAG_CANARY_PERCENT=5
```

三个环境变量均由中央 Viper 加载器绑定到 `config.yaml` 的 `multiagent` 配置段；Multi-Agent 代码只在
使用点读取最新的 `config.Get()` 快照，不再直接读取环境变量。等价的文件配置为：

```yaml
multiagent:
  team: software
  runtime: legacy
  dag_canary_percent: 5
```

比例必须是 0–100 的整数。系统按团队名和任务 ID 确定性分桶，并把选中的 runtime 写入任务 Trace，
恢复任务时继续使用原 runtime。百分比灰度期间应保持 `runtime=legacy`；显式设置 `runtime=dag` 仍表示
100% DAG。配置校验拒绝 0–100 以外的比例，重载失败保留原配置快照。
环境变量变更后需要重启进程；文件中的合法 runtime/灰度比例变更可通过配置重载生效。

通过 `GET /api/metrics` 和 OpenTelemetry runtime 延迟直方图对比 DAG/Legacy 的完成率、失败率、
fallback、平均延迟和 P95。回滚时把比例设为 0 并重启；已开始的任务保留持久化 runtime，新任务走
Legacy。systemd 环境示例和操作检查表见 `deploy/systemd/README.md`。
