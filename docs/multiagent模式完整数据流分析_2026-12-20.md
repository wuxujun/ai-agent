# multiagent 模式完整数据流分析（2026-12-20）

> 范围：`AI_AGENT_ORCHESTRATOR_MODE=multiagent` 时，`orchestrator.Engine` 驱动的完整数据流。
> 方法：静态阅读 `internal/multiagent/`（91 个文件，含测试）、`internal/orchestrator/multiagent.go`、
> `internal/orchestrator/refine.go`，以及 `plancritic`/`promptguard`/`evidencefilter`/`evidenceconflict`/
> `sourcecredibility`/`types.ExecutionAdmission*` 等被 Coordinator 依赖的横切包。
> 环境限制：本机 `go build`/`go test`/`git` 因 xcode-select 权限问题不可用，本文档完全基于代码阅读，
> 未做新的运行时验证（项目状态：`go test ./internal/multiagent/... ./internal/orchestrator/...` 已于
> 2026-12-20 核实全量通过）。
> 目的：作为下一次人工审查 / 继续开发该模块时的技术基线文档。

---

## 0. 全局角色速查

| 角色/类型 | 生产实现 | 是否调用 LLM | 关键文件 |
|---|---|---|---|
| Planner | `PlannerAgent` | 是 | `planner_agent.go` |
| PlanCritic | `CriticAgent` → `plancritic.LLMCritic` | 是 | `critic_agent.go`, `internal/plancritic` |
| Researcher | `ResearcherAgent` | 否（纯工具执行） | `researcher_agent.go` |
| Executor | `ExecutorAgent` | 否（纯工具执行） | `researcher_agent.go` |
| Writer | `WriterAgent` | 是 | `writer_agent.go` |
| Verifier（草稿+复核两段式） | `VerifierAgent`（实现 `CheckpointFinalVerifier`） | 是 | `verifier_agent.go` |
| PromptInjectionDetector | `promptguard.LLMDetector` | 是（+确定性规则兜底） | `internal/promptguard` |
| EvidenceRelevanceFilter | `evidencefilter.LLMFilter` | 是（+确定性去重兜底） | `internal/evidencefilter` |
| EvidenceConflictResolver | `evidenceconflict.LLMResolver` | 是 | `internal/evidenceconflict` |
| SourceCredibilityScorer | `sourcecredibility.LLMScorer` | 是 | `internal/sourcecredibility` |
| ExecutionAdmission | 由构造方注入的 `types.ExecutionAdmissionChecker` | 否 | `internal/types/execution_admission.go` |

`NewCoordinator`（`agent_dispatch.go`）是生产环境的标准装配函数，上述默认实现均在此处注入。

---

## 1. 端到端数据流图

### 1.1 入口与 Coordinator.Run 顶层分支

```mermaid
flowchart TD
    A["orchestrator.Engine.runMultiAgentNext\n(internal/orchestrator/multiagent.go)"] --> A1{"e.Coordinator == nil ?"}
    A1 -- 是 --> A1e["返回错误：multiagent 模式必须配置 Coordinator"]
    A1 -- 否 --> A2{"task 已终态 且 !CanResumeTask ?"}
    A2 -- 是 --> A2s["跳过，直接返回 nil"]
    A2 -- 否 --> A3["planRefinement(ctx, task)\n(orchestrator/refine.go)\n解析『在线改进实验』canary 决策"]
    A3 --> A4["refine.applyOverlay(...)\n命中则 SetTeamOverlay(taskID)\n注册一次性 team 配置覆盖"]
    A4 --> B["c.Coordinator.Run(ctx, task)\n(multiagent/coordinator.go)"]
    B --> Z["defer refineCleanup() 清理 overlay"]
    B --> C["e.assessAsync(...)\n异步记录 harness 评估样本（不影响任务结果）"]

    B --> B1["BindExecutionAdmission + 绑定 taskID/tenant 作用域\n绑定 retrieval/budget/routing-hints ctx"]
    B1 --> B2["teamsConfigForTask(task)\n加载 teams.yaml + overlay，得到 TeamConfig"]
    B2 --> B3["newTeamConfigSnapshot → digest\nwithTeamConfigSnapshot(ctx)"]
    B3 --> B4{"enforceTeamLifecycleResumePolicy\nTeam 是否 retired ?"}
    B4 -- 是 --> B4e["task.Status=Partial，写 unresolved=team_retired\nCoordinator.Run 返回 nil（吞掉内部 err！）"]
    B4 -- 否 --> B5{"enforceTeamConfigResumePolicy\n与上次持久化的 team+digest 是否一致 ?"}
    B5 -- "不一致 & require_match" --> B5e["写 trace，task.Status=Partial，\nunresolved=team_config_changed，\nCoordinator.Run 返回 nil（同样吞掉 err）"]
    B5 -- "一致 或 use_latest" --> B6["resolveTaskRuntime\n(runtime_canary.go，DAG 灰度分桶)"]
    B6 --> B7{"pendingVerifierDraft(task) 存在\n（verify_draft checkpoint 未完成）？"}
    B7 -- 是 --> R["resumeVerifierCheckpoint\n(coordinator_audit.go)，见 §3.4"]
    B7 -- 否 --> B8{"runtimeMode==DAG\n且 configuredWorkflow ∈ {Research,Reviewed}？"}
    B8 -- 是 --> D1["runResearchWorkflowDAG / runReviewedWorkflowDAG\n固定工作流 + DAG 运行时，见 §6"]
    B8 -- 否 --> B9{"runtimeMode==DAG\n且 configuredWorkflow==Adaptive？"}
    B9 -- 是 --> D2["先 runPlanPhase，再 resolveWorkflow 路由\n→ runResearchWorkflowDAGFromPlan /\n   runReviewedWorkflowDAGFromPlan，见 §6/§7"]
    D2 --> D2e{"返回 adaptiveDAGEscalationError ?"}
    D2e -- 是 --> D2f["仅此分支：降级为 RuntimeLegacy，\n调用 runLegacyWorkflow 重新从 Plan 跑起"]
    D2e -- 否 --> D2g["正常返回"]
    B9 -- 否（DAG 但工作流未迁移，或 runtimeMode==Legacy） --> L["runLegacyWorkflow，见 §2"]
```

**关键事实**：

- `teamsConfigForTask` 失败（team 名不存在）会使 `task.Status = types.StatusFailed` 并把 error 原样返回——这是少数会让 `runMultiAgentNext` 真正收到非 nil error 的路径之一（`coordinator.go` 第 112 行附近）。
- `enforceTeamLifecycleResumePolicy` / `enforceTeamConfigResumePolicy` 两个"阻断"分支都是**返回 `nil`**，详见 §8、§11、§12。
- `resolveTaskRuntime` 的决策会被写入一条 `multiagent_runtime_selection` trace 并在 resume 时优先读取已持久化的选择（保证同一 task 跨多次 `Run` 调用使用相同 runtime），见 §6.4。
- DAG 侧 `adaptiveDAGEscalationError` 的优雅降级**只存在于 `configuredWorkflow == WorkflowAdaptive` 这一分支**；固定配置为 `Research`/`Reviewed` 的 DAG 路径没有这个降级口子（详见 §12 可疑点）。

### 1.2 Legacy 运行时的阶段循环（`runLegacyWorkflow`）

```mermaid
flowchart TD
    P["runPlanPhase\n(coordinator_plan.go)"] --> RT["resolveWorkflow\n(teams.go)\n按 Adaptive 路由规则选 Research/Reviewed\n（非 Adaptive 则原样返回）"]
    RT --> RV{"workflow == Reviewed ?"}
    RV -- 是 --> CA["requireCriticApproval（阻塞门禁，含有限次重规划）"]
    RV -- 否 --> CR["critiqueResearchPlan（非阻塞，仅审计 trace）"]
    CA --> LOOP
    CR --> LOOP
    subgraph LOOP["循环：Research/Execute → Write/Verify → Adaptive Depth"]
      direction TB
      RS["runResearchPhase\n(dag_scheduler.go)\n分批/并行执行 ResearchStep"] --> WB{"workflow == Reviewed ?"}
      WB -- 是 --> VF["runVerifyPhase\n两段式 Draft+Verify，含 checkpoint"]
      WB -- 否 --> WF["runWritePhase\nWriter 生成草稿 + 可选 AnswerVerifier 复核"]
      VF --> AD{"draftConfidence==low\n且预算/步数充足\n且 depthIterations<maxIterations ?"}
      WF --> AD
      AD -- 是 --> RP["requestAdaptiveDepthPlan\n生成补充步骤（可能把 Research 升级为 Reviewed）"]
      RP --> RS
      AD -- 否 --> DONE["跳出循环，按 executionComplete/finalSufficient\n决定最终 task.Status"]
    end
```

### 1.3 DAG 运行时的三种静态图（`workflow_graph.go: BuildWorkflowGraph`）

```mermaid
flowchart LR
    subgraph GR["WorkflowResearch 图"]
      direction LR
      gp1["plan\n(Planner)"] --> gp2["research\n(Researcher)"] --> gp3["write\n(Writer)"]
    end
    subgraph GV["WorkflowReviewed 图"]
      direction LR
      gv1["plan\n(Planner)"] --> gv2["critique\n(Critic)\ncondition=Always"] --> gv3["execute\n(Executor)\ncondition=Approved"] --> gv4["verify\n(Verifier)"]
    end
    subgraph GA["WorkflowAdaptive 图（两条互斥分支）"]
      direction LR
      ga1["plan\n(Planner)"] -->|condition=RouteResearch| ga2["research\n(Researcher)"] --> ga3["write\n(Writer)"]
      ga1 -->|condition=RouteReviewed| ga4["critique\n(Critic)"] --> ga5["execute\n(Executor)\ncondition=Approved"] --> ga6["verify\n(Verifier)"]
    end
```

> 注意：`BuildWorkflowGraph(WorkflowAdaptive)` 这张六节点图目前**从未被 `WorkflowRuntime.Run` 直接调度执行**——
> `Coordinator.Run` 对 Adaptive+DAG 的处理方式是先跑 `runPlanPhase`，用 `resolveWorkflow` 选出 `Research`/`Reviewed`
> 后，再各自用三节点/四节点图调度（见 §6.3）。六节点的 Adaptive 图只在 `annotateWorkflowGraph` 里被构建用来算
> digest 写进 trace/span，供可观测性使用，并不驱动真正的节点调度。这是一个值得记录的设计事实（而非 bug）。

---

## 2. Plan 阶段详解

### 2.1 入口：`coordinator_plan.go: runPlanPhase`

1. 先检查 `planner.NextJITRetrievalDecision(task)`（JIT 即时检索路由器）：若有决策且 `!decision.Stop`，直接用
   `researchPlanFromJITDecision` 构造一个单步 `ResearchPlan`（action 取自路由决策），**完全跳过 LLM Planner 调用**。
2. 否则调用 `c.planWithSkills(ctx, task)`（`coordinator_skills.go`）：
   - `prepareSkillContext`：按 goal 关键词匹配最多 3 个已安装 skill（`skillMatchScore`：100=精确技能名、50=技能名各词均命中、1=描述关键词命中），
     注入到 Planner 的 system/user prompt，并记录其 `AllowedTools` 并集到 ctx（供 `enforceSkillAllowlist` 使用）。
   - `inspectPlanningMemories`：**PromptInjectionDetector 第一次调用点**——对 `task.Memories` 做确定性规则
     （`promptguard.DeterministicFindings`）+ LLM 检测（若配置），被判定为注入的记忆会被整体剔除，不传给 Planner。
   - `c.Planner.Plan(ctx, goal, workspace, memories)` → `PlannerAgent.Plan`：
     - 组装 `plannerSystemPrompt`（固定规则，含"禁止重复 step""rag_search 为空需降级 web_search"等 11 条规则）+
       `plannerArtifactPolicy`（限制滥用 `write_file`）。
     - 工具枚举来自 `plannerResearchActionsFor`（基于 `tools.Names()` 排除 `use_skill`/`*_fetch`/`memory_get` 等
       "详情类"工具，这些工具只能由 Coordinator 自动插入，不能被 Planner 直接规划，见 2.3）。
     - 结构化输出走 `callLLMJSON` + JSON Schema（2~8 步，特定条件下允许 1 步）。
     - **工具参数修复**：`PlannerAgent.repairToolArguments` → 对每个 step 用 `planner.ValidateToolArguments` 校验参数，
       校验失败且是 `ToolArgumentValidationError` 时调用 `ArgumentRepairer.Repair`（LLM 修复），结果写入
       `step.RepairedParameters`（不进入 JSON 序列化，但会被 `stepToParams` 优先使用，贯穿后续 approval/execution）。
   - `rejectSkillResearchSteps` + `enforceSkillAllowlist`：拒绝把 `use_skill` 当研究步骤，以及过滤不在技能白名单内的
     action（受 `config.Skill.EnforceAllowedTools` 开关控制）。
3. **Plan 后处理**（均在 `runPlanPhase`/`coordinator_retrieval.go`）：
   - `enforceJITResearchPlan`：若目标明显是"外部事实检索"且 trace 里还没试过首选检索 action，就把整个 plan 重写成单步
     `rag_search`/等效 action。
   - `enforceControlledWikiInitialPlan`：wiki/wiki_graph/wiki_suggest 团队的首轮 plan 强制收敛为单步 `wiki_search`。
   - `enforceWorkspaceResearchPlan`：目标明显指向本地工作区但 plan 全是外部检索 action 时，整体重写为
     `find_files`+`search_text` 两步。
   - `ensureExplicitWorkspaceFileReads`：goal 文本里显式提到的文件名（正则匹配 `.md/.go/.json/...`）若没有对应
     `read_file` 步骤，则补一条（但不超过 `task.MaxSteps`）。
4. 写入 trace：`Action="plan"`, `Query="planner"`, `Observation="[planner] <thought_summary> — N step(s) planned"`,
   `AgentRole=Planner`，并把 team 配置 digest 作为 `Evidence{Path:"team_config"}` 附在 trace 上。
5. `task.Hypothesis = plan.ThoughtSummary`；`task.Status = StatusRunning`；`task.StepCount++`。

失败行为：`PlannerAgent.Plan`/JSON 校验/参数修复任一失败，`runPlanPhase` 直接返回 `error`，`runLegacyWorkflow`/DAG
`plan` 节点都会让 `task.Status = StatusFailed` 并把 error 向上传播（唯一例外是 DAG 分支——节点失败由
`WorkflowRuntime.Run` 统一包装成 `WorkflowNodeError` 再向上抛）。

### 2.2 Critic 审查（Plan 阶段的把关）

- **Research workflow**：`critiqueResearchPlan` → `reviewResearchPlan(..., required=false, countStep=false)`：仅当
  `plancritic` scene 开启、`plancritic.ShouldCritique` 判定需要、且该 plan 指纹未被审过时才真的调用 LLM；结果只写审计
  trace（`Action=plan_critic`，由 `plancritic.ApplyResult` 写入），**不会阻塞也不会修改 plan**，失败只记 warn log。
- **Reviewed workflow**：`requireCriticApproval`（`coordinator_audit.go`）：
  - `maxReplans`（来自 `TeamConfig.CriticPolicy.MaxReplans`，默认 1，clamp 到 `[0,5]`）。
  - 循环：对当前 plan 计算指纹，若与 `seenPlans` 中任一已尝试过的指纹重复，直接判定"收敛失败"报错退出（防止
    Critic/Replanner 死循环）；否则调用 `reviewResearchPlan(..., required=true, countStep=true)`（这次必须有
    `PlanCritic`，必须写审计 trace 且计入 `task.StepCount`）。
  - approved 则返回该 plan；否则若未超过 `maxReplans` 次，调用 `c.replanWithSkills` 生成修订计划（同样过
    `enforceJITResearchPlan`/`enforceWorkspaceResearchPlan`/`ensureExplicitWorkspaceFileReads`），写一条
    `Query="critic_replan"` 的 plan trace，继续下一轮审查；超过次数则返回 error，调用方把 `task.Status=Failed`。

### 2.3 "详情类"工具与两阶段检索的设计

Planner 永远不能直接规划 `wiki_fetch`/`wiki_graph_fetch`/`rag_fetch`/`memory_get`（`plannerResearchActions` 显式剔除）。
这些工具的调用由 Coordinator 在 Research 阶段读到 `wiki_search`/`rag_search`/`memory_search`/`wiki_graph` 等"搜索类"
结果后，通过 `retrievalFollowupSteps`（`coordinator_retrieval.go`）自动插入到待执行队列前端（见 §4.4）。这保证了
"候选 ID 必须先存在才能被 fetch"的依赖顺序，且不依赖 Planner 的 LLM 判断。

---

## 3. Research / Execute 阶段详解

### 3.1 批次划分：`dag_scheduler.go: partitionBatch`

> 命名提示：尽管文件叫 `dag_scheduler.go`，这里的代码其实是 **Legacy 运行时**与 DAG 运行时**共用**的核心执行逻辑
> （`runResearchPhase`/`runBatchParallel`/`runBatchSerial`），并不是 DAG 图调度本身（真正的 DAG 调度在
> `workflow_runtime.go`）。详见 §12。

- `isReadOnlyAction`：由工具注册表的 `RiskLevel` 决定（`tools.IsParallelSafe`），新注册的只读工具自动可并行，未知
  工具一律按串行处理。
- `requiresSequentialDiscovery`：`find_files`/`search_text` 即使是只读工具也强制单独串行执行（因为其输出常被后续
  step 的参数依赖，与同批并行矛盾）。
- `partitionBatch`：从队首开始，若首步非只读或是"强制串行发现类"，单独返回一步作串行批次；否则尽量多取连续只读步，
  上限为 `min(ToolBudget剩余, MaxSteps剩余)`。
- **前瞻式 token 预算防御**（`runResearchPhase` 内）：当 `task.TokenBudget>0` 且并行批次 `len>1` 时，按
  `estimateTokensPerStep`（取 trace 里非 plan/stop 动作的平均 token 消耗，无样本时回退 2000）估算批次能塞进剩余预算
  的最大步数，超出部分放回 `currentSteps` 队首，下一轮再处理。

### 3.2 并行执行：`runBatchParallel`

- 固定 worker 数 `min(maxBatchConcurrency=5, len(batch))`，用 channel 分发任务索引，`sync.WaitGroup` 等待。
- 每个 worker 执行 `c.executeWorkflowStep` → 按 `workflowFromContext(ctx)` 分流到 `Executor.Execute`（Reviewed）或
  `Researcher.Research`（Research/Adaptive-Research 分支）。
- 结果按原始索引顺序合并回 `task.Trace`（避免并发写乱序），每条工具 trace 之后立即追加：
  1. `c.inspectStepEvidence`（PromptInjectionDetector，条件见 §9）产生的审计 trace（若非 nil）；
  2. `c.filterStepEvidence`（EvidenceRelevanceFilter）产生的审计 trace（若非 nil）。
- **预算扣减的既定契约**：`task.ToolBudget -= len(batch)`，即使因 ctx 取消导致批次内部分 step 被跳过也按整批扣减
  （`coordinator_concurrency_test.go`/`parallel_batch_quickfix_test.go` 显式断言这一行为）。
- 批次结束后 `task.Status = StatusRunning` 并触发一次 `EventCallback`，让订阅方能看到"仍在运行"而非卡在上一个状态。

### 3.3 串行执行：`runBatchSerial`

- 每步先检查预算/步数是否已耗尽，再检查 ctx 是否取消。
- **高风险工具（`RiskLevel=High`）的审批闸门**：
  - 若该 action 已被用户在本任务中拒绝过（`userRejectedActions`），直接跳过并写"previously rejected by the user"
    的失败 trace，不再二次询问。
  - 否则必须有 `c.SuspendForApproval`；没有则记一条"approval handler unavailable"的失败 trace 并 `break`（整个批次
    终止，`anyFailed=true`，由上层触发 replan）。
  - 有则调用 `SuspendForApproval(WithApprovalAgentRole(ctx, role), task, action, params)`：
    - 返回 `approved=false` → 批次终止（拒绝 trace 已由 `SuspendForApproval` 内部写入）；
    - 返回修改过的 `newParams` → 通过 `paramsToStep` 覆盖原 `RepairedParameters`（approval 阶段的参数覆盖优先级
      高于 Plan 阶段的参数修复结果，`tool_argument_repair_test.go: TestApprovalParametersOverrideRepairedParameters`
      显式覆盖该顺序）。
- 正常执行后同样依次跑 PromptInjectionDetector → EvidenceRelevanceFilter 审计，并按 `task.ToolBudget--` 逐步扣减
  （与并行批次"整批扣减"不同，这里是逐步扣减）。

### 3.4 失败重试与 Workflow 升级（`runResearchPhase` 内嵌循环）

- `anyFailed && replansCount<maxReplans(=3)` 时触发 `c.replanWithSkills`（独立于 Plan 阶段 Critic 的重规划计数器、
  也独立于 Adaptive Depth 的扩展计数器，三者互不感知，见 §12）。
- 若 `configuredWorkflow==Adaptive` 且当前仍是 Research 路由，对新 plan 调用 `resolveAdaptiveWorkflow`：若判定应升级
  为 Reviewed（原因前缀 `execution_replan:`），写 `multiagent_workflow_route` trace 并把 `ctx`/`result.Workflow` 都
  切到 Reviewed（这是单向升级，不会反向降级）。
- Reviewed 下的重规划同样要过 `requireCriticApproval`；Research 下只走非阻塞 `critiqueResearchPlan`。
- 批次执行后插入 `retrievalFollowupSteps` 产生的后续步骤到 `currentSteps` 队首（见 3.5），优先于其余待办步骤执行。

### 3.5 JIT 跟进检索：`coordinator_retrieval.go: retrievalFollowupSteps`

对刚执行完的证据批次扫描：
- `wiki_fetch` 结果里若发现 `wiki://` 来源且当前团队是 `wiki_graph`/`wiki_suggest`，自动追加
  `wiki_graph`（depth=2,direction=both）或 `wiki_suggest`（limit=5）步骤。
- `wiki_graph` 结果（`wiki_graph` 团队）优先用 `FollowupURIs`（工具返回的内部路由状态字段，不进 JSON/不进最终证据）
  取最多 3 个候选发起 `wiki_graph_fetch`；若为空则退化为解析 `Observation` JSON 字符串自行提取（兼容旧 Researcher
  实现）。
- `wiki_search`/`rag_search`/`memory_search` 结果体是候选列表（`{results:[{id,slug}]}`），按
  `config.RAG.JITFetchMaxItems`/`config.Wiki.FetchMaxItems`（默认 3）截断后生成对应的 `wiki_fetch`/`rag_fetch`/
  `memory_get` 步骤。其中 wiki 候选用 `selectWikiFetchCandidateIDs` 做"类目多样化"挑选（优先覆盖
  sources/entities/comparisons/concepts 四个类目各取一条，再补齐剩余名额）。

### 3.6 JIT 路由的两级触发

1. **Plan 阶段前置**：`planner.NextJITRetrievalDecision(task)` 在 `runPlanPhase` 最前面检查，命中则完全跳过 LLM
   Planner。
2. **Plan 阶段后置**：`enforceJITResearchPlan` 对 LLM 产出的 plan 做二次检查——仅当"目标尚无支撑证据
   (`!planner.HasSupportingEvidence`) 且存在首选 JIT 检索 action 且该 action 尚未在 trace 中尝试过"时才整体覆盖 plan。

---

## 4. Critic / Verifier 阶段详解（Reviewed workflow 的 Verify 环节）

> Plan 阶段的 Critic 把关已在 §2.2 描述，本节聚焦 Verify。

### 4.1 两种 Verifier 实现路径

`runVerifyPhase`（`coordinator_audit.go`）优先判断 `c.FinalVerifier` 是否实现 `CheckpointFinalVerifier`
（`Draft`+`Verify`+`Finalize` 三个方法）：

- **生产路径（`VerifierAgent` 默认实现该接口）**：走两段式
  1. `verifier.Draft(ctx, goal, evidence, memories)`：复用 `WriterAgent.buildPrompt` 的证据格式化逻辑，system prompt
     为 `finalVerifierDraftSystemPrompt`，产出 `VerificationDraft{FinalAnswer, EvidenceSummary, DraftConfidence}`。
     失败/质量校验不过（`validateVerificationDraft`）最多重试 2 次（第 2 次带
     `withAnswerRegeneration` 标记提示模型"上次是占位内容，请重新生成"）。
  2. `appendVerifierDraftCheckpoint`：把 draft+证据+`executionComplete/Reason` 序列化写入一条
     `Action="verify_draft"` 的 trace（`AgentRole=Verifier`），并更新 `task.FinalAnswer = draft.FinalAnswer`——
     **这一步写完之后任务即可安全中断并在下次 resume 时跳过 Planner/Critic/Executor/Draft 直接进入 Verify**。
  3. `c.PersistTask(ctx, task)`（若注入了该回调）：失败则记 `recordVerifierFailure(retryable=false)`，
     `task.Status=Failed`（因为草稿已经生成但没能持久化，无法安全依赖"下次能读到这条 trace"去恢复）。
  4. `verifier.Verify(ctx, goal, draft.FinalAnswer, checkpoint.Evidence)`：产出
     `VerificationResult{Supported, Issues}`。调用失败 → `recordVerifierFailure(retryable=true)` →
     `task.Status=Partial` + `unresolved+=final_verification_retry_required`（**可恢复**：下次 `Coordinator.Run`
     会命中 `pendingVerifierDraft` 并走 `resumeVerifierCheckpoint`，不重新生成 draft，只重跑 Verify）。
  5. `finalVerificationOutput` 合并 draft+verification；`applyFinalVerificationOutput` 写最终
     `Action="verify"` trace 并更新 `task.FinalAnswer`。
- **兼容路径（自定义 `FinalVerifier` 未实现 checkpoint 接口）**：直接调用 `c.FinalVerifier.Finalize`
  一次性产出 `FinalVerificationOutput`，**没有 checkpoint，不可从 Verify 中途恢复**，重试同样是最多 2 次的本地循环。

### 4.2 Verify 前的证据准备（Legacy 循环与 DAG 的 `runReviewedDAGVerification` 一致）

在调用 `runVerifyPhase`/`runWritePhase` 之前：

```
writerEvidence := allEvidence 的拷贝
if annotation := c.resolveEvidenceConflicts(ctx, task, allEvidence); annotation != nil {
    writerEvidence = append(writerEvidence, *annotation)   // 追加"冲突/可信度标注"伪证据条目
}
if c.ResolveMemoryConflicts != nil {
    c.ResolveMemoryConflicts(ctx, task)                     // 解决历史记忆冲突（与本轮证据无关的另一机制）
}
```

即 EvidenceConflictResolver（+条件触发的 SourceCredibilityScorer）在这里被调用一次，产出的标注以一条伪
`StepEvidence{StepID:"evidence-conflicts"}` 形式并入交给 Writer/Verifier 的证据列表，而不是直接改写原始证据
（详见 §9）。

### 4.3 publication 质量闸门

所有最终面向用户的答案（Writer 输出、Verifier draft、Verifier 最终输出）都要过
`answer_quality.go: validateGeneratedAnswer`：拒绝空字符串、已知占位词（"...", "N/A", "TBD", "无", "暂无",
"不知道", "无法回答", "待补充" 等，中英文均覆盖）、纯符号、单字符等。未通过时统一替换为
`invalidAnswerFallback = "Answer generation failed because the model returned placeholder content. Please retry the task."`
并把 `task.Status` 置为 `StatusFailed`（Writer 路径）或在 `applyFinalVerificationOutput` 里强制
`Supported=false, DraftConfidence=low`（Verifier 路径）。

### 4.4 Checkpoint 恢复：`resumeVerifierCheckpoint`

由 `Coordinator.Run` 顶部的 `pendingVerifierDraft(task)` 检测触发（见 §1.1）。恢复逻辑：

1. 强制 `ctx` 的 workflow 为 `Reviewed`（即使 `configuredWorkflow` 当时是 `Adaptive`，因为能进入 Verify 阶段就说明
   当初已经路由/升级到了 Reviewed）。
2. `runtimeMode` 的选择：若 `runtimeMode==DAG` 且 `configuredWorkflow ∈ {Reviewed, Adaptive}` 则保持 DAG；否则降级为
   Legacy 执行 `resumeVerifierCheckpoint`。
3. 校验 `checkpoint.Draft`（`validateVerificationDraft`）；调用 `verifier.Verify`；成功后
   `removeUnresolvedReason(verifierRetryReason)` 并按 `checkpoint.ExecutionComplete && output.Supported` 决定
   `Completed` 还是 `Partial`。
4. **DAG 特有的收尾**：若走的是 DAG 分支，成功后额外调用 `completeReviewedDAGVerifierCheckpoint`
   （`reviewed_workflow_runtime.go`）——手工把 DAG checkpoint 里的 `verify` 节点状态补记为 `Succeeded`，否则下次
   `WorkflowRuntime.Run` 读到同一 digest 的 checkpoint 时，会因为 `verify` 节点仍是 `Pending` 而重新调度一次
   verify 节点（即使顶层 `resumeVerifierCheckpoint` 已经手动跑过一次），造成不一致。

---

## 5. 工具参数修复机制（跨 Plan/Replan/Approval 复用）

- 触发点：`PlannerAgent.repairToolArguments`（`Plan`/`Replan` 两处都调用），仅当
  `config.LLMSceneToolArgumentRepair` 被配置且 `llmcore.AllowedForTaskContext` 允许时生效。
- 判定：对每个 step 先用 `planner.ValidateToolArguments(action, params)` 校验，仅在返回
  `*planner.ToolArgumentValidationError`（结构化、已知的参数错误）时才调用 `ArgumentRepairer.Repair`；其他类型的
  错误直接向上抛出（不会被"修复"掩盖）。
- 结果写入 `step.RepairedParameters`（`json:"-"`，不进入 LLM 看到的 plan JSON），后续 `stepToParams` 优先取
  `RepairedParameters`（存在即整体替换，而非与原字段合并）。
- 与审批的交互：若该 step 之后触发高风险审批并被用户修改参数，`paramsToStep(newParams, &step)` 会覆盖掉
  `RepairedParameters`（见 `tool_argument_repair_test.go: TestApprovalParametersOverrideRepairedParameters`），即
  "人工审批修改" 优先级高于 "LLM 自动修复"。

---

## 6. DAG 运行时详解

### 6.1 图模型：`workflow_graph.go`

- `WorkflowGraphNode{ID, Role, DependsOn, Condition}`，`Condition ∈ {Always, RouteResearch, RouteReviewed, Approved}`。
- `Validate()`：强制恰好一个根节点、无自依赖/重复依赖、依赖目标必须存在、角色/条件必须是已知枚举、且必须能生成有效
  的拓扑排序（无环）。
- `TopologicalLevels()`：Kahn 算法分层，**同层内节点顺序按原始声明顺序做稳定排序**（保证 digest 和调度顺序可复现）。
- `Summary()`：对节点做规范化（按 ID 排序、`DependsOn` 排序）后 `sha256` 取前 12 字节 hex 作为 `Digest`，连同
  `NodeCount/LevelCount/MaxLevelWidth/ConditionalNodes` 一起作为可观测性指标写入 span/trace。

### 6.2 执行引擎：`workflow_runtime.go: WorkflowRuntime.Run`

- 按层级顺序遍历：每层先计算每个节点的"依赖是否就绪"（依赖节点为 `Skipped` 则本节点也标记 `Skipped`；依赖节点非
  `Succeeded` 也非 `Skipped` 则视为状态非法直接返回错误——正常运行中不会出现，只有 checkpoint 损坏时才可能触发）。
- 对就绪节点调用 `evaluateWorkflowNodeCondition` 判断是否激活（`Approved` 条件要求至少一个依赖的
  `WorkflowNodeResult.Approved` 非 nil，且全部为 true 才算通过；`RouteResearch`/`RouteReviewed` 按传入的 `route`
  参数二选一）。未激活的节点标记 `Skipped`（**不是失败**，不影响其后继节点，只要后继节点自己的条件允许）。
- 激活节点通过 `executeLevel` 用一个有界并发的 goroutine 池执行（`MaxConcurrency`，不足 1 时强制为 1；**当前所有
  生产调用点都显式传 `MaxConcurrency: 1`**，见 §12 可疑点）。任一节点失败会 `cancel()` 同层其余节点的 `runCtx`
  （协作式取消，被取消的节点记录 `context.Canceled` 作为失败原因）。
- **每层执行完立即落盘一次 checkpoint**（`r.save`，即使该层没有任何激活节点也会存一次）：
  `SaveCheckpoint` 回调把 `WorkflowRuntimeCheckpoint`（含每个节点的 `States/Results/Errors`，`ActiveTeam/TeamDigest`）
  序列化后调用 `upsertWorkflowRuntimeCheckpoint` 写入/覆盖同一个 `(GraphDigest, Route)` 的
  `multiagent_workflow_checkpoint` trace，再调用 `c.persistTaskDetached`（脱离当前请求 ctx 的生命周期，带独立 10s
  超时，见 §6.4）持久化整个 task。由于目前所有图都是"每层恰好一个有效节点"的线性链（Adaptive 的两个分支互斥），
  **checkpoint 粒度在实践中等价于"每个节点一次"**。
- 单个节点结果大小上限 256KB（`workflowNodeResultMaxBytes`），全部已完成节点结果累计上限 1MB
  （`workflowResultsMaxBytes`），超限直接判失败。
- Checkpoint 恢复 (`restoreWorkflowExecution`)：版本必须是 v1 或 v2（`isSupportedWorkflowCheckpointVersion`）；
  `Workflow/Route/GraphDigest` 必须与当前运行时完全一致（否则整体拒绝，视为"配置已变更，不能安全恢复"）；
  **历史遗留的 `Running`/`Failed` 节点状态在恢复时一律被重置为 `Pending`**（即"失败即重跑"，不保留失败原因/部分
  进度）。

### 6.3 三个工作流专属文件的职责划分

| 文件 | 职责 |
|---|---|
| `research_workflow_runtime.go` | `runResearchWorkflowDAG(FromPlan)`：3 节点图的 node executor（plan/research/write），`runResearchDAGSynthesis` 承载 write 节点内部的 Adaptive Depth 循环 |
| `reviewed_workflow_runtime.go` | `runReviewedWorkflowDAG(FromPlan)`：4 节点图的 node executor（plan/critique/execute/verify），`runReviewedDAGVerification` 承载 verify 节点内部的 Adaptive Depth 循环，`completeReviewedDAGVerifierCheckpoint` 处理顶层 resume 后的一致性补偿 |
| `adaptive_workflow_runtime.go` | 仅定义 `adaptiveDAGEscalationError` 这一个哨兵错误类型，供 `coordinator.go` 做 `errors.As` 判别后降级 |
| `workflow_runtime_checkpoint.go` | checkpoint 的 trace 读写（`upsertWorkflowRuntimeCheckpoint`/`persistedWorkflowRuntimeCheckpoint`），按 `(GraphDigest, Route, TeamDigest)` 三元组匹配 |

两个 `*WorkflowRuntime` node executor 内部复用的仍是 Legacy 的同一套函数：`runPlanPhase`/`runResearchPhase`/
`runWritePhase`/`runVerifyPhase`/`requireCriticApproval`——DAG 运行时并没有重新实现业务逻辑，只是把"Legacy 的线性
`for` 循环" 替换成了 "按静态图拓扑调度 + 每层 checkpoint"的外壳。证据在节点间通过
`researchDAGEvidenceRef{TraceIndex, StepID, Action, TraceAction, Failed}` 引用传递而不是整份拷贝，`restoreEvidence`
按 `TraceIndex` 回查 `task.Trace`，并对 `action` 做一致性校验（不一致且 `Failed=false` 时报错；`Failed=true` 时只
warn log 后跳过，见 §12 的不对称处理）。

### 6.4 Adaptive + DAG 的 escalation 降级（仅此一处）

`Coordinator.Run` 中：

```
if runtimeMode == RuntimeDAG && configuredWorkflow == WorkflowAdaptive {
    plan, _ := c.runPlanPhase(ctx, task)
    route := resolveWorkflow(...)
    dagErr := runResearchWorkflowDAGFromPlan(...) 或 runReviewedWorkflowDAGFromPlan(...)
    var escalationErr *adaptiveDAGEscalationError
    if errors.As(dagErr, &escalationErr) {
        // 记录 fallback 原因 + 指标，runtimeMode 改为 Legacy
        return c.runLegacyWorkflow(ctx, task, teamCfg, configuredWorkflow)
    }
    return dagErr
}
```

触发源头是 `research_workflow_runtime.go` 里 `"research"` 节点 executor：执行完 `runResearchPhase` 后若发现
`result.Workflow == WorkflowReviewed`（即执行期因失败重试触发了 Research→Reviewed 升级，见 §3.4/§7），直接返回
`&adaptiveDAGEscalationError{reason:"research_replan_escalated_to_reviewed"}`，**不管 `configuredWorkflow` 是什么**。
但只有 `Coordinator.Run` 里 Adaptive+DAG 这一条分支做了 `errors.As` 识别并优雅降级；固定配置 `workflow: research` +
`runtime: dag` 的团队如果触发了同样的升级条件，这个 `adaptiveDAGEscalationError` 会被 `runResearchWorkflowDAG`
（非 FromPlan 版本）原样当作普通错误向上抛（`Coordinator.Run` 对应分支只有 `span.RecordError` + `return err`，
没有 `errors.As` 处理），详见 §12。

---

## 7. 自适应深度与路由详解

### 7.1 Adaptive Depth（"draft confidence 低 → 要不要多跑几步"）

- 配置：`TeamConfig.AdaptiveDepth.MaxIterations`（`*int`，nil 时默认 2，`iterationLimit()` clamp 到 `[0,5]`）。
- `newAdaptiveDepthState`：以初始 plan 的 `plancritic.Fingerprint` 预置进 `seenPlans`，防止第一次扩展就与原始计划
  完全重复。
- 触发条件（Legacy 主循环，`coordinator.go`）：
  `draftConfidence=="low" && depthIterations<maxDepthIterations && task.ToolBudget>0 && multiAgentToolStepCount(task)<task.MaxSteps && !tokenBudgetExhausted(task)`。
  DAG 侧（`runResearchDAGSynthesis`/`runReviewedDAGVerification`）用的是等价的反向写法（任一条件不满足就
  `break`）。
- `requestAdaptiveDepthPlan`（`adaptive_depth.go`）：写一条 `Query="adaptive_depth"` 的说明性 trace → 调用
  `c.replanWithSkills` → 过三件套 enforce 函数 → `state.acceptPlan`：若新 plan 指纹与历史重复，写
  `Query="adaptive_depth_repeated_plan"` 的 trace 并返回 `nil`（**即使重复仍计入已消耗的 planner token 用量**，因为
  LLM 调用已经发生），调用方据此直接跳出循环。
- 扩展出的新 plan 若使当前仍是 Research 的 Adaptive 任务满足升级条件（`resolveAdaptiveWorkflow`），会在此处升级为
  Reviewed（原因前缀无统一标记，Legacy 路径不加前缀，仅 `runResearchPhase`/执行期重试路径加
  `execution_replan:` 前缀，`resolveWorkflow` 对 resume 场景加 `resume_escalation:` 前缀——三处前缀不统一，纯粹是
  字符串可读性上的差异，不影响判定逻辑）。

### 7.2 Adaptive Workflow 路由：`teams.go: resolveWorkflow` / `resolveAdaptiveWorkflow`

```mermaid
flowchart TD
    S["resolveAdaptiveWorkflow(routing, task, plan)"] --> C1{"plan 中存在 RiskLevelHigh 工具\n且 !routing.AllowResearchHighRiskTools ?"}
    C1 -- 是 --> R1["Effective=Reviewed\nreason=high_risk_action:<action>"]
    C1 -- 否 --> C2{"complexity ∈ routing.ReviewedComplexities\n(默认 [\"high\"]) ?"}
    C2 -- 是 --> G1["applyReviewedBudgetGate\n(reason=complexity:<x>)"]
    C2 -- 否 --> C3{"intent ∈ routing.ReviewedIntents ?"}
    C3 -- 是 --> G2["applyReviewedBudgetGate\n(reason=intent:<x>)"]
    C3 -- 否 --> C4{"len(plan.Steps) >= ReviewedMinPlanSteps\n(>0 时才生效) ?"}
    C4 -- 是 --> G3["applyReviewedBudgetGate\n(reason=plan_steps)"]
    C4 -- 否 --> D1["Effective=Research\nreason=default_research"]
    G1 --> OUT
    G2 --> OUT
    G3 --> OUT
    R1 --> OUT["workflowRouteDecision"]
    D1 --> OUT
```

- `applyReviewedBudgetGate`：若 `ReviewedMinRemainingLLMCalls>0` 且剩余 LLM 调用数不足，把 `Effective` 打回
  `Research`，`reason` 前缀 `budget_fallback:llm_calls:`；**随后**（无 `else`）再检查
  `ReviewedMinRemainingTokens>0` 且剩余 token 不足，同样打回 `Research`，`reason` 前缀改写为
  `budget_fallback:tokens:`——**两个条件都触发时，最终 `reason` 只保留 tokens 版本，llm_calls 的回退原因字符串会
  被覆盖丢失**（功能结果不受影响，`Effective` 始终是 `Research`，但可观测性上的 `reason` 不完整，见 §12）。
- `resolveWorkflow`：封装了"是否已有持久化路由决策"的判断——若之前已经路由为 `Research` 且本次重新评估判定应升级
  （`reevaluated.Effective==Reviewed`），加前缀 `resume_escalation:` 返回；若之前已经路由为 `Reviewed`，直接复用
  （Reviewed 不会被"降级"回 Research，单向升级原则贯穿三处触发点）。

### 7.3 三套"重试/扩展"计数器的独立性（横向对比，呼应 §12）

| 机制 | 计数器位置 | 默认上限 | 触发条件 | 影响范围 |
|---|---|---|---|---|
| 执行失败重规划 | `runResearchPhase` 内 `replansCount`/`maxReplans` | 3（硬编码） | 批次内任一 step 失败 | 单次 Research/Execute 阶段调用 |
| Critic 拒绝重规划 | `requireCriticApproval` 内 `replanCount`/`maxReplans` | 1（`CriticPolicy.MaxReplans`，clamp `[0,5]`） | Critic 判定 `Approved=false` | 仅 Reviewed workflow 的 Plan/Replan 门禁 |
| Adaptive Depth 扩展 | 主循环 `depthIterations`/`maxDepthIterations` | 2（`AdaptiveDepth.MaxIterations`，clamp `[0,5]`） | Writer/Verifier 产出 `draftConfidence=="low"` | 整个 Write/Verify ↔ Research/Execute 循环 |

三者完全独立、互不感知彼此的计数，详见 §12 的成本风险分析。

---

## 8. Team 配置与生命周期对一次任务运行的影响

### 8.1 配置加载链路

1. `teams.yaml` 由 `teams_cache.go: loadTeamsFileCached` 按 `(path, size, mtime)` 做 stat 缓存，避免每个任务都重新
   读盘；解析失败（损坏 YAML）时保留上一份已知良好的内容并只打 error log（绝不让单次坏文件直接让服务失去所有
   team 配置）。额外用严格解码 `teamsUnknownFieldsError` 检测拼写错误的字段名，但只 warn，不阻断。
2. `GetTeamsConfig` 在原始文件内容之上叠加**进程级运行时覆盖**（`applyRuntimeTeamOverrides`）：
   `AI_AGENT_MULTIAGENT_WORKFLOW` 环境变量覆盖 `workflow`；`config.Get().MultiAgent.Runtime` 覆盖 `runtime`；
   `config.Get().MultiAgent.DAGCanaryPercent` 总是覆盖 `DAGCanaryPercent`（无条件覆盖，即 teams.yaml 里写的
   `dag_canary_percent` 对 `ActiveTeam` 永远被进程配置值取代）。
3. `teamsConfigForTask(task)`：若 `task.Team` 非空，先校验该 team 存在，再 `applyRuntimeTeamOverrides` + `applyTeamOverlay`；
   若为空则用 `GetTeamsConfig()` 的 `ActiveTeam`（仅为兼容旧任务）。
4. `applyTeamOverlay`（`team_overlay.go`）：若存在该 `task.ID` 的进程内存覆盖（由 refine canary 注册，见 §8.4），且
   覆盖记录的 team 与当前 `ActiveTeam` 一致，就把 `cfg.Teams[ActiveTeam]` 整体替换为覆盖后的 `TeamConfig`——这一步
   发生在 digest 计算**之前**，所以 overlay 命中时计算出的 `teamConfigSnapshot.Digest` 就是"覆盖后"的配置摘要。

### 8.2 快照与 digest：`teams.go: newTeamConfigSnapshot`

- 计算 digest 前会清空 `Lifecycle` 字段、以及当 `Runtime` 解析结果为 `Legacy` 时清空 `Runtime` 字段，再
  `sha256(json)` 取前 12 字节——即 **lifecycle 变更（active↔draining↔retired）和 "legacy vs 未设置" 的
  runtime 差异都不会改变 digest**，但 `DAGCanaryPercent`、workflow、各 Agent 的 prompt/model 等任何其它字段变化都会
  改变 digest。

### 8.3 两道"断点恢复策略"闸门（均在 `Coordinator.Run` 最开始）

| 检查 | 文件/函数 | retired/配置变更时的行为 | 对 `Coordinator.Run` 返回值的影响 |
|---|---|---|---|
| Team 退役拦截 | `team_snapshot.go: enforceTeamLifecycleResumePolicy` | `task.Status=Partial`，`unresolved+=team_retired` | **返回 `nil`**（内部 `ErrTeamRetired` 被吞掉，只 `log.Warn`） |
| Team 配置变更拦截 | `team_snapshot.go: enforceTeamConfigResumePolicy` | 取决于 `ResumeConfigPolicy`：<br>`use_latest`：静默采用新配置并继续执行（写一条带新 digest evidence 的 trace，`task.Team/TeamConfigDigest` 更新）；<br>`require_match`：`task.Status=Partial`，`unresolved+=team_config_changed`，**不更新** `task.Team/TeamConfigDigest` | `require_match` 命中时**同样返回 `nil`**（err 仅用于内部 `log.Warn`） |

`HasPendingTeamConfigChange(task)`（`verifier_checkpoint.go` 同级的 `team_snapshot.go`）供外部判断"任务是否卡在等待
人工确认使用新配置"，是 `orchestrator.Engine.CanResumeTask` 用来判定"可否对一个已终态/Partial 任务再次调用
`Coordinator.Run`"的两个条件之一（另一个是 `HasPendingVerifierDraft`）。

`draining` 状态**不会**被 `enforceTeamLifecycleResumePolicy` 拦截（只拦 `retired`）——其设计意图是"不再接受新任务，
但已经分配到该 team 的任务继续跑完"，但本函数本身**不**区分"新任务"与"已运行任务"，实际的"不接受新任务"约束是在
更上游的任务创建/team 选择逻辑里（`resolveTeamSelection`：非 `Active` 一律拒绝，包括 `draining`）做的，与本函数各自
生效在不同阶段。

### 8.4 两套互斥的灰度/覆盖机制

| | DAG Runtime Canary | Harness Refine Canary（在线改进实验） |
|---|---|---|
| 位置 | `multiagent/runtime_canary.go` | `orchestrator/refine.go` + `multiagent/refine_canary.go` + `multiagent/team_overlay.go` |
| 分桶算法 | `stableRuntimeBucket(activeTeam, taskID)`（sha256 取前 8 字节 mod 100） | 同一个 `stableRuntimeBucket` 函数（通过 `RefineBucket` 暴露） |
| 配置 | `TeamConfig.DAGCanaryPercent` | `config.MultiAgent.HarnessRefine.{Enabled,CanaryPercent,LessonsDir}` |
| 持久化 | trace `Action=multiagent_runtime_selection`（resume 时优先读取，保证 runtime 不漂移） | trace `Action=harness_refine_selection`（resume 时重新应用同一 lesson，保证 team digest 不漂移） |
| 命中后的效果 | `Coordinator.Run` 内选择 DAG 还是 Legacy 执行路径 | 用 `SetTeamOverlay(taskID, team, refinedTeamConfig)` 注册一次性进程内覆盖，Run 结束后 `defer refineCleanup()` 清理 |
| 互斥规则 | — | `RefineGate.Bucketed()` 显式规定：若 `Runtime==RuntimeDAG`，或 `Runtime==RuntimeLegacy` 但同一哈希桶也落入 `DAGCanaryPercent` 区间，则直接判定不命中（两套 canary 不叠加，一次只改一个变量） |

**需要复核的边界**（详见 §12 最后一条）：`RefineGate.Runtime` 来自 `planRefinement` 里的
`teamsCfg.ActiveRuntime()`——这是**配置态**的 runtime，而不是 `resolveTaskRuntime` 结合 `persistedRuntimeSelection`
后得到的**该任务实际生效**的 runtime。如果某任务此前已经因为 DAG canary 被固定为 DAG 执行，但后续 `teams.yaml`/
进程配置把 `DAGCanaryPercent` 调低甚至 `Runtime` 改回 `legacy`，resume 这个任务时 `planRefinement` 会按
"配置态 Legacy" 来判断是否应用 refine overlay，可能让一个实际在跑 DAG 的任务又被 refine overlay 命中——与注释
"Refinements never stack with the DAG canary" 的意图可能不完全一致，需要下次人工确认是否是已知可接受的边界还是
需要修复的不一致。

### 8.5 Team 生命周期管理与审计

- `team_lifecycle_manager.go: UpdateTeamLifecycle`：乐观并发（`expectedRevision` 必须等于当前 `teams.yaml` 内容的
  `sha256` 前 12 字节），直接在原始 YAML 文本上定位目标 team 的 `lifecycle:` 行做字符串级替换（保留其余格式/注释），
  原子写入（临时文件 + `rename`）。禁止把**默认 team**（进程配置的 `MultiAgent.Team` 或某租户的
  `DefaultMultiAgentTeam`）的 lifecycle 改为非 `active`（`ErrTeamLifecycleDefault`）。
- `team_lifecycle_audit.go`：JSONL 哈希链审计日志（`PreviousHash`/`Hash` 形成防篡改链），默认路径
  `data/team-lifecycle-audit.jsonl`，默认容量上限 64MB（可用环境变量覆盖），写满后需要先 `ArchiveTeamLifecycleAudit`
  （同样是乐观并发，基于文件 digest）才能继续写入；查询支持跨"当前文件+历史归档目录"合并、按时间倒序分页。
- `team_health.go`：在 `config.RegisterReloadValidator` 注册了 `ValidateTeamRoutingConfig`，每次配置热加载都会校验
  "默认 team 必须存在且为 active""各租户的默认/白名单 team 必须存在且默认 team 必须是 active"等约束，校验失败会
  阻止本次配置重载生效（具体阻断方式取决于 `config` 包对 reload validator 失败的处理，未在本次范围内展开）。

---

## 9. 七个横切机制的调用顺序与作用位置

以一次典型的 **Reviewed workflow、Legacy 运行时** 任务为例，按真实发生的时间顺序列出：

1. **PromptInjectionDetector**（对历史记忆）——`prompt_guard.go: inspectPlanningMemories`，在
   `planWithSkills`/`replanWithSkills` 内、调用 Planner/Replanner LLM **之前**。先跑确定性规则
   (`promptguard.DeterministicFindings`) 再补充 LLM 检测，两者的发现取并集（按 `SourceID` 去重），被判定命中的
   memory 整条剔除，不会出现在喂给 Planner 的 prompt 里。
2. **PlanCritic**——Research 非阻塞 `critiqueResearchPlan` / Reviewed 阻塞 `requireCriticApproval`
   （含有限次重规划），发生在 Plan 阶段产出计划之后、Research/Execute 执行之前。
3. **ExecutionAdmission**——`types.CheckExecutionAdmission`，在 `agent_dispatch.go: executeWorkflowStep` 每次工具
   调用前都会检查（贯穿整个 Research/Execute 阶段的每一步，不止一次性检查）。
4. **PromptInjectionDetector**（对单步证据）——`prompt_guard.go: inspectStepEvidence`，在 `runBatchParallel`/
   `runBatchSerial` 里，工具执行**之后立刻**调用，**先于**第 5 步。仅当 `tools.IsExternalTool(action)` 为真才生效；
   工具执行失败（`failed=true`）时默认跳过检测，**除非该工具是 MCP 工具**（`tools.IsMCPTool`）——即便失败也要检测
   MCP 返回内容，因为 MCP server 的错误信息本身也可能携带不可信文本。命中后按工具类型决定脱敏方式：MCP 工具统一替换
   为固定的 `promptguard.QuarantineMessage`；其它外部工具替换为 `"external content quarantined (<category>)"`。
5. **EvidenceRelevanceFilter**——`evidence_filter.go: filterStepEvidence`，紧跟在第 4 步之后、**同一次** for 循环体
   内，对同一条证据的 `Observation`/`Evidence` 做片段级别的"保留/丢弃"（`evidencefilter.Extract`→`Filter`→
   `Apply`），结果直接原地覆盖 `evidence.Observation`/`evidence.Evidence`（即第 5 步看到的是第 4 步脱敏之后的
   文本）。
6. **EvidenceConflictResolver**——`evidence_conflict.go: resolveEvidenceConflicts`，在 Write/Verify 阶段**开始前**对
   本轮累积的**全部**证据做一次性跨来源冲突检测（不是逐步调用）。仅当
   `evidenceSourcesFromResearch` 从全部证据中抽取出的"可引用片段"数 `>=2` 时才调用；结果按
   `evidenceconflict.Fingerprint(sources)` 在 trace 历史里查重，命中则直接复用旧结果（不重复调用 LLM）。
7. **SourceCredibilityScorer**——**严格是第 6 步的条件子步骤，不是独立并行机制**：只有当第 6 步
   `err==nil && len(result.Conflicts)>0` 时才会被调用，且只对"冲突涉及到的来源"打分
   (`conflictSourceIDs(conflicts)`)。没有冲突（或冲突解析失败）时**完全不会被调用**。

**补充说明（非题目列出的 7 个机制之一，但处于相邻位置，容易混淆）**：`Coordinator.ResolveMemoryConflicts`
（由构造方注入的回调，类型不在上述 5 个接口清单内）在第 6/7 步**之后**、Writer/Verifier 真正生成答案**之前**被
调用，用于解决"任务历史记忆"（`task.Memories`）层面的冲突，与本轮刚采集的 `StepEvidence` 无关，是另一套独立机制。

---

## 10. `task.Trace` 写入内容一览

| 阶段/机制 | `Action` | `Query` | `Observation` 格式要点 | `AgentRole` | 写入位置 |
|---|---|---|---|---|---|
| Plan | `plan` | `planner` | `[planner] <thought_summary> — N step(s) planned` | Planner | `coordinator_plan.go: runPlanPhase` |
| Replan（执行失败触发） | `plan` | `replanner` | `[replanner] <thought_summary> — N step(s) revised due to failure` | Planner | `dag_scheduler.go: runResearchPhase` |
| Replan（Adaptive Depth 触发） | `plan` | `replanner` | `[replanner] <thought_summary> — N replacement step(s) planned` | Planner | `coordinator.go` 主循环 / `research_workflow_runtime.go` / `reviewed_workflow_runtime.go` |
| Replan（Critic 拒绝触发） | `plan` | `critic_replan` | `[planner] <thought_summary> — N revised step(s) after critic review` | Planner | `coordinator_audit.go: requireCriticApproval` |
| Adaptive Depth 提示 | `plan` | `adaptive_depth` | `[coordinator] draft confidence was low; requesting additional steps for deeper investigation` | Planner | `adaptive_depth.go` |
| Adaptive Depth 去重终止 | `plan` | `adaptive_depth_repeated_plan` | `[coordinator] adaptive depth replanner repeated a seen plan; stopping deeper investigation` | Planner | `adaptive_depth.go` |
| Plan Critic 审查 | `plan_critic`（`plancritic.TraceAction`） | — | 由 `plancritic.ApplyResult` 写入，含结构化 issue 列表 | Critic | `coordinator_audit.go` → `internal/plancritic` |
| 工具执行（Research/Execute） | 工具名（如 `search_text`） | `buildStepQuery(step)`（结构化，按 action 拼关键字段） | 正常：`[researcher]/[executor] <tool observation>`；失败：`[...] fatal error: ...` 或工具自身错误信息 | Researcher / Executor | `dag_scheduler.go: runBatchParallel/runBatchSerial` |
| 高风险工具拒绝/未执行 | 工具名 | `buildStepQuery(step)` | `[...] skipped: action was previously rejected by the user` 或 `blocked before execution: approval handler unavailable` | Researcher / Executor | 同上 |
| PromptInjectionDetector 审计（记忆） | `prompt_injection_detect` | — | `promptguard.NewAuditTrace("historical_memory", ...)` | Planner | `prompt_guard.go` |
| PromptInjectionDetector 审计（证据） | `prompt_injection_detect` | — | `promptguard.NewAuditTrace("research_output", ...)` | Researcher/Executor | `prompt_guard.go` |
| EvidenceRelevanceFilter 审计 | `evidence_relevance_filter` | — | `evidencefilter.NewAuditTrace(...)` | Researcher/Executor | `evidence_filter.go` |
| EvidenceConflictResolver | `evidence_conflict_resolve`（`types.TraceActionEvidenceConflict`） | `evidenceconflict.Fingerprint(sources)` | 冲突列表 | Researcher | `evidence_conflict.go` |
| SourceCredibilityScorer | `source_credibility_score`（`types.TraceActionSourceCredibility`） | 冲突 fingerprint | 可信度评分 | Researcher | `evidence_conflict.go` |
| Write | `write` | `writer` | `[writer] Draft confidence: <level> \| Summary: <summary>`；失败：`[writer] synthesis error: ...` | Writer | `agent_dispatch.go: runWritePhase` |
| Verify Draft Checkpoint | `verify_draft` | `verifier_draft_checkpoint` | 序列化的 `verifierDraftCheckpoint`（draft+evidence+executionComplete） | Verifier | `verifier_checkpoint.go` |
| Verify（最终） | `verify` | `verifier` | `[verifier] supported=<bool> confidence=<level> \| Summary: <summary>`；失败：`[verifier] final verification error: ...` | Verifier | `coordinator_audit.go` |
| 工作流路由决策 | `multiagent_workflow_route` | `<Effective workflow>` | 序列化的 `workflowRouteDecision{Configured,Effective,Reason}` | Planner | `agent_dispatch.go: appendWorkflowRouteTrace` |
| Runtime 灰度选择 | `multiagent_runtime_selection` | `<Runtime>` | 序列化的 `runtimeSelection{...,Bucket,Percent,Source}` | Planner | `runtime_canary.go` |
| Team 配置变更 | `multiagent_team_config_change` | `<ResumeConfigPolicy>` | 序列化的 `teamConfigChange{Previous,Current,Policy}` | Planner | `team_snapshot.go` |
| DAG 运行时 Checkpoint | `multiagent_workflow_checkpoint` | `<Workflow>` | 序列化的 `WorkflowRuntimeCheckpoint`（原地覆盖同 digest 的旧记录，不追加新 trace 条目） | Planner | `workflow_runtime_checkpoint.go` |
| 在线改进实验选择 | `harness_refine_selection` | `<lesson_id>` | 序列化的 `RefineSelection{...,Bucket,Percent,Source}` | Planner | `refine_canary.go` |

> 所有写入 `task.Trace` 的条目都会递增 `task.StepCount`，**除了** `upsertWorkflowRuntimeCheckpoint` 对已存在的同
> digest checkpoint 做"原地覆盖"时（不新增条目，不额外递增 `StepCount`）。

---

## 11. 导致失败 / 部分完成 / 降级的分支条件汇总

| # | 触发条件 | 代码位置 | 结果 |
|---|---|---|---|
| 1 | `e.Coordinator == nil` | `orchestrator/multiagent.go: runMultiAgentNext` | 返回 error，任务不启动 |
| 2 | `teamsConfigForTask` 找不到 `task.Team` 对应配置 | `coordinator.go: Coordinator.Run` | `task.Status=Failed`，返回 error |
| 3 | 当前 team `Lifecycle==retired` | `team_snapshot.go: enforceTeamLifecycleResumePolicy` | `task.Status=Partial`，`unresolved+=team_retired`，**`Run` 返回 `nil`** |
| 4 | team 配置 digest 变化且 `ResumeConfigPolicy==require_match` | `team_snapshot.go: enforceTeamConfigResumePolicy` | `task.Status=Partial`，`unresolved+=team_config_changed`，**`Run` 返回 `nil`** |
| 5 | Planner/Replanner LLM 调用失败、JSON 校验失败、参数修复失败、技能白名单拒绝 | `coordinator_plan.go`/`coordinator_skills.go` | 返回 error，`task.Status=Failed`（经由调用方设置） |
| 6 | Reviewed workflow 下 Critic 重规划耗尽（收敛失败或超过 `maxReplans`） | `coordinator_audit.go: requireCriticApproval` | 返回 error，`task.Status=Failed` |
| 7 | 高风险工具无 `SuspendForApproval` 回调 | `dag_scheduler.go: runBatchSerial` | 该批次 `anyFailed=true`，记录失败 trace；若重规划也无法绕开，最终 `task.Status=Partial`（`execution_step_failed`） |
| 8 | 用户拒绝某高风险 action | `runBatchSerial` + `SuspendForApproval` | 该 step 失败，之后同一 action 永不再问（`userRejectedActions` + `dropRejectedSteps`） |
| 9 | `task.ToolBudget<=0` 或 `tokenBudgetExhausted(task)` | `dag_scheduler.go: runResearchPhase` | `result.Complete=false`，`Reason=tool_budget_exhausted`/`token_budget_exhausted`，最终可能 `task.Status=Partial` |
| 10 | 工具步数达到 `task.MaxSteps` | `runResearchPhase` | `Reason=max_tool_steps_reached`，同上 |
| 11 | `ctx.Done()` 在 Research 阶段触发 | `runResearchPhase` | `Reason=context_cancelled`，立即 `return`，上层把 `task.Status` 保持不变由调用方处理（Legacy 循环里紧接着 `select{ case <-ctx.Done(): return ctx.Err() }` 会把 error 原样返回） |
| 12 | Writer 输出未通过质量校验（连续 2 次） | `agent_dispatch.go: runWritePhase` | `task.Status=Failed`，`task.FinalAnswer=invalidAnswerFallback` |
| 13 | Verifier Draft 生成/质量校验失败（连续 2 次） | `coordinator_audit.go: runVerifyPhase` | `recordVerifierFailure(retryable=false)` → `task.Status=Failed` |
| 14 | Verifier checkpoint 持久化失败（`PersistTask` 报错） | `runVerifyPhase` | `recordVerifierFailure(retryable=false)` → `task.Status=Failed` |
| 15 | Verifier 最终 `Verify` 调用失败 | `runVerifyPhase` / `resumeVerifierCheckpoint` | `recordVerifierFailure(retryable=true)` → `task.Status=Partial` + `unresolved+=final_verification_retry_required`（**可恢复**） |
| 16 | `output.Supported==false` 或执行未完整 | `applyFinalVerificationOutput` / Legacy 主循环末尾 | `task.Status=Partial`，`unresolved` 追加对应原因（`final_answer_not_fully_supported` 或具体 `executionReason`） |
| 17 | DAG 节点执行异常（含工具异常、条件评估失败、结果校验失败） | `workflow_runtime.go: WorkflowRuntime.Run` | 包装为 `*WorkflowNodeError`；`write`/`verify` 节点的失败若已把 `task.Status` 设为 `Failed`，`runResearchWorkflowDAGFromPlan`/`runReviewedWorkflowDAGFromPlan` 会**吞掉**这个 Go error（`return nil`），对外表现为"成功返回但任务失败" |
| 18 | DAG Research 节点检测到 `research_replan_escalated_to_reviewed` | `research_workflow_runtime.go` | **仅 Adaptive+DAG 分支**：`errors.As` 识别后降级为 `RuntimeLegacy` 重跑；**固定 Research+DAG 配置**：原样报错，无降级（见 §12） |
| 19 | Context 在 DAG 层级执行前被取消 | `workflow_runtime.go: Run` | 直接返回 `ctx.Err()`，checkpoint 保留在最后一次成功落盘的状态 |
| 20 | `ExecutionAdmissionChecker.CheckExecutionAdmission` 拒绝 | `types/execution_admission.go` + `agent_dispatch.go: executeWorkflowStep` | 返回 `types.ErrExecutionAdmission`（或原始 `context.Canceled/DeadlineExceeded`），该 step 执行失败，走正常的失败/重规划路径 |
| 21 | Admission 绑定深度 `>=8` 层嵌套 | `types/execution_admission.go: BindExecutionAdmission` | 返回 `ErrExecutionAdmission`，防止无限递归绑定 |

---

## 12. 已知限制与可疑点

> 本节如实记录阅读过程中的疑点，不代表一定是 bug，部分可能是刻意的设计权衡；下次人工审查建议逐条确认。

1. **`dag_scheduler.go` 命名误导**：该文件实际承载的是 Legacy 运行时和 DAG 运行时**共用**的并行/串行批次执行逻辑
   （`runResearchPhase`/`runBatchParallel`/`runBatchSerial`/`partitionBatch`），并非 DAG 图调度器本身（真正的 DAG
   调度在 `workflow_runtime.go`）。纯命名/文件组织问题，但容易让后续维护者误判代码边界。

2. **`WorkflowRuntime.MaxConcurrency` 在生产路径上形同虚设**：`runResearchWorkflowDAGFromPlan`/
   `runReviewedWorkflowDAGFromPlan` 都显式传 `MaxConcurrency: 1`。目前三张静态图都是"每层恰好一个有效节点"的线性
   链（`WorkflowAdaptive` 的两条分支虽然同属 `plan` 的下一层，但由互斥的 `RouteResearch`/`RouteReviewed` 条件保证
   同一次运行只有一个会被激活），所以并发参数当前没有实际发挥作用。如果未来图变复杂（例如同层出现多个真正可并行
   的节点），需要记得同步调整这个硬编码值。

3. **固定 Research/Reviewed workflow 的 DAG 路径没有 escalation 降级口**：`research_workflow_runtime.go` 的
   `"research"` 节点无论 `configuredWorkflow` 是什么，只要检测到执行期升级为 Reviewed 就返回
   `adaptiveDAGEscalationError`。但 `Coordinator.Run` 只在 `configuredWorkflow==WorkflowAdaptive` 的 DAG 分支里做了
   `errors.As` 识别并优雅降级到 Legacy；固定配置为 `workflow: research` + `runtime: dag` 的团队若在执行期触发同样
   的升级条件（例如 replan 后计划里出现高风险工具），会直接把这个错误当成普通失败向上抛，而不会像 Adaptive 那样
   降级或"透明转 Reviewed 继续跑"。这与错误原因字符串
   `research_replan_escalated_to_reviewed` 所暗示的语义（应该转成 Reviewed 继续执行）不完全一致——代码里根本没有
   为固定 Research+DAG 配置实现"透明转 Reviewed"的路径。建议下次确认这是已知限制还是需要补的功能。

4. **两处"断点恢复策略"阻断分支都静默吞掉内部 error**：`enforceTeamLifecycleResumePolicy`（Team 退役）和
   `enforceTeamConfigResumePolicy`（`require_match` 策略下的配置变更）在 `Coordinator.Run` 里命中时都是
   `log.Warn(...); return nil`。调用方 `runMultiAgentNext` 乃至更上层只检查 `err != nil` 的代码路径会完全看不到这两
   种情况发生过，只能通过检查 `task.Status==Partial` 并解析 `task.Unresolved` 里的魔法字符串
   （`"team_retired"`/`"team_config_changed"`）才能分辨。这是一个容易被忽视的"静默失败"模式，建议在文档/监控层面
   显式说明，或考虑未来给 `Coordinator.Run` 增加一个可区分这两种"预期内阻断"与"真正异常"的返回信号。

5. **`applyReviewedBudgetGate` 的 reason 字符串覆盖问题**：当 `ReviewedMinRemainingLLMCalls` 和
   `ReviewedMinRemainingTokens` 两个预算回退条件同时触发时，由于是顺序 `if`（无 `else`），最终 `decision.Reason`
   只保留 `budget_fallback:tokens:` 版本，`llm_calls` 维度的回退原因会被覆盖丢失。不影响功能结果（`Effective` 始终
   正确地回退为 `Research`），但影响可观测性（trace/metrics 里记录的 `reason` 不完整）。

6. **`researchDAGEvidencePayload.restoreEvidence` 对损坏证据引用的容错不对称**：`TraceIndex` 越界或
   `task.Trace[idx].Action` 与引用不匹配时，若该证据原本 `Failed==true` 只打 warn log 并跳过；若 `Failed==false`
   则直接返回 error 导致整个 write/verify 节点失败。这个不对称设计的意图可能是"失败证据丢了无所谓，成功证据丢了
   必须报错"，但如果未来某个工具把失败结果错误标记为 `Failed=false`（或反之），会表现出不一致的恢复行为，值得关注。

7. **三套"重试/扩展"计数器彼此独立、无全局预算约束**（详见 §7.3 的表格）：执行失败重规划（硬编码上限 3）、
   Critic 拒绝重规划（默认上限 1，可配到 5）、Adaptive Depth 扩展（默认上限 2，可配到 5）三者互不感知对方的计数。
   理论最坏情况下一次任务可能在三者的乘积规模上消耗 LLM 调用（例如每次 Adaptive Depth 扩展内部又各自触发一轮
   执行失败重规划和 Critic 拒绝重规划）。虽然 `ToolBudget`/`TokenBudget`/`MaxSteps`/`LLMCallBudget` 能兜底，
   但没有一个"全局重试预算"统一约束这三套机制的组合上限，纯粹依赖各预算字段的配置是否足够保守。这是成本/性能
   角度值得关注的设计点，不一定是 bug。

8. **Harness Refine Canary 读取的是"配置态" runtime，而非"该任务实际生效的" runtime**：`orchestrator/refine.go:
   planRefinement` 用 `teamsCfg.ActiveRuntime()`（反映当前 `teams.yaml`/进程配置）填充 `RefineGate.Runtime`，而不是
   `resolveTaskRuntime` 结合 `persistedRuntimeSelection`（即该任务历史上实际走过的 runtime）得到的结果。如果某任务
   此前已经被 DAG canary 固定为 DAG 执行，但之后运营把 `DAGCanaryPercent` 调低或 `Runtime` 改回 `legacy`，resume
   该任务时 `RefineGate.Bucketed()` 会按"配置态 Legacy"判断，可能让一个实际在跑 DAG 的任务又被 refine overlay
   命中——这与代码注释 "Refinements never stack with the DAG canary" 的意图可能存在偏差。由于两套 canary 分别维护
   在 `multiagent`/`orchestrator` 两个包里、状态来源不一致（一个读 persisted trace，一个读实时配置），建议下次
   复核这是否是已被接受的边界情况（概率极低且后果有限：只是多了一次 harness 评估/overlay，不影响正确性）还是
   需要让 `planRefinement` 改用 `resolveTaskRuntime` 的结果。

9. **DAG checkpoint 恢复时把历史 `Failed` 节点重置为 `Pending`**：`restoreWorkflowExecution` 对
   `WorkflowNodePending/Running/Failed` 一律统一映射为 `Pending`，即"失败即重跑"，不保留上次失败的具体原因（虽然
   `Errors` map 会在下一次该节点真正失败时被覆盖写入，但恢复瞬间看不到"这个节点之前失败过"这一事实，只能从
   旧 trace 里翻查）。这是刻意的简化（恢复语义就是"重试"），但如果需要做"失败原因趋势分析"，当前的 checkpoint
   设计不直接支持。

10. **`Workflow` 条件常量命名与 Adaptive 六节点图的实际使用方式不完全对齐**：`BuildWorkflowGraph(WorkflowAdaptive)`
    构建的六节点图（含 `RouteResearch`/`RouteReviewed` 两条互斥分支）目前只用于 `annotateWorkflowGraph` 计算
    digest 写入可观测性数据，并不会被真正的 `WorkflowRuntime.Run` 调度执行（实际调度总是落在三节点或四节点的固定
    图上，见 §1.3 结尾的说明）。这不是功能缺陷，但第一次读代码容易误以为 Adaptive 的运行时调度是在六节点图上做
    条件分支，实际并非如此。

---

## 13. 关键函数/文件速查索引（便于下次继续开发时跳转）

- 入口：`internal/orchestrator/multiagent.go: runMultiAgentNext`、`CanResumeTask`
- 在线改进实验：`internal/orchestrator/refine.go: planRefinement / applyOverlay / assessAsync`
- Coordinator 主控：`internal/multiagent/coordinator.go: Coordinator.Run / runLegacyWorkflow`
- Plan：`coordinator_plan.go`、`planner_agent.go`、`coordinator_skills.go`、`coordinator_audit.go`
  （`critiqueResearchPlan`/`requireCriticApproval`）
- Research/Execute：`dag_scheduler.go`（`runResearchPhase`/`runBatchParallel`/`runBatchSerial`/`partitionBatch`）、
  `coordinator_retrieval.go`（JIT 相关）、`agent_dispatch.go`（`executeWorkflowStep`/`runWritePhase`）、
  `researcher_agent.go`
- Verify：`coordinator_audit.go: runVerifyPhase`、`verifier_agent.go`、`verifier_checkpoint.go`
- DAG 运行时：`workflow_graph.go`、`workflow_runtime.go`、`workflow_runtime_checkpoint.go`、
  `research_workflow_runtime.go`、`reviewed_workflow_runtime.go`、`adaptive_workflow_runtime.go`
- 自适应深度与路由：`adaptive_depth.go`、`teams.go`（`resolveWorkflow`/`resolveAdaptiveWorkflow`）
- Team 配置与生命周期：`teams.go`、`teams_cache.go`、`team_overlay.go`、`team_snapshot.go`、`team_health.go`、
  `team_lifecycle_manager.go`、`team_lifecycle_audit.go`、`runtime_canary.go`、`refine_canary.go`
- 横切机制：`prompt_guard.go`、`evidence_filter.go`、`evidence_conflict.go`，底层实现在
  `internal/promptguard`、`internal/evidencefilter`、`internal/evidenceconflict`、`internal/sourcecredibility`、
  `internal/plancritic`、`internal/types/execution_admission.go`
- 质量闸门：`answer_quality.go`
- 相关测试文件（按覆盖范围，非穷举）：`jit_retrieval_test.go`（JIT 路由/跟进检索）、
  `parallel_batch_test.go`/`parallel_batch_quickfix_test.go`/`coordinator_concurrency_test.go`（并行批次执行语义）、
  `tool_argument_repair_test.go`（参数修复+审批覆盖优先级）、`workflow_routing_test.go`（Adaptive 路由矩阵+
  resume escalation）、`plan_critic_test.go`/`critic_veto_regression_test.go`（Critic 把关）、
  `replanner_feedback_test.go`（Replanner 读取 Critic 反馈）、`memory_conflict_test.go`（记忆冲突解决时序）、
  `execution_admission_test.go`（Admission 绑定）、`coordinator_escalation_test.go`（Adaptive DAG escalation）、
  `detached_persistence_scope_test.go`（`persistTaskDetached` 的租约/请求作用域隔离）、
  `writer_failure_test.go`（Writer 失败标记任务失败而非伪装成功）、`regression_fixes_test.go`（历史回归点集合）。
