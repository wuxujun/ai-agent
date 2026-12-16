# 记忆检索支持 Meilisearch 方案（2026-12-15）

状态：**第一、二阶段已实现，第二阶段待编译与测试确认**（见 15、16 节）。已确认：Docker 部署 Meilisearch 1.12；embedding 使用 Ollama `bge-m3`（1024 维）；拆分为两个索引（默认索引、会话索引）。

## 1. 目标与范围

在现有 `store.vector_search`（`in_process` / `pgvector` / `paradedb`）之外，新增 `meilisearch`：把记忆（`types.Memory`）同步到 Meilisearch，由它完成关键词 + 向量的混合检索。

- 只接管 `QueryMemories` 的排序与召回。任务、trace、审批、会话、记忆的**原始数据仍存放在现有存储**（SQLite / PostgreSQL / Redis / Memory），它们是唯一可信来源。
- Meilisearch 是可重建的二级索引：数据丢失或不一致时，从主存储重建即可。
- 适用于所有主存储类型，不再像 `pgvector` / `paradedb` 那样只支持 PostgreSQL。

不在范围内：外部 RAG（xkt `rag_search`）与 Wiki 检索，它们已有各自的服务端检索。

## 2. 现状

| 项 | 现状 |
| --- | --- |
| 接口 | `Store.SaveMemory`、`Store.QueryMemories(ctx, query, embedding, limit)`；`MemoryManagementStore.ListMemories / DeleteMemory / DeleteAllMemories`；`TaskDeletionStore.DeleteTask / DeleteAllTasks`（会连带删除任务的记忆） |
| 租户/会话隔离 | `store.WithTenantScope`、`store.WithSessionScope` 写入 ctx，各后端在查询时过滤；`default` 租户兼容空 `tenant_id` |
| 时间衰减 | 各后端排序后调用 `memory.ApplyTimeDecay(score, timestamp, now, store.memory_decay_rate)` |
| 向量来源 | `memory.GetEmbedding`：当前经 LiteLLM `agent-embedding`（→ `gemini/gemini-embedding-2-preview`），远程失败时回退为本地确定性向量 |
| 当前部署 | `.env`：PostgreSQL + `vector_search=paradedb`，`pgvector_dimensions=1536` |

## 3. Meilisearch 能力（与本方案相关的部分）

依据 Meilisearch 官方文档：

- **userProvided embedder**：在索引设置的 `embedders` 中声明 `source: "userProvided"` 与必填的 `dimensions`；文档的保留字段 `_vectors.<embedder>` 存放预先计算的向量；`regenerate: false` 表示 Meilisearch 不会覆盖该向量。`_vectors` 中某个 embedder 为空或 null 时，该文档被视为没有向量，在 AI 检索中排在最后 [@4acb51]。
- **查询**：使用 userProvided embedder 时，搜索请求**必须**带 `vector`，并通过 `hybrid.embedder` 指定 embedder；`vector` 可以和 `filter`、`sort` 同时使用 [@4acb51]。
- **混合比例**：`semanticRatio` 为 0 时只做关键词检索，为 1 时只做向量检索，介于两者之间时两种结果合并；默认 0.5 [@55edd8 @3929cb]。
- **其他 embedder 来源**：也支持 openAi、ollama、rest（可对接任意 HTTP 接口，包括 Gemini）等由 Meilisearch 自行生成向量的方式；修改 embedder 的模型、来源、维度等配置可能触发全量重建索引 [@0b806a]。

## 4. 关键设计决策

### 4.1 向量由 ai-agent 生成（userProvided），不让 Meilisearch 调用模型

| 方案 | 优点 | 缺点 |
| --- | --- | --- |
| **userProvided（推荐）** | 查询向量与文档向量出自同一个 `memory.GetEmbedding`，模型与维度一致；embedding 调用仍计入任务预算与观测；Meilisearch 不需要持有模型凭据 | 写入和查询前都要先算向量 |
| rest embedder 指向 LiteLLM | Meilisearch 自动批量生成、缓存向量 | 需要把 LiteLLM 地址和密钥交给 Meilisearch；查询向量与文档向量可能来自不同配置；embedding 成本绕开任务预算；改模型配置会全量重建 |

### 4.2 不把本地兜底向量写入 Meilisearch

`GetEmbedding` 在远程失败时会返回本地确定性向量，其维度与语义都与远程模型不同。写入时**只有维度等于 `meilisearch.dimensions` 的向量**才放进 `_vectors.memory`，否则写 `null`：文档仍可被关键词检索命中，只是不参与向量排序 [@4acb51]。查询时同样：查询向量维度不匹配时退化为纯关键词检索（`semanticRatio: 0`）。

这同时解决了上一节检查中发现的"本地向量与远程向量混存"问题——至少在 Meilisearch 这一路不会混存。

### 4.3 写入采用"主存储成功后同步索引 + 失败入重试队列"

- `SaveMemory`：先写主存储；成功后写 Meilisearch。Meilisearch 写入失败**不影响** `SaveMemory` 的返回，只记入重试队列与指标，避免索引故障拖垮任务流程。
- 删除（`DeleteMemory` / `DeleteAllMemories` / `DeleteTask` / `DeleteAllTasks`）：主存储删除成功后，按 ID 或过滤条件删除索引文档；失败同样入重试队列。**查询时再用主存储校验一次**（见 4.5），保证已删除的记忆不会被返回。
- 重试队列首版放在进程内（有界、带指数退避）；进程重启丢失的部分由启动对账补齐（见 6.3）。

### 4.4 租户隔离由过滤条件保证，并在查询结果上二次校验

- 每个文档带 `tenant_id`、`session_id`、`task_id`，三者设为 `filterableAttributes`。
- 查询时根据 ctx 中的 `tenantScope` / `sessionScope` 生成 `filter`，例如：`(tenant_id = "project_a") AND session_id = "s1"`；`default` 租户对应 `(tenant_id = "default" OR tenant_id = "")`。
- **没有租户范围的查询直接拒绝**（返回错误并回退到主存储），防止因调用方漏传 ctx 而跨租户检索。
- 过滤值一律按 Meilisearch filter 语法转义（双引号与反斜杠），租户 ID 已由 `tenantIDPattern` 限制字符集。
- 返回结果再按 `tenant_id`、`session_id` 校验一遍，不符合的丢弃。

### 4.5 主存储回读，Meilisearch 只提供排序

Meilisearch 返回 `id` 列表与得分后，用主存储按 ID 批量读取完整记忆（`GetMemoriesByIDs`，需新增），以主存储内容为准：

- 已删除但索引未同步的记忆不会返回；
- 不需要把 `embedding_json` 等大字段返回给调用方；
- 时间衰减在回读后统一用 `memory.ApplyTimeDecay` 计算，与其他后端行为一致。

### 4.6 降级

Meilisearch 不可用、超时、返回错误或查询缺少租户范围时，**回退到主存储原有的检索逻辑**（与 ParadeDB 失败时回退的做法一致），并记录 `retrieval_fallback` 指标。

## 5. 索引设计

索引名：`<index_prefix>memories`，例如 `ai_agent_memories`。单一索引，靠过滤条件隔离租户（与现有表结构一致）。

### 5.1 文档结构

```json
{
  "id": "mem-7f3c…",
  "tenant_id": "project_a",
  "session_id": "session-a",
  "task_id": "task-91…",
  "goal": "PBL 历史旅行指南的导师是谁？",
  "key_findings": "…",
  "final_answer": "…",
  "timestamp": 1765850000,
  "_vectors": { "memory": { "embeddings": [0.012, -0.03, …], "regenerate": false } }
}
```

- `id` 使用记忆 ID；若含 Meilisearch 主键不允许的字符，使用其 SHA-256 前 32 位十六进制作为 `id`，原 ID 放在 `memory_id` 字段。
- 不写入 `embedding_json`。
- `final_answer` 与 `key_findings` 按字节上限截断后写入（默认 16 KB），只用于关键词匹配；返回内容以主存储为准。

### 5.2 索引设置

```json
{
  "searchableAttributes": ["goal", "key_findings", "final_answer"],
  "filterableAttributes": ["tenant_id", "session_id", "task_id", "timestamp"],
  "sortableAttributes": ["timestamp"],
  "displayedAttributes": ["id", "memory_id", "tenant_id", "session_id", "task_id", "timestamp"],
  "embedders": {
    "memory": { "source": "userProvided", "dimensions": 1536 }
  }
}
```

`displayedAttributes` 不包含正文与 `_vectors`，搜索结果只返回 ID 与元数据。

### 5.3 查询

```json
{
  "q": "PBL 导师",
  "vector": [0.012, -0.03, …],
  "hybrid": { "embedder": "memory", "semanticRatio": 0.5 },
  "filter": "(tenant_id = \"project_a\") AND session_id = \"session-a\"",
  "limit": 20,
  "showRankingScore": true
}
```

- 请求 `limit × candidate_multiplier` 条候选（默认 4 倍，上限 `memory_candidate_limit`），回读主存储并做时间衰减后取前 `limit` 条。
- `q` 为空时只用向量；向量缺失或维度不符时去掉 `vector` 与 `hybrid`，只做关键词检索。

## 6. 运维

### 6.1 启动时

1. 校验配置：`url` 必填；`dimensions` 必须大于 0；非回环地址要求 `https`；API Key 只从环境变量读取。
2. 创建索引（若不存在）并比对设置；设置不一致时：
   - `filterableAttributes`、`searchableAttributes` 等不影响向量的设置直接更新；
   - `embedders.memory.dimensions` 不一致时**不自动修改**（会触发全量重建），记录错误并让该后端进入降级状态，需运维执行重建（6.2）。
3. 失败不阻止服务启动（除非 `meilisearch.required: true`），检索走降级路径。

### 6.2 重建索引

新增命令 `go run ./cmd/memory-reindex`：

- 从主存储分页读取全部记忆，重新计算或复用 `embedding_json` 中维度正确的向量，批量写入一个新索引 `<prefix>memories_<时间戳>`；
- 完成后用 Meilisearch 的索引交换（swap）把新索引切换为正式索引，再删除旧索引，切换过程中检索不中断；
- 支持 `--tenant` 只重建某个租户、`--dry-run` 只统计。

### 6.3 一致性对账

后台每 `reconcile_interval`（默认 1 小时）对比主存储与索引的记忆数量（按租户），差异超过阈值时补写缺失文档、删除多余文档。重启后首次对账也会补上进程内重试队列丢失的写入。

### 6.4 异步任务

Meilisearch 的写入与删除是异步任务。写入路径不等待任务完成；对账与重建等待任务完成并检查失败状态。

## 7. 配置

```yaml
store:
  vector_search: "meilisearch"      # 新增取值；其余取值不变
  meilisearch:
    url: "http://127.0.0.1:7700"
    api_key_env: "AI_AGENT_MEILISEARCH_API_KEY"   # 只用环境变量传入
    index_prefix: "ai_agent_"
    embedder: "memory"
    dimensions: 1536                 # 必须与 embedding 实际输出维度一致
    semantic_ratio: 0.5
    candidate_multiplier: 4
    request_timeout_seconds: 3
    max_text_bytes: 16384
    required: false                  # true 时索引不可用则启动失败
    reconcile_interval_seconds: 3600
    allow_private_network: true      # 本机部署需要；生产按实际网络设置
```

环境变量：`AI_AGENT_STORE_VECTOR_SEARCH=meilisearch`、`AI_AGENT_MEILISEARCH_API_KEY`（建议使用只能访问 `ai_agent_*` 索引的专用 Key，而不是 master key）。

## 8. 代码落点

| 文件 | 内容 |
| --- | --- |
| `internal/store/meilisearch/client.go` | 精简 HTTP 客户端：索引设置、文档批量写入/删除、按过滤条件删除、搜索、任务状态查询、索引交换；使用 `policy.ConfiguredHTTPClient` |
| `internal/store/meilisearch/index.go` | `MemoryIndex`：文档映射、过滤条件生成与转义、维度检查、结果校验 |
| `internal/store/meilisearch_store.go` | `meiliMemoryStore` 装饰器：包装任意 `Store`，重写 `SaveMemory`、`QueryMemories`、删除类方法；其余方法透传；重试队列与降级 |
| `internal/store/store.go` | 新增可选接口 `MemoryByIDReader { GetMemoriesByIDs(ctx, ids) }`；`Open` 根据 `vector_search` 决定是否套装饰器 |
| `internal/store/{sqlite,postgres,redis,memory}.go` | 实现 `GetMemoriesByIDs`（带租户范围过滤） |
| `internal/config/config.go` | `MeilisearchConfig`、默认值、环境变量绑定、校验；`vector_search` 允许 `meilisearch` |
| `cmd/memory-reindex/main.go` | 重建命令 |
| `internal/metrics` | `memory_index_write_total{result}`、`memory_index_query_seconds`、`memory_index_fallback_total{reason}`、`memory_index_drift` |

装饰器保留主存储的所有可选接口（`TaskSummaryStore`、`SessionStore`、`DurableApprovalStore` 等），通过内嵌主存储实现透传；需要逐一确认类型断言（如 `h.store.(*store.SQLiteStore)` 这类具体类型判断）在包装后仍然成立，必要时提供 `Unwrap()`。

## 9. 与现有向量后端的关系

| 后端 | 适用主存储 | 关键词 | 向量 | 说明 |
| --- | --- | --- | --- | --- |
| `in_process` | 全部 | 简单匹配 | Go 内计算 | 默认 |
| `pgvector` | PostgreSQL | — | pgvector | |
| `paradedb` | PostgreSQL | BM25 | pgvector，RRF 融合 | 当前部署使用 |
| `meilisearch` | 全部 | Meilisearch 全文（支持中文分词、拼写容错） | userProvided 向量，混合排序 | 本方案 |

迁移路径：保持 PostgreSQL 为主存储，执行一次重建后把 `vector_search` 从 `paradedb` 改为 `meilisearch`；回退只需改回配置，无需迁移数据。

## 10. 测试计划

| 测试 | 验证 |
| --- | --- |
| 过滤条件 | 租户、会话、`default` 兼容空租户；含引号、反斜杠的值被正确转义 |
| 无租户范围 | 查询被拒绝并回退主存储 |
| 跨租户 | 伪造 Meilisearch 返回其他租户 ID 时被二次校验丢弃 |
| 维度 | 本地兜底向量写入为 `null`；查询向量维度不符时只做关键词检索 |
| 回读 | 索引命中但主存储已删除的记忆不返回 |
| 降级 | Meilisearch 超时、5xx、不可达时回退主存储并计数 |
| 写入失败 | `SaveMemory` 仍成功，文档进入重试队列，恢复后补写 |
| 删除 | 删除记忆、删除任务、清空租户时同步删除索引文档 |
| 启动 | 维度不一致时进入降级，不自动重建；`required: true` 时启动失败 |
| 重建 | 新索引写入完成后交换，过程中检索可用 |
| 装饰器透传 | 包装后 `TaskSummaryStore`、`SessionStore`、`DurableApprovalStore` 等接口仍可用 |
| 集成（可选） | `AI_AGENT_RUN_EXTERNAL_INTEGRATION=true` 时连接真实 Meilisearch 跑端到端 |

单元测试使用 `httptest` 模拟 Meilisearch HTTP 接口，不依赖真实服务。

## 11. 分阶段实施

| 阶段 | 内容 |
| --- | --- |
| P1 | 客户端、索引设置、装饰器（写入/查询/删除/降级）、`GetMemoriesByIDs`、配置、单元测试 |
| P2 | 重建命令（索引交换）、对账、指标 |
| P3 | 可选：把 ask 的会话历史源和 JIT `memory_search` 的候选数量、`semantic_ratio` 做成可按请求调整 |

## 12. 部署确认后的调整（Meilisearch 1.12 + Ollama bge-m3 + 双索引）

### 12.1 Meilisearch 1.12 需要开启实验特性

向量检索在 1.13 才转为稳定并默认开启；1.13 起 `/experimental-features` 不再接受 `vectorStore` [@f46fd7]。因此在 **1.12** 上必须先开启：

```bash
curl -X PATCH "$MEILI_URL/experimental-features" \
  -H "Authorization: Bearer $AI_AGENT_MEILISEARCH_API_KEY" -H 'Content-Type: application/json' \
  --data-binary '{"vectorStore": true}'
```

实现上：

- 启动时读取 `GET /version`，版本低于 1.13 时检查 `GET /experimental-features` 中 `vectorStore` 是否为 `true`；为 `false` 时记录错误并进入"仅关键词检索"降级（不自动修改实验开关，避免改动共享实例）。
- 升级到 1.13 及以上后该检查自动跳过，无需改配置。
- 实验特性的接口在版本间可能变化，建议尽早升级到 1.13+。

1.12 已支持本方案用到的其他能力：userProvided embedder 与混合检索（1.6+）、`_vectors` 的 `regenerate` 字段（1.9+）[@773a1d @1c4574]、联合检索 `/multi-search` 的 `federation`（1.10+）[@0caa71]。

Docker 示例：

```yaml
services:
  meilisearch:
    image: getmeili/meilisearch:v1.12
    environment:
      MEILI_MASTER_KEY: ${MEILI_MASTER_KEY}
      MEILI_ENV: production
      MEILI_NO_ANALYTICS: "true"
    ports: ["127.0.0.1:7700:7700"]
    volumes: ["./data/meili:/meili_data"]
```

`MEILI_MASTER_KEY` 只用于创建 ai-agent 专用 Key（权限限定为 `ai_agent_*` 索引的 `search`、`documents.*`、`indexes.*`、`settings.*`、`tasks.get`），ai-agent 只持有专用 Key。

### 12.2 embedding 改用 Ollama bge-m3（1024 维）

`bge-m3` 输出 1024 维稠密向量 [@3fa777 @b20f59]。

项目现有 Ollama 调用（`internal/memory/embed.go` 的 `getOllamaEmbedding`）：请求 `POST <base_url>`（自动补 `/embeddings`），请求体 `{"model":..., "prompt":...}`，读取响应的 `embedding` 字段；模型取 `embedding.model`；本机地址时先探测 Ollama 是否运行、模型是否已拉取；Ollama 不需要 API Key。

配置：

```yaml
llm:
  scenes:
    embedding:
      provider: "ollama"
      base_url: "http://127.0.0.1:11434/api/embeddings"
embedding:
  model: "bge-m3"
store:
  pgvector_dimensions: 1024       # 若仍保留 pgvector/paradedb
  meilisearch:
    dimensions: 1024
```

`.env` 中 `AI_AGENT_EMBEDDING_MODEL=agent-embedding` 会覆盖 `embedding.model`，需要改为 `bge-m3`，`AI_AGENT_STORE_PGVECTOR_DIMENSIONS=1536` 改为 `1024`。

注意：

- **已有记忆需要重建向量**：当前库中的向量来自 `agent-embedding`（Gemini），与 bge-m3 不在同一向量空间，维度也不同。切换后需用 `cmd/memory-reindex --reembed` 用 bge-m3 重新计算并写入主存储与 Meilisearch；未重建前，旧向量在 Meilisearch 中写为 `null`，只参与关键词检索。
- **探测只针对本机**：`ProbeOllama` 只在地址含 `localhost` / `127.0.0.1` 时执行。Ollama 在 Docker 中且用服务名访问时不会探测，失败时直接回退本地向量；建议同时把 Ollama 端口映射到本机回环地址。
- **embedding 不再经 LiteLLM**，因此 LiteLLM 上的 `agent-embedding` 别名不再使用；规划器等其他场景不受影响。
- Meilisearch 使用 userProvided，**不直接调用 Ollama**；1.13 起 Ollama 地址格式的变化（必须以 `/api/embed` 或 `/api/embeddings` 结尾）[@f46fd7] 与本方案无关。

### 12.3 两个索引：默认索引与会话索引

| 索引 | 名称 | 内容 | 用途 |
| --- | --- | --- | --- |
| 默认索引 | `ai_agent_memories` | `session_id` 为空的记忆（不属于会话的任务产生的记忆） | 租户级知识，跨会话检索 |
| 会话索引 | `ai_agent_session_memories` | `session_id` 非空的记忆 | 会话上下文检索 |

两个索引的设置相同（5.2 节），`embedders.memory.dimensions` 都为 1024。

**写入路由**：`SaveMemory` 按 `session_id` 是否为空写入对应索引。同一记忆 ID 只会出现在一个索引中；记忆的 `session_id` 变化时（目前不会发生）先从旧索引删除。

**查询路由**（与 ask 的会话历史两层检索对应）：

| ctx 范围 | 查询方式 |
| --- | --- |
| 租户 + 会话 | 只查会话索引，`filter: tenant_id = … AND session_id = …` |
| 仅租户（含 ask 的同租户层、JIT `memory_search`） | 用 `/multi-search` 的 `federation` 同时查两个索引并按排序分数合并 [@0caa71]；两个查询都带 `tenant_id` 过滤 |

联合检索中两个索引都使用 hybrid 查询，返回结果带 `_federation.indexUid`，用于在 `Evidence.Source` 中区分 `history:tenant`（默认索引）与 `history:session`（会话索引）。

**删除路由**：

| 操作 | 处理 |
| --- | --- |
| `DeleteMemory(id)` | 两个索引都按 ID 删除（未知所在索引时） |
| `DeleteTask(id)` | 两个索引都按 `task_id = …` 过滤删除 |
| `DeleteAllMemories(tenant)` | 两个索引都按 `tenant_id = …` 过滤删除 |
| 会话归档 | 不删除；如需清理，可按 `session_id` 过滤删除会话索引 |

**重建与对账**：两个索引各自重建（各自生成带时间戳的新索引再交换）、各自对账；`memory-reindex --index default|session|all`。

配置：

```yaml
store:
  meilisearch:
    indexes:
      default: "ai_agent_memories"
      session: "ai_agent_session_memories"
```

### 12.4 对第 8 节代码落点的补充

| 文件 | 补充 |
| --- | --- |
| `internal/store/meilisearch/client.go` | `GetVersion`、`GetExperimentalFeatures`、`MultiSearch`（federation） |
| `internal/store/meilisearch/index.go` | `routeIndex(mem)`；按范围选择单索引查询或联合查询；联合结果按 `_federation.indexUid` 标注来源 |
| `cmd/memory-reindex` | `--index`、`--reembed`（用当前 embedding 配置重新计算向量并回写主存储） |

### 12.5 测试补充

| 测试 | 验证 |
| --- | --- |
| 版本检查 | 1.12 且 `vectorStore=false` 时降级为关键词检索；1.13+ 跳过检查 |
| 写入路由 | 有 `session_id` 写会话索引，无则写默认索引 |
| 查询路由 | 有会话范围只查会话索引；仅租户时发出包含两个查询的联合请求，且两个查询都带租户过滤 |
| 删除 | 按 ID、任务、租户删除时两个索引都发出删除请求 |
| 维度 | 非 1024 维向量（含本地兜底向量、旧 Gemini 向量）写为 `null` |

## 13. 已确认：Ollama 本机部署、降级保留 PostgreSQL + ParadeDB

### 13.1 Ollama

ai-agent 通过 `http://127.0.0.1:11434/api/embeddings` 访问本机 Ollama。地址含 `127.0.0.1`，`ProbeOllama` 会在每次调用前检查服务是否运行、`bge-m3` 是否已拉取，失败时日志会给出明确原因（随后回退本地向量，按 4.2 节不写入 Meilisearch 向量）。

部署前执行：

```bash
ollama pull bge-m3
curl -s http://127.0.0.1:11434/api/embeddings -d '{"model":"bge-m3","prompt":"测试"}' \
  | python3 -c 'import json,sys; print(len(json.load(sys.stdin)["embedding"]))'   # 应输出 1024
```

### 13.2 降级路径：PostgreSQL + ParadeDB

主存储保持 PostgreSQL。新增配置项 `store.meilisearch.fallback_vector_search`，取值为现有的 `in_process` / `pgvector` / `paradedb`，此处设为 `paradedb`：

- `store.vector_search: meilisearch` 时，装饰器包装 PostgreSQL 存储；`QueryMemories` 先查 Meilisearch，失败或降级时调用 PostgreSQL 的 `QueryMemories`，后者按 `fallback_vector_search` 走 ParadeDB（BM25 + pgvector，RRF 融合）。
- `SaveMemory` 先由 PostgreSQL 写入（含 `embedding_vector`，供 ParadeDB 使用），再同步 Meilisearch。两路使用同一个 bge-m3 向量。
- PostgreSQL 内部判断检索方式时读取的是 `store.vector_search`；改为读取"有效 PostgreSQL 检索方式"：`vector_search` 为 `meilisearch` 时取 `fallback_vector_search`，否则取 `vector_search`。涉及 `usePostgresPGVector`、`usePostgresParadeDB` 等函数。
- `pgvector_dimensions` 改为 1024，与 `meilisearch.dimensions` 一致；启动时两者不一致则报错。

**pgvector 维度迁移**：现有 `embedding_vector` 为 1536 维（Gemini），HNSW 表达式索引按 1536 建立。切换到 1024 后：

1. `ensurePGVector` 会按新维度重建表达式索引；旧的 1536 维向量不参与 1024 维索引查询（维度过滤），ParadeDB 的 BM25 分支仍可召回这些记忆。
2. 执行 `memory-reindex --reembed`，用 bge-m3 重新计算所有记忆的向量，同时回写 PostgreSQL（`embedding_json`、`embedding_vector`）并写入两个 Meilisearch 索引。
3. 重建完成前，Meilisearch 与 ParadeDB 的向量检索都只覆盖新写入的记忆；关键词检索覆盖全部记忆。

### 13.3 完整配置

`config.yaml`：

```yaml
llm:
  scenes:
    embedding:
      provider: "ollama"
      base_url: "http://127.0.0.1:11434/api/embeddings"

embedding:
  model: "bge-m3"

store:
  type: "postgres"
  vector_search: "meilisearch"
  pgvector_dimensions: 1024
  meilisearch:
    url: "http://127.0.0.1:7700"
    api_key_env: "AI_AGENT_MEILISEARCH_API_KEY"
    indexes:
      default: "ai_agent_memories"
      session: "ai_agent_session_memories"
    embedder: "memory"
    dimensions: 1024
    semantic_ratio: 0.5
    candidate_multiplier: 4
    request_timeout_seconds: 3
    max_text_bytes: 16384
    fallback_vector_search: "paradedb"
    required: false
    reconcile_interval_seconds: 3600
    allow_private_network: true
```

`.env` 需要修改的项：

```bash
AI_AGENT_STORE_VECTOR_SEARCH=meilisearch         # 原 paradedb
AI_AGENT_STORE_PGVECTOR_DIMENSIONS=1024          # 原 1536
AI_AGENT_EMBEDDING_MODEL=bge-m3                  # 原 agent-embedding
AI_AGENT_MEILISEARCH_API_KEY=<ai-agent 专用 key>  # 新增
```

`.env` 中的值会覆盖 `config.yaml`，以上几项必须在 `.env` 中同步修改。

### 13.4 上线顺序

1. 启动 Meilisearch 1.12，开启 `vectorStore` 实验特性，创建专用 Key。
2. `ollama pull bge-m3`，确认输出 1024 维。
3. 修改 `config.yaml` 与 `.env`，暂时保持 `AI_AGENT_STORE_VECTOR_SEARCH=paradedb`。
4. 执行 `memory-reindex --reembed --index all`：重算 PostgreSQL 中的向量，并建立两个 Meilisearch 索引。
5. 改为 `AI_AGENT_STORE_VECTOR_SEARCH=meilisearch`，重启服务。
6. 观察 `memory_index_fallback_total` 与 `memory_index_drift` 指标。回退时把 `vector_search` 改回 `paradedb` 即可，数据无需迁移。

### 13.5 测试补充

| 测试 | 验证 |
| --- | --- |
| 降级到 ParadeDB | Meilisearch 不可用时调用 PostgreSQL `QueryMemories`，且走 ParadeDB 分支 |
| 有效检索方式 | `vector_search=meilisearch` 时，PostgreSQL 的 pgvector 写入与 ParadeDB 查询仍然启用 |
| 维度一致性 | `pgvector_dimensions` 与 `meilisearch.dimensions` 不一致时启动失败 |

## 14. 待确认

1. 现有记忆数量，用于评估 `--reembed` 重建时间（bge-m3 在本机运行，速度取决于硬件）。

## 15. 第一阶段实现说明

### 15.1 文件

| 文件 | 内容 |
| --- | --- |
| `internal/meili/index.go` | Meilisearch HTTP 客户端与索引逻辑：版本与 `vectorStore` 检查、两个索引的设置、按 `session_id` 路由写入、会话范围只查会话索引、仅租户范围用 `/multi-search` 联合查询两个索引、过滤条件转义、结果二次租户校验、按 ID / 任务 / 租户删除、主键规范化 |
| `internal/meili/adapter.go` | 把 `meili.Index` 适配为 `store.SecondaryMemoryIndex` |
| `internal/store/secondary_index.go` | `SecondaryMemoryIndex` 接口；`querySecondaryIndex`（要求租户范围，候选回读 PostgreSQL，时间衰减）；`getMemoriesByIDs`（按 ID 回读并再次过滤租户与会话）；异步同步队列（有界、最多 5 次指数退避重试）；对外的 `SaveMemory` / `DeleteMemory` / `DeleteAllMemories` / `DeleteTask` / `DeleteAllTasks` 在主写入成功后调度索引同步 |
| `internal/store/postgres.go` | 原有实现改名为 `*Primary`；`QueryMemories` 优先查二级索引，失败时记录降级指标并继续走原有 PostgreSQL 排序；`usePostgresPGVector` / `usePostgresParadeDB` 改用 `EffectivePostgresVectorSearch()`；`Close` 停止同步队列 |
| `internal/config/config.go` | `MeilisearchConfig`、默认值、`EffectivePostgresVectorSearch()`；`vector_search: meilisearch` 的校验（要求 postgres、url、dimensions，回退方式合法，`pgvector_dimensions` 与 `dimensions` 一致） |
| `cmd/server/meili_builder.go` | 启动时创建并初始化索引，挂到 PostgreSQL 存储；`required: false` 时初始化失败只告警，后续请求按 30 秒间隔重试初始化 |
| `cmd/server/main.go` | 创建存储后调用 `configureMemoryIndex` |

### 15.2 与方案的差异

- **只支持 PostgreSQL 主存储**（与确认的降级方式一致），没有做通用装饰器，因此 `*store.PostgresStore` 的类型断言（指标、导出等）不受影响。
- **不在启动时修改已有 embedder**：维度不一致时关闭向量检索（只做关键词），需执行重建。
- **索引初始化失败不阻止写入路径**：同步队列中的操作会在索引恢复后重试；超过重试次数的操作由后续重建修复。
- **对账（6.3 节）与 `memory-reindex` 命令（6.2 节）属于第二阶段**，尚未实现。

### 15.3 配置

```yaml
store:
  type: "postgres"
  vector_search: "meilisearch"
  pgvector_dimensions: 1024
  meilisearch:
    url: "http://127.0.0.1:7700"
    api_key_env: "AI_AGENT_MEILISEARCH_API_KEY"
    default_index: "ai_agent_memories"
    session_index: "ai_agent_session_memories"
    embedder: "memory"
    dimensions: 1024
    semantic_ratio: 0.5
    candidate_multiplier: 4
    request_timeout_seconds: 3
    max_text_bytes: 16384
    fallback_vector_search: "paradedb"
    required: false
    allow_private_network: true
```

### 15.4 测试

| 文件 | 覆盖 |
| --- | --- |
| `internal/meili/index_test.go` | 1.12 未开启 `vectorStore` 时关闭向量且不配置 embedder；1.12 开启后启用；1.13+ 跳过实验特性检查；已有 embedder 维度不一致时关闭向量；按会话路由写入；维度不符的向量写为 `null`；会话范围只查会话索引且过滤条件正确；仅租户范围联合查询两个索引；无租户范围拒绝查询；其他租户的命中被丢弃；过滤值转义；删除任务时两个索引都删除；主键规范化 |
| `internal/store/secondary_index_test.go` | 无租户范围拒绝使用索引；索引错误向上返回以触发 PostgreSQL 降级 |
| `internal/config/meilisearch_config_test.go` | `EffectivePostgresVectorSearch` |

## 16. 第二阶段：重建命令 `memory-reindex`

### 16.1 用法

```bash
# 只统计，不修改
go run ./cmd/memory-reindex --dry-run
# 切换到 bge-m3 后：用当前 embedding 配置重算所有向量，回写 PostgreSQL，并重建两个索引
go run ./cmd/memory-reindex --reembed --index all
# 只重建会话索引（不重算向量）
go run ./cmd/memory-reindex --index session
# 对比 PostgreSQL 与两个索引的文档数（不一致时退出码为 3）
go run ./cmd/memory-reindex check
```

命令读取与服务相同的 `config.yaml` 与 `.env`，要求 `store.type: postgres`，并配置 `store.meilisearch.url` 与 `dimensions`；`store.vector_search` 不必是 `meilisearch`，因此可以在切换前（仍为 `paradedb`）执行。

### 16.2 流程

1. 检查 Meilisearch 是否支持向量检索（1.12 需已开启 `vectorStore`），否则直接失败。
2. 为要重建的索引创建临时索引 `<索引名>_<UTC 时间戳>` 并写入设置。
3. 按 ID 分页扫描 PostgreSQL 的全部记忆：
   - `--reembed`：用 `memory.EmbeddingText`（与新记忆生成向量时的文本一致）重新计算向量；**维度不等于 `dimensions` 时立即中止**（`GetEmbedding` 在 Ollama 不可用时会悄悄返回本地向量，这里不允许写入）；通过后回写 PostgreSQL 的 `embedding_json` 与 `embedding_vector`。
   - 按 `session_id` 写入对应的临时索引。
4. 全部写入完成后调用 `/swap-indexes` 交换临时索引与正式索引，再删除交换后的旧数据。
5. 任一步失败时删除临时索引，**正式索引保持不变**。注意：`--reembed` 中途失败时，已处理的记忆在 PostgreSQL 中已经是新向量，可直接重新执行命令。

### 16.3 新增文件

| 文件 | 内容 |
| --- | --- |
| `cmd/memory-reindex/main.go` | 命令入口：`--index`、`--reembed`、`--page-size`、`--dry-run`、`check` |
| `internal/meili/reindex.go` | `Rebuilder`（临时索引、批量写入、交换、清理）、`WaitTask`、`DocumentCount` |
| `internal/store/memory_reindex.go` | `ScanMemories`（按 ID 分页）、`UpdateMemoryEmbedding`（同步 pgvector）、`CountMemoriesByTenant` |
| `internal/memory/memory.go` | 抽出 `EmbeddingText`，`CreateMemoryFromTask` 与重建共用 |
| `internal/meili/reindex_test.go` | 写入临时索引而非正式索引、交换与清理、只重建会话索引、1.12 未开启向量时提前失败 |

### 16.4 未实现

- 服务内的定时对账（6.3 节）：用 `memory-reindex check` 加外部定时任务替代；差异需要修复时执行一次重建。
- 按租户重建（`--tenant`）。
