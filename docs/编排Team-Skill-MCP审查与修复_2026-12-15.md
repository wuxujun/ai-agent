# 编排 / Team / Skill / MCP 审查与修复记录（2026-12-15）

范围：`internal/multiagent`（Coordinator、DAG 调度、Team 配置、Skill 注入）、`internal/mcpclient`、`internal/tools/mcp*.go`、`internal/skills`、`internal/policy`（URL 校验）、`cmd/server/mcp_builder.go`。`.worktrees/` 下的副本未审查。审批、存储、API 层不在本轮范围内。

相关提交：

| 提交 | 内容 |
| --- | --- |
| `a0545e8` | 第一、二批修复（编排、MCP、Skill、Team、已拒绝操作重放、`read_only` 并行声明、多智能体 `allowed-tools`） |
| `8521fbf` | `local-rag-file-search` 声明 `allowed-tools`；三份配置补充 MCP `read_only` 说明。该提交同时带入了此前未提交的 SKILL.md v1.1.0 重写 |
| 回归测试提交 | `mcpclient/regression_test.go`、`tools/mcp_regression_test.go`、`multiagent/regression_fixes_test.go` |
| Critic 否决测试提交 | `multiagent/critic_veto_regression_test.go` |
| `153a6d6` | 第三批：MCP SSE 提前返回、租户开放与 `read_only` 无效配置警告、`teams.yaml` 严格字段警告与 `AI_AGENT_TEAMS_FILE`，及其测试 |
| `f82c0bc` | API 层：多租户时强制 `workspace_root`；校验自定义任务 ID；新增 `api.auth.disallow_client_task_id` |
| `f050d22` | JWT：JWKS 刷新移出验证器锁，并发刷新共享一次请求 |
| `67e4159` | 审批恢复：旧数据中通过 API 取消的任务不再恢复执行已批准的操作 |

## 问题与处理

### 高优先级

| 编号 | 问题 | 处理 | 文件 |
| --- | --- | --- | --- |
| H-1 | **Critic 否决可被绕过。** Reviewed 流程中恢复计划被 Critic 拒绝后，`runResearchPhase` 只设置 `task.Status = Failed`，`Err` 为 nil；上层继续进入 Write/Verify，低置信度时自适应深度还会把状态改回 Running 并再次规划。自适应深度里的 Critic 拒绝只 `break`，`Run` 返回 nil | 拒绝时设置 `result.Err`；上层发现 `task.Status == Failed` 立即返回；自适应深度扩展前检查失败状态；自适应深度中被拒绝时返回 error | `dag_scheduler.go`, `coordinator.go` |
| H-2 | **MCP 会话状态跨租户共享。** 每个 MCP server 只有一个 Client，共享同一个 cookie jar 和会话头 | 移除 cookie jar。启动时对未配置 `allowed_tenants` 的服务器打警告（默认开放行为保持不变，避免单租户部署启动后不可用） | `mcpclient/client.go`, `cmd/server/mcp_builder.go` |
| H-3 | **多智能体路径不执行 Skill 的 `allowed-tools`。** 白名单只在单智能体 planner 中校验 | 把注入 Skill 的 `allowed-tools` 合并为白名单，规划和重规划后校验；受 `skill.enforce_allowed_tools`（默认 true）控制。未声明 `allowed-tools` 的 Skill 不加限制 | `coordinator_skills.go` |
| H-4 | **用户措辞可强制触发 Skill，并可导致任务失败。** 匹配使用子串（`sql` 命中 `nosql`），中文 2 个二字词组即命中；命中 Skill 正文合计超过 64KB 时整个 plan/replan 报错 | 改为按词边界计分（名称完全匹配 100、名称各词都出现 50、描述启发 1），最多注入 3 个，超出 64KB 的跳过不报错；中文二字词组门槛提高到 3。**已选中但读不到的 Skill 仍然 fail closed**（现有测试 `TestCoordinatorInjectsSkillsBeforePlanAndReplan` 的要求） | `coordinator_skills.go` |

### 中优先级

| 编号 | 问题 | 处理 | 文件 |
| --- | --- | --- | --- |
| M-1 | MCP 会话失效（服务端重启、返回 404）后不会重新初始化，之后的调用持续失败直到进程重启 | 有会话时收到 404 返回 `ErrSessionExpired`，重置会话、重新 initialize 并重试一次 | `mcpclient/client.go` |
| M-2 | schema 使用 `oneOf/anyOf/allOf/additionalProperties`，或者没有 `properties` 时，`Execute` 只转发 `properties` 中的参数，参数被静默丢弃 | 识别开放 schema（`mcpSchemaIsOpen`），这种情况下参数原样转发 | `tools/mcp.go` |
| M-3 | SSE 响应用 `io.ReadAll` 读完整个流才解析；服务端保持连接时只能等到超时。`TrimSpace` 会删掉 data 行里有意义的空白 | 读到请求 id 对应的事件就立即返回，跳过通知和服务端请求；data 行只去掉一个前导空格 | `mcpclient/client.go` |
| M-4 | image/audio 的 base64 `data` 直接拼进 Observation，最多 8MB | image/audio 及超过 4KB 的 `data` 改为占位文本 `[<type> content omitted: N bytes]` | `mcpclient/client.go` |
| M-5 | `risk_level: low` 的远程 MCP 工具会被当作只读，自动并行执行并跳过审批 | 新增配置 `read_only`。MCP 工具需同时满足 `risk_level: low` 和 `read_only: true` 才能并行，否则串行。审批仍只由 `risk_level` 决定。配置了 `read_only` 但 `risk_level` 不是 low 时启动打警告 | `config/config.go`, `tools/mcp.go`（`IsParallelSafe`）, `dag_scheduler.go`, `cmd/server/mcp_builder.go` |
| M-6 | 用户拒绝某个操作后，重规划可能再次提出它，最多打扰用户 3 次，重规划次数用完后剩余步骤仍会执行 | 两层防护：重规划后删除已拒绝的高风险步骤（全部被删时重规划失败）；串行执行时遇到已拒绝的高风险操作直接跳过，不再请求审批，并记录 `approval/previously_rejected`，不计入工具步数。**按操作名判断，不区分参数** | `coordinator_skills.go`, `dag_scheduler.go` |
| M-7 | Token 预算截断并行批次时，`trimmed` 与 `batch` 共用底层数组 | 先克隆，再用三下标切片限制容量 | `dag_scheduler.go` |
| M-8 | 环境变量和 `config.yaml` 的 Workflow、Runtime、`DAGCanaryPercent` 覆盖只作用于默认 `ActiveTeam`，显式指定 Team 的任务拿不到 | 抽出 `applyRuntimeTeamOverrides`，在 `teamsConfigForTask` 中对任务实际选中的 Team 生效 | `teams.go`, `agent_dispatch.go` |
| M-9 | `config.yaml` 指定的 team 不在 `teams.yaml` 中时，覆盖逻辑会凭空创建一个全零配置的 Team 并通过校验 | teams.yaml 定义了任何 Team 时不再创建新 Team；没有 teams.yaml 时仍沿用内置 default | `teams.go` |

### 低优先级

| 编号 | 问题 | 处理 | 文件 |
| --- | --- | --- | --- |
| L-1 | frontmatter 的 `allowed-tools: [a, b]` 被解析成 `"[a"` 和 `"b]"` | 支持方括号写法；`[]` 表示显式的空白名单 | `skills/frontmatter.go` |
| L-2 | `mcpRemoteTool.Parameters()` 只做浅拷贝，嵌套 schema 可被调用方修改 | 改为深拷贝 | `tools/mcp.go` |
| L-3 | `teams.yaml` 按相对路径查找，结果取决于启动目录；拼错的字段被静默忽略 | 新增 `AI_AGENT_TEAMS_FILE` 指定路径；额外用 `KnownFields(true)` 严格解析一次，发现未知字段时**只警告不报错** | `teams_cache.go` |
| L-4 | Team overlay 是全局 map，中途 panic 时可能残留 | **不需要修改。** 复核发现 `orchestrator/multiagent.go:49` 已用 `defer refineCleanup()` 清理，审查初稿判断有误 | — |

### 未处理

| 问题 | 说明 |
| --- | --- |
| Skill 资源列表会列出超过 64KB、实际无法读取的文件 | 调用时才报错，影响较小 |
| `NewWithHTTPClient` 跳过 URL 策略校验 | 注释已说明由调用方负责；建议只在测试中使用 |
| 每个 MCP server 的超时默认 15 秒，整次请求共用 | 可在配置中调大 `timeout_seconds` |
| `tests/release_workflow_test.go` 要求 `ci.yml` 中存在 `test` job，实际 job 名为 `unit` / `race` | 与本次修改无关（`ci.yml` 最后修改于 12-13），按用户要求暂不处理；会阻塞 Release 质量门禁 |

## 行为变化

1. **Critic 拒绝后 `Run` 返回 error**，以前返回 nil 并且任务状态为 Failed。依赖 nil 判断成功的调用方需要调整。
2. **MCP 并行需要显式声明 `read_only: true`。** 以前只配了 `risk_level: low` 的服务器现在改为串行。
3. **显式指定的 Team 也会应用运行时覆盖。** 配置中写了不存在的 Team 名会报"未配置"，不再用全零配置运行。
4. **Skill 匹配变严格**，以前靠子串或中文二字词组命中的 Skill 可能不再自动注入。
5. **被拒绝的高风险操作名在同一任务内不会再执行**，即使参数不同。
6. **MCP SSE 读到对应响应就返回**，流中后续的事件不再读取。

## 配置说明

### 让 MCP 工具并行执行

```yaml
mcp:
  servers:
    - name: "github"
      url: "https://mcp.example.com/mcp"
      authorization_env: "GITHUB_MCP_AUTHORIZATION"
      risk_level: "low"   # 不需要审批
      read_only: true     # 声明工具无副作用，允许并行（每批最多 5 个）
      allowed_tenants: ["project_a"]   # 多租户部署建议填写，否则启动时警告
```

两项缺一项就串行执行。只有服务器的工具全部只读时才设置 `read_only: true`，否则有写操作的工具会绕过审批并且并发执行。修改 MCP 配置需要重启。

### 让多智能体执行 Skill 白名单

`skill.enforce_allowed_tools` 默认是 `true`（`config.go:742`），不需要修改。在 `SKILL.md` 的 frontmatter 中声明：

```yaml
allowed-tools: find_files, search_text, read_file, rag_search, rag_fetch, memory_search, memory_get
```

当前 Skill 的声明情况：

| Skill | allowed-tools |
| --- | --- |
| `code-review` | `find_files, search_text, read_file, git_diff`（原有） |
| `local-rag-file-search` | `find_files, search_text, read_file, rag_search, rag_fetch, memory_search, memory_get`（本次新增） |

一次任务命中多个 Skill 时，允许的工具取并集。

### 固定 teams.yaml 路径

```sh
export AI_AGENT_TEAMS_FILE=/opt/ai-agent/teams.yaml
```

不设置时仍按 `teams.yaml`、`../teams.yaml`、`../../teams.yaml` 的顺序查找。

## 回归覆盖

| 测试 | 覆盖 |
| --- | --- |
| `TestCoordinatorCriticRejectedRecoveryPlanStopsWorkflow` | Critic 拒绝恢复计划后 `Run` 返回 error、状态为 Failed、Verifier 未调用、执行器只调用 1 次 |
| `TestCallToolReinitializesAfterSessionExpiry` | 404 后重新 initialize 并重试成功 |
| `TestCallToolOmitsBinaryContent` | image `data` 不写入结果文本 |
| `TestMCPSchemaIsOpen` | 开放 / 封闭 schema 的 5 种情况 |
| `TestMCPParallelRequiresReadOnly` | 只有 low 加 read_only 才能并行；nil 工具不可并行 |
| `TestMCPParametersDeepCopy` | `Parameters()` 返回深拷贝 |
| `TestSkillMatchUsesWordBoundaries` | `sql` 不命中 `nosql`，名称完全匹配得 100 分 |
| `TestDropRejectedStepsRemovesReproposedAction` | 重规划删除已拒绝步骤；只剩被拒绝步骤时报错 |
| `TestSerialBatchSkipsPreviouslyRejectedAction` | 已拒绝的操作被跳过且不再请求审批 |
| `TestEnforceSkillAllowlist` | 白名单内允许、白名单外拒绝、无白名单时不限制 |
| `TestRuntimeOverridesDoNotCreatePhantomTeam` | 覆盖不会创建未配置的 Team |
| `TestReadSSEResponseReturnsBeforeStreamCloses` | 服务端保持连接时，读到对应 id 的事件即返回，跳过进度通知，保留 data 中的空白 |
| `TestReadSSEResponseNoMatch` | 流中没有对应 id 的响应时报错 |
| `TestMCPConfigWarnings` | 未配置 `allowed_tenants` 时警告；`read_only` 配合非 low 风险时警告；已禁用服务器不警告 |
| `TestTeamsUnknownFieldsError` | 拼错的字段被报出，合法配置和空文件不报 |
| `TestTeamsFileEnvOverridesWorkingDirectory` | `AI_AGENT_TEAMS_FILE` 优先于当前目录下的 teams.yaml |

第三批的测试在 `153a6d6` 中一起提交。

## 验证状态

| 检查 | 结果 |
| --- | --- |
| `go build ./...` | 通过（第二批之后） |
| `go test ./internal/...` | 全部通过（第二批之后） |
| `go test -race ./internal/multiagent/ ./internal/mcpclient/ ./internal/tools/` | 通过 |
| 回归测试与 Critic 否决测试 | 通过 |
| 第三批修改 | `go build ./...` 通过；`go test ./internal/mcpclient/ ./internal/multiagent/ ./cmd/server/` 通过 |
| `tests/` 包 | `TestReleaseRequiresSameCommitQualityGate` 失败，原因见"未处理" |

未使用真实 MCP 服务验证，MCP 相关测试均使用进程内模拟服务。

## 第二轮：审批、存储、API 层

范围：`internal/api` 路由与租户中间件、`task_handler.go`、`task_approval_handler.go`、`approval_policy.go`、`orchestrator/approval_bus.go` 与 `engine_approvals.go` 的审批结果处理、`internal/store` 中所有拼接 SQL 的位置。审批恢复/租约、任务恢复与导入、JWT 与控制台会话只做了粗读。

### 已修复

| 编号 | 问题 | 处理 | 文件 |
| --- | --- | --- | --- |
| A-1 | **工作区路径不受租户限制（高）。** `api.auth.require_tenant_workspace_root` 默认 false，未配置 `workspace_root` 的租户可把任务工作区指向任意非敏感目录，包括其他租户的项目目录 | 配置了 2 个及以上租户时，未配置 `workspace_root` 的非管理员租户创建任务返回 403。单租户或无租户配置时行为不变 | `api/task_handler.go` |
| A-2 | **自定义任务 ID 可探测其他租户（低）。** 任务 ID 全局唯一，冲突返回 409，可判断其他租户是否用过某个 ID | 自定义 ID 使用 `validRequestID` 校验格式（最长 128，字母数字和 `-_.:`）。新增 `api.auth.disallow_client_task_id`（环境变量 `AI_AGENT_API_DISALLOW_CLIENT_TASK_ID`，默认 false），开启后非管理员不能自定义 ID | `api/task_handler.go`, `config/config.go` |

**破坏性变更：** 已部署的多租户实例中，未配置 `workspace_root` 的非管理员租户升级后不能再创建任务。升级前需要为每个非管理员租户配置 `workspace_root`。仓库中的三份配置只有一个租户 `project_a`，且已配置，不受影响。`disallow_client_task_id` 默认关闭，因为现有客户端和测试大量使用自定义 ID。

### 检查后确认无问题

| 方面 | 结论 |
| --- | --- |
| SQL 注入 | `internal/store` 中 18 处字符串拼接 SQL 均为代码常量列名/表名/排序表达式与 `$n` 占位符，用户输入全部参数化。`ORDER BY %s` 只取固定字符串或 pgvector 距离表达式 |
| 路由租户隔离 | `/api/tasks/:id/*` 全部经过 `TaskTenantMiddleware`，租户不匹配返回 404。审批、会话、记忆按 ID 访问时在存储层按调用者租户过滤。删除全部任务/记忆、导出、指标、配置重载需要管理员 |
| 审批重复/重放 | 持久化审批使用"仅待审批时更新"的原子操作，重复返回 409，过期返回 410。审批单必须属于 URL 中的任务。Redis 总线校验租户；指定审批 ID 未匹配时不会回退批准同任务的其他审批 |
| 自批 | 开启 `approval_disallow_self` 后，创建者与审批人都必须是已验证的个人身份，actor 来自认证结果，不能从请求体伪造 |
| 审批时修改参数 | 修改后的参数经过 `ValidateToolArguments` 与 `ValidateApprovalPolicy`；经 Redis 转发到其他实例时，执行端 `engine_approvals.go:669` 会再次校验 |
| 跨租户审批 | 需要同时满足：显式开启、`approval_mode: actors`、禁止自批、审批人在名单中 |

### 回归覆盖

| 测试 | 覆盖 |
| --- | --- |
| `TestCreateTaskMultiTenantRequiresWorkspaceRoot` | 2 个租户时，未配置 `workspace_root` 返回 403，已配置返回 201 |
| `TestCreateTaskClientIDValidation` | 格式不合法的 ID 返回 400，合法 ID 返回 201 |
| `TestCreateTaskDisallowClientTaskID` | 开关开启后，非管理员自定义 ID 返回 400，不带 ID 返回 201，管理员自定义 ID 返回 201 |

`cross_tenant_approval_test.go` 与 `self_approval_test.go` 中用于创建任务的租户补充了 `WorkspaceRoot`，以符合新规则。

### 验证状态

`go test -count=1 ./internal/api/` 通过；`go test -count=1 ./internal/config/` 通过。

## 第三轮：认证与恢复

范围：`api/jwt.go`、`api/console_session.go`、`api/middleware.go`（认证中间件）、`api/task_restore.go`、`orchestrator/approval_recovery_lease.go`、`cmd/server/production_hardening.go`。`engine_approvals.go` 的启动恢复扫描，以及存储层的导入/恢复实现（`task_restore*.go`、`sqlite_restore_versions.go`、`task_export*.go`）未逐行审查，只确认了其 SQL 参数化。

### 已修复

| 编号 | 问题 | 处理 | 文件 |
| --- | --- | --- | --- |
| N-2 | **JWKS 刷新阻塞全部 Bearer 认证（可用性）。** `cachedKeys` 在网络请求期间持有锁，JWKS 服务变慢时，所有 JWT 验证排队，最长等待 `jwks_request_timeout_seconds` | 锁内只判断缓存；网络请求在锁外进行。缓存有效的请求立即返回。同时需要新密钥的请求共享一次拉取。共享拉取不受单个请求取消影响，等待者被取消时立即返回。拉取失败保留旧密钥。"每 5 秒最多强制刷新一次"的限制不变 | `api/jwt.go` |

### 低风险注意事项（未修改）

| 编号 | 说明 | 建议 |
| --- | --- | --- |
| N-1 | 控制台退出登录的吊销记录只在当前进程内存中（代码注释已说明）。多实例部署时，被盗 Cookie 在其他实例上仍可使用，直到 8 小时会话到期或上游 token 过期 | 需要时把吊销记录放入 Redis |
| N-3 | 全局 `api.api_key` 认证为 `default` 租户且带管理员权限 | 多租户部署时按超级管理员凭据保管，或不配置，只用各租户自己的 key |

### 检查后确认无问题

| 模块 | 结论 |
| --- | --- |
| JWT | 只接受 RSA 和允许的算法；强制校验签发方、受众、过期时间；密钥至少 2048 位、指数合法、重复 kid 拒绝；无 kid 时仅在 JWKS 只有一把密钥时可用；JWKS 响应最大 1MB、不跟随重定向、有 SSRF 防护；租户字段格式校验 |
| 控制台会话 | Cookie 使用 AES-GCM 加密，HttpOnly、SameSite=Strict，非本机时加 Secure；写操作要求 CSRF token（常量时间比较）与同源；每个请求重新验证 Cookie 中保存的 Bearer token；支持密钥轮换 |
| 认证中间件 | API Key 常量时间比较；`X-API-Key` 不转发给 JWT/introspection；未配置 API Key 时拒绝访问；管理员只由本地租户配置决定；`require_known_tenant` 默认 true |
| 测试身份 | `testPrincipal` 只能通过 `export_test.go` 设置，正式构建无法触发，且配置了 API Key 时不生效 |
| 任务恢复校验 | 需要管理员；URL 参数白名单；数据量 4KB 到 8MB；在独立临时环境中校验，不写入正式存储 |
| 审批恢复租约 | 恢复前抢占任务租约并续期；获取后重新读取任务，租户变化则中止；租约丢失时取消后续执行 |

### 回归覆盖

| 测试 | 覆盖 |
| --- | --- |
| `TestJWKSRefreshDoesNotBlockCachedCallers` | 两个未知 kid 请求只发出 1 次 JWKS 请求；拉取挂起时，使用缓存密钥的请求 2 秒内返回；两个等待者都拿到新密钥 |
| `TestJWKSWaiterCancellation` | 等待者被取消后立即返回 `context.Canceled`，共享拉取照常成功 |

### 验证状态

`go test -count=1 -race ./internal/api/ -run 'JWKS|JWT|Jwt'` 通过，无数据竞争；`go test -count=1 ./internal/api/` 通过。

## 第四轮：审批恢复与导出/导入

范围：`orchestrator/engine_approvals.go`（`RecoverApprovedApproval`、`RecoverRejectedApproval`、`isRecoverableApprovalTask`）、`orchestrator/approval_recovery_dispatch.go`、`api/task_export.go`、`store/task_restore.go`（`decodeJointRestore`、`TaskRestoreSandbox`）、`approvalcrypto` 的 AAD 绑定。

### 已修复

| 编号 | 问题 | 处理 | 文件 |
| --- | --- | --- | --- |
| R-1 | **旧数据中用户主动取消的任务可能恢复执行已批准的操作（低）。** 没有 `TerminationKind` 的旧任务按 `ErrorCode` 判断是否可恢复，`task_canceled` 同时用于 API 取消和进程内部取消。用户通过 API 取消时若审批已批准未执行，重启后该操作可能被执行 | 新增 `legacyUserCancellation()`：旧数据中 `ErrorCode == "task_canceled"` 且错误信息含 "via API" 时不恢复，与新数据的 `user_cancelled` 一致。进程内部取消（"Task was canceled."）、客户端断开、超时仍可恢复。`cmd/server/build.go` 的 `recoverableStartupFailure` 只做候选筛选，最终由 `isRecoverableApprovalTask` 把关，未修改 | `orchestrator/engine_approvals.go` |

### 检查后确认无问题

| 模块 | 结论 |
| --- | --- |
| 已批准审批的恢复 | 校验任务与审批的 ID、租户和可恢复状态；先抢任务租约再抢审批租约并重新读取；过期拒绝；密文与租户/任务/审批 ID/用途绑定（AEAD 附加数据，长度前缀），跨任务或跨租户无法解密；操作名必须与审批请求一致；修改过的参数重新做参数和策略校验；检查预算；用条件更新把审批标为"已消费"，同一审批最多执行一次；执行结果经过注入检测与相关性过滤；租约丢失时不保存、不继续 |
| 恢复分发 | 任务与审批租户不一致时拒绝；分发方式由启动时代码决定，不受任务内容或请求影响；失败不回退到旧路径 |
| 任务导出 | 需要管理员；参数白名单；租户必须已登记；数据量 4KB 到 8MB；按租户读取 |
| 导入校验 | JSON 严格解析且规范化后逐字节一致；schema、SHA-256、包含/排除清单必须匹配；任务租户必须是请求租户；trace 序号连续、记忆属于同一会话、审批格式合法、数量与清单一致；只写入独立的临时 SQLite，不恢复执行；导出数据不含租约、工作区文件和密钥 |

### 回归覆盖

| 测试 | 覆盖 |
| --- | --- |
| `TestLegacyAPICancellationIsNotApprovalRecoverable` | API 取消（含 FinalAnswer 中有 `context canceled`）不恢复；普通取消、客户端断开、超时恢复 |

### 验证状态

`go test -count=1 ./internal/orchestrator/ ./cmd/server/` 通过。

### 尚未审查

沙箱（`policy/containersandbox`）、工具实现（`execute_code`、`write_file`、`http_fetch` 等）、Wiki / Brain 模块。


## 2026-12-20 验证补记

在 main `ba01cb9` 上，相关回归随 `go test ./...` 全量测试和编排、multiagent、API、planner 目标包单次 race **验证通过**。Registry、JSON schema、GenAI schema、ValidateDecision、MCP 动态注册和租户隔离的现有回归测试通过。最新 nightly 仍有 planner 重试测试隔离问题；本轮审查范围和新增风险见 [2026-12-20 深度验收报告](ask接口编译测试验收_2026-12-20.md)。
