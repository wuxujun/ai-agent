# ai-agent 项目 · multiagent 模式 P0 优化实施提示词

> 使用方式：把下面「提示词正文」整段交给 Claude Code / Kiro 等编码助手执行。
> 范围：仅 P0 两项（可观测性修复，风险低），不包含 P1/P1-2（需要先确认产品预期，见
> `docs/multiagent优化方案_2026-12-20.md` 第3节）。

---

## 提示词正文

你正在协助优化 Go 项目 ai-agent（模块路径 `github.com/wuxujun/ai-agent`，本地路径
`/Users/xujunwu/Documents/IDEAProject/ai-agent`）中 `AI_AGENT_ORCHESTRATOR_MODE=multiagent`
模式下 `internal/multiagent/` 包的两处可观测性问题。背景分析见
`docs/multiagent模式完整数据流分析_2026-12-20.md`（第8、12节）与
`docs/multiagent优化方案_2026-12-20.md`（P0-1、P0-2）。请先读这两份文档的相关章节，
再开始改动。

### 任务一：断点恢复策略闸门的静默失败改为可区分信号

**问题**：`internal/multiagent/team_snapshot.go` 里的 `enforceTeamLifecycleResumePolicy`
（Team 退役拦截）和 `enforceTeamConfigResumePolicy`（`require_match` 策略下的配置变更拦截），
命中阻断条件时都是「设置 `task.Status=Partial`、写 `task.Unresolved`、`log.Warn(...)`、然后
返回 `nil`」。调用方 `Coordinator.Run` 把这个 `nil` 原样返回给 `runMultiAgentNext`，导致
任何只检查 `err != nil` 的调用方/监控完全看不到这两种阻断发生过，只能靠解析
`task.Unresolved` 里的字符串（`"team_retired"` / `"team_config_changed"`）才能分辨。

**要求**：
1. 在 `internal/multiagent` 包内定义两个哨兵 error（建议 `ErrTeamRetired`、
   `ErrTeamConfigChanged`，具体命名请先看包内是否已有类似命名约定，沿用约定）。
2. 修改 `enforceTeamLifecycleResumePolicy` 和 `enforceTeamConfigResumePolicy`：命中阻断时
   仍然设置 `task.Status=Partial` 和 `task.Unresolved`（保持现有字段行为完全不变，不要破坏
   已依赖这些字段的下游逻辑和测试），但让函数返回对应的哨兵 error 而不是 `nil`。
3. 修改 `Coordinator.Run` 中调用这两个函数的地方：捕获到哨兵 error 后，**仍然返回 `nil`**
   给上层调用方（这是关键约束——不能改变现有调用方感知到的"成功/失败"语义，只是内部要能
   区分）。可以通过以下任一方式让"内部可区分"：
   - 在 `Coordinator` 结构体上增加一个线程不安全但调用方式明确的字段（如
     `LastResumeBlockReason string`），或
   - 增加一个可选回调字段（类似现有的 `EventCallback`），在命中阻断时调用它并传入原因字符串，或
   - 你认为更符合本仓库现有风格的其他低侵入方式。
   请先搜索 `Coordinator` 结构体当前有哪些类似的回调字段（`EventCallback`、
   `TokenCallback` 等），参考它们的命名和调用约定，保持风格一致。
4. 在 `internal/metrics` 包中（搜索 `ObserveMultiAgentConfigChange`、
   `ObserveMultiAgentRuntimeEvent` 等已有的 multiagent 相关指标函数作为参考）新增一个指标
   方法，建议命名 `ObserveMultiAgentResumeBlocked(reason string)`，在上述两处阻断命中时调用，
   方便监控面板直接统计阻断次数而不必 grep trace 日志。
5. **禁止事项**：不要修改 `task.Status`/`task.Unresolved` 的现有取值和写入时机（这是很多
   测试和下游消费者依赖的契约）；不要修改 `enforceTeamLifecycleResumePolicy`/
   `enforceTeamConfigResumePolicy` 的阻断判定条件本身（只改返回值类型和调用方的处理方式）；
   不要让这个改动影响 `runMultiAgentNext`/外部 API 收到的错误语义（它们应该继续看到
   `err == nil` + `task.Status == Partial`）。
6. 补充/更新相关单元测试：搜索现有覆盖这两个函数的测试文件（提示：
   `team_lifecycle_test.go`、`team_lifecycle_manager_test.go` 或类似命名），为新增的哨兵
   error 和新指标调用补充断言。

### 任务二：`applyReviewedBudgetGate` 的 reason 字符串覆盖问题

**问题**：`internal/multiagent/teams.go` 的 `applyReviewedBudgetGate` 函数中，当
`ReviewedMinRemainingLLMCalls` 和 `ReviewedMinRemainingTokens` 两个预算回退条件**同时**
触发时，代码是两个独立的 `if`（没有 `else if`），导致后面那个 `if`（tokens 维度）会把前面
`if`（llm_calls 维度）写入 `decision.Reason` 的内容直接覆盖掉。最终功能结果不受影响
（`Effective` 字段始终正确回退为 `Research`），但 `Reason` 字段只保留了 tokens 版本的文案，
llm_calls 维度的回退原因丢失，影响 trace/metrics 里记录的可观测性信息完整性。

**要求**：
1. 定位 `applyReviewedBudgetGate` 函数（文件内搜索该函数名）。
2. 把两个 `if` 分支各自产生的 reason 片段都保留下来，当两者都触发时用分号 `;` 拼接成一个
   字符串（例如 `"budget_fallback:llm_calls:3;budget_fallback:tokens:1500"`），而不是让后者
   覆盖前者。单独触发时保持原有的单一 reason 格式不变（不要在只触发一个条件时也加分号或
   做其他格式变化，避免影响依赖该字符串前缀做判断的下游代码，例如搜索代码库中是否有
   `strings.HasPrefix(reason, "budget_fallback:")` 之类的用法并确认兼容）。
3. **不要修改** `Effective` 字段的回退逻辑本身，只修改 `Reason` 字段的拼接方式。
4. 补充单元测试：构造一个两个条件同时触发的场景，断言 `Reason` 字符串同时包含
   `budget_fallback:llm_calls:` 和 `budget_fallback:tokens:` 两段内容。搜索现有覆盖
   `applyReviewedBudgetGate`/`resolveAdaptiveWorkflow` 的测试文件（提示：
   `workflow_routing_test.go`），参考其现有测试写法补充新用例。

### 通用要求

1. 两个任务改动完成后，运行 `go build ./...` 和
   `go test ./internal/multiagent/... ./internal/orchestrator/...`（必要时加 `-race`），
   确认全部通过，不要引入新的测试失败。
2. 改动范围严格限制在上述两个问题涉及的文件和其直接依赖（哨兵 error 定义、metrics 新增
   方法、对应测试文件），不要顺手"优化"或重构本次任务未提及的代码。
3. 完成后在 `docs/` 目录下新建一份简短的验收记录，命名格式
   `multiagent-P0优化验收_2026-12-20.md`（若当天日期已变化，用实际完成日期），记录：
   - 具体改了哪些文件、哪些函数
   - 新增的哨兵 error / metrics 方法的名称和用法
   - `go build`/`go test` 的执行结果
   - 如果发现本提示词的假设与实际代码不符（例如 `Coordinator` 字段命名、metrics 包函数
     签名与本文描述不同），如实记录你做了什么调整，不要为了"听话"而削足适履。
4. 不要触碰 `docs/multiagent优化方案_2026-12-20.md` 中标记为 P1、P2 或"已确认不构成风险"
   的条目——那些需要先与产品/业务侧确认预期，本次不在范围内。

如果在实施过程中发现任务一、任务二的某个具体代码细节与本提示词描述的不一致（比如函数
已被重命名、或者阻断逻辑比描述的更复杂），请先如实指出不一致之处，再给出你认为合理的调整
方案，不要在未说明的情况下静默偏离。
