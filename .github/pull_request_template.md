<!--
PR 模板：github.com/wuxujun/ai-agent
请按 AGENTS.md 填写。不要粘贴 API Key、Authorization 头、Cookie、审批数据或带凭据的 DSN。
-->

## 关联 Issue
Closes #

## 动机
<!-- 为什么改？解决了什么问题？ -->

## 改动说明
<!-- 描述行为上的变化，不只是写“修复 bug”。 -->

## 影响的包
<!-- 例如：internal/orchestrator, internal/tools -->

## 配置与契约变化
- [ ] 无
- [ ] `config.yaml`（注明是否支持热重载，还是需要重启）
- [ ] `teams.yaml`（已确认交叉校验和启动校验通过）
- [ ] API 请求或响应变化（已更新 `Sample/agent-api.http`，并在下方附示例）
- [ ] 新增环境变量：
- [ ] 数据迁移：

<!-- API 变化时，在这里附上请求和响应示例 -->

## 风险评估
- [ ] 涉及高风险领域（认证、审批加密、internal/policy、工作区边界、出站 URL 或私有网络、租户隔离）→ 需打 `high-risk` 标签，合并前人工确认
- [ ] 审批风险等级有变化
- [ ] 涉及并发（orchestrator、审批、SSE、热重载、注册表、coordinator）

并发影响说明：
<!-- 涉及并发时，说明共享状态、锁、channel、取消信号是怎么处理的 -->

## 验证
<!-- 贴出实际执行的命令和结果摘要 -->
```bash
go vet ./...
go test ./...
# 涉及并发时：
go test -race ./internal/<pkg>/...
```

## 自查清单
- [ ] 只对本次改动的 Go 文件运行了 gofmt
- [ ] 日志使用 `logger.Component`，没有新增 `log.Printf`
- [ ] 配置通过 `config.Get()` 在使用时读取，没有保存返回的指针
- [ ] 新工具通过 `tools.Registry` 注册，并经过 `internal/policy`
- [ ] Bug 修复附带了回归测试
- [ ] 测试不依赖真实凭据，也不会产生 LLM 费用
- [ ] 日志和错误信息里没有密钥、请求体或上游原始响应
- [ ] 没有提交 `.env`、数据库文件、`data/` 或 `workspace/` 的内容
- [ ] 没有使用破坏性的删除或 Git 命令
