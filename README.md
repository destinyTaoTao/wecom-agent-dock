![WeCom Agent Dock](docs/assets/cover.webp)

# WeCom Agent Dock

在企业微信群里 **@ 机器人**，让运行在你电脑上的 **Codex、Claude Code、OpenCode v2、Pi、DSH、WorkBuddy Code 或 ZCode** 比较分支、解释代码、整理测试用例。管理员为群设置项目和背景，成员直接提问，各自续聊。

[下载最新版](https://github.com/destinyTaoTao/wecom-agent-dock/releases/latest) · [快速开始](#快速开始) · [群里怎么用](#群里怎么用) · [整体架构](#整体架构) · [使用指南](docs/GETTING_STARTED.md) · [常见问题](docs/GETTING_STARTED.md#常见问题)

> 网关主动连接企业微信，无需开放公网端口或单独部署数据库。运行机器要保持在线。Agent 按自己的配置访问模型服务，问题和所需上下文可能发往远端，调用会消耗对应账号的额度。

## 快速开始

已有安装请先看[备份与更新](docs/GETTING_STARTED.md#运行目录和更新)，从 0.5 或更早开发版切换需要全新的数据目录。

首次试用准备好一个能正常问答的 Agent 和一个企业微信智能机器人即可。向导第 3 步输入 `none` 就能暂不接入项目，日后随时可改。

### 1. 准备账号

1. 用将来运行机器人的系统账号安装并登录 [Codex CLI](https://learn.chatgpt.com/docs/codex/cli)、[Claude Code](https://code.claude.com/docs/zh-CN/quickstart)、[OpenCode v2](https://opencode.ai/docs/) 或[其他原生 CLI](docs/GETTING_STARTED.md#原生引擎对照)，在终端先问一个简单问题。指定分支或查看提交历史时还需要 Git。
2. 在企业微信进入 **工作台 → 智能机器人 → 创建机器人 → 手动创建 → API 模式创建**，选择 **使用长连接**。将可见范围限制到试用成员，保存 Bot ID 和 Secret。[创建步骤](docs/GETTING_STARTED.md#企业微信与-cli)
3. 凭据只在运行机器上填写。试用阶段无需准备代码仓库，也无需为普通问答扫码授权。

### 2. 下载并启动

在 [Releases](https://github.com/destinyTaoTao/wecom-agent-dock/releases/latest) 的 **Assets** 中按文件后缀选包，[核对 SHA-256](docs/GETTING_STARTED.md#选择程序包) 后完整解压。预编译包无需安装 Go。

| 系统 | 下载文件后缀 | 解压后双击根目录里的 |
| --- | --- | --- |
| Windows x64 | `windows-amd64.zip` | **`start.cmd`** |
| Mac，Apple 芯片 | `darwin-arm64.tar.gz` | **`start.command`** |
| Mac，Intel 芯片 | `darwin-amd64.tar.gz` | **`start.command`** |

**首次启动**会自动打开向导，保存后自检并连接企微。下次双击同一个文件，程序沿用已有配置。只生成配置可用 `setup.cmd` 或 `setup.command`。

**首次启动时，群权限回车默认选 `native-full`**，使用所选 CLI 的本机技能和 MCP。仅向完全可信的群开放。只想开放受控工具时，输入 `restricted`。

> [!WARNING]
> **同一实例的所有群共用群权限。** `native-full` 请求跳过 CLI 审批和 Codex 沙箱，获准提问的成员可能以运行账号的权限写入本机和远端。请只向完全信任的成员开放。代码目录不能限制原生工具。

- 选择已登录的 Agent。没检测到时可按向导中的链接安装，输入 `retry` 重试，或用 `back` 重选权限。
- 模型和思考强度回车沿用 CLI 默认值。输入 `1` 或 `#1` 选第一个本机候选，也能手填第三方模型 ID。纯数字 ID 如 `1` 请填 `id 1`，模型名叫 `default` 时填 `id default`。
- 视角选 `dev`。代码目录输入 `none` 使用新建的空目录，直接回车会自动扫描常用开发目录。机器人显示名请填企微完整昵称并保留空格。填入 Bot ID 和 Secret，不清楚管理员 UserID 可以留空。

输入 `back` 返回上一项，核对时输入 `1` 到 `4` 可以直接改对应步骤。沿用仅管理员私聊，核对权限后输入 `y` 保存，回车取消。确认词输错可重试。启动后保持窗口打开。[查看五步向导](docs/GETTING_STARTED.md#安装向导)

### 3. 配对并完成第一次问答

没有管理员时，等前台窗口提示企微订阅成功，在 **15 分钟内私聊**机器人，发送控制台显示的整条 `/pair` 命令。首次打开单聊窗口时，机器人也会自动发送欢迎引导（不消耗模型额度；未开放普通私聊的成员打开单聊可直接看到自己的 `UserID`，省去手敲 `/whoami`）。再私聊发 `/whoami` 确认管理员身份。已指定管理员的用户可以直接验证身份。

看到“配对码已隐藏”时，先停掉当前实例，再双击 `start.cmd` 或 `start.command` 前台启动。部分 Git Bash 窗口会把输出转到管道，Windows 也可以改用 PowerShell。[配对排查](docs/GETTING_STARTED.md#常见问题)

把机器人加入测试群。管理员每次通过企微的 **@ 菜单选中机器人**，一条一条发送命令，收到回复再发下一条。只 @ 机器人也能查看开群引导；群开启后空 @ 机器人会返回当前绑定项目、默认环境、已知结论（FAQ）与文档统计，以及按群视角定制的提问示例。

| 谁能在群里提问 | 管理员怎么开群 |
| --- | --- |
| 个人或全员可信的小群 | 发送 `/init`。未设置群名单时，通过机器人准入的群成员都能提问 |
| 只开放给指定成员 | 先让成员私聊 `/whoami` 核对 UserID。把 `/allow <UserID>` 中的 `<UserID>` 换成对方的账号，逐人添加，用 `/allow list` 核对名单，最后发 `/init`。名单只限制提问，群内答案对全群可见 |

看到“初始化完成”后，请同一位有权限的成员分别 @ 机器人发送下面两条消息。

```text
订单提交超时后，用户又点了一次提交。请列出三条防止重复扣款的测试用例。
把第二条展开成操作步骤和预期结果。
```

机器人能接着第二条用例回答，就跑通了开群、模型调用和个人续聊。普通问答无须扫码。用 `/context` 核对群背景。没有回复时，先看[连接与登录排查](docs/GETTING_STARTED.md#常见问题)。

| 要管理的权限 | 操作入口 |
| --- | --- |
| 谁能管理本实例 | 首次在私聊 `/pair`，日后用本机管理中心 `5` 核对或撤销 |
| 谁能在本群提问 | 群内 `/allow`、`/allow remove`、`/deny`、`/unblock`。管理中心 `4` → `5` 设置机器人自身的准入名单，管理员也受限制 |
| 群成员可以使用哪些本机工具 | 管理中心 `7` → `1` 选择全部群共用的 `group_mode`。切换前管理员可私聊 `/groups` 核对已开群 |
| 企微文档、会议等工具缺权限 | 管理中心 `8` 配置企微工具，管理员按提示私聊对应机器人发送 `/auth 服务名`，只在本机扫码 |

### 设置好以后

双击 **`manage.cmd` 或 `manage.command`** 打开本机管理中心。首页显示连接、群数、管理员人数及待处理变更。常用入口如下。

| 需要做什么 | 管理中心 |
| --- | --- |
| 调整模型和思考强度 | `6` → `2`，按引擎分别设置 |
| 改项目目录 | `7` → `2`，可填写多个仓库的共同父目录 |
| 仅允许指定成员私聊 | `7` → `4` 添加名单，保存后在 `7` → `3` 选 `allowlist` |
| 排查离线和凭据问题 | `11` 查看连接记录，`4` → `2` 按编号修复，`9` 本机自检（可输入 `smoke` 继续做端到端连接与模型推理冒烟） |
| 查看用量或项目 | `12` 查近 7 天统计，`13` 扫描本机项目 |

自检通过后，普通设置可由管理员发 `/reload`。需要重启时等执行和排队数归零后选 `3`。[管理中心与更新](docs/GETTING_STARTED.md#运行目录和更新)

习惯用终端时，在解压目录运行 `.\wecom-agent-dock.exe configure`（macOS 用 `./wecom-agent-dock configure`）。**下表序号属于 `configure` 菜单。**

| 需要做什么 | 入口 |
| --- | --- |
| 换默认 Agent 或调整权限 | 选 `1` 换引擎，`3` 改群权限，`6` 改私聊策略。遇到兼容性冲突可留在菜单继续调整，本轮修改会保留 |
| 换模型或调整思考强度 | 选 `9`，为各 Agent 单独设置。输入 `default` 取消该项覆盖。OpenCode v2 用 `provider/model#variant`。[模型与思考强度](docs/GETTING_STARTED.md#模型与思考强度) |
| 更新凭据、增删机器人、管理静态管理员 | 选 `11`，也可直接运行 `bots`。手写配置里 `admins:` 留空时也能直接添加首位管理员。[机器人和管理员](docs/GETTING_STARTED.md#机器人和管理员) |
| 启用企微通讯录和扫码提示 | 选 `10` 配置 `wecom-cli`。普通问答可跳过。[通讯录和扫码](docs/GETTING_STARTED.md#通讯录和扫码) |
| 停止或登录自启 | 配对完成后按 Ctrl+C 退出前台，再双击 `autostart.cmd` 或 `autostart.command`。停止用 `stop.cmd` 或 `stop.command`。[启停和更新](docs/GETTING_STARTED.md#运行目录和更新) |

保存后先运行 `check`（需要同时验证企微长连接与生效默认引擎最小推理时运行 `check -smoke`；本机同目录运行中实例会走回环状态核验而不会触发企微互踢，目录锁不约束其他机器或其他数据目录共用凭据；脚本验收可用 `check -json`）。模型和静态管理员可由管理员发 `/reload` 重载，改机器人名称、连接或凭据后要重启。**从旧版升级时**，如果为机器人设置了 `allow_from`，请先把需要使用它的管理员也列入名单。该限制同样适用于配对和管理命令。

## 群里怎么用

### 比较两个分支

假设 `orders` 仓库有 `main` 和 `release/1.0` 分支，`payments` 仓库有 `dev` 分支。请换成自己的项目和分支，或者跟着[可复现的双仓库示例](docs/GETTING_STARTED.md#用两个演示仓库验证分支对比)在空目录里创建它们。

如果仓库在试用目录之外，先[调整扫描目录](docs/GETTING_STARTED.md#安装后修改设置)，自检通过后由管理员发 `/reload`。未绑定项目的群也可能查到扫描范围内的项目，请只选择允许共享的目录。

在测试群里，管理员逐条 @ 机器人。**`/init` 指定项目会替换整份绑定并重建群背景，`/project add` 只追加。** 已有群先用 `/project list` 查看。

```text
/project scan
/init orders@main, orders@release/1.0
/project add payments@dev
/project list
```

分支用 `@` 指定，环境用 `env` 指定。例如 `/init orders@uat` 绑定分支，`/init orders env uat` 则使用本地目录并指定环境。遇到 `/init orders uat` 这样的歧义写法，机器人会提示你选一种，不改群设置。单发 `/init` 会保留此前设置的环境、名单、视角和引擎。

迭代结束后，发 `/project remove orders@release/1.0` 单独解绑旧分支。移除全部绑定先发 `/project clear` 核对影响。两种操作都保留业务背景和环境。同步或整理较久时会显示进度，请等最终回执。

看到订单的两个分支和支付的一个分支后，由同一成员依次提问。

```text
对比 orders 的两个分支，退款时限有什么变化？请列出文件和原文。
以新时限为准，给我一组刚好到期和超过时限的测试用例。
```

### 修改群背景

管理员用 `/context` 说清要改什么，也可用 `/env` 直接设置默认环境。每行单独发送，校验通过就生效，无需再确认或重新授权成员。

```text
/context 本群负责退款联调，验收要求是同一笔订单只能退款一次。
/context 补充验收要求，退款时限改为 48 小时。
/env SIT3
/context
```

最后一条查看群设置。环境名只指定查询目标，查数据还需相应工具和权限。误改背景时，用 `/context history` 核对最近 5 版，再用 `/context rollback` 恢复上一版。单独的 `/env` 不生成背景版本，要改回环境可再发一次 `/env` 加原环境名。[换分支、补文档与回滚](docs/GETTING_STARTED.md#群背景编辑与回滚)

### 引用消息继续排查

![演示对话。成员引用订单超时消息，补充虚构请求号，机器人核对代码和日志后给出依据。](docs/assets/conversation.svg)

图中使用虚构数据。查日志要先接入相应工具并授权。机器人只能读取企微推送给它的消息、引用片段和已保存的资料，无法补拉整群聊天记录。

| 你想做什么 | 群内 @ 机器人后发送 |
| --- | --- |
| 追问、换话题 | 直接提问或追问。发 `/new 帮我看支付回调` 另起话题并立即提问，单发 `/new` 或 `/reset` 只重置自己的会话 |
| 看状态和权限 | `/status` 查群编号、项目和权限摘要；`/whoami` 查看本人身份与提问权限；`/help` 查常用命令，`/help all` 按身份展开更多用法 |
| 管理员管理提问范围 | `/allow list` 公开显示名单。`/allow <UserID>` 添加或恢复成员，`/allow remove <UserID>` 仅移出白名单。`/deny <UserID>` 禁止提问，`/unblock <UserID>` 仅解除黑名单。`/on`、`/off` 请单独发送 |
| 长任务、取消 | `/long 对比两个分支并列出回归用例`、`/stop` |
| 补发、续查 | 单独发 `/last` 取回最近保存的答案，收到续接提示时单发 `/continue` |
| 评价与查群资料 | 直接点回复气泡自带的 👍/👎 评价（或发 `/feedback good\|bad`）。发 `/faq list` 看已核实的结论目录，发 `/faq 2` 查看第 2 条全文，发 `/doc` 看文档。管理员引用结论发 `/pin`（长回答自动提炼紧凑摘要并回显收录编号与正文预览）或用 `/faq delete 2` 删除第 2 条 |
| 管理员调整群设置 | `/agent list`、`/model list`、`/effort list` 只查询。`/agent claude` 切换引擎，重选同一引擎保留模型和强度。`/role qa` 改为测试视角，`/status` 查看群视角和本人视角，`/env` 查看默认环境 |

**`/model` 只改当前引擎的模型。** 先发 `/agent list` 核对引擎。使用 Claude Code 时先发 `/agent claude`，再发 `/model sonnet`。使用 Codex 时可发 `/agent codex`，再用 `/model` 加本机可用的模型 ID。单改强度发 `/effort high`。指定模型或强度会固定当前引擎，`/agent default` 恢复全部跟随。[模型与思考强度](docs/GETTING_STARTED.md#模型与思考强度) · [企微工具扫码](docs/GETTING_STARTED.md#通讯录和扫码)

第一次问答就提示模型或强度不支持时，先看 `/model` 和 `/effort` 显示的来源。群内设置错了才用 `/model default` 或 `/effort default` 清除。若跟随本机引擎配置，在管理中心 `6` → `2` 修改并重载。若使用 CLI 默认值，请在同一运行账号下验证 CLI。

默认最多排队 10 分钟，出队后普通任务最多执行 30 分钟，`/long` 单次 60 分钟。默认 5 分钟转后台，完成后再通知提问人。[排队、并发和超时](docs/GETTING_STARTED.md#排队和长任务)

## 整体架构

![普通群聊架构。网关通过 WebSocket 收发群消息，管理群工作区和会话，Agent CLI 按权限使用工具并请求模型。](docs/assets/architecture.svg)

网关和 CLI 运行在同一台电脑。模型服务由 CLI 配置决定。图中红色分支表示两种工具权限，适用范围见[权限边界](#权限边界)。

- **网关管理消息和状态。** 同一成员在同一群里按顺序执行，线程按群、成员和引擎分别保存。群背景、FAQ 和文档由本群共享。
- **Agent 负责分析。** 普通提问会带上允许使用的上下文。自然语言修改群背景走独立的临时调用，网关校验结果后再保存。查看历史和回滚不调用模型。
- **项目按需读取。** 扫描建立本地索引。绑定分支后，网关用独立 Git 工作树准备代码，默认距上次同步满 5 分钟后在下次提问前尝试刷新。刚推送代码时管理员可发 `/sync`。

### Agent 每次都会收到哪些信息

![同一成员继续提问时，网关先判定能否复用会话，再决定是否补发群资料，最后加上本轮问题。](docs/assets/context.svg)

**首次带上，变化后再带一次。** 修改群背景或默认环境、追加或替换项目和分支、同一分支同步到新提交后，网关在**每位成员下次提问时**带上最新资料。只要原会话可用，就能接着聊。资料没再变，下一轮就省略重复内容。

默认不按空闲分钟数或提问轮数自动换话题。超过 14 天未活跃的会话记录会被定期清理。权限变化或引擎线程失效时，也可能需要重新开始。

**Agent 已经记得项目位置？** 可以跳过 `/project describe`。需要按业务名查仓库时，管理员发 `/project describe orders 负责下单和退款` 即可保存检索摘要。摘要供本机所有未绑定项目的群检索，不能授予文件权限。 用 `/project describe list` 查看当前索引中的摘要，`/project describe clear orders` 删除该项目的共享摘要。

[会话变化速查表](docs/GETTING_STARTED.md#哪些操作会换会话) · [一条消息的执行过程](docs/GETTING_STARTED.md#从消息到回复) · [本地存储与会话隔离](docs/GETTING_STARTED.md#哪些数据会保留) · [多分支与同步](docs/GETTING_STARTED.md#多项目与迭代)

## 权限边界

| 群模式 | 工具范围 |
| --- | --- |
| `restricted` | 受控文件读取、搜索和 Git 历史，支持的引擎可接入只读 MCP |
| `trusted` | 在受控能力上添加已授权的技能和经过审核的查询脚本 |
| `native` | 使用所选 CLI 的非交互权限，可能写入 |
| `native-full` | 请求跳过 CLI 审批和 Codex 沙箱，限完全可信的团队 |

原生群支持全部七个引擎。受控群和普通成员私聊可选 Codex、Claude Code、OpenCode v2，其中 OpenCode 仅接入本地只读工具。默认仅管理员能私聊。管理员私聊使用单独的 CLI 权限设置，开放给普通成员的私聊仍受控。`/role` 改变回答视角，不授予权限。**群回复对全群可见，提问白名单不能限制谁能看到答案。**

### 复用本机技能和 MCP

首次向导选择 `native-full` 后已启用本机工具。管理员发 `/agent list` 查看本群可用的引擎，发 `/agent opencode` 或 `/agent pi` 等指令切换。每个引擎使用各自的登录、技能和 MCP 配置。若希望沿用 CLI 自身的非交互审批规则，可将 `config.yaml` 已有的 `group_mode` 改为下面的值。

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
