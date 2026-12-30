![WeCom Agent Dock](docs/assets/cover.webp)

# WeCom Agent Dock

在企业微信群里 @ 机器人，让运行在自己电脑上的 **Codex、Claude Code 或 OpenCode v2** 查代码、核对需求、排查故障。网关主动连接企业微信，无需开放公网端口。

管理员给群绑定项目、分支和环境。成员共享这些背景，各自续聊。默认全局可同时处理 5 个问题，同一人在同一群里连续发问会按顺序执行。原生群绑定分支后，同群问答排队使用该群的独立工作树，其他群仍可并行。单独发送纯文本 `/last` 取回本人答案时，无需等待其他成员释放工作树。

[快速开始](#快速开始) · [群里怎么用](#群里怎么用) · [复用本机技能和 MCP](#复用本机技能和-mcp) · [权限边界](#权限边界) · [接入与运维指南](docs/GETTING_STARTED.md) · [完整配置](config.example.yaml)

## 群里怎么用

比如测试同事在群里提到下单超时。引用那条消息再 @ 机器人，就能把原话带进自己的会话。

![对话示意。机器人先询问请求号，收到补充后结合代码和测试环境日志给出判断。](docs/assets/conversation.svg)

上例使用虚构数据。查日志需要运行账号有对应的查询工具和权限。机器人能用的是企微推送给它的消息、引用内容和它保存的问答。**无法通过智能机器人长连接补拉整群历史。** 重要决定可以引用原消息，交给管理员归档。[企微消息说明](https://developer.work.weixin.qq.com/document/path/100719)

| 想做什么 | 在群内 @ 机器人后发送 |
| --- | --- |
| 继续问，或换个话题 | 直接追问，或发 `/new 帮我看支付回调` |
| 查项目、环境、权限 | `/status`、`/whoami` |
| 停止、补发、续查 | `/stop` 停止本人的任务，`/last` 补发最近答案，`/continue` 续接未完成的排查 |
| 看资料、给反馈 | `/doc`、`/faq`、`/feedback good`、`/feedback bad` |
| 管理员开群 | `/init orders main` 绑定单个项目，`/init template` 填写多项目、迭代和背景 |
| 管理员切换引擎 | `/agent claude`、`/agent codex gpt-6.2-sol high`、`/agent default` |
| 管理员维护群知识 | 引用文字发 `/doc save acceptance`。用 `/review` 看反馈，核实后收录到 FAQ |

默认最多排队 10 分钟，出队后普通问答最多执行 30 分钟。预计耗时较长时发 `/long <question>`，仅本次可执行 60 分钟。排查时会更新进度，默认 5 分钟仍未完成就转后台，完成后在原会话通知提问人。发 `/help` 可查看当前身份的命令。

## 快速开始

### 1. 创建企业微信智能机器人

在企业微信客户端打开 **工作台 → 智能机器人 → 创建机器人 → 手动创建**。选 **API模式创建**，连接方式选 **使用长连接**。先把可见范围限制到试用成员。[查看企微官方截图](https://open.work.weixin.qq.com/help2/pc/cat?doc_id=21677)

![创建机器人、配置长连接、复制 Bot ID 和 Secret、设置可见范围并保存的步骤](docs/assets/wecom-setup.svg)

### 2. 下载、解压并首次设置

先安装并登录 **Codex、Claude Code 或 OpenCode v2** 中的任意一种，在终端确认能提问。使用指定分支还需要 Git。到 [GitHub Releases](https://github.com/destinyTaoTao/wecom-agent-dock/releases) 选择包含 `setup` 向导的版本，按[文件后缀和校验方法](docs/GETTING_STARTED.md#选择程序包)解压到可写目录。

| 平台 | 首次使用 |
| --- | --- |
| Windows x64 | 双击 `scripts\start.cmd`，没有配置时自动进入向导，完成后自检并启动。只想做配置可双击根目录的 `setup.cmd` |
| macOS | 双击 `setup.command` 配置。再从解压目录运行 `./wecom-agent-dock check -config ./config.yaml && sh scripts/run.sh --config ./config.yaml` |

向导会引导你选 **群权限、默认 Agent 和新群视角**，再选代码目录、填写机器人信息。回车选择第一个通过检测的 CLI 和开发者视角 `dev`。在新群偏好中输入 `edit` 可调整排队、执行时限和分支同步间隔。输入 Bot ID 和 Secret 时不会回显。保存前后都能核对关键设置，确认后自动扫描项目并显示别名。

**先判断哪些人能使用这个机器人。** 向导为完全信任的团队预选 `native-full`，需要手动输入 `native-full` 确认。它允许所有获准提问的群成员通过运行账号执行本机和远端写操作。首次试用、成员不确定或只装了 OpenCode v2 时选 `restricted`。私聊默认仅管理员可用。

已有配置不会被覆盖。在程序目录用 `wecom-agent-dock config show` 查看关键设置，用 `wecom-agent-dock configure` 重新选项。Windows 请用 `.\wecom-agent-dock.exe`，macOS 用 `./wecom-agent-dock`。[设置向导](docs/GETTING_STARTED.md#安装向导) · [安装后修改设置](docs/GETTING_STARTED.md#安装后修改设置)

<details>
<summary>没有对应发行包时，从含向导的源码构建</summary>

准备 Git 和 Go 1.26.3 或兼容工具链。

```sh
git clone https://github.com/destinyTaoTao/wecom-agent-dock.git
cd wecom-agent-dock
```

Windows 用 PowerShell 运行以下命令。macOS 运行 `sh scripts/build.sh all`。构建后按上表设置，macOS 也可用 `./wecom-agent-dock setup`。

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\scripts\build.ps1 -Action all
```

</details>

> 升级已有实例请先备份并沿用原配置。从 0.5 或更早版本升级需要新的 `data_dir`，重新配对和开群。[升级注意事项](docs/GETTING_STARTED.md#首次启动)

### 3. 配对并开群

未填写管理员 UserID 时，启动后 15 分钟内**私聊**发送控制台显示的 `/pair <code>`，用 `/whoami` 确认身份。加入内部测试群后，管理员 @ 机器人发 `/project search orders` 查找项目，再按需选择一种方式开群。

- 只绑定一个分支，发 `/init orders main`。
- 需要比较多个分支，可以用下面这句话。核对预览后，由原管理员在原群 10 分钟内发 `/confirm` 保存或 `/cancel` 放弃。

```text
/init 绑定 orders 的 main 和 release/1.0 分支，还有 payments 的 dev 分支，环境 SIT6，角色测试
```

也可以发 `/init ai 本群负责订单联调，绑定 orders 的 main 和 release/1.0 分支`，让当前 Agent 整理开群草稿。发 `/context 补充验收要求，重复提交不得生成新订单` 继续修改，核对后再发 `/confirm`。已有群也能[编辑和回滚群背景](docs/GETTING_STARTED.md#群背景草稿与回滚)。

用 `/status` 确认配置，再问“orders 的两个分支在重复下单校验上有什么差异？给出文件和方法名”。绑定的分支默认每隔 5 分钟按需刷新，刚推送后可发 `/sync` 立即同步。扫描到的其他仓库不会自动拉取。[扫描范围和项目摘要](docs/GETTING_STARTED.md#自动发现与手动绑定) · [多项目与同步规则](docs/GETTING_STARTED.md#多项目与迭代)

## 复用本机技能和 MCP

如果同一个账号在终端里已经能查日志、读飞书文档，群里可以直接用这套工具。Codex 和 Claude Code 各自发现技能、插件和 MCP。每次提问都会启动 CLI，续聊时传入原会话 ID。新增技能、更新脚本或调整 MCP 后，CLI 会按自己的规则重新加载。**不用复制技能、维护技能包或逐个登记脚本。**

**只给可信团队开启。** 这项设置会影响同一实例下所有已开启的群。先核对群成员和提问名单，再在 `config.yaml` 里替换原有的 `group_mode`。需要沿用本机 CLI 非交互权限时，使用下面这一行。

```yaml
group_mode: native
```

如果工具需要人工确认，后台调用可能失败。只有愿意让群成员以运行账号的权限执行命令时，才改用 `group_mode: native-full`。它会请求跳过 CLI 审批和 Codex 沙箱。**这两种原生模式都无法保证只读**，可能修改代码、数据库和远端服务。业务只读要求通过提示词传达。

网关仍按群和成员分别续聊。技能自己的缓存、经验和学习记录由本机工具管理，可能跨用户、跨群共享。[原生配置和验证方法](docs/GETTING_STARTED.md#直接使用本机技能和-mcp)

## 权限边界

| 会话 | 工具从哪里来 |
| --- | --- |
| `restricted` 群聊、普通成员私聊 | 限定范围的文件读取、搜索、Git 历史和[受控 MCP](docs/GETTING_STARTED.md#受控-mcp) |
| `trusted` 群聊 | 在受限工具上增加获准的技能、[飞书查询](docs/GETTING_STARTED.md#飞书文档)和[已审查的脚本](docs/GETTING_STARTED.md#需要运行脚本的技能) |
| `native`、`native-full` 群聊 | 直接使用运行账号在当前目录可用的 Codex 或 Claude Code 工具 |
| 管理员私聊 | 使用本机 CLI，权限由管理员配置决定。群内 `/exec` 和 `/takeover` 单独开启 |

下图展示手动配置模板默认的 `restricted` 群聊。它和 `trusted` 都不提供通用 Shell。脚本和 MCP 仍需使用只读服务账号，避免接入写库、部署或推送凭据。

![受控群聊通过企微长连接、本机网关和 Agent 适配器调用只读工具和外部模型服务](docs/assets/architecture.svg)

群回复所有成员可见，`access.raw_roles` 默认为空。模型会接收本次问题和用到的上下文，接入前请确认代码和数据的使用范围。[权限和存储](docs/GETTING_STARTED.md#权限与数据边界) · [上线验收](docs/GETTING_STARTED.md#验收清单)

## 开发和扩展

网关使用 Go 和 SQLite。`internal/wecom` 处理长连接及流式回复，`internal/bot` 管理授权和上下文，`internal/scheduler` 控制并发，`internal/workspace` 管理群文件与独立工作树。

新引擎通过 `internal/agent` 的 `Adapter` 接入。注册时声明能力，补齐配置、事件解析、权限、续聊和取消测试。OpenCode v2 可用本地只读工具，暂不接入外部 MCP 和原生技能镜像。[适配与验证](docs/GETTING_STARTED.md#开发验证)

本项目独立开发，与企业微信和所接入的 Agent 厂商无隶属关系。[MIT](LICENSE) · [第三方许可](THIRD_PARTY_NOTICES.txt)
