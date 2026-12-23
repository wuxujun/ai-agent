# multiagent P0 优化验收（2026-12-20）

## P0-1：恢复策略阻断可观测性

- `internal/multiagent/team_snapshot.go`：保留已有 `ErrTeamRetired`，新增 `ErrTeamConfigChanged`。`enforceTeamConfigResumePolicy` 在 `require_match` 阻断时通过 `%w` 包装哨兵，保留原有错误文案和配置摘要信息。`enforceTeamLifecycleResumePolicy` 已支持 `errors.Is(err, ErrTeamRetired)`，无需修改。
- `internal/multiagent/coordinator.go`：`Coordinator.Run` 使用 `errors.Is` 识别两种预期阻断，记录指标，并同步调用可选的 `ResumeBlockedCallback(taskID, reason)`。reason 为 `team_retired` 或 `team_config_changed`。调用方仍收到 `nil`，任务仍为 `Partial`，原有 `Unresolved`、trace、StepCount、Team 及 TeamConfigDigest 的写入行为保持一致。
- `internal/metrics/metrics.go`：新增 `Collector.ObserveMultiAgentResumeBlocked(reason string)`，每次命中策略闸门计数一次。OpenTelemetry counter 为 `agent.multiagent.resume.blocked`，使用 `reason` 属性区分两类阻断。未知 reason 不计数，避免高基数标签。原有配置变更 blocked/migrated 统计继续生效。

`GET /api/metrics` 的 Snapshot 增加以下累计计数，可直接用于监控。

| JSON 字段 | 含义 |
|---|---|
| `multiagent_resume_blocks` | 恢复闸门阻断总次数 |
| `multiagent_resume_team_retired_blocks` | Team 退役阻断次数 |
| `multiagent_resume_team_config_changed_blocks` | `require_match` 配置变更阻断次数 |

## P0-2：预算回退原因完整性

`internal/multiagent/teams.go` 的 `applyReviewedBudgetGate` 独立检查两个原有预算条件，收集各自的 reason 后以 `;` 拼接。单独触发时沿用原文案，例如 `budget_fallback:llm_calls:complexity:high`。同时触发时结果为 `budget_fallback:llm_calls:complexity:high;budget_fallback:tokens:complexity:high`。Effective 仍回退到 Research。现有 `multiAgentRouteCategory` 使用 `strings.Contains(reason, "budget_fallback:")`，组合 reason 可正常归类为一次预算回退。

## 实际代码与提示词的差异

- 两个恢复闸门原本已经返回非 nil error，由 `Coordinator.Run` 转为 nil。退役闸门已有哨兵，因此仅为配置变更补充哨兵，并在调用处增加显式识别和观测。
- 双预算问题实际源于 LLM calls 分支的提前返回，导致 tokens 条件未执行。本次移除提前返回并保留两个原始路由原因片段。原有单项 reason 的后缀是路由理由（如 `complexity:high`），本次继续使用该格式。
- 参考 `EventCallback` 和 `TokenCallback` 采用带 taskID 的可选回调，避免在共享 Coordinator 上增加可变的最近一次阻断原因字段。

## 测试与验收结果

- `internal/multiagent/team_snapshot_test.go`：强化配置变更哨兵断言，新增两类阻断的 Run、回调、计数、状态及快照断言；已有 `team_lifecycle_test.go` 覆盖退役哨兵及 active/draining 放行。
- `internal/multiagent/workflow_routing_test.go`：新增双预算同时触发用例，精确断言组合 reason 和 Effective；既有单预算用例覆盖原格式。
- `internal/metrics/metrics_test.go`：验证按原因累计计数、未知 reason 忽略、与旧指标独立、组合 reason 的既有分类兼容性。

| 验证命令 | 结果 |
|---|---|
| `go build ./...` | 通过（退出码 0，Go 模块 stat cache 写入权限提示未影响构建） |
| `go test ./internal/multiagent/... ./internal/orchestrator/... ./internal/metrics` | 全部通过 |
| `go test ./...` | 全部通过 |
| `go test -race ./internal/multiagent/... ./internal/orchestrator/... ./internal/metrics` | 全部通过（未发现数据竞争） |
| `git diff --check` | 通过 |

验证环境为 Go 1.26.12（darwin/amd64）。本次范围为 P0-1、P0-2，P1、P2 及已确认不构成风险的条目未纳入实施。
