# multiagent 模式优化方案（2026-12-20）

> 基于 `docs/multiagent模式完整数据流分析_2026-12-20.md` 第12节「已知限制与可疑点」10 条记录，
> 制定分级优化方案。本文档只做方案与优先级排序，具体改动交由编码助手执行（见文末提示词）。

## 1. 问题清单与分级

按"影响范围 × 修复成本"排序，分四档：

### P0（建议优先修复：影响可观测性/运维排障，修复成本低）

| # | 问题 | 位置 | 影响 |
|---|---|---|---|
| 4 | 两道断点恢复策略闸门（Team 退役、配置变更 require_match）命中时 `Coordinator.Run` 静默 `return nil`，吞掉内部 error | `team_snapshot.go: enforceTeamLifecycleResumePolicy` / `enforceTeamConfigResumePolicy` | 调用方/监控只看 `err != nil` 会完全漏掉这两种情况，只能靠解析 `task.Unresolved` 里的魔法字符串才能分辨。生产环境容易出现"任务卡在 Partial 但没人知道为什么"。 |
| 5 | `applyReviewedBudgetGate` 的 reason 字符串覆盖问题：两个预算回退条件同时触发时，`llm_calls` 维度的回退原因被 `tokens` 维度覆盖丢失 | `teams.go: applyReviewedBudgetGate` | 不影响功能结果（Effective 始终正确回退为 Research），但影响可观测性：trace/metrics 里的 reason 不完整，排障时会误判触发原因。 |

### P1（建议近期修复：有实际一致性风险，但概率较低或后果有限）

| # | 问题 | 位置 | 影响 |
|---|---|---|---|
| 3 | 固定 `workflow: research/reviewed` + `runtime: dag` 配置下，执行期触发的 Research→Reviewed escalation 没有优雅降级路径，直接报错退出 | `research_workflow_runtime.go`（返回 `adaptiveDAGEscalationError`）+ `coordinator.go`（仅 `WorkflowAdaptive` 分支做 `errors.As` 识别降级） | 与错误原因字符串 `research_replan_escalated_to_reviewed` 暗示的语义不符——听起来像"已转 Reviewed 继续跑"，实际是任务直接失败。影响所有固定 workflow+DAG 组合的团队配置。 |
| 8 | Harness Refine Canary 读取"配置态" runtime 而非"任务实际生效的" runtime，与 DAG Runtime Canary 可能在极小概率下重叠生效 | `orchestrator/refine.go: planRefinement` 使用 `teamsCfg.ActiveRuntime()`，而非 `resolveTaskRuntime` + `persistedRuntimeSelection` 的结果 | 与代码注释"Refinements never stack with the DAG canary"的设计意图存在偏差。触发条件苛刻（任务 resume 时又恰好运维调整了 DAGCanaryPercent/Runtime 配置），后果有限（多一次 harness 评估/overlay，不影响正确性）。 |

### P2（建议记录为已知限制，暂不修复或低优先级排期）

| # | 问题 | 位置 | 说明 |
|---|---|---|---|
| 6 | `researchDAGEvidencePayload.restoreEvidence` 对损坏证据引用的容错不对称（Failed=true 只告警跳过，Failed=false 直接报错） | DAG evidence 恢复逻辑 | 设计意图明确（"失败证据丢了无所谓，成功证据丢了必须报错"），只有当某工具把失败结果误标为 `Failed=false`（或反之）时才会表现异常，属于防御性设计的边界情况。 |
| 9 | DAG checkpoint 恢复时把历史 `Failed` 节点统一重置为 `Pending`，不保留上次失败的具体原因（无法做失败趋势分析） | `workflow_runtime_checkpoint.go: restoreWorkflowExecution` | 刻意的简化设计（"恢复语义就是重试"），`Errors` map 会在该节点真正失败时被覆盖写入，只是恢复瞬间看不到历史。 |
| 10 | `Workflow` 条件常量命名与 Adaptive 六节点图的实际使用方式不完全对齐（六节点图只用于 digest 计算，不驱动真实调度） | `workflow_graph.go: BuildWorkflowGraph(WorkflowAdaptive)` | 不是功能缺陷，是文档/注释容易让人误解实际调度路径，建议补充代码注释而非改动逻辑。 |

### 已确认不构成风险，无需行动

| # | 问题 | 说明 |
|---|---|---|
| 7 | 三套重试/扩展计数器互相独立、无全局预算约束 | `ToolBudget`/`TokenBudget`/`MaxSteps`/`LLMCallBudget` 能兜底，是成本/性能角度的设计权衡，不是 bug，建议只记录不改动。 |

## 2. 修复方案

### P0-1：断点恢复策略闸门增加可区分的返回信号

**目标**：让调用方能在不解析 `task.Unresolved` 字符串的前提下，区分"内部阻断（预期行为）"和"真正的运行时错误"。

**方案（选其一，建议 A）**：

- **方案 A（侵入小，向后兼容）**：定义哨兵 error（如 `ErrTeamRetired`、`ErrTeamConfigChanged`），`enforceTeamLifecycleResumePolicy`/`enforceTeamConfigResumePolicy` 在命中阻断时返回这个哨兵 error 而不是 `nil`；`Coordinator.Run` 顶层捕获这两个哨兵 error 后，仍按现有逻辑设置 `task.Status=Partial` 并返回 `nil`（保持现有调用方行为不变），但新增一个可选的 `Coordinator.LastBlockReason` 字段或回调，供需要区分的调用方（监控、Engine 层）查询。这样现有依赖"返回 nil 就是成功"的代码不受影响，同时新增了可观测的信号。
- **方案 B（更彻底但有破坏性）**：直接让这两个闸门返回非 nil 的哨兵 error，`runMultiAgentNext` 识别后转换为日志/metrics 事件但仍不向上抛出失败状态。影响面更大，需要排查所有调用 `Coordinator.Run` 的路径是否都做了 `errors.Is` 兼容处理。

**建议**：先用方案 A 落地，成本低、不破坏现有行为。同时在 `metrics.Collector` 里补一个 `ObserveMultiAgentResumeBlocked(reason string)` 计数器，方便监控面板直接看到阻断次数，不用去 grep trace。

### P0-2：`applyReviewedBudgetGate` reason 字符串不覆盖

**方案**：把两个独立的回退原因都保留，用 `;` 或 slice 拼接，而不是后者覆盖前者。例如 `reason = "budget_fallback:llm_calls:X;budget_fallback:tokens:Y"`，或者把 `Reason` 字段从 `string` 改为 `[]string`（影响面更大，不建议在此次顺带做）。优先选择字符串拼接的低风险方案。

### P1-1：固定 workflow+DAG 的 escalation 优雅降级

**方案**：复用 `coordinator.go` 里已有的 `adaptiveDAGEscalationError` 识别与降级逻辑，把它从"仅 `WorkflowAdaptive` 分支"扩展到"所有 `runtimeMode==DAG` 分支"。具体做法：

- 在 `runResearchWorkflowDAG`（非 FromPlan 版本，供固定 `workflow: research` 配置使用）的调用处也加上 `errors.As(err, &escalationErr)` 判断；命中时同样降级为 `RuntimeLegacy` 并调用 `runLegacyWorkflow` 重新从 Plan 跑起（注意：这会重复消耗一次 Plan 阶段的 LLM 调用，需要在日志里说明，且需要确认这是可接受的代价，还是需要在 Legacy 回退时想办法复用 DAG 阶段已经产生的 evidence）。
- 或者（更保守）：如果产品侧认为"固定配置为 research/reviewed + dag 就不应该支持降级"，那么至少要把错误信息改得更准确，去掉容易引起误解的 `research_replan_escalated_to_reviewed` 字样，换成明确说明"该配置不支持运行时 workflow 升级，任务失败"的错误文案。

**建议**：先确认产品/业务预期（是否允许固定 DAG 配置也做降级），这决定选哪个方向；本方案文档默认建议"支持降级"，因为这样行为更一致、对用户更友好。

### P1-2：Harness Refine Canary 改用任务实际生效的 runtime

**方案**：把 `orchestrator/refine.go: planRefinement` 里获取 `RefineGate.Runtime` 的来源，从 `teamsCfg.ActiveRuntime()`（配置态）改为复用 `multiagent.resolveTaskRuntime` 的结果（结合 `persistedRuntimeSelection`，即该任务历史上实际走过的 runtime）。需要注意调用时机——`planRefinement` 目前在 `Coordinator.Run` 之前执行（见 `multiagent.go: runMultiAgentNext`），而 `resolveTaskRuntime` 是在 `Coordinator.Run` 内部才会被调用，需要考虑是否要把 runtime 解析提前，或者改变调用顺序让 `planRefinement` 延后到 Coordinator 内部某个点执行。这是本方案里改动面最大的一项，需要仔细设计调用时序，建议单独拆一个 PR，不要跟 P0 的改动混在一起。

## 3. 建议的执行顺序

1. P0-1、P0-2 可以合并为一个小 PR，风险低，建议第一批落地。
2. P1-1 需要先确认产品预期（是否支持固定配置降级），建议先找相关 owner 对一句话，再动代码。
3. P1-2 改动面最大，涉及调用时序调整，建议单独一个 PR，做好前后行为对比测试（覆盖"resume 时配置已变更"的场景）。
4. P2 的三条和已确认无需行动的一条，建议直接追加到 `docs/multiagent模式完整数据流分析_2026-12-20.md` 或新开一个"已知限制跟踪"文档里存档，不建议本轮动代码。
