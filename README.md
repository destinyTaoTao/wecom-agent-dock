![WeCom Agent Dock](docs/assets/cover.webp)

# WeCom Agent Dock

在企业微信群里 **@ 机器人**，让运行在你电脑上的 **Codex、Claude Code 或 OpenCode v2** 比较分支、解释代码、整理测试用例。管理员为群设置项目和背景，成员直接提问，各自续聊。

[下载最新版](https://github.com/destinyTaoTao/wecom-agent-dock/releases/latest) · [快速开始](#快速开始) · [群里怎么用](#群里怎么用) · [整体架构](#整体架构) · [使用指南](docs/GETTING_STARTED.md) · [常见问题](docs/GETTING_STARTED.md#常见问题)

> 网关主动连接企业微信，无需开放公网端口或单独部署数据库。运行机器要保持在线。Agent 按自己的配置访问模型服务，问题和所需上下文可能发往远端，调用会消耗对应账号的额度。

## 快速开始

已有安装请先看[备份与更新](docs/GETTING_STARTED.md#运行目录和更新)，从 0.5 或更早开发版切换需要全新的数据目录。

首次试用只需要一个能正常问答的 Agent 和一个企业微信智能机器人。可以先在空目录里跑通问答，之后再接入 Git 仓库。

### 1. 准备账号

1. 用将来运行机器人的系统账号安装并登录一种 Agent CLI，在终端先问一个简单问题。指定分支或查看提交历史时还需要 Git。
2. 在企业微信进入 **工作台 → 智能机器人 → 创建机器人 → 手动创建 → API 模式创建**，选择 **使用长连接**。将可见范围限制到试用成员，保存 Bot ID 和 Secret。[创建步骤](docs/GETTING_STARTED.md#企业微信与-cli)
3. 在电脑上新建一个空文件夹，作为首次试用的代码目录。请把凭据留在本机，勿发到聊天中。

### 2. 下载并启动

在 [Releases](https://github.com/destinyTaoTao/wecom-agent-dock/releases/latest) 的 **Assets** 中按文件后缀选包，[核对 SHA-256](docs/GETTING_STARTED.md#选择程序包) 后完整解压。预编译包无需安装 Go。

| 系统 | 选择文件 | 首次启动 |
| --- | --- | --- |
| Windows x64 | `windows-amd64.zip` | 双击 `scripts\start.cmd`。向导完成后自动自检并启动。根目录的 `setup.cmd` 只做配置 |
| Mac，Apple 芯片 | `darwin-arm64.tar.gz` | 双击 `setup.command`，完成后执行下方命令 |
| Mac，Intel 芯片 | `darwin-amd64.tar.gz` | 同上 |

macOS 在解压后的程序目录打开终端，执行下面的启动命令。

```sh
./wecom-agent-dock check -config ./config.yaml && sh scripts/run.sh --config ./config.yaml
```

**向导怎么选？** 第一次建议在群权限处输入 `restricted`。选择已登录的 Agent，默认视角可选 `dev`，代码目录选刚才的空文件夹。填写 Bot ID 和 Secret，管理员 UserID 不清楚可以留空。沿用仅管理员私聊时，核对试用设置，输入 `y` 保存。启动后保持窗口打开。[查看五步向导](docs/GETTING_STARTED.md#安装向导)

> [!WARNING]
> 群权限这一步直接回车会预选 `native-full`，保存这一模式需要手输 `native-full`。获准提问的成员可能以运行账号的权限写入本机和远端。**同一实例的所有群共用此设置。** 代码目录留空会自动扫描常用开发目录。

### 3. 配对并完成第一次问答

未填写管理员 UserID 时，在启动后 **15 分钟内私聊**机器人，发送控制台显示的整条 `/pair` 命令。再私聊发 `/whoami` 确认管理员身份。已指定管理员的用户可以直接验证身份。

把机器人加入测试群。以下每行是一条消息，每次都通过企微的 **@ 菜单选中机器人**，收到回复后再发下一条。第一条由管理员发送，后两条由同一位成员发送。

```text
/init
订单提交超时后，用户又点了一次提交。请列出三条防止重复扣款的测试用例。
把第二条展开成操作步骤和预期结果。
```

看到“初始化完成”，且机器人能接着第二条用例回答，就跑通了开群、模型调用和个人续聊。用 `/context` 核对群背景。没有回复时，先看[连接与登录排查](docs/GETTING_STARTED.md#常见问题)。

## 群里怎么用

### 比较两个分支

假设 `orders` 仓库有 `main` 和 `release/1.0` 分支，`payments` 仓库有 `dev` 分支。请换成自己的项目和分支，或者跟着[可复现的双仓库示例](docs/GETTING_STARTED.md#用两个演示仓库验证分支对比)在空目录里创建它们。

如果仓库在试用目录之外，先[调整扫描目录](docs/GETTING_STARTED.md#安装后修改设置)，自检通过后由管理员发 `/reload`。未绑定项目的群也可能查到扫描范围内的项目，请只选择允许共享的目录。

在新测试群里，管理员先发 `/project scan` 刷新索引，用 `/project search orders` 查项目。再发下面这条消息，让当前 Agent 整理背景并绑定项目。

```text
/init ai 本群负责退款联调，绑定 orders 的 main 和 release/1.0 两个分支，还有 payments 的 dev 分支。旧版退款时限是 24 小时，重点关注重复退款。
```

发 `/project list` 核对三条绑定。成员随后可以这样提问和追问。

```text
对比 orders 的两个分支，退款时限有什么变化？请列出文件和原文。
以新时限为准，给我一组刚好到期和超过时限的测试用例。
```

### 修改群背景

已有群用 `/context` 增补和修改。管理员每次单独发送一行，校验通过直接生效。

```text
/context 补充验收要求，同一笔订单重复申请只能退款一次。
/context 补充新版退款时限为 48 小时，保留旧版说明。
/context
```

`/context` 展示项目、默认环境和背景摘要。`/context show` 看全文，`/context history` 看最近 5 版，`/context rollback` 恢复上一版。**只改背景会保留问答会话，重新绑定项目或分支会清空本群旧会话。** [更多示例与回滚范围](docs/GETTING_STARTED.md#群背景编辑与回滚)

### 引用消息继续排查

![演示对话。成员引用订单超时消息，补充虚构请求号，机器人核对代码和日志后给出依据。](docs/assets/conversation.svg)

图中使用虚构数据。查日志要先接入相应工具并授权。机器人只能读取企微推送给它的消息、引用片段和已保存的资料，无法补拉整群聊天记录。

| 你想做什么 | 群内 @ 机器人后发送 |
| --- | --- |
| 追问、换话题 | 直接追问，或 `/new 帮我看支付回调` |
| 看状态和权限 | `/help` 查看命令。`/status` 可能展示工作目录，`/whoami` 会展示身份标识 |
| 长任务、取消 | `/long 对比两个分支并列出回归用例`、`/stop` |
| 补发、续查 | `/last` 取回最近保存的答案，收到续接提示时用 `/continue` |
| 查群资料 | `/doc` 看文档，`/faq` 看已核实的结论 |
| 管理员调整群设置 | `/agent claude` 切换引擎，`/role qa` 改为测试视角，`/env` 查看默认环境 |

默认最多排队 10 分钟，出队后普通任务最多执行 30 分钟，`/long` 单次 60 分钟。默认 5 分钟转后台，完成后再通知提问人。[排队、并发和超时](docs/GETTING_STARTED.md#排队和长任务)

## 整体架构

下图展示普通群聊中，一条提问如何到达 Agent 并返回答案。

```mermaid
flowchart TB
    W["企业微信 · 群内提问"]
    G["本机 Go 网关<br/>鉴权、去重、排队、回复"]
    D[("SQLite<br/>群设置、会话索引、审计")]
    A["本机 Agent 适配层<br/>Codex / Claude Code<br/>OpenCode v2"]
    P["群工作区<br/>背景、文档、分支快照"]
    C["受控工具<br/>按范围读取和查询"]
    M["模型服务<br/>按 CLI 配置连接"]
    N["原生工具<br/>运行账号的技能和 MCP"]
    W <-->|WebSocket 长连接| G
    G <--> D
    G <-->|问题、上下文、进度与答案| A
    G <--> P
    A -->|受控模式| C
    A <--> M
    A -->|原生模式| N
    classDef core fill:#e0f2fe,stroke:#0284c7,color:#0c4a6e
    classDef service fill:#e6f8f1,stroke:#0f907b,color:#114e43
    class G,A core
    class W,M service
```

- **网关管理消息和状态。** 同一成员在同一群里按顺序执行，线程按群、成员和引擎分别保存。群背景、FAQ 和文档由本群共享。
- **Agent 负责分析。** 普通提问会带上允许使用的上下文。自然语言修改群背景走独立的临时调用，网关校验结果后再保存。查看历史和回滚不调用模型。
- **项目按需读取。** 扫描建立本地索引。绑定分支后，网关用独立 Git 工作树准备代码，默认距上次同步满 5 分钟后在下次提问前尝试刷新。刚推送代码时管理员可发 `/sync`。

[一条消息的执行过程](docs/GETTING_STARTED.md#从消息到回复) · [本地存储与会话隔离](docs/GETTING_STARTED.md#哪些数据会保留) · [多分支与同步](docs/GETTING_STARTED.md#多项目与迭代)

## 权限边界

| 群模式 | 工具范围 |
| --- | --- |
| `restricted` | 受控文件读取、搜索和 Git 历史，支持的引擎可接入只读 MCP |
| `trusted` | 在受控能力上添加已授权的技能和经过审核的查询脚本 |
| `native` | Codex 或 Claude Code 使用本机 CLI 的非交互权限，可能写入 |
| `native-full` | 请求跳过 CLI 审批和 Codex 沙箱，限完全可信的团队 |

OpenCode v2 支持受控模式下的本地只读工具，不接入外部 MCP 或原生群工具。默认仅管理员能私聊。管理员私聊使用单独的 CLI 权限设置，开放给普通成员的私聊仍受控。`/role` 改变回答视角，不授予权限。**群回复对全群可见，提问白名单不能限制谁能看到答案。**

### 复用本机技能和 MCP

仅在所有获准成员都能使用运行账号的工具时开启。先核对全局、机器人和群选用的引擎，确保都使用 Codex 或 Claude Code。用运行账号在目标目录验证 CLI 能完成查询，再修改 `config.yaml` 里已有的 `group_mode` 字段。

```yaml
group_mode: native
```

执行 `check` 后由管理员发 `/reload`，再用 `/status` 核对。原生模式每轮启动 CLI，由 CLI 自行加载技能、插件和 MCP。新增工具也可能对获准成员开放。需要严格控制访问时，请参阅[受控工具](docs/GETTING_STARTED.md#受控工具)和[权限与数据边界](docs/GETTING_STARTED.md#权限与数据边界)。

## 安装后管理

- [调整默认 Agent、角色、代码目录和超时](docs/GETTING_STARTED.md#安装后修改设置)
- [登录自启、停止、备份与更新](docs/GETTING_STARTED.md#运行目录和更新)
- [健康检查与审计](docs/GETTING_STARTED.md#健康检查与审计) · [团队接入验收](docs/GETTING_STARTED.md#验收清单) · [配置模板](config.example.yaml)

## 从源码构建

使用 Git 和 Go 1.26.3 或兼容工具链。安装了平台包的用户可以跳过这一步。

```sh
git clone https://github.com/destinyTaoTao/wecom-agent-dock.git
cd wecom-agent-dock
```

Windows PowerShell 执行 `powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\scripts\build.ps1 -Action all`，macOS 执行 `sh scripts/build.sh all`。构建通过后按[快速开始](#快速开始)配置。

[源码模块与调用链](docs/GETTING_STARTED.md#源码导航) · [开发验证与打包](docs/GETTING_STARTED.md#开发验证)

本项目独立开发，与企业微信和所接入的 Agent 厂商无隶属关系。[MIT](LICENSE) · [第三方许可](THIRD_PARTY_NOTICES.txt)
