# multiagent P1-2 优化验收（2026-12-20）

## 问题回顾

`docs/multiagent模式完整数据流分析_2026-12-20.md` 第12节第8条：Harness Refine Canary
（`orchestrator/refine.go: planRefinement`）判断"任务是否正在跑 DAG runtime"时，读取的是
`teamsCfg.ActiveRuntime()`——团队配置文件/进程配置的**静态值**，而不是该任务**实际生效**的
runtime（即结合 DAG canary 分桶 + 任务历史 trace 里持久化的 runtime 选择记录后的结果）。

触发条件：任务首次运行时被 DAG canary 命中（跑 DAG），之后运维调低 `DAGCanaryPercent` 或把
`Runtime` 改回 `legacy`，该任务此后 resume（例如等待 verifier checkpoint 恢复）时，
`RefineGate.Runtime` 会被错误地喂入"legacy"，导致 `RefineGate.Bucketed()` 的
`if g.Runtime == RuntimeDAG { return false }` 这道硬性闸门失效，可能让一个实际在跑 DAG 的
任务被套上 refine overlay——与代码注释"Refinements never stack with the DAG canary"的设计
意图不符。

## 修改内容

1. **`internal/multiagent/runtime_canary.go`**：新增导出函数
   `ResolveEffectiveRuntime(task *types.Task, activeTeam string, team TeamConfig) OrchestrationRuntime`。
   内部复用已有的私有函数 `resolveTaskRuntime`（优先读取 `task.Trace` 里的持久化选择记录，
   没有才按 DAG canary 分桶计算），对外暴露"任务实际会/已经执行的 runtime"这一语义，供包外
   调用方（如 orchestrator 包的 refine 逻辑）使用，替代直接读取 `TeamsConfig.ActiveRuntime()`
   这个纯配置态值。
2. **`internal/orchestrator/refine.go`**：`planRefinement` 构造 `RefineGate.Runtime` 时，从
   `teamsCfg.ActiveRuntime()` 改为调用 `multiagent.ResolveEffectiveRuntime(task, teamsCfg.ActiveTeam, teamCfg)`。

**未改动**：`resolveTaskRuntime`（私有函数本身）、`RefineGate.Bucketed()` 的判定逻辑、
`planRefinement`/`applyOverlay` 的调用时机（仍在 `Coordinator.Run` 之前，未做跨包调用顺序
重构）。本次修复证明：`resolveTaskRuntime` 是纯函数（只依赖 task/snapshot/configured 三个
入参，不依赖 Coordinator 内部运行时状态），因此只需新增一个导出包装函数即可修复，不需要
挪动调用时机，改动面比最初评估的小。

## 新增测试

`internal/multiagent/runtime_canary_test.go` 新增
`TestResolveEffectiveRuntimeSurvivesOperatorConfigChange`：

1. 构造任务，首次以 `DAGCanaryPercent: 100` 调用 `ResolveEffectiveRuntime`，确认返回
   `RuntimeDAG`（并在 `task.Trace` 留下持久化记录，这一步复用了 `resolveTaskRuntime` 已有的
   持久化副作用）。
2. 模拟运维把 `DAGCanaryPercent` 调到 `0`，再次调用 `ResolveEffectiveRuntime`，断言仍返回
   `RuntimeDAG`（证明优先读取了持久化记录，而非被当前配置带偏）。
3. 用上一步返回值构造 `RefineGate`，断言 `Bucketed()` 为 `false`（证明闸门在拿到正确的
   `Runtime` 值后，确实按设计阻止了 refine overlay 与 DAG 任务叠加）。

## 验证结果

| 命令 | 结果 |
|---|---|
| `go test ./internal/multiagent/... -run TestResolveEffectiveRuntimeSurvivesOperatorConfigChange -v` | PASS |
| `go test ./internal/multiagent/... ./internal/orchestrator/...` | 全部 `ok` |
| `go vet ./internal/multiagent/... ./internal/orchestrator/...` | 无输出，通过 |

验证环境：用户本机终端（darwin），非沙箱环境执行（本次会话的沙箱对 `go`/`git` 命令行工具
访问受限，所有 `go build`/`go test`/`go vet` 命令均由用户在终端手动执行后回贴结果）。

## 范围说明

本次改动严格限定于 P1-2 一项，涉及 2 个生产代码文件（各 1 处改动）+ 1 个测试文件（新增 1 个
测试函数）。P1-1（固定 workflow+DAG 配置的 escalation 降级）仍待确认产品预期后再排期，
P2 的三条和已确认无需行动的一条维持原状，未在本次改动范围内。
