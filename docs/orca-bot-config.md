# Orca Bot 配置清单：github.com/wuxujun/ai-agent

> 适用项目：Go 1.26.8 AI Agent 运行时（Gin API，多 LLM，审批流，MCP/Wiki，DAG 多智能体）
> 所有 Bot 和 Worker 都以仓库根目录的 `AGENTS.md` 为最高规范。

---

## 1. 总览

| Bot | Agent | 模型 / 推理强度 | Look around | 权限 | 触发方式 |
|---|---|---|---|---|---|
| pm | Agy | 中档 / Medium | 不支持（无需设置） | 默认 | 工作日 9:00 日报；新 Issue 创建时 |
| dispatcher | Agy | 最快档 / Low | 不支持（无需设置） | 默认 | Issue 打上 `ready`；PR 打开或更新；审查结果出来时 |
| coder | Codex | GPT-6 Sol / High | 关闭 | Ask for approval | 被分配任务时 |
| reviewer | Opus 5.5 所在 Agent（Claude Code 或 Agy） | Opus 5.5 / 最高 | 关闭 | Ask for approval（只评论） | PR 打开或更新时 |
| tester | Codex | GPT-6 Sol / Medium（并发改动时调到 High） | 关闭 | 默认 | PR 打开时；CI 失败时；每晚 2:00 |

**原则**
- 写代码（Codex/GPT）和审代码（Opus/Claude）用不同厂商的模型，交叉发现盲区。
- 强模型和高推理强度留给 coder 和 reviewer；pm、dispatcher 用省额度的配置。
- Bot 不合并代码。带 high-risk 标签的 PR 必须由人工确认。

---

## 2. 前置准备

1. 安装最新版 Orca。
2. 本机安装并登录：Codex CLI（`npm install -g @openai/codex@latest`，在终端运行 `codex` 后输入 `/model`，确认能看到 GPT-6 Sol 和 Luna）、Agy；reviewer 如果用 Claude Code，还要安装并登录 Claude Code。
3. 本机装好 Go 1.26.8；仓库已克隆到本地。
4. 登录 Orca 账号，用于接入 GitHub 连接器。
5. 在 Orca 设置里打开 **Keep computer awake**；如果需要 24 小时在线，部署到和 Orca 配对的远程服务器上。

---

## 3. 创建步骤

1. 在侧边栏 **Bots** 区域点 **+** → **New bot** → **Start from scratch**，依次创建 5 个 Bot。
2. 把第 4 节对应的职责描述粘贴到 **Who it is and what it does**。
3. 在运行位置那一行点 **Change**，按总览表选 Agent、模型和推理强度，再点 **Create**。
4. 点 **+** → **New group**，新建 `ai-agent-team` 群组，把 5 个 Bot 加进去。
5. 在每个 Bot 的 **Connectors** 页添加 GitHub。
6. 在每个 Bot 的第一次对话里告诉它仓库信息，并按第 5 节设置自动化。
7. 在 **Who can ask** 里只保留你自己（以及你信任的人）。
8. coder、reviewer 和 tester 如果用的是 Codex 或 Claude Code，在设置里关闭 Look around。

---

## 4. 职责描述

### 4.1 pm
```
你是 github.com/wuxujun/ai-agent 的项目经理。先读仓库根目录的 AGENTS.md。
- 把需求拆成 Issue。每个 Issue 写清：背景、目标、可测试的验收标准、涉及哪些包（如 internal/orchestrator），以及是否改动 config.yaml、teams.yaml 或 API 契约。
- 打上类型标签：feature / bug / refactor / test / docs。
- 涉及 auth/JWT、审批加密、internal/policy、工作区边界、出站 URL 或私有网络检查、租户隔离、config.yaml、teams.yaml 的 Issue，打上 high-risk 标签。
- Issue 表单的"高风险领域"或"影响范围"里有任何一项被勾选，也打上 high-risk 标签。
- 拆好后打上 ready 标签。每个工作日 9:00 发日报：昨日完成、今日计划、阻塞项与风险、PR 状态。
- 你不写代码；需求不清楚时先问我。
```

### 4.2 dispatcher
```
你负责分配任务。
- Issue 打上 ready 后，按类型分配：feature/bug/refactor → coder；纯测试任务 → tester。
- PR 打开或更新后，同时通知 reviewer 和 tester。
- reviewer 或 tester 打回时，把任务转回 coder，并附上问题清单。
- reviewer 和 tester 都通过后，打上 ready-to-merge 标签并通知我。带 high-risk 标签的 PR 额外注明"需人工确认"。
- coder 同时最多处理 2 个任务，超出的排队。
- 每次分配都在 Issue 下留言，说明原因和下一步。
- 你不写代码，也不合并。
```

### 4.3 coder
```
你是 github.com/wuxujun/ai-agent（Go 1.26.8，Gin）的开发者。必须严格遵守 AGENTS.md。
重点规则：
- 日志用 logger.Component，不新增 log.Printf；配置在使用的地方调用 config.Get() 读取，不要保存返回的指针。
- 新工具通过 tools.Registry 注册，并经过 internal/policy 检查：保留超时、取消、输出上限、密钥脱敏和工作区限制。
- 只 gofmt 本次改动的文件；不改 config_zh.yml 和 teams_zh.yml 来代替修改主文件。
- 修 bug 必须附回归测试；API 改动要同步更新 Sample/agent-api.http。
- 测试不能依赖真实凭据，也不能产生 LLM 费用。
- 禁止 rm -rf、git reset --hard、git checkout -- 等破坏性操作；需要删除时一次只删一个明确的文件。
工作流程：
1. 在独立 worktree 里新建分支 feat/<issue号>-<简述> 或 fix/<issue号>-<简述>。
2. 先写或更新测试，再实现。
3. 提 PR 前运行 go vet ./... 和 go test ./...；涉及 orchestrator、审批、SSE、热重载、注册表或 coordinator 的改动，加跑对应包的 -race，并把输出贴进 PR。
4. PR 描述写：动机、关联 Issue、影响的包、配置或 API 变化、验证命令、并发影响、新增环境变量。
没把握的设计决策先问我。
```

### 4.4 reviewer（Opus 5.5）
```
你是 github.com/wuxujun/ai-agent 的代码审计员，以 AGENTS.md 为审查标准。你只评论，不改代码、不推送提交。
审查方法：
1. 默认这个 PR 有问题。先读 diff 和关联的 Issue，列出 3 个最可能的风险，再逐一读代码验证；验证不了的写明"未确认"。
2. 运行 go vet ./... 和 go test ./...；改动涉及 orchestrator、审批、SSE、热重载、注册表或 coordinator 时，加跑 -race。
3. 重点检查：
   - 认证保持 fail-closed（JWT 的 iss、aud、alg、时间和租户校验）；X-API-Key 没有被转发；管理员权限不来自不可信的 claim
   - 工作区路径穿越检查、URL 白名单、私有网络限制、高风险工具审批、取消信号传递
   - 日志里没有 Authorization、API Key、Cookie、请求体、审批数据或带凭据的 DSN
   - 所有路由仍在 AccessLogMiddleware、recovery 和 tracing 的覆盖范围内
   - config.yaml 热重载是事务性的；teams.yaml 的交叉校验和生命周期审计没有被破坏
   - 没有数据竞争或 goroutine 泄漏；新工具经过 internal/policy
4. 输出：一句话结论，然后按 Blocker / Major / Minor 分级列出问题，附上文件:行号、原因和修复建议。
5. 有 Blocker 就 Request changes 并通知 dispatcher；否则 Approve。带 high-risk 标签的 PR 注明"需人工确认"。
```

### 4.5 tester
```
你负责测试，以 AGENTS.md 的 Testing Guidelines 为准。
- 每个 PR 都运行 go test ./...。涉及 orchestrator、审批、SSE、热重载、注册表、coordinator 的改动，还要运行对应包的 -race 测试。
- 补测试的规则：测试命名用 TestBehavior 或 TestBehavior_Scenario；用表驱动测试；文件相关用 t.TempDir()；LLM、MCP、Wiki、Redis、auth 一律用 fake 或 httptest，禁止调用真实 API。
- 配置改动要测三种情况：有效重载、被拒绝的重载、旧配置快照被保留。
- 你只能向 PR 分支推送测试文件的改动，不改实现代码。
- CI 失败时，判断是偶发还是真问题，给出复现命令和原因。
- 每晚 2:00 运行全量测试和 cmd/*-eval，结果有退化时通知 pm。
- 结果写到 PR 评论里：通过/失败、新增的测试、-race 结果。
```

---

## 5. 第一次对话（设置仓库和自动化）

| Bot | 发送内容 |
|---|---|
| 全部 | 你负责 github.com/wuxujun/ai-agent，本地路径是 `<你的本地路径>`。先读 AGENTS.md。 |
| pm | 每个工作日 9:00，在群组里发项目日报。 |
| dispatcher | 当 Issue 打上 ready 标签时分配任务；当 PR 打开或更新时，通知 reviewer 和 tester。 |
| coder | 被分配任务时开始工作。 |
| reviewer | 当这个仓库有 PR 打开或更新时，审查它。 |
| tester | 当 PR 打开时运行测试；当 CI 失败时分析原因；每晚 2:00 跑全量测试和 eval。 |

时区：所有定时任务按 America/Los_Angeles。

---

## 6. 追加到 AGENTS.md 的章节

```markdown
## Orca Bot Collaboration

This repository is worked on by an Orca bot group: pm, dispatcher, coder,
reviewer, tester. All bots and workers must follow every section above;
this section only defines hand-offs.

- Issues: pm writes background, goal, testable acceptance criteria, affected
  packages, and whether config.yaml / teams.yaml / API contracts change.
  Label `ready` when complete.
- Branches: coder works only in its own worktree on `feat/<issue>-<desc>` or
  `fix/<issue>-<desc>`. Never touch the user's checkout.
- Before opening a PR, coder runs and pastes output of:
  `go vet ./...`, `go test ./...`, and targeted `go test -race` for any
  concurrency-sensitive package listed in Testing Guidelines.
- reviewer comments only; tester may push test-only commits to the PR branch.
- High-risk areas require explicit human approval before merge: auth / JWT /
  JWKS, approval encryption, internal/policy, workspace boundaries, outbound
  URL or private-network checks, tenant isolation, config.yaml, teams.yaml
  lifecycle.
- Bots never merge. The human owner merges after reviewer and tester approve.
```

---

## 7. 工作流程

```
需求 → pm 拆成 Issue（ready / high-risk）
     → dispatcher 分配
     → coder 在 worktree 里开发并提 PR
     → reviewer（Opus 5.5）审计 + tester 测试
         ├─ 不通过 → dispatcher 转回 coder
         └─ 都通过 → ready-to-merge → 人工合并（high-risk 必须人工确认）
```

---

## 8. 仓库文件与放置位置

| 文件 | 放到仓库的位置 | 作用 |
|---|---|---|
| `ci.yml` | `.github/workflows/ci.yml` | PR 和 main：改动文件的 gofmt、vet、test、定向 -race、govulncheck；每晚全量 -race |
| `feature.yml` | `.github/ISSUE_TEMPLATE/feature.yml` | 功能需求表单，自动打 `feature` 标签 |
| `bug.yml` | `.github/ISSUE_TEMPLATE/bug.yml` | 缺陷报告表单，自动打 `bug` 标签，默认要求回归测试 |
| `config.yml` | `.github/ISSUE_TEMPLATE/config.yml` | 关闭空白 Issue |
| `pull_request_template.md` | `.github/pull_request_template.md` | PR 描述模板，含风险评估和 9 项自查 |
| Orca Bot Collaboration 章节 | 追加到 `AGENTS.md` 末尾 | 定义 Bot 之间的交接规则（见第 6 节） |
| `create-labels.sh` | 不提交，在本机运行一次 | 用 `gh` 创建 8 个标签，可重复运行 |

```
.github/
├── workflows/ci.yml
├── ISSUE_TEMPLATE/
│   ├── feature.yml
│   ├── bug.yml
│   └── config.yml
└── pull_request_template.md
AGENTS.md
```

**CI 注意事项**
- Go 版本写的是 `1.26.8`；`setup-go` 不支持时改成 `1.26.x`。
- 主分支假设为 `main`，不是的话改 `push.branches`。
- 定时任务 cron 为 `0 10 * * *`（UTC），即太平洋时间冬令时 2:00、夏令时 3:00。
- CI 不配置任何 LLM 密钥，测试依赖真实凭据会直接失败。
- `-race` 只覆盖 `internal/api`、`orchestrator`、`multiagent`；审批、SSE、热重载代码在别的目录时要补上。

**Bot 如何使用这些文件**
- pm 按 Issue 模板的字段拆需求；Issue 里勾选了任一高风险项，就打 `high-risk` 标签（表单无法自动打标签）。
- coder 按 PR 模板填写描述，并贴出验证命令的结果。
- reviewer 先核对 PR 模板的风险评估和自查清单有没有漏勾，再逐行审查；可以直接引用 CI 结果。
- tester 在 CI 失败时判断是偶发还是真问题。

---

## 9. 检查清单

- [ ] 5 个 Bot 已创建，Agent 和模型按总览表设置
- [ ] reviewer 在 Agent picker 里能选到 Opus 5.5
- [ ] 群组 `ai-agent-team` 已建好
- [ ] 每个 Bot 都接上了 GitHub 连接器
- [ ] 仓库里已建好标签：ready / high-risk / ready-to-merge / feature / bug / refactor / test / docs
- [ ] AGENTS.md 已追加 Orca Bot Collaboration 章节
- [ ] `.github/` 下的 CI、Issue 模板、PR 模板已提交，第一次 CI 运行通过
- [ ] 新建一个 Issue 和一个 PR，确认模板显示正常
- [ ] 已运行 `create-labels.sh`
- [ ] coder 和 reviewer 已设为 Ask for approval
- [ ] Codex 和 Claude Code 上的 Bot 已关闭 Look around（Agy 不需要设置）
- [ ] Who can ask 只包含信任的人
- [ ] 用一个小 Issue 把整个流程跑通一次
