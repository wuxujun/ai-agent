# multiagent P1-1 复核结论（2026-12-20）—— 维持现状，不修改代码

## 结论先行

`docs/multiagent优化方案_2026-12-20.md` 中 P1-1 记录的"固定 `workflow: research/reviewed` +
`runtime: dag` 配置下 escalation 没有优雅降级路径"这一描述**不够准确**。深入代码后确认：

**这不是"降级路径缺失"的 bug，而是"升级判断本身对固定配置不可达"的既有设计现状。**
固定 `workflow: research` 配置的 DAG 执行路径，在当前代码里**永远不会**产生
`research_replan_escalated_to_reviewed` 这个 escalation error。代码无需改动，维持现状即可。

## 排查过程（如实记录，含一次需要撤回的错误实现）

### 第一步：接受最初的问题描述，实现"优雅降级"

按 `docs/multiagent优化方案_2026-12-20.md` 的描述，在
`internal/multiagent/coordinator.go` 的固定 workflow DAG 分支里，给
`runResearchWorkflowDAG` 的调用结果加了 `errors.As(err, &escalationErr)` 判断，命中时降级调用
`runLegacyWorkflow`。

### 第二步：发现降级目标 workflow 参数传错

实现过程中发现：如果像 Adaptive 分支那样原样传 `configuredWorkflow`（此时固定为
`WorkflowResearch`）给 `runLegacyWorkflow`，`resolveWorkflow` 内部只有
`configured == WorkflowAdaptive` 时才会重新评估路由，固定配置会被原样返回 `Research`，等于
丢弃了刚检测到的升级信号。于是改为显式传 `WorkflowReviewed`。

### 第三步：补充单元测试，运行后发现 escalation 从未被触发

复用 `reviewed_workflow_test.go` 里的 `escalatingAdaptivePlanner`（它的 `Replan` 会产出
`write_file` 高风险步骤）写了一个测试，跑起来后：

- 任务完整跑完了 3 轮 replan，全部用 **Research 路径的 Researcher**（日志显示
  `[researcher] input unavailable`）执行 `write_file`，而不是预期中应该升级到 Reviewed 后用
  Executor 执行。
- 全程 `"runtime":"dag"`，从未出现我加的降级日志。
- 最终 `task.Status == "partial"`，`Unresolved: [execution_step_failed]`——任务没有报错失败，
  但也完全没有经历 escalation/降级，只是普通的 Research 重试耗尽后走了正常的 Partial 收尾。

说明我加的 `errors.As` 判断永远收不到 `*adaptiveDAGEscalationError`，是死代码。

### 第四步：定位真正原因

`internal/multiagent/dag_scheduler.go` 的 `runResearchPhase` 里，判断是否要把
`result.Workflow` 设为 `WorkflowReviewed`（进而让调用方产生 escalation error）的代码是：

```go
if configuredWorkflow == WorkflowAdaptive && workflowFromContext(ctx) != WorkflowReviewed {
    escalation := resolveAdaptiveWorkflow(routing, task, newPlan)
    if escalation.Effective == WorkflowReviewed {
        ...
        result.Workflow = WorkflowReviewed
        ...
    }
}
```

这个 if 条件的第一项 `configuredWorkflow == WorkflowAdaptive` **硬编码排除了固定配置**。
`runResearchPhase` 本身不区分调用方是"固定 research"还是"Adaptive 路由到 research"，它只是
忠实转发调用方传入的 `configuredWorkflow`；固定配置传进来的值天然不等于 `WorkflowAdaptive`，
所以这段升级判断对固定配置来说永远不会执行，`result.Workflow` 永远保持调用方原来设的值，
不可能变成 `WorkflowReviewed`，自然也不会触发 escalation error。

`research_workflow_runtime.go` 里 `if result.Workflow == WorkflowReviewed { return ...,
&adaptiveDAGEscalationError{...} }` 这一判断本身没问题，只是上游条件决定了它对固定配置
是死代码。

### 第五步：确认产品决策并撤回

把这个更底层的发现同步后，产品决策为：**维持现状**。放宽触发条件（去掉
`configuredWorkflow == WorkflowAdaptive` 限制，让固定配置也能被执行期升级）等于把"固定配置
在边界情况下可能被自动路由到不同 workflow"这件事换了个触发时机重新引入——这正是最初讨论
P1-1 时权衡过并明确不想要的结果（固定配置的确定性应该被尊重）。

已撤回的改动：
- `internal/multiagent/coordinator.go` 中加入的 `errors.As` 判断与降级调用代码，恢复为原始的
  简单 if/else，仅保留一条注释说明"该分支的 escalation 对固定配置不可达，原因见本文档"。
- 删除测试文件 `coordinator_fixed_workflow_escalation_test.go`（它断言的行为——固定配置下
  escalation 触发并降级——在当前设计下不会发生，保留会误导未来的读者）。

## 为什么不需要改错误信息

最初方案里还提到"错误信息 `research_replan_escalated_to_reviewed` 暗示已转 Reviewed，容易
误导"，这个顾虑本身是对的，但既然已经确认该 error 对固定配置不可达，固定配置路径执行失败时
产生的是其他真实错误（工具失败、LLM 调用失败等），这些错误本来就有各自准确的描述，不涉及
这个误导性文案，因此不需要额外改动错误信息。

## 验证结果

| 命令 | 结果 |
|---|---|
| `go build ./...` | 通过 |
| `go vet ./internal/multiagent/...` | 无输出，通过 |
| `go test ./internal/multiagent/... ./internal/orchestrator/...` | 全部 `ok` |

验证环境：用户本机终端（darwin），非沙箱环境执行。

## 本次改动范围

**最终代码状态 = 未改动**（实现 → 发现问题 → 撤回，净改动为零，仅保留一条解释性注释和一份
存档文档）。P1-1 的产品决策是"维持现状，这是已确认的既有设计，不是待修复的 bug"，
`docs/multiagent优化方案_2026-12-20.md` 和
`docs/multiagent模式完整数据流分析_2026-12-20.md` 中关于这一条的描述建议在下次整理时
更新为本文档的结论，避免后续分析重复走一遍同样的排查过程。
