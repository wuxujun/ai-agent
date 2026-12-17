# 工作台 Prompt 管理设计方案

## 1. 功能范围

工作台顶部导航增加第三项「Prompt 管理」，位于「审批待办」之后。当前租户在设置中完成「租户 Prompt Team 初始化」后，入口立即出现，刷新页面或重新登录后仍可使用。移动端的账号导航同步显示该入口。

列表和详情支持查看当前租户获准使用的 Team Prompt、标签和历史版本，正文和版本元数据均来自 Langfuse。工作台可编辑最新版本的正文并保存为新版本。标签发布和回滚继续在 Langfuse 中操作。

| 页面 | 内容与交互 |
| --- | --- |
| 设置 `#/settings` | 显示初始化状态、上次完成时间和处理数量。成功后提供「打开 Prompt 管理」，已开通租户可再次运行初始化以补齐新增 Prompt。 |
| 列表 `#/prompts` | 显示 Prompt 名称、关联 Team 和角色、最新版本与已有标签。按 Team 或名称筛选，支持翻页和刷新。 |
| 详情 `#/prompts?name=…&version=…` | 默认打开最新版本，可从历史版本中切换。展示标签及原始正文，聊天 Prompt 按消息顺序显示。在最新版本视图中可编辑正文。 |

## 2. 启用条件与初始化

现有接口 [`POST /api/tenant/prompt/init`](../internal/api/prompt.go) 从登录身份取得租户，筛选允许使用的 Team，再初始化 `tenants/<tenant_id>/<prompt_name>` 下的副本。当前响应包含处理数量，后端尚无可持久查询的初始化完成记录。现有导航和设置位于 [Console 静态资源](../internal/api/console_assets)。

增加服务端初始化完成记录，以「租户 ID + Langfuse 项目标识」为键。项目标识建议取规范化 Host 与 Public Key 的指纹，记录完成时间和处理数量。更换 Secret Key 时延续原记录。如果更换 Public Key，即使仍在同一项目，也需要重新确认一次。记录保存在配置的 Store 中。SQLite 和 PostgreSQL 使用独立表，Redis 使用租户及项目隔离的持久键并沿用部署的持久化策略，Memory 用于进程内开发和测试。

启用条件为：当前身份具有租户、Langfuse 已启用且凭证齐备、当前租户至少存在一个允许访问的已命名 Team Prompt，且该租户和当前 Langfuse 项目已有完成记录。每次查询和初始化使用一致的配置快照，避免热更新期间将旧项目的结果写到新项目下。

| 状态 | 导航和设置行为 |
| --- | --- |
| 尚未初始化 | 隐藏入口，设置提示初始化。打开详情或列表直链时显示提示并提供设置链接。 |
| 首次初始化进行中或失败 | 入口保持隐藏。失败时显示处理数量并允许重试，已创建的远端副本由重试复用。 |
| 初始化成功 | 至少有一个待处理 Prompt，且全部按现有选择器在 Langfuse 中确认成功后写入完成记录。状态刷新后显示入口。 |
| 已开通后再次初始化失败 | 保留之前的完成记录，在设置显示本次失败。列表中新增或被删除的 Prompt 显示缺失状态。 |
| 无可用 Team Prompt、配置不可用或状态存储故障 | 隐藏入口，设置显示对应原因。零条目的成功响应只表示没有初始化对象。 |
| 已开通但 Langfuse 临时故障 | 保留入口和完成记录，数据页显示加载错误与重试按钮。 |

初始化成功响应应在完成记录提交后返回。首次写记录失败时返回可重试错误，重试时重新向 Langfuse 确认已有副本。初始化检查使用实时远端结果，避免把运行时缓存当作本次成功的依据。同一租户和项目的并发初始化应串行处理。单实例可复用现有初始化互斥，多实例需要共享存储租约，等待和远端调用沿用请求超时。

**已有租户的升级行为**：历史初始化没有持久凭证。升级后在设置中运行一次原有的幂等初始化，确认已有 Prompt 后即可开通，并保留已有版本。单个 Prompt 的存在只能证明该资源存在。

## 3. 接口与 Langfuse 读取

| ai-agent 接口 | 行为 |
| --- | --- |
| `GET /api/tenant/prompt/status` | 返回 `enabled`、`state`，以及可用的 `initialized_at` 和处理数量。读取当前配置、允许的 Team 及完成记录，可独立于 Langfuse 网络响应。 |
| `POST /api/tenant/prompt/init` | 复用现有初始化接口及响应字段，处理完成后提交状态。 |
| `GET /api/tenant/prompts?team=&q=&page=&limit=` | 根据当前租户允许的 Team 推导 Prompt 名称，排序、筛选及分页后，从 Langfuse 读取对应元数据。 |
| `GET /api/tenant/prompts/detail?name=&version=` | `name` 为配置中的原始名称，由后端校验并转换成租户名。返回可选版本和选定版本的正文，省略 `version` 时读取 `latest`。 |
| `PATCH /api/tenant/prompts/detail?name=` | 校验当前租户和 Team 权限。请求包含 `base_version` 和 `prompt`。文本 Prompt 接收字符串，聊天 Prompt 按顺序接收可编辑消息的正文数组。成功创建返回 `201`，正文相同返回 `200`，基准版本过期返回 `409`。 |

列表候选集由 `teams.yaml` 和当前租户的 Team 访问范围确定，由服务器对候选名称排序、去重和分页，再通过 `GET /api/public/v2/prompts?name=…` 查询该页的每个租户 Prompt。对远端返回名做完整名称匹配。共享 Prompt 名称只显示一行，列出该租户可见的 Team 和角色。最新版本、标签与历史版本号取自 Langfuse 元数据，确认为空的查询可显示「Prompt 缺失」。对每页条目数、出站并发、请求时长和响应大小设置上限。 [Langfuse API 参考](https://api.reference.langfuse.com/) · [Langfuse Prompt 列表参数](https://langfuse.com/faq/all/list-prompts-by-label)

详情通过 `GET /api/public/v2/prompts/{name}` 读取。用明确的版本号或 `label=latest` 选择版本，并传 `resolve=false` 获取原始内容，保留其中的引用标签，避免将引用的其他 Prompt 正文带入租户详情。后端校验返回名称和版本，按文本或聊天结构返回经过筛选的字段。现有 [`ResolveStrict`](../internal/promptmanager/client.go) 共用运行时缓存、会将内容转为执行用字符串，管理页新增结构化读取方法，复用现有 HTTP 传输和大小限制。 [Langfuse API 参考](https://api.reference.langfuse.com/) · [Langfuse 版本和标签规则](https://langfuse.com/docs/prompt-management/features/prompt-version-control)

| 场景 | API 行为 |
| --- | --- |
| 登录过期或缺少租户身份 | 分别返回 `401` 或 `403`。 |
| 有租户身份但尚未完成初始化 | 列表和详情返回 `403` 及稳定的错误码 `prompt_management_not_initialized`。 |
| 名称超出允许范围，或授权名称及版本在 Langfuse 中缺失 | 详情统一返回 `404`，越权名称在出站请求前拦截。 |
| 版本号、分页参数非法 | 返回 `400`。 |
| 本地配置或状态存储不可用、远端失败、远端超时 | 分别返回 `503`、`502`、`504`。远端限流作为可重试错误处理。 |

## 4. 租户隔离与页面状态

- 复用当前 Console 会话、API 鉴权及初始化写请求的 CSRF 校验。列表和详情每次都重新校验启用状态与 Team 访问范围，租户身份只由认证上下文提供。浏览器只访问 ai-agent，Langfuse 凭证保留在服务端。
- 通过 [`TenantPromptName`](../internal/promptmanager/tenant.go) 构造并校验作用域。Prompt 名称可以含斜杠，前端用查询参数传递名称，由后端对 Langfuse 路径参数作一次编码。同步使用当前 Team 访问范围，撤销 Team 后该 Team 独有的 Prompt 从列表和详情中即时收回访问。
- Langfuse 请求沿用配置主机、私网访问策略、禁重定向和超时。管理页正文以纯文本渲染，响应标记为 `Cache-Control: no-store`。浏览器只在当前会话内保存启用状态和页面数据，退出时清理。日志和 Trace 使用计数、耗时及错误分类，Prompt 正文、远端响应体和凭证留在请求处理范围内。
- 登录后异步读取启用状态，任务页和审批待办可以先加载。初始化完成后刷新启用状态并更新导航，即使用户已切换到其他路由也只更新当前同一会话。Prompt 页使用现有路由请求防护，旧请求结果随路由或会话切换失效。
- 初始化记录只控制工作台管理能力。任务执行沿用当前租户优先的解析策略和任务级版本固定规则。管理页展示的最新版本与 Team 配置选择器分别标示，方便核对运行配置。

## 5. 实施与验收

1. 为当前 Store 增加初始化状态读写，接入已有初始化流程和状态 API。验证首次部分失败、空集合、写入失败、重试、并发、重启及 Langfuse 项目切换。
2. 实现 Langfuse 元数据和正文读取及租户列表、详情接口。用 `httptest` 验证完整名称匹配、含斜杠名称、历史版本、引用标签、错误映射及跨租户请求。补充 [HTTP 请求样例](../Sample/agent-api.http)，验证收回 Team 权限后旧直链也被拒绝。
3. 接入顶部和移动端入口、设置状态、列表与详情。浏览器验收覆盖未开通、初始化成功立即显示、刷新和重新登录、旧租户重新确认、直接访问未开通页面、空列表、Langfuse 超时及不同租户登录，回归任务和审批待办。
4. 实施时运行 `go test ./...`，对 API、初始化和状态存储运行竞态测试，并运行 `tests/console` 下的浏览器测试。在目标 Langfuse 部署上用测试租户确认版本、鉴权和原始正文读取契约。

## 6. 正文编辑

保存前读取当前最新版本，并核对用户打开编辑器时的版本号。初始化与保存共用租户和 Langfuse 项目级租约，共享存储的工作台实例串行写入。直接通过 Langfuse 写入的客户端由 Langfuse 处理并发。

保存保留聊天消息的角色、顺序和占位符，也保留 Prompt 配置。Langfuse 为新版本赋予 `latest`，发布标签继续指向原版本。Team 配置选择 `latest` 时，后续任务可使用新版本。运行中的任务继续使用固定版本。 [Langfuse 版本和标签规则](https://langfuse.com/docs/prompt-management/features/prompt-version-control)

正文编辑可以保留或移除原有 Langfuse 引用。新增及修改引用通过 Langfuse 的项目权限管理，避免工作台写入会解析到其他租户正文的引用。版本冲突时编辑器保留草稿，并提供在新标签页查看最新版本的入口。 [Langfuse Prompt 引用规则](https://langfuse.com/docs/prompt-management/features/composability)
