![WeCom Agent Dock — 一艘驶向三个终端的引航船](docs/assets/cover.webp)

# WeCom Agent Dock

**在企业微信里 @ 一下，就能让电脑上的 Claude Code、Codex 或 OpenCode 帮你查代码、读截图、排查问题。** 群里可以直接追问，也可以引用先前的回复继续讨论。

A self-hosted WeCom gateway for local AI coding agents, skills and read-only MCP tools.

[快速开始](#快速开始) · [接入与配置指南](docs/GETTING_STARTED.md) · [配置模板](config.example.yaml) · [权限与数据边界](#权限与数据边界) · [MIT](LICENSE)

## 在群里怎么用

管理员在群内 @ 机器人发送 `/init orders main`，或发 `/init 模板` 获取结构化多行卡片一次绑定多仓库、环境、迭代与背景。之后成员就可以发截图、归档文档或描述问题。下图是一段虚构对话，演示一次带上下文的追问。

![模拟群聊。先排查订单提交超时，再确认重试是否会重复创建订单。](docs/assets/conversation.svg)

| 想做什么 | 在企微里发送 |
| --- | --- |
| 绑定项目并开群（支持单行或结构化多行） | 管理员发 `/init orders main` 或 `/init 模板` |
| 看自己的角色、权限来源和原文展示状态 | `/whoami` |
| 确认当前项目、分支、文档、委派与引擎 | `/status` |
| 取消当前任务，或换一个话题 | `/stop` 或 `新问题 帮我看这段报错` |
| 补发最近的答案，或继续未完的排查 | `/last` 或 `/continue` |
| 切换引擎、设置默认查询环境、归档群文档 | 管理员发 `/claude`、`/codex`、`/opencode`、`/env stage` 或带文件 `/doc 名称` |
| 群内按需临时委派技能（`trusted` 模式） | 管理员发 `/grant <技能> [30m\|2h\|1d\|on] [@人]`、`/revoke`、`/grants` |
| 群内管理员显式接管（需在配置主动开启） | 管理员文字直发 `/exec <指令>` 或 `/takeover [分钟\|status\|off]` |
| 核对通讯录权限 | 管理员私聊 `/auth contact`。需要扫码时二维码只在运行电脑上显示 |

每位成员在每个群、每个引擎中拥有独立会话。群内公开问答可以通过引用或相同业务单号关联。绑定多个仓库时，机器人可对照各自的分支快照；通过 `/doc` 归档到群 `docs/` 的文档也会自动纳入上下文感知，保留文件位置和排查依据。

## 快速开始

准备好支持 **WebSocket 长连接** 的企业微信智能机器人、一个已在本机登录的 Agent CLI（使用 Claude Code 建议 **2.1.x 及以上**版本，以完整支持受限与免弹窗参数），以及 Git 和 Go 1.26.3 或兼容版本。只做普通问答时，可以先跳过通讯录、技能和 MCP。

### 1. 克隆并构建

```sh
git clone https://github.com/destinyTaoTao/wecom-agent-dock.git
cd wecom-agent-dock
```

**Windows PowerShell**

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\scripts\build.ps1 -Action all
.\wecom-agent-dock.exe init-config
```

**macOS 终端**

```sh
sh scripts/build.sh all
./wecom-agent-dock init-config
```

### 2. 编辑本机配置

在生成的 `config.yaml` 中把 `default_agent` 设为已登录的 `claude`、`codex` 或 `opencode`，把 `project_root` 指向本机已有的项目目录。机器人凭据可以用模板中的环境变量，也可以把模板的 `bots` 整段替换为下面的配置。

```yaml
bots:
  - name: dock
    credentials_file: "~/.wecom-agent-dock/secrets/primary.yaml"
```

凭据文件只包含 `bot_id` 和 `bot_secret`，保存在仓库外。参考[文件格式与首次配对](docs/GETTING_STARTED.md#首次启动)。不要把个人令牌、内部网址、真实群聊或配置文件提交到 Git。

### 3. 自检并启动

| 平台 | 检查配置和 CLI | 前台运行 |
| --- | --- | --- |
| Windows | `.\wecom-agent-dock.exe check` | `.\wecom-agent-dock.exe run` |
| macOS | `./wecom-agent-dock check` | `./wecom-agent-dock run` |

首次启动时，如果没有配置管理员，请**私聊机器人**发送控制台显示的 `/pair 六位码`。再到测试群 @ 机器人发送 `/init`，用 `/status` 查看群配置。最后发一个普通问题验证模型确实能回答。`check` 只做本机自检。

## 工作原理

![企业微信通过长连接访问本机网关。网关按身份与会话调度 Agent，Agent 访问项目快照、模型服务与获准的只读工具。](docs/assets/architecture.svg)

网关使用 Go 和纯 Go SQLite。它主动连接企业微信，无需公网回调服务。模型请求仍会发送到本机 CLI 配置的服务商，外部工具只在配置和授权范围内使用。

| 群聊能力 | Claude Code | Codex | OpenCode |
| --- | --- | --- | --- |
| 续接会话 | 支持，另有常驻进程池 | 支持 | 支持 |
| 截图和文件 | 通过 Read 读取 | 原生图片和本地文件 | 原生图片和文件 |
| 受控 HTTP MCP | 支持 | 支持 | 未接入 |
| trusted 群本机技能镜像 | 支持 | 支持 | 保持受限 |

## 权限与数据边界

- **谁能提问**由私聊策略、群开关和名单决定。管理员身份只来自配置或配对。`/role qa` 只切换回答视角。
- **管理员原生权限与群内接管**：管理员私聊默认保留本机完整技能、原生 MCP（Claude 默认不自动注入 `read_only_mcp`）与 Auto-Memory，具体写入能力由各自权限配置（如 Claude `permission_mode`、Codex `sandbox_mode`）显式控制。群内接管（`admin_group_takeover`）默认关闭；主动开启后，仅管理员可通过文字直发 `/exec` 一次性接管或 `/takeover` 限时接管，并强制与普通群会话及共享工作树隔离、不向群员扩散、全程走凭据脱敏与审计。
- **能调用什么**由群模式和引擎能力决定。默认 `restricted`。在 Windows 上，Codex 受限于 `unelevated` 沙箱不支持路径级 `deny-read`，`restricted` 模式虽保持只读并关闭联网，但仍无法屏蔽运行账号本身可读的本机文件，请使用专用低权限账号并配合 NTFS ACL 隔离敏感目录与凭据。`trusted` 允许授权群成员使用本机技能，并支持三级技能权限收敛（`trusted_skill_exclude_prefixes` 永久排除 > `privileged_skills` 仅管理员 > `delegable_skills` 按群/按人 `/grant` 临时放开并到期自动收回，放行后原汁原味执行）。请配合 `trusted_drop_env_vars`、可信团队、专用系统账号和只读数据源使用。
- **回复给谁看**取决于发送位置。`access.raw_roles` 默认为空，常见个人字段会打码。按角色启用原文后，符合条件的提问产生的群回复对**全群**可见。凭据与模型 API Key 过滤独立执行。请先用虚构数据验收。
- **本地保存什么**包括群文档、会话索引、审计、附件和短期答案恢复。受控会话内置常见云/凭据/Agent 隐私目录禁区与禁读红线；仍应将运行目录和数据目录放在 Git 工作区外，单独设置访问权限。

[配置职位映射与扫码授权](docs/GETTING_STARTED.md#通讯录和扫码) · [接入技能和 MCP](docs/GETTING_STARTED.md#技能和工具) · [Windows / macOS 日常运维与自启](docs/GETTING_STARTED.md#日常运维)

## 开发与扩展

`internal/wecom` 收发消息，`internal/bot` 处理命令、授权和环境路由，`internal/agent` 管理 CLI、进程与工具代理。`internal/workspace` 维护独立 Git 工作树。`internal/scheduler` 管理并发和取消。

增加新引擎时，在 `internal/agent` 实现 `Adapter`，在 `NewEngine` 注册，并在 `internal/config` 增加配置与别名。用 `Capabilities` 声明实际支持的功能。补充输出解析、超时、取消和权限测试后执行下面的检查。

| 操作 | Windows PowerShell | macOS 终端 |
| --- | --- | --- |
| 静态检查与测试 | `.\scripts\build.ps1 -Action check` | `sh scripts/build.sh check` |
| 生成源码与三个平台的发行包 | `.\scripts\package.ps1` | `CGO_ENABLED=0 go run ./scripts` |

支持构建 Windows x64、macOS Apple Silicon 和 Intel 版本。Windows 和 Linux 已运行离线测试。macOS 两种架构已交叉编译，首次部署请按[验收清单](docs/GETTING_STARTED.md#验收清单)核对本机 CLI 和图形授权窗口。

## 许可证

本项目采用 [MIT License](LICENSE)。依赖的版权声明和许可条款见 [THIRD_PARTY_NOTICES.txt](THIRD_PARTY_NOTICES.txt)。本项目独立开发，与企业微信和所接入的 Agent 厂商无隶属关系。
