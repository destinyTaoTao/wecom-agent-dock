![WeCom Agent Dock](docs/assets/cover.webp)

# WeCom Agent Dock

在企业微信群里 @ 机器人，让运行在自己电脑上的 **Codex 或 Claude Code** 查代码、核对需求、排查故障。网关主动连接企业微信，无需开放公网端口。

管理员给群绑定项目、分支和环境。成员共享这些背景，各自续聊。默认可同时处理 5 个问题，同一人在同一群里连续发问会按顺序执行。

[快速开始](#快速开始) · [群里怎么用](#群里怎么用) · [权限边界](#权限边界) · [接入与运维指南](docs/GETTING_STARTED.md) · [完整配置](config.example.yaml)

## 群里怎么用

比如测试同事在群里提到下单超时。引用那条消息再 @ 机器人，就能把原话带进自己的会话。

![对话示意。机器人先询问请求号，收到补充后结合代码和测试环境日志给出判断。](docs/assets/conversation.svg)

上例使用虚构数据，查日志需先接入只读工具。机器人能用的是企微推送给它的消息、引用内容和它保存的问答。**无法通过智能机器人长连接补拉整群历史。** 重要决定可以引用原消息，交给管理员归档。[企微消息说明](https://developer.work.weixin.qq.com/document/path/100719)

| 想做什么 | 在群内 @ 机器人后发送 |
| --- | --- |
| 继续问，或换个话题 | 直接追问，或发 `新问题 帮我看支付回调` |
| 查项目、环境、权限 | `/status`、`/whoami` |
| 停止、补发、续查 | `/stop` 停止本人的任务，`/last` 补发最近答案，`/continue` 续接未完成的排查 |
| 看资料、给反馈 | `/doc`、`/faq`、`/反馈 有用`、`/反馈 有误` |
| 管理员开群 | `/init orders main` 绑定单个项目，`/init 模板` 填写多项目、迭代和背景 |
| 管理员切换引擎 | `/agent claude`、`/agent codex gpt-6.2-sol high`、`/agent default` |
| 管理员维护群知识 | 引用文字发 `/doc 保存 验收规则`。用 `/复盘` 看反馈，核实后收录到 FAQ |

排查时会更新当前阶段，比如“📄 正在读取飞书文档”。默认 5 分钟仍未完成就转后台，完成后在原会话通知提问人。排队和执行各有 10 分钟时限。发 `/help` 可查看当前身份的命令。

## 快速开始

### 1. 创建企业微信智能机器人

在企业微信客户端打开 **工作台 → 智能机器人 → 创建机器人 → 手动创建**。选 **API模式创建**，连接方式选 **使用长连接**。先把可见范围限制到试用成员。[查看企微官方截图](https://open.work.weixin.qq.com/help2/pc/cat?doc_id=21677)

![创建机器人、配置长连接、复制 Bot ID 和 Secret、设置可见范围并保存的步骤](docs/assets/wecom-setup.svg)

### 2. 准备本机程序

在运行账号下安装并登录一种 CLI，先在终端确认能正常提问。有对应平台发行包时，按[选包与校验](docs/GETTING_STARTED.md#首次启动)解压即可。从源码构建需要 Git 和 Go 1.26.3 或兼容工具链。

```sh
git clone https://github.com/destinyTaoTao/wecom-agent-dock.git
cd wecom-agent-dock
```

Windows 在 PowerShell 执行下面的命令。macOS 执行 `sh scripts/build.sh all`。使用平台包时跳过编译，直接生成配置。

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\scripts\build.ps1 -Action all
```

| 操作 | Windows PowerShell | macOS 终端 |
| --- | --- | --- |
| 首次生成配置 | `.\wecom-agent-dock.exe init-config` | `./wecom-agent-dock init-config` |
| 配置完成后自检 | `.\wecom-agent-dock.exe check` | `./wecom-agent-dock check` |
| 前台启动 | `.\wecom-agent-dock.exe run` | `./wecom-agent-dock run` |

### 3. 填好配置，再自检和启动

只编辑生成的 `config.yaml`。首次使用先确认这三项。

- 把上图的两个**凭据**设为运行进程的环境变量，或按[凭据文件示例](docs/GETTING_STARTED.md#凭据和首次配对)将密钥单独保存在仓库外。
- 默认**引擎**为 `codex`，模型 `gpt-6.2-sol`，推理强度 `high`。账号不支持该组合时，将 `agents.codex.model` 和 `effort` 都设成 `""`，或把 `default_agent` 改为 `claude`。
- 用 `project_root` 限制**项目扫描范围**。留空时自动发现常用开发目录下的 Git 项目。群未绑定项目时可查询发现的仓库。试用时建议指向一个只含演示项目的目录。

> **从旧开发版升级请使用新的 `data_dir`，重新配对和开群。**

按表格执行 `check` 和 `run`。`check` 只检查本机。首次运行没有管理员时，**私聊**机器人发送控制台给出的 `/pair 六位码`。确认 `/whoami` 显示管理员后，把机器人加入内部测试群。

### 4. 验证一次问答

管理员在群里 @ 机器人发送 `/init 模板`，替换示例后整段发送。也可以用 `/init` 直接开群，或按下面的写法只绑定指定仓库。

```text
/init
项目：orders@main，payments@release/1.0
环境：SIT3
迭代：订单重试和支付回调联调
背景：重点核对重复下单、支付超时和退款规则。
```

发 `/status` 核对项目和分支，再问“订单创建入口在哪个文件？请给出方法名和依据”。接着问“它在哪里判断重复请求？”核对两次答案与仓库是否一致。

## 权限边界

![普通群聊从企微长连接到本机网关、Agent 适配器、只读工具和外部模型服务的路径](docs/assets/architecture.svg)

| 会话 | 能使用什么 |
| --- | --- |
| 默认群聊 `restricted`、普通成员私聊 | Codex 和 Claude Code 使用限定范围的文件读取、搜索、Git 历史及配置的只读 MCP |
| 已授权的 `trusted` 群成员 | 额外加载允许的原生技能。可单独接入飞书文档和管理员审查过的查询脚本 |
| 管理员私聊 | 使用本机 CLI 的技能、MCP 和配置的权限模式。群内原生接管需另外开启，默认关闭 |

普通群聊不开放通用 Shell、构建、改库、改代码或 Git 推送入口。**脚本以运行账号执行，数据源也必须使用只读账号。** 建议单独建立低权限系统账号，避免将个人凭据交给群聊。

群回复所有成员可见，`access.raw_roles` 默认为空。模型会接收本次问题和用到的上下文，接入前请确认代码和数据的使用范围。[技能、飞书与 MCP](docs/GETTING_STARTED.md#技能和工具) · [权限和存储](docs/GETTING_STARTED.md#权限与数据边界) · [上线验收](docs/GETTING_STARTED.md#验收清单)

### 已经在用本机技能，怎么接进群？

启用 `group_mode: trusted` 后，Codex 和 Claude Code 可以读取获准技能的原始 `SKILL.md` 和参考文档。管理员按技能需要的能力配置一次。

| 技能需要做什么 | 接入方式 |
| --- | --- |
| 读项目、查现有 MCP | 配置只读 MCP 的工具和环境。无需登记 Python 脚本 |
| 读飞书需求、核对表格 | 用[飞书应用身份](docs/GETTING_STARTED.md#飞书文档)读取明确分享的链接，可限制到选区、工作表范围或视图 |
| 调用本机排查脚本 | 在 `trusted_skill_packs` 引用一个[已审查的技能包](docs/GETTING_STARTED.md#需要运行脚本的技能)，一次接入查实例、看日志等多个动作 |
| 记住排查经验 | 可选开通[个人排查笔记](docs/GETTING_STARTED.md#个人排查笔记)。查询成功后才能记录，按群、成员、引擎和查询隔离 |

上线前先运行 `wecom-agent-dock skills -config config.yaml -env test1`，把 `test1` 换成配置中的环境名，预览普通群员可见的技能工具。这个检查不会启动模型或查询业务服务。

## 开发和扩展

网关使用 Go 和 SQLite。`internal/wecom` 处理长连接及流式回复，`internal/bot` 管理授权和上下文，`internal/scheduler` 控制并发，`internal/workspace` 管理群文件与独立工作树。

新引擎通过 `internal/agent` 的 `Adapter` 接入。注册时声明能力，补齐配置、事件解析、权限、续聊和取消测试。OpenCode v2 可用本地只读工具，暂不接入外部 MCP 和原生技能镜像。[适配与验证](docs/GETTING_STARTED.md#开发验证)

本项目独立开发，与企业微信和所接入的 Agent 厂商无隶属关系。[MIT](LICENSE) · [第三方许可](THIRD_PARTY_NOTICES.txt)
