# AI Agent 打包与安装手册

本手册适用于主服务 `cmd/server`。发布包包含 Server、嵌入式控制台、`config.yaml`、`teams.yaml`、随包 Skill、配置示例、构建清单与本手册。Linux 包另附 systemd 单元。目标机无需安装 Go。SQLite 为单节点默认存储，PostgreSQL、Redis、Docker 执行沙箱、Wiki/MCP 和 OTel 按部署需求单独配置。

## 1. 构建与正式发版

从仓库根目录执行。构建机需要 `go.mod` 声明的 Go 版本或兼容的更新版本、Bash、`tar`、`zip`（构建 Windows 包时）以及 `sha256sum` 或 `shasum`。在 Git 检出目录构建可记录源提交与工作区状态。

```bash
go test ./...
go vet ./...
./build.sh --version v1.0.0-rc.1
# 只构建指定平台时使用另一输出目录
./build.sh --version v1.0.0-rc.1 --platform linux/amd64,linux/arm64 --output dist/linux-rc
```

默认构建 Linux 和 macOS 的 amd64、arm64，以及 Windows amd64。每个平台生成解包目录、`.tar.gz` 或 `.zip`、同名 `.sha256` 文件。脚本会拒绝覆盖已有包。构建中断后，可换新输出目录重试。解包后查看 `build-provenance.json`，确认版本、提交、平台及 `git_dirty`。正式包应来自已通过 CI 的干净提交。

GitHub Actions 的发布工作流位于源码仓库的 `.github/workflows/release.yml`。推送 `v*` 标签或在 Actions 页面手动派发后，工作流先运行 CI，再调用 `build.sh`，生成五个平台的资产与汇总 `SHA256SUMS` 并发布。带 `-rc.1` 等预发布标识的版本会被标为预发布。GitHub 资产名省略版本号，例如 `ai-agent-linux-amd64.tar.gz`。首次正式发版前确认版本号、发布权限和分发许可。若计划对外分发，还应确认第三方组件的许可和声明要求。

## 2. 选择平台与校验

| 目标系统 | 选择依据 | 文件格式 |
| --- | --- | --- |
| Linux | `uname -m` 为 `x86_64` 选 amd64，为 `aarch64` 选 arm64 | `.tar.gz` |
| macOS | Intel 选 amd64，Apple 芯片选 arm64 | `.tar.gz` |
| Windows | x64 选 amd64 | `.zip` |

将压缩包与对应校验文件放在同一目录。以下以本地 Linux 包为例。

```bash
sha256sum -c ai-agent-v1.0.0-rc.1-linux-amd64.tar.gz.sha256
tar -xzf ai-agent-v1.0.0-rc.1-linux-amd64.tar.gz
cd ai-agent-v1.0.0-rc.1-linux-amd64
```

macOS 可用 `shasum -a 256 -c <校验文件>`。下载 GitHub Release 时，对汇总清单中选中资产的那一条记录进行核对。Windows PowerShell 使用 `Get-FileHash .\ai-agent-windows-amd64.zip -Algorithm SHA256`，与 `SHA256SUMS` 对应行比较后再用 `Expand-Archive .\ai-agent-windows-amd64.zip` 解压。

## 3. 前台试运行

进入解包后含 `server` 或 `server.exe` 的目录。从同一目录启动，以便加载 Team、Skill 和相对路径的 SQLite 数据。将 `ai-agent.env.example` 复制成该目录的 `.env`，Unix 下用 `chmod 600 .env` 收紧权限。填写随机的 `AI_AGENT_API_KEY` 和实际的模型密钥 `OPENAI_API_KEY`。环境文件选择 `config.single-node.example.yaml` 作为直连模型的启动配置。随包 `config.yaml` 提供了包含 LiteLLM 网关和场景模型映射的完整参考。

```bash
./server
```

Windows 中运行 `.\server.exe`。在另一个终端执行以下检查，PowerShell 中使用 `curl.exe`。

```bash
curl -fsS http://127.0.0.1:8088/ping
curl -fsS http://127.0.0.1:8088/ready
```

用 `X-API-Key` 请求 `GET /api/metrics` 验证鉴权，再参考源码仓库的 `Sample/agent-api.http` 创建并运行一条测试任务，检查任务终态和结果。控制台路径是 `/console`。浏览器登录需要额外配置 Bearer 认证和 `AI_AGENT_CONSOLE_SESSION_KEY`（32 字节 Base64 密钥）。`/ready` 返回 200 表示当前探针通过。默认 `gateway` 模式下，直连模型可能显示 `configured_unverified`。切换到 `inference` 模式会发送模型请求，可能计费。前台运行可用 Ctrl+C 关闭。

## 4. Linux systemd 新装

以下命令从 Linux 解包目录执行，适用于全新节点。使用具有 sudo 权限的运维账号。已安装的实例按后面的升级流程操作。

```bash
getent group ai-agent >/dev/null || sudo groupadd --system ai-agent
id ai-agent >/dev/null 2>&1 || sudo useradd --system --gid ai-agent --home-dir /opt/ai-agent --shell "$(command -v nologin)" ai-agent
sudo install -d -m 0755 /opt/ai-agent
sudo install -d -m 0750 -o ai-agent -g ai-agent \
  /opt/ai-agent/data /opt/ai-agent/logs /opt/ai-agent/workspace
sudo install -m 0755 server /opt/ai-agent/server
sudo install -m 0644 config.yaml config.single-node.example.yaml teams.yaml /opt/ai-agent/
sudo cp -R skills /opt/ai-agent/
sudo install -d -m 0750 /etc/ai-agent
sudo install -m 0600 ai-agent.env.example /etc/ai-agent/ai-agent.env
sudo install -m 0644 ai-agent.service /etc/systemd/system/ai-agent.service
sudoedit /etc/ai-agent/ai-agent.env
```

填好 API 与模型密钥后启动。专用用户需要读配置及 Skill，并写入 unit 中列出的 `data/`、`logs/`、`workspace/`。如改用其他状态、日志或工作区路径，一并更新目录权限和 systemd 的 `ReadWritePaths`。

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now ai-agent
sudo systemctl status ai-agent --no-pager
sudo journalctl -u ai-agent -n 80 --no-pager
curl -fsS http://127.0.0.1:8088/ping
curl -fsS http://127.0.0.1:8088/ready
```

修改 `ai-agent.env` 后用 `sudo systemctl restart ai-agent`。对支持热重载的 YAML 配置使用 `sudo systemctl reload ai-agent`，再查日志确认候选配置已生效。更新 unit 后要执行 `daemon-reload` 并重启。

随包 env 示例用于本机或受控单节点。多租户上线前，参照 `config.production.example.yaml` 配置实际身份提供方、签发方、受众、已知租户、Workspace 与 Wiki 隔离，以及工具执行限制。将环境文件的 `AI_AGENT_CONFIG_FILE` 指向审核后的 YAML，按需调整或移除其中的认证、LLM、存储及遥测覆盖项。保持回环监听，通过受控 TLS 入口访问。使用持久化审批时保存现用密钥及必要的历史密钥，升级或回滚沿用同一套 keyring。需要跨节点运行时，请按源码仓库的 `deploy/ha/README.md` 配置共享 PostgreSQL、Redis 总线与同路径 Workspace，并逐项演练。

## 5. 升级、回滚与故障定位

1. 在预发布环境安装新包，用现有配置样本核对服务启动、登录、任务、审批与选用的依赖。记录当前版本和目标版本。
2. 安排维护窗口并停止服务。将当前二进制、YAML、Skill 和 unit 复制到独立备份目录。安全保管环境文件、审批密钥及历史密钥。SQLite 实例应在停机后备份整个 `data/`，包括存在的 SQLite 伴随文件，同时备份受管理的 Workspace。PostgreSQL 按源码仓库的 `deploy/backup/README.md` 备份并验证可恢复。
3. 安装校验通过的新二进制，逐项合并新版本与现有 `config.yaml`、`teams.yaml` 和 Skill。保留原环境文件及运行状态目录。更新 unit 时执行 `daemon-reload`，然后启动并复跑健康和试任务检查。
4. 如果验收失败，停止服务并恢复上一版二进制、配置、Skill 与 unit。先确认旧版兼容当前数据格式；若存在不兼容的迁移，按备份恢复流程恢复对应的一致性快照，评估升级后新增数据的处理，再启动旧版并复验。

| 现象 | 排查位置 |
| --- | --- |
| 进程退出或 `/ping` 不通 | `journalctl`、监听地址、平台架构、配置文件路径与目录权限 |
| `/ping` 成功但 `/ready` 返回 503 | 查看响应中的 `llm_scenes`、`teams`、`wiki`、`brain` |
| 请求返回 401 或 403 | 认证模式、凭据、租户 Team 和 Workspace 权限 |
| 就绪但任务失败 | 检查任务 Trace、模型权限、场景模型映射与系统时间 |
| SQLite 或日志写入失败 | 检查工作目录、服务账号权限及 unit 的 `ReadWritePaths` |

下线服务使用 `sudo systemctl disable --now ai-agent`。根据保留要求归档工作区、数据库和服务配置。
