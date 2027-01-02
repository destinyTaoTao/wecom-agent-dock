# WeCom Agent Dock 使用与部署指南

[返回首页](../README.md) · [下载最新版](https://github.com/destinyTaoTao/wecom-agent-dock/releases/latest) · [配置模板](../config.example.yaml) · [常见问题](#常见问题)

| 你要做什么 | 从哪里开始 |
| --- | --- |
| 在新电脑上运行 | [选包](#选择程序包) → [准备账号](#企业微信与-cli) → [五步设置](#安装向导) → [验证第一条回复](#启动并验收第一条消息) |
| 在已经开通的群里提问 | [提问、追问和取消](#群和会话) · [长任务](#排队和长任务) · [反馈](#反馈和复盘) |
| 给群接入代码和业务背景 | [双仓库实操](#用两个演示仓库验证分支对比) · [项目索引](#项目和环境) · [修改和回滚](#群背景编辑与回滚) |
| 给团队开放工具 | [权限与数据边界](#权限与数据边界) · [本机技能和 MCP](#直接使用本机技能和-mcp) · [受控工具](#受控工具) · [通讯录和扫码](#通讯录和扫码) |
| 维护或开发 | [调整设置](#安装后修改设置) · [模型与思考强度](#模型与思考强度) · [机器人和管理员](#机器人和管理员) · [架构与原理](#架构与工作原理) · [自启和更新](#运行目录和更新) · [验收清单](#验收清单) · [开发验证](#开发验证) |

## 首次启动

先在测试群用虚构数据跑通问答。机器需要保持在线，网关会主动连接企业微信。Agent CLI 按自己的配置访问模型服务，问题和相关资料可能发往远端并消耗账号额度。建议用专用系统账号运行，只授予必要权限。

### 选择程序包

打开 [GitHub Releases 最新版](https://github.com/destinyTaoTao/wecom-agent-dock/releases/latest)，展开 **Assets**，下载下表对应的压缩包和同版本的 `SHA256SUMS.txt`。预编译包已经包含程序和启动脚本，无需安装 Go 或单独部署数据库。更新已有实例先看[升级说明](#运行目录和更新)。

| 运行平台 | 文件后缀 | 需要准备 |
| --- | --- | --- |
| Windows x64 | `windows-amd64.zip` | PowerShell、可用的 Agent CLI |
| Apple Silicon Mac | `darwin-arm64.tar.gz` | 终端、可用的 Agent CLI |
| Intel Mac | `darwin-amd64.tar.gz` | 终端、可用的 Agent CLI |
| 源码构建 | `source.zip` 或 Git 克隆 | Git、Go 1.26.3 或兼容工具链，见[构建步骤](../README.md#从源码构建) |

用 `Get-FileHash -Algorithm SHA256 .\文件名.zip` 或 `shasum -a 256 文件名.tar.gz` 对比同一套包的 `SHA256SUMS.txt`。核实来源后解压，进入含可执行文件和 `config.example.yaml` 的目录。Mac 建议用 `tar -xzf 文件名.tar.gz` 保留执行权限。系统拦截未签名程序时可从源码构建。

### 企业微信与 CLI

在企业微信客户端的 **工作台 → 智能机器人** 里选择 **创建机器人 → 手动创建 → API 模式创建**。连接方式选 **使用长连接**，妥善保管生成的 Bot ID 和 Secret。设置机器人可见范围，保存配置。API 模式无需在创建页面预览调试。[官方分步截图](https://open.work.weixin.qq.com/help2/pc/cat?doc_id=21677)

网关主动连接 `wss://openws.work.weixin.qq.com`。请使用智能机器人的凭据，普通群机器人 Webhook 地址不能填在这里。确认网络能访问企业微信和所用模型服务。[企微长连接协议](https://developer.work.weixin.qq.com/document/path/101463)

选择一个引擎，按官方指南安装并登录。可选 [Codex CLI](https://learn.chatgpt.com/docs/codex/cli)、[Claude Code](https://code.claude.com/docs/zh-CN/quickstart)、[OpenCode v2](https://opencode.ai/docs/) 或[其他原生 CLI](#原生引擎对照)。用将来运行网关的系统账号在终端发一个简单问题，确认能正常回答。

读取指定分支、查看本地历史还需要 Git。Windows 上，受控工具使用的隔离登录和技能镜像需要创建符号链接的权限。仅用原生群和管理员私聊时，网关无需创建这些链接。

### 安装向导

只想先试用问答，第 3 步输入 `none`，保存时自动创建空目录。也可以选已建好的演示目录，之后随时[更改扫描位置](#安装后修改设置)。凭据仅在本机输入，请勿发进聊天。

**没找到可用引擎时**，按屏幕上的安装链接准备一种 CLI，用相应命令的 `--version` 和 `--help` 检查能否找到 CLI。输入 `retry` 重新检测当前模式，`back` 重选权限。若刚修改 PATH，请退出向导，重新打开启动入口。

**只需双击一个文件。** 从 `v0.12.0` 起，Windows 双击解压根目录下的 `start.cmd`，macOS 双击 `start.command`。首次设置完成后自动自检并在前台启动。再次双击会沿用已有配置，若自检失败则先按提示修复。保持窗口打开，按 Ctrl+C 停止。后台自启已在运行时，请勿重复启动。

| 用途 | Windows | macOS |
| --- | --- | --- |
| 完成设置并启动 | `start.cmd`，原有的 `scripts\start.cmd` 也可以使用 | `start.command` |
| 只设置，稍后启动 | `setup.cmd` | `setup.command` |
| 管理中心，查看状态、改设置和重启 | `manage.cmd` | `manage.command` |
| 停止当前实例 | `stop.cmd` | `stop.command` |
| 安装或移除登录自启 | `autostart.cmd` | `autostart.command` |
| 终端中只做设置 | `.\wecom-agent-dock.exe setup -config .\config.yaml` | `./wecom-agent-dock setup -config ./config.yaml` |

使用原有配置时可直接跳到[启动验收](#启动并验收第一条消息)。需要手写 YAML 时可改用[手动配置](#凭据和首次配对)。

| 向导步骤 | 初次试用怎么选 | 后续可调整的内容 |
| --- | --- | --- |
| 1. 群权限和 Agent | **回车选 `native-full`**，再选已登录的 CLI。需要限制工具时选 `restricted` | 回车选首个可用的 CLI。没有可用原生引擎时，按提示回车切换到 `restricted` 重新检测。模型和思考强度可留空，或选择[本机模型和第三方路由](#模型与思考强度) |
| 2. 新群偏好 | 沿用 `dev` 和仅管理员私聊 | `qa` 偏测试，`pm` 偏产品。视角不改变授权。输入 `edit` 可改私聊策略、执行和排队超时（秒）、分支刷新间隔（分钟） |
| 3. 扫描范围 | 输入 `none` 暂不接入项目 | 可填多个仓库的共同父目录。首次直接回车会自动扫描常用开发目录，未绑定项目的群也可能查到这些仓库 |
| 4. 机器人信息 | 如果检测到 `wecom-cli`，普通问答回车跳过。用机器人在企微中的完整昵称作显示名，保留昵称里的空格。管理员 UserID 不清楚可留空或输入 `pair`，实际账号叫 pair 时填 `id:pair` | 显示名默认 `main`。Bot ID 和 Secret 隐藏输入，回车后提示已收到。保存在新数据目录的 `secrets/primary.yaml`，主配置只记录路径 |
| 5. 核对并保存 | 首次使用 `native-full` 和仅管理员私聊时，输入 `y` 保存，回车取消 | 若选择 `native` 或开放普通成员私聊，按提示输入确认词。输入无法识别时会保留草稿并重新询问 |

> [!WARNING]
> **同一实例的所有群共用群权限。** 向导默认的 `native-full` 请求跳过 CLI 审批和 Codex 沙箱。未限制提问名单时，所有已开启群的成员都可能触发本机或远端写入。扫描目录不能限制原生工具。仅在信任所有可提问成员时使用。

选项写错、凭据留空或 UserID 格式不对时，按提示重填当前项。输入 `back` 退回上一项，回车保留已经填好的值。核对页输入 `1`、`2`、`3` 或 `4` 可以只改对应步骤，改完回到核对页。重新编辑已填的管理员时输入 `pair` 改用首次配对。更换 Bot ID 后需要重填 Secret，勿粘贴群 Webhook 地址或使用昵称代替 UserID。

两项凭据都不会回显，收到输入不代表企微已接受。向导不会覆盖已有配置、继承旧安装的授权或注册登录自启。检测 CLI 时只核对版本和必要参数，不能代替真实问答。

保存前，向导会按最终选择的群权限、私聊策略、模型和强度复检引擎。若当前 CLI 不支持新增参数，可在提示处重新选择模型和强度，输入 `default` 单独清除不支持的覆盖值。其他步骤的输入会保留。

### 启动并验收第一条消息

**先确认只启动一次。** 已双击 `start.cmd` 或 `start.command` 启动时，保持该窗口打开，直接做下方第 1 步的连接检查。只做了设置的用户在程序目录执行对应平台命令，先通过 `check` 自检。

```powershell
# Windows PowerShell
.\wecom-agent-dock.exe check -config .\config.yaml
if ($LASTEXITCODE -eq 0) { .\wecom-agent-dock.exe run -config .\config.yaml }
```

```sh
# macOS
./wecom-agent-dock check -config ./config.yaml && sh scripts/run.sh --config ./config.yaml
```

`check` 默认完全离线运行：打开 SQLite，检查配置、本机 Git 可用性和 CLI 参数，提示凭据、符号链接和工具配置问题，不发起企微网络连接或模型调用。省略 `-config` 时依次使用 `WECOM_AGENT_DOCK_CONFIG` 和当前目录的 `config.yaml`。

需要端到端验证“企微凭据长连接 + 各机器人生效默认引擎登录与模型路由”时，可显式加上 `-smoke`（也在管理中心选 `9` 后输入 `smoke` 触发）；自动化脚本验收可加 `-json` 输出不含凭据、路径和身份标识的结构化诊断结果：

```powershell
# 端到端冒烟（本机同目录运行中实例会走回环 /status 核验并跳过重复握手，避免互踢）
.\wecom-agent-dock.exe check -smoke -config .\config.yaml
# 输出脱敏 JSON 诊断报告（可与 -smoke 组合）
.\wecom-agent-dock.exe check -json -config .\config.yaml
```

`check -smoke` 会按各机器人实际生效的 `default_agent` 与有效模型配置去重后发起隔离无工具最小推理。离线探测企微长连接期间会在 `<data_dir>/wecom-agent-dock.lock` 上持有排他实例锁，**该目录锁仅约束本机共用同一 `data_dir` 的进程，不能防止其他机器或其他数据目录同时使用同一套企微凭据**。遇到状态端口身份冲突、仅持锁而无 `/status` 响应，或磁盘配置与独立凭据变更尚未重载/重启生效时，命令不会发起新握手，并以非零退出码（JSON `ok: false`、`smoke.wecom_skipped: true`）标记为未验证，避免虚报新凭据已通过。

若 `bot_id` 或 `bot_secret` 来自环境变量，运行中的实例只能确认当前连接在线，无法通过文件版本核实进程环境。此时 `check -smoke` 同样返回未验证和非零退出码，即使变量没有变化。需要验证当前环境凭据时，请在实例停用后运行检查。多引擎结果请查看 `smoke.agents` 和整体 `ok`。兼容字段 `smoke.default_agent` 优先展示参与检查的全局默认引擎，否则展示首个实际检查的引擎。

**按场景看自检结果。** 每个引擎分别显示群聊、管理员私聊和普通成员私聊的支持情况。机器人默认引擎必须满足群聊及已开放的成员私聊。管理员私聊问答缺参数时会单独提示，`/pair` 和 `/whoami` 等管理命令仍能用。未使用的引擎可以缺失。例如开放普通成员私聊时，Pi 可以单独用于原生群，但不能设为同时服务成员私聊的默认引擎。

1. **检查连接。** 保持前台窗口打开，等“企微长连接订阅成功”。失败时按窗口或 `<data_dir>/status.txt` 提示检查。默认[健康检查](http://127.0.0.1:18900/healthz)成功表示至少一个机器人在线，多个机器人要在[本机状态页](http://127.0.0.1:18900/status)逐项核对 `bots`。
2. **确认管理员身份。** 没有静态或已配对管理员时，从**首个机器人订阅成功**起 15 分钟内，打开机器人单聊会收到迎新提示，按提示私聊发送前台控制台给出的整条 `/pair` 命令（包含六位码，配对码本身绝不会通过企微下发）。多机器人共用这段时间，断线重连不会续期。勿在群里发送。已指定管理员时跳过配对。私聊发 `/whoami` 核实身份。
3. **启用测试群。** 把机器人加入群聊。管理员每次通过企微的 @ 菜单选中机器人。全员可信时直接发 `/init`。只开放给部分成员时，对方打开与机器人的单聊窗口（或私聊发 `/whoami`）即可直接看到并复制自己的 `UserID`。把 `/allow <UserID>` 中的 `<UserID>` 替换为实际账号，逐人添加，用 `/allow list` 核对并发送 `/init`。先设名单不会提前开群，初始化后保留名单。收到初始化完成的回复后发 `/context` 核对背景，或空 `@机器人` 查看群上下文摘要与单个角色提问示例。用 `/status` 核对群编号、项目和权限概况。`/on`、`/off` 不接收参数，`/on alice` 不会开启群聊或修改名单。
4. **验证模型和续聊。** 同一成员在群内发下面两条消息。每次都 @ 机器人，等上一条回答完成再发下一条。

```text
订单提交超时后，用户又点了一次提交。请列出三条防止重复扣款的测试用例。
把第二条展开成操作步骤和预期结果。
```

能收到三条用例，追问又能接上其中第二条，就完成了首次验证。若群命令正常但普通问题失败，优先检查 Agent 登录、模型和额度。[按现象排查](#常见问题)

| 想要的权限 | 由谁在哪里操作 |
| --- | --- |
| 成为实例管理员 | 首位管理员私聊 `/pair`，后续由运行机器的维护者在管理中心 `5` 管理静态和配对管理员 |
| 让指定成员在群里提问 | 群管理员在目标群使用 `/allow`、`/deny` 和 `/unblock`，前提是用户通过机器人自身的 `allow_from` |
| 调用企微文档、会议等服务 | 管理中心 `8` 配置 `wecom-cli`，管理员按提示私聊 `/auth`，在本机桌面扫码。普通问答不需要这项权限 |
| 调整群内可用的本机工具 | 管理中心 `7` → `1` 修改全实例的 `group_mode`。授权提问前确认成员可信，回答对全群可见 |

## 用两个演示仓库验证分支对比

**目标**是在同一群里比较 `orders` 的两个分支，再从 `payments` 读取退款次数上限。两个仓库只包含虚构配置，不依赖远端 Git、数据库或额外技能。模型问答仍需正常登录和可用额度。

### 创建演示仓库

使用 Git 2.28 或更高版本。在向导选定的**空代码目录**（选择 `none` 时看保存后的扫描范围）打开 PowerShell 或 macOS 终端，该目录应位于其他 Git 仓库之外。请勿在已有 `orders` 或 `payments` 的位置重复执行。`git config --file` 只写两个演示文件，提交身份仅供当前命令使用。

```sh
git init -b main orders
git config --file orders/refund.ini refund.windowHours 24
git -C orders add refund.ini
git -C orders -c user.name=Demo -c user.email=demo@example.invalid commit -m "24 hours"
git -C orders switch -c release/1.0
git config --file orders/refund.ini refund.windowHours 48
git -C orders -c user.name=Demo -c user.email=demo@example.invalid commit -am "48 hours"
git -C orders switch main
git init -b dev payments
git config --file payments/policy.ini refund.maxCount 1
git -C payments add policy.ini
git -C payments -c user.name=Demo -c user.email=demo@example.invalid commit -m "One refund"
```

### 扫描和绑定

如果仓库放在其他目录，先用 [`configure`](#安装后修改设置) 更改扫描位置，完成自检和 `/reload`。请使用测试群，下面的 `/init` 会替换整份项目绑定。

管理员逐条 @ 机器人。先扫描并搜索项目，核对后一次绑定三个分支。

```text
/project scan
/project search orders
/project search payments
/init orders@main, orders@release/1.0, payments@dev
/project list
```

看到 `orders @ main`、`orders @ release/1.0`、`payments @ dev` 三条绑定，说明代码已就绪。也可以按[首页示例](../README.md#比较两个分支)先绑定两个分支，再用 `/project add payments@dev` 追加。两种写法任选一种，都不调用模型。

### 提问并核对结果

同一成员分别发送下面两条消息。

```text
读取 orders 两个分支的 refund.ini 和 payments 的 policy.ini。用表格比较退款时限和每单退款次数上限，列出分支、文件和字段。
假设只看时限，订单提交后第 30 小时申请退款，两个版本的判断有什么区别？
```

回答措辞可以不同。用下面三项核对机器人是否读对了文件。

| 项目和分支 | 证据 | 应读到的值 |
| --- | --- | --- |
| `orders@main` | `refund.ini` 的 `refund.windowHours` | 24 小时，第 30 小时已超时 |
| `orders@release/1.0` | 同一文件和字段 | 48 小时，第 30 小时仍在时限内 |
| `payments@dev` | `policy.ini` 的 `refund.maxCount` | 每单最多 1 次 |

如果两个值相同，先用 `/project list` 确认确实绑定了两个分支。在演示目录运行 `git -C orders show main:refund.ini` 和 `git -C orders show release/1.0:refund.ini` 核对提交内容。即使本地 `orders` 仍停在 `main`，网关也能通过独立工作树读取另一分支。

### 追加背景再回滚

管理员逐条发送，先保存一条验收约定，再让 Agent 修改。每一步都等到成功回复后再继续。

```text
/context 追加验收约定，所有时间统一按 UTC 记录，保留当前项目和分支。
/context 把验收记录的时区改为北京时间，其他内容不变。
/context show
/context history
/context rollback
/context show
```

第一次查看应是北京时间。确认历史中编号 1 的记录为 UTC 再回滚，最后查看应恢复 UTC。三条项目绑定和仓库里的文件值应保持不变。想逐字保存可以用 `/context append 所有时间统一按 UTC 记录。`。[回滚的范围与编号](#群背景编辑与回滚)

## 手动配置与调整

### 安装后修改设置

在程序目录运行下列命令。macOS 请将 `.\wecom-agent-dock.exe` 换成 `./wecom-agent-dock`。多实例时在 `configure`、`bots`、`config show` 或 `config set` 后、键名之前加 `-config <path>` 指定配置。

```powershell
.\wecom-agent-dock.exe config show
.\wecom-agent-dock.exe configure
```

`config show` 只显示文件里的关键设置，不显示凭据和成员标识。`configure` 可以按序号连改几项，分支刷新间隔和两项超时在高级设置中。回车结束选择，核对时输入 `back` 返回并保留本轮修改。输错确认词可重试，确认页直接回车或输入 `q` 会放弃修改。只改一项时，在程序名后接下表命令，例如 `./wecom-agent-dock config set default_role qa`。

也可以从[本机管理中心](#运行目录和更新)进入分组，或使用 `configure -section agent`（引擎与模型）、`configure -section access`（权限与目录）、`configure -section wecom`（企微工具）。分组菜单从 1 开始编号，输入 `all` 展开完整菜单。编辑时用 `back` 返回。以下序号以不带参数的 `configure` 为准。

**切换权限后怎么选引擎？** 改群权限（`3`）或私聊策略（`6`）时，程序会重新检测本机 CLI。例如默认引擎是 Pi，群权限改为 `restricted` 后，选 `1` 指定可用的 Codex、Claude Code 或 OpenCode v2。原引擎不可用时，回车只返回菜单。没有兼容引擎时，可调整权限，或安装 CLI 后选 `1` 重新检测。

如果提示某个机器人单独指定了 `default_agent`，按提示的序号检查 `config.yaml` 中的 `bots` 列表。可以保留兼容的群权限，也可以取消本轮编辑，修改或删除对应机器人的 `default_agent` 后再试。保存前发现引擎冲突时，`configure` 会保留本轮修改供继续调整。单条 `config set` 校验失败时不会写入文件。

| 示例 | 影响 |
| --- | --- |
| `config set default_agent claude` | 修改默认 Agent。单独指定引擎的机器人和群保留原选择，群内用 `/agent default` 恢复跟随 |
| `config set default_role qa` | 修改新群视角。已有群可用 `/role default` 复制当前默认值 |
| `config set group_mode restricted` | 修改整个实例的群权限。另可选 `trusted`、`native` 或 `native-full`，切换前核对所有已启用群的成员范围 |
| `config set project_root "C:\projects"` | 更改扫描起点，`none` 新建试用空目录，`auto` 恢复常用目录。保留已绑定项目。重载后用 `/project scan` 刷新 |
| `config set sync.ttl_minutes 10` | 设置按需自动刷新间隔，`0` 仅手动刷新 |
| `config set concurrency.turn_timeout_seconds 1800` | 设置普通问答的执行时限为 30 分钟 |
| `config set concurrency.queue_timeout_seconds 600` | 设置排队时限为 10 分钟，`/long` 同样适用 |
| `config set dm_policy admin_only` | 限制为仅管理员私聊。选择 `open` 会允许可见成员私聊，普通成员仍走受控工具。先在 `configure` 第 13 项保存 `allowed_dm_users`，再选择 `allowlist` 即可只对指定成员开放 |
| `config set access.wecom_cli wecom-cli` | 同 `configure` 第 10 项。也可填程序绝对路径，`off` 关闭。启用后仍需[初始化和授权](#通讯录和扫码) |

命令仅修改本机配置文件，保留凭据引用和其他字段。复杂 YAML 写法无法安全修改时会提示手动编辑。保存后先运行 `check`，再由管理员发送 `/reload` 并核对 `/status`。修改权限可能取消在途请求。原生群切回受控模式前，若群内单独指定了 Pi、DSH、WorkBuddy Code 或 ZCode，请先用 `/agent` 切换到 Codex、Claude Code 或 OpenCode v2。机器人身份、凭据和数据目录等其他配置请按[运行目录和更新](#运行目录和更新)处理。

`none` 会在主目录下新建专用空目录，避免扫描常用开发目录。它不清除已有群绑定和手写的 `repos`，也不能限制原生工具能访问的路径。

若保存时程序意外退出，先确认没有其他配置编辑进程在运行，并检查原配置是否完整。确认对应的 `config.yaml.edit-lock` 已失效后再移除它。残留的 `.dock-config-*.tmp` 可能包含凭据，按私有配置处理，不要上传。不要清理正在运行的机器人实例锁。

### 模型与思考强度

**第一次设置**只需配置所选的 Agent。**日后调整**时用 `configure` 第 `9` 项，选任意引擎，设置模型和该引擎支持的强度。可以接着再选 `9` 配置其他引擎，无需改变默认 Agent。首次回车沿用 CLI 默认值，编辑时回车保留当前值，输入 `default` 单独清除该项覆盖。向导、模板和省略 `agents` 的配置都不再预设 Codex 模型或强度。

**已有第三方模型**时，输入 `1` 或 `#1` 选择第一项，也能直接填 CLI 使用的模型 ID、别名或路由。有候选时，纯数字按序号处理，越界会要求重选。填写字面 ID 用 `id 1`、`id default`。单独输入 `default` 清除覆盖。命令行 `config set` 无需选择序号。向导参考 Codex 的 `config.toml`、Claude 的 `settings.json`、OpenCode 的 `opencode.json`、Pi 和 WorkBuddy Code 的 `models.json`，最多列出 8 个候选。识别到 Codex 的 `model_reasoning_effort`、Claude 的 `effortLevel` 或 OpenCode 模型的可用变体时也会提示。回车不会把候选写入配置。

候选旁标注了来源。Codex 优先读取显式指定的 `agents.codex.codex_home`。原生群还会参考运行账号及引擎环境中的 `CODEX_HOME`、`CLAUDE_CONFIG_DIR`。OpenCode 的 `provider` 和 `providers` 中声明的模型会合并去重。标有“仅供参考”的来源不代表当前 CLI 已采用其中的设置。配置放在别处、使用 JSONC 或通过插件提供时可能没有候选。这里不会联网查询账号权限，也不会把服务地址、密钥或插件复制到网关配置。不要在模型栏填写凭据。

| Agent | 模型和强度示例，接在程序名后 | 支持的覆盖方式 |
| --- | --- | --- |
| Codex | `config set agents.codex.model vendor/route.v1`、`config set agents.codex.effort high` | `none`、`minimal`、`low`、`medium`、`high`、`xhigh` |
| Claude Code | `config set agents.claude.model sonnet[1m]`、`config set agents.claude.effort medium` | `low`、`medium`、`high`、`xhigh`、`max` |
| OpenCode v2 | `config set agents.opencode.model "vendor/model#deep"` | 用 `provider/model`，若供应商提供变体可加 `#variant`。不另设 `effort` |
| Pi | `config set agents.pi.model "provider/model"` | 用 `agents.pi.effort` 设置推理强度，对应 CLI 的 `--thinking` |
| DSH | `config set agents.dsh.model "deepseek-official/deepseek-flash"` | 可再设 `agents.dsh.effort`。覆盖值通过临时配置传入，保留本机 headless 默认设置 |
| WorkBuddy Code | `config set agents.workbuddy.model "vendor/model"` | 用 `agents.workbuddy.effort` 设置推理强度 |
| ZCode | 在本机 CLI 中选择 | 该版本的单轮命令沿用本机模型和推理设置 |

表内模型和变体是示例。修改全局或机器人默认引擎使用的模型、强度时，保存前会核对所需的 CLI 参数。`configure` 检查失败后保留本轮输入，选 `9` 修正。`config set` 检查失败时不写文件。可预先配置尚未启用的其他引擎。具体模型支持哪些档位由 CLI 版本和供应商决定，不确定时先留空。要恢复默认，例如依次运行 `config set agents.codex.model default` 和 `config set agents.codex.effort default`。每条命令保存前都会要求确认。

**模型名与服务认证分开配置。** 受控会话使用隔离目录。仅指定模型名不会把个人 Codex 或 OpenCode 的自定义供应商配置带入隔离目录。受控 Claude 默认不读取个人模型认证。若 `~/.claude/settings.json` 的 `env` 含可用认证字段，首次选择受控 Claude 时可单独同意读取。后续用 `configure` 第 `12` 项或 `config set agents.claude.use_model_settings true` 开启，仅传给受控 Claude 允许的字段。关闭用 `false`。开启前确认获准成员可以使用该账号和服务。原生群使用运行账号的 CLI 配置，[按原生权限核对工具](#直接使用本机技能和-mcp)。

**生效顺序**为当前会话选定的引擎、机器人 `default_agent`、全局 `default_agent`。群内明确设置的模型或强度优先，其余字段沿用该引擎的配置。修改本机配置后先 `check`，再由管理员发 `/reload` 和 `/status` 核对。后台找不到 CLI 时可设置 `agents.<引擎>.binary` 的绝对路径。

**只调当前群**时，管理员在群里 @ 机器人，单独发送以下文字命令。私聊调整只影响对应私聊。切换引擎、模型或强度前请等任务完成。只把当前生效的值改成固定值，或恢复跟随后实际参数不变时，保留任务与续聊。实际切换模型或强度后重新开始对话。

| 目的 | 示例 |
| --- | --- |
| 看当前设置 | `/agent list` 按当前使用场景检查本机 CLI。`/model list` 和 `/effort list` 查看值与来源，后者还会列出档位。这三条命令省略参数或改用 `help` 也只查询，不影响任务 |
| 查看或选择特殊模型名 | 候选仅在本机查看，管理中心选 `6` → `2`。模型 ID 恰好叫 `list`、`help` 或 `default` 时请发 `/model set list`、`/model set help` 或 `/model set default` |
| 重选当前引擎 | 已指定 Codex 模型与强度后，再发 `/agent codex` 保留两项。只给新模型时沿用原强度。`/init` 中重选同一引擎也是如此。换到另一引擎不会继承前一个引擎的覆盖值 |
| 只改一个值 | `/model vendor/route.v1` 或 `/effort high` 保留另一项，并固定当前引擎。OpenCode v2 用 `/model vendor/model#deep` |
| 同时切换引擎和强度 | `/agent claude default high` 沿用配置中的 Claude 模型。不要省略中间的 `default` |
| 恢复跟随 | `/model default` 或 `/effort default` 只清除该字段，已固定的引擎仍然保留。`/agent default` 一并清除引擎、模型和强度覆盖 |

`/model` 不会代你切换引擎。例如先发 `/agent claude`，再发 `/model sonnet`。如果当前是 Codex，直接发 `/model sonnet` 会把 `sonnet` 当作 Codex 的模型 ID。使用第三方路由时请按该 CLI 的实际配置填写。切换前会检查 CLI 和参数兼容性，检查失败保留原设置。仍需用虚构问题验证模型、账号和额度。

**模型或思考强度不被接受时**，管理员先发 `/model` 和 `/effort` 看来源。当前会话指定的值可用 `/model default` 或 `/effort default` 清除。若跟随引擎配置，本机管理中心选 `6` → `2`，选对引擎后改为有效值或输入 `default`，保存、自检并发 `/reload`。若已经是 CLI 默认，请在运行机器人的账号下检查模型路由、变体、服务权限和认证。群内的 `default` 不会修改电脑上的配置文件。

**能问答但无法整理群背景时**，请检查受控会话的供应商配置和认证。`/init ai` 和调用 AI 的 `/context` 修改沿用群模型及强度，但整理过程隔离个人历史与工具，原生群中能使用的第三方服务不一定在此环境可用。切勿把密钥发到群里。可以先用 `/init` 开群，再按[背景编辑说明](#群背景编辑与回滚)补资料。

### 机器人和管理员

在程序目录运行 `.\wecom-agent-dock.exe bots` 或 `./wecom-agent-dock bots`。也可以从 `configure` 第 `11` 项进入。机器人管理每次单独保存一项，有其他待保存设置时先保存或取消。 下表序号属于完整的 `bots` 菜单，管理中心有独立的[分组序号](#运行目录和更新)。

| 选项 | 操作和影响 |
| --- | --- |
| `1` 改显示名 | 只修改本机识别用的名称，请与企微实际昵称保持一致 |
| `2` 更新凭据 | 选目标机器人，重新输入 Bot ID 和 Secret。仅更新独立的 `credentials_file`。内联或环境变量凭据按提示在来源处修改。更换 Bot ID 会沿用原有群、管理员和准入配置，高权限模式需重新确认 |
| `3` 新增机器人 | 输入独立名称和凭据，在 `<data_dir>/secrets` 下新建独立文件。共享本实例管理员、数据和群模式。新机器人不会复制其他机器人的 `allow_from`，启动前检查可见范围和准入名单 |
| `4` 添加、`5` 移除静态管理员 | 使用本人核对过的 UserID。添加前按机器人编号核对准入结果，身份对全实例生效，但不会自动扩大 `allow_from`。移除静态身份后，已配对的人仍是管理员 |
| `6` 移除机器人 | 删除该配置条目及内联字段，独立凭据文件和历史记录保留。至少保留一个机器人 |
| `7` 查看管理员 | 分别显示静态与配对管理员数量和部分隐藏的标识。若同一个人有两种授权，彻底撤权要同时处理 |
| `8` 撤销单人配对 | 停机前核对身份。停机后按本次配对列表输入 `#1` 等编号，或直接输入完整 UserID。核对提示再输入 `revoke` 确认。若脱敏后同名，必须使用完整 UserID。静态管理员不受影响 |
| `9` 重新开放配对 | 先停机且确认没有静态管理员。输入 `pair` 撤销全部配对。下次双击 `start.cmd` 或 `start.command` 前台启动，由首位成功配对的人获得实例管理权 |
| `10` 机器人准入 | 为指定机器人维护 `allow_from`。这是群和私聊共同的第一道检查，静态管理员和配对管理员也要通过 |

如果独立凭据文件丢失，先找备份。也可在管理中心选 `4` → `2`，按原路径重建。多份丢失时，按提示的缺失编号逐一修复，全部完成后再运行 `check` 和重启。仅支持配置文件同目录或 `data_dir/secrets` 内的独立 YAML，父目录须已存在、路径不经过链接且文件系统支持硬链接。不会覆盖损坏文件。超出范围时请在本机恢复原文件并检查访问权限。

核对机器人或静态管理员操作时，输入 `back` 可返回修改。新增或更新机器人时，返回后回车保留已填的凭据，更换 Bot ID 后须重新填写 Secret。

手写配置省略 `admins`，或写成 `admins:`、`admins: null`、`admins: ~`、`admins: []`，都可以直接选 `4` 添加首位静态管理员。不要给 `null` 或 `~` 加引号。

先备份私有配置和凭据。列表编辑可能重排对应的 `bots` 或 `admins` 段。保存后运行 `check`。静态管理员可由现有管理员发 `/reload` 或重启生效，其他操作都要重启。检查本机状态页后，私聊 `/whoami` 确认身份。不同组织或权限范围请分开实例、运行账号和数据目录。

### 凭据和首次配对

**手动配置时使用**。执行 `.\wecom-agent-dock.exe init-config`（Windows）或 `./wecom-agent-dock init-config`（macOS），从[模板](../config.example.yaml)生成 `config.yaml`，已有文件不会被覆盖。配置使用 UTF-8，Windows 路径可写成 `C:/projects`。只编辑私有配置。

**方式一**。沿用模板，把 `WECOM_BOT_ID` 和 `WECOM_BOT_SECRET` 放进实际运行进程的环境。不要把密钥写到命令参数或群消息。

下图第 4 步只针对环境变量方式。使用安装向导时，凭据文件已由程序生成，可以跳过这一节。

![创建智能机器人及配置长连接的四步示意](assets/wecom-setup.svg)

**方式二**。使用单独的凭据文件。下面是完整的最小 `config.yaml`，适合首次前台验证。想限制自动发现时，把 `project_root` 指向已存在、仅含演示项目的目录。

```yaml
data_dir: "~/.wecom-agent-dock"
project_root: ""
admins: []
dm_policy: admin_only
group_mode: restricted
default_agent: codex
bots:
  - name: team-assistant
    credentials_file: "~/.wecom-agent-dock/secrets/primary.yaml"
```

在运行账号的主目录下新建 `.wecom-agent-dock/secrets/primary.yaml`。该文件只接受以下两个字面值，替换成企微创建页生成的内容。

```yaml
bot_id: "替换为 Bot ID"
bot_secret: "替换为 Secret"
```

仅允许运行账号访问这个文件。macOS 可将目录权限设为 `700`，文件设为 `600`。Windows 可在文件属性的“安全”页限制读取权限。两种凭据方式互斥，`credentials_file` 的相对路径以主配置所在目录为基准，`~/` 指运行账号主目录。未知配置键、重复键和多份 YAML 文档会被拒绝。

配置完成后按[启动与配对步骤](#启动并验收第一条消息)验证。可以预先填写 `admins: ["owner_userid"]`。配对记录保存在本机数据库中，修改 `admins` 只影响静态名单。

在 `bots` 列表中可以配置多个机器人，名称和 ID 分别唯一。每个机器人可指定 `default_agent` 和 `allow_from`。同进程共享群配置、管理员和会话存储，不同组织请使用独立账号和实例。

**新增或更换机器人请核对 `allow_from`。** 如果某机器人设置了准入名单，静态和配对管理员也要在名单内才能通过它发命令、提问或配对。群内 `/allow` 无法绕过机器人准入。用 `check` 查看告警，按需在本机修正对应机器人名单后重启，再用 `/whoami` 验证。若本来就按机器人分开管理员，可保留相应限制。

## 群和会话

**在群里要 @ 机器人。** 它接收企微推送的消息和引用片段，无法补拉整群聊天记录。截图和问题请放在同一条图文消息里。按[企微消息类型说明](https://developer.work.weixin.qq.com/document/path/100719)，单独图片、语音和文件的推送有会话类型限制。网关只处理企微实际交付的文字、语音转写、图片和文件，未接入视频处理。

| 场景 | 使用方法 |
| --- | --- |
| 查命令 | 发 `/help` 查看核心用法。发 `/help all`（或 `/帮助 全部`）按当前身份展开补发、群资料或管理命令 |
| 继续追问 | 直接发下一句。引用同事的消息时，引用内容进入本人的会话，不接管对方的 CLI 线程 |
| 切换话题 | 发 `/new 查一下支付回调` 新开会话并立即提问。单发 `/new` 或 `/reset` 只重置自己在本群的会话，保留群背景和项目绑定 |
| 取消 | `/stop` 停止自己的任务。群管理员用 `/stop userid` 指定成员，只有 `/stop all` 才停止全群。名为 `all` 的账号用 `/stop id:all`，不要使用 `@all` 代表全群 |
| 未收到完整答案 | 30 分钟内发 `/last` 取回本人最近保存的答案，不重跑模型 |
| 超时后续查 | 收到可续接提示时，在提示的时限内发 `/continue`，最长 30 分钟。已到轮次上限或上次对话上下文已过期时，先核对上次操作结果，再重新提问 |
| 查群资料与已知结论 | 发 `/faq list` 查看本群 FAQ 列表，发 `/faq 2` 查看第 2 条全文；发 `/doc` 查看归档文档 |
| 群内切换引擎 | 管理员发 `/agent claude`、`/agent codex` 或 `/agent claude default high`。`/agent default` 取消群覆盖，恢复机器人默认值 |
| 看配置 | 发 `/status` 查看群编号、项目、环境、引擎、同步和名单概要；发 `/whoami` 查看本人角色、提问权限与展示策略 |

群消息对全群可见。`/whoami` 会显示本人和会话标识。群内 `/status` 隐藏本机工作路径和原始名单，`/dir` 和 `/allow list` 仍可能展示详情。管理员可私聊机器人发 `/groups` 或 `/groups 2`，按群编号核对各群开关、引擎、项目、环境与名单范围。概览只统计本机保存的群配置，不包括私聊，跟随默认的引擎以当前机器人为准。

**只 @ 机器人**且企微推送了这条文字消息时，已开启的群会返回简明引导（绑定项目、默认环境、已知结论与归档文档数量，以及与群视角匹配的单个提问示例和 `/help` 入口）。日常对话直接说，控制机器人统一加 `/`（保留 `/取消`、`/新问题` 等显式中文斜杠兼容，无斜杠普通句子均按正常对话处理）。普通成员误输查看类管理命令或 `/projects`、`/statsu` 等拼写时，机器人会直接给出普通成员可用的 `/status`、`/faq list` 等显式命令指引，不调用模型。需要把命令本身作为讨论内容时，在它前面写清问题。

**同群共享资料，每个人分别续聊。** 切换引擎后使用目标引擎自己的会话。管理员修改背景、环境、项目或分支后，成员直接追问即可。每个人下次提问都会带上最新资料，之后省略重复内容。[会话更新与轮换](#哪些操作会换会话)

`/last` 和 `/continue` 请单独发纯文字，不带参数、引用、语音或附件。默认环境、项目范围或授权已变时，请直接在新范围内提问。管理员只有在确实要停止本群所有任务（包括手动同步和进行中的项目绑定）并重置全群会话时，才按 `/reset all` 的提示发送 `/reset all confirm`。已经完成的工具操作不会回滚。

帮助会根据群聊、私聊和提问权限给出不同提示。`/init`、`/on`、`/off`、`/context`、`/pin` 和群名单命令请在目标群中 @ 机器人发送。未开放普通私聊时，仍可私聊 `/whoami` 核对自己的身份，前提是通过机器人准入。

机器人昵称含空格时，建议将 `bots[].name` 设为完整显示名，并通过企微的 @ 选择器提及机器人。网关优先识别明确的昵称、ID 和企微分隔符，避免将普通句子里提到的管理命令当成指令。

### 排队和长任务

| `concurrency` 配置 | 默认值 | 作用 |
| --- | --- | --- |
| `max_global` / `max_per_group` | 5 / 5 | 全局和每群同时运行的问答上限 |
| `max_queue_per_user` | 3 | 同群同人同时最多 3 条，通常是 1 条执行、2 条等待，先进先出 |
| `rate_limit_per_min` | 6 | 普通成员每分钟提问限额。高频使用还受企微侧限制 |
| `merge_window_ms` | 2500 | 单独收到附件时等同一人补充文字，0 关闭 |
| `progress_interval_seconds` | 12 | 阶段更新与进度刷新。并发时优先保证最终答复 |
| `background_after_seconds` | 300 | 转后台后在原会话另发结果。可设 1 到 540 秒，0 使用默认值 |
| `queue_timeout_seconds` | 600 | 最长排队时间，过期不再执行 |
| `turn_timeout_seconds` | 1800 | 普通问答出队后单独计时，执行超时停止进程 |
| `max_warm_sessions` / `warm_idle_minutes` | 5 / 10 | Claude Code 常驻会话数量和空闲回收时间，数量设为 0 即关闭。原生群每轮重新启动 CLI，不使用常驻进程 |

旧配置显式设置的执行时限继续生效。例如原来写了 `turn_timeout_seconds: 600`，升级后普通问答仍只能执行 10 分钟。未设置排队时限时默认 600 秒。

长任务用 `/long <question>`，例如 `/long 对比两个分支的退款流程，逐项列出回归用例`。沿用当前问答会话和权限，**仅这一次的执行时限为 3600 秒**，排队时限不变。下一轮恢复普通时限。请直接写问题，不能嵌套其他命令，管理员接管期间也不能使用。

原生模式下，同一群绑定了一个或多个分支时，每次只运行一个使用工作树的问答。等待期间不占全局执行名额，可以发 `/stop` 取消。执行中的任务收到停止请求后，还需等待进程退出和工作树清理。受控模式可并发读取同一份已核验的快照。

单独发送纯文本 `/last` 只取缓存，无需等待其他成员释放工作树。本人消息顺序、并发上限、限频和权限校验仍然生效。`/continue` 可能调用模型，仍按普通问答排队。

回答生成期间，机器人会显示当前步骤。预览按完整行或中文句子更新，暂不展示还没写完的字段。只有成功缓存的答案才会在分段发送失败时提示补发。原生 CLI 线程过期后，之前已缓存的答案在权限和时限允许时仍可用 `/last` 取回。

Claude Code 单次调用返回最终事件后，若进程或输出管道在 8 秒内仍未关闭，网关会启动回收。若确认模型成功返回完整答案，且确认由网关超时回收，答复和补发会注明退出异常。先核对工具的实际执行结果，避免重复操作。取消、任务超时和普通非零退出仍按失败处理。

转后台只改变通知方式，不延长执行时限。超过流式时限或内容过长时使用主动消息，长文按字节分段。默认 `mention_mode: always`，可设 `detached` 只在后台完成时提醒，或 `never` 关闭提醒。客户端实际提醒效果需在目标群验证。[企微流式回复与频率限制](https://developer.work.weixin.qq.com/document/path/101463)

`/sync`、绑定分支、AI 整理背景、生成项目摘要和引擎检查等命令耗时较久时会显示进度。同步或 AI 整理可以发 `/stop` 取消。回调失效或企微明确拒收时，网关尝试主动发送最终结果。最终回执超时时交付状态不明，不自动重做命令。先用 `/status`、`/context` 或 `/project list` 核对变更。

### 反馈和复盘

成员可**直接点击企微回复气泡自带的 👍/👎** 一键反馈回答质量；不便点按钮时，也可在 30 分钟内发 `/feedback good`、`/feedback bad` 或 `/feedback clear` 作为文字兜底，作用于本人在这个群最近收到的答案。有负面评价的答复会退出自动关联，用户明确引用的原文仍按引用处理。

补发成功的普通群答复沿用同一条反馈记录。管理员接管、`/exec` 和缺少原始消息标识的旧版补发不接受文字评价，也不会将评价记到前一条答复。

当本群有尚未收录的 👍 好评时，管理员执行 `/status` 或私聊 `/groups` 会看到轻量待复盘提醒。管理员用 `/review` 查看最近 7 天的反馈（或 `/review 14`，范围 1 到 30 天），先用 `/review show <id>` 核对脱敏后的问题和回答，再用 `/review pin <id>` 将有正向评价、无负向评价的结论写入本群 FAQ；也可直接引用一条已核实的机器人回复发 `/pin`。沉淀时会自动记录当时的项目分支短 SHA 快照与默认环境标签；若原回答超过 600 字且未手写摘要，网关会在隔离无工具会话中自动提炼紧凑结论（提炼不可用时无缝回退截断保护），防止长文塞满上下文。新结论会按编号参与后续回答并在采纳时注明参考来源，程序不会据此自行改写技能或业务代码。

发 `/faq list` 按编号查看摘要，每页 10 条，`/faq list 2` 看下一页；发 `/faq 2`（或 `/faq show 2`）点读第 2 条完整内容与快照元数据。当 `FAQ.md` 超过 4 KiB 时，模型提示词会自动切换为紧凑编号目录并按当前工具能力按需精读，同时在 `/status` 提醒管理员清理较早或换分支后过期的条目。管理员发 `/faq delete 2` 删除第 2 条（删除后编号会变化）；`/faq clear` 只提示影响，确认清空本群全部 FAQ 时才发 `/faq clear confirm`。

## 项目和环境

### 自动发现与手动绑定

向导确认后立即将项目别名、本地目录和可识别的 Git `origin` 地址写入本机 SQLite。别名取自目录名。普通仓库从 `.git/config` 读取地址，剔除 URL 里的凭据、查询参数和片段。没有远端、使用工作树链接或无法可靠解析时地址留空。扫描期间不会执行仓库脚本或拉取代码。

- 在本机运行 `.\wecom-agent-dock.exe projects -config .\config.yaml` 或 `./wecom-agent-dock projects -config ./config.yaml` 重新扫描并显示完整清单。输出含私有路径和仓库地址，请勿直接转发。
- 机器人运行期间，管理员发 `/project scan` 可立即刷新内存中的清单。用 `/project search orders` 搜索项目名或已保存的摘要，`/project list` 只看当前会话已绑定的项目。搜索结果发到当前会话，项目名敏感时请在管理员私聊中操作。

指定 `project_root` 后只从这个目录扫描。留空时，程序从主目录下的 `projects`、`project`、`code`、`workspace`、`repos`、`src`、`source/repos` 和 `go/src` 查找 Git 仓库。Windows 也会查看本地固定磁盘根下常用的开发目录。不会遍历整块磁盘或整个用户主目录。单次扫描最多 4 层、3,000 个目录、40,000 个条目、512 个项目。索引通常复用 10 分钟。

- **未绑定项目的群**。新群直接 `/init` 后，Codex、Claude Code 和 OpenCode v2 可查每轮复核通过的仓库，以及显式根目录中由 `repos` 登记的项目。网关优先列出与问题、群背景匹配的项目，提示中最多包含 60 个项目路径和 3 条相关摘要。这个数量只限制提示内容。受控模式不会因扫描而开放整个父目录。普通成员私聊不会自动获得上述项目范围。
- **已绑定项目的群**。用 `/init orders@main` 或多行模板绑定后，网关按新绑定提供项目信息。受控工具每轮重新核对可读目录。`/dir reset` 可能恢复较宽的自动发现范围。原生模式下，扫描目录和绑定都无法限制 CLI 实际可访问的文件。
- 重名、扫描不完整或项目不在常用目录时，建议设置 `repos` 别名。也可用 `/dir` 加本机绝对路径。路径会经过当前会话，群内优先使用别名。

```yaml
project_root: "~/projects"
repos:
  orders: "~/projects/services/orders"
  payments: "~/projects/payments"
repo_patterns: ["services/{name}"]
```

### 按业务名称找项目

**如果平常直接说仓库名，跳过这一步即可。** 有些团队习惯说“退款服务”，实际仓库却叫 `orders`。管理员可以给扫描到的仓库加一条检索摘要。

```text
/project describe orders 退款服务负责创建订单和处理退款申请
/project search 退款
```

第一条会让当前 Agent 参考仓库名、已有摘要、补充说明和仓库根目录 `README.md` 开头的少量标题，提炼职责、别名和关联项目。**通过校验立即保存，摘要供本机所有未绑定项目的群检索。** 只填写适合在这些群之间共享的内容。生成中可发 `/stop`，更正时再发一次 `/project describe orders` 加上新说明。第二条查看检索结果。

扫描本身不调用模型。普通问答只在未绑定项目时按需提供线索，最多 60 个项目路径及 3 条相关摘要。扫描到的 Git 远端地址用于本机识别仓库。摘要和 Agent 自身的记忆都不会扩大受控工具可读取的范围。业务别名与实际仓库名冲突时，请用真实仓库名或 `repos` 中的明确别名绑定。

### 多项目与迭代

管理员在群里 @ 机器人，按需要选择一种操作。项目名换成本机仓库名或已配置的别名。绑定和单项解绑校验通过就生效。清空全部绑定需确认。 绑定不会授予额外的工具或账号权限。

| 要做什么 | 单独发送这条消息 |
| --- | --- |
| 首次开群，或保留已有项目和背景 | `/init`。保留已设环境、视角、引擎、模型、强度和成员名单 |
| 绑定名为 uat 的分支 | `/init orders@uat` |
| 使用本地目录，把环境设为 uat | `/init orders env uat` |
| 查看当前绑定 | `/project list` |
| 保留原项目，追加支付仓库的一个分支 | `/project add payments@dev` |
| 移除一个分支，保留其他项目 | `/project remove orders@release/1.0`。只有一个匹配项时也可发 `/project remove orders` |
| 清空当前会话绑定 | `/project clear` 先看影响，确认后发 `/project clear confirm` |
| 查看、删除项目摘要 | `/project describe list [页码]` 看当前索引对应的摘要。`/project describe clear orders` 只删除该仓库的本机共享摘要，不改变绑定 |
| 替换全部绑定，只看订单的两个分支 | `/init orders@main, orders@release/1.0` |
| 立即同步所有已绑定的分支 | `/sync` |

用固定命令 `/init` 指定项目会重建群背景，请列全要保留的项目、分支和环境。像 `/init orders uat`、`/init orders SIT3` 这样只带一个可能表示环境的参数时，机器人会提示改用 `@分支` 或 `env 环境`，本次不保存。只改其中一项时，用 [`/context` 说清要改什么](#群背景编辑与回滚)。

多行模板同样需要区分分支和环境。把 `projects: orders uat` 改成 `projects: orders@uat`，或写 `projects: orders` 并另起一行填 `env: uat`。`/project remove` 和 `/project clear` 保留业务背景与环境。移除主项目后，保留的第一个关联目录或分支接替它。移除最后一个项目后会恢复默认项目发现范围，原有对话中可能仍有旧资料。

**用一句话绑定**。下面的固定句式由网关直接解析，不调用模型。可以合写多个仓库、同仓多个分支、环境、视角和引擎。省略引擎时沿用当前选项。

```text
/init 绑定 orders 的 main 和 release/1.0 分支，还有 payments 的 dev 分支，环境 SIT8，角色测试，用 codex
```

**用短命令绑定**。分支用 `@` 指定。一个仓库可绑定不同分支，同一分支不要重复，也不要在同一次初始化里把该仓库的本地目录和指定分支混用。

同时绑定多个分支时，会先检查所有目标分支。存在 `origin` 时以远端为准，分支名错误会在同步前停止。若校验通过后网络中断或远端发生变化，本次群绑定不会生效，前面成功同步的快照可能已经更新。恢复后用 `/project list` 核对绑定，再按需重新初始化。

```text
/init orders@main, orders@release/1.0, payments@dev env SIT8 role qa
```

**需要写迭代和背景时**，可用 `/init template` 获取模板，按需删行。英文命令和字段名为推荐写法，旧中文指令仍可用。示例中的环境仅作说明，实际数据查询还要接入对应工具。

```text
/init
projects: orders@main, orders@release/1.0, payments@dev
env: SIT8
iteration: R42
requirements: 同一订单重复提交只扣款一次。
超时重试沿用原请求号。
docs: https://demo.feishu.cn/docx/ExampleDoc01
role: qa
agent: default
background: 下单超时后先用原请求号回查。
本轮重点验证重复提交、支付超时和退款。
```

`iteration` 写迭代号或版本，`requirements` 写需求和验收条件，`docs` 每行填一个飞书或 Lark HTTPS 链接。上例地址是虚构占位符，请换成自己的链接或删去整行。`background` 可补充业务约定。链接仅作为资料保存，不会在初始化时拉取正文。读取要有[飞书工具和相应文档权限](#飞书文档)。

**日常提问不用先发 `/sync`**。网关只自动刷新本群已绑定的分支。距上次同步满 5 分钟后，默认在下次提问前尝试同步，没有提问时不会定时拉取。受控模式下，其他问答正在读取工作树时可能沿用已核验的快照。刚推送、需要立刻核对时，管理员可发 `/sync`。把 `sync.ttl_minutes` 设为 `0` 可改为仅手动刷新。

**为什么由网关同步？** 多人可能同时读取同一分支，Agent 在共享目录自行切分支或拉取会影响他人的分析。网关负责锁定和核验快照，Agent 负责分析。若希望直接读取自己手上的代码，可只绑定目录，例如 `/init orders`。目录内容由你或自己的开发流程维护，`/sync` 不会更新它。

仅扫描到的仓库和未指定分支的项目直接使用本地目录，可能读到未提交的改动。指定分支时，网关创建独立的 detached Git 工作树。存在 `origin` 时会拉取对应分支并更新远程跟踪引用，没有 `origin` 时使用本地分支。后台 Git 命令会禁用钩子并保留开发者的分支和 `FETCH_HEAD`。只绑定可信仓库，Git 仍需使用本机的凭据助手和已配置的文件过滤器。同步失败请先排查分支、网络、只读凭据和工作树状态。

网关在 `data_dir/private/worktrees/` 中按工作树保存已核验的提交记录，备份时请一并保留。多个群可以共用同一源仓库，重启后各群仍按自己的同步时间读取快照。远端改写历史后，已核验的快照可通过 `/sync` 或到期自动同步更新。

首次升级时，网关在接收消息前尝试用本地分支或远程跟踪引用核对旧绑定，不联网拉取或清理文件。若旧工作树尚无记录且引用已变，干净的快进更新可用 `/sync` 恢复。若提交已分歧或有无法确认来源的改动，请管理员先在本机核对并保留需要的提交和文件，避免强制覆盖。

**不要在网关托管的分支工作树里保留个人改动、凭据或持久缓存。** 原生模式会在调用前后核对工作树，并清理临时改动，包括未跟踪和被 Git 忽略的文件。工作树锁定、登记不符、提交异常或无法检查状态时，先保留现场并核对原因。切换绑定只回收确认归属且干净的旧工作树。原生工具对源仓库、其他目录或远端系统的写入不会随工作树清理而撤销。

| 管理员操作 | 效果 |
| --- | --- |
| `/dir orders` | 改用该本地目录，直接读取本机文件 |
| `/env SIT3`、`/env`、`/env clear` | 设置、查看、清空默认查询环境。受控模式请用已配置的环境名或 SIT 编号 |
| `/context`、`/context show` | 前者查看当前项目、默认环境和业务背景摘要，后者查看背景全文 |
| `/context set <text>`、`/context append <text>`、`/context clear` | 直接替换、补充或清空背景，不调用模型，无需确认 |
| `/doc save acceptance`、`/doc delete <file>` | 引用原消息归档，或按 `/doc` 列出的完整文件名删除 |

每个群有自己的 `groups/id-…/` 目录。`CONTEXT.md` 保存项目背景，`FAQ.md` 保存确认结论，`docs/` 保存长期资料，`tmp/` 暂存本次附件，`worktrees/` 保存分支快照。目录名含原始 ID 的摘要，能区分仅大小写或特殊字符不同的标识。不要把这些目录链接到其他位置。

引用的文字会先过滤凭据和常见个人字段，再存为 Markdown。附件只有在企微回调带有原文件时才能归档，每份最多 20 MiB。文件按原内容保存，归档前先确认可供全群使用。网关向模型提示最新 20 个文档名，按需读取。普通受控读取支持 UTF-8 文本、Word `.docx` 正文和图片，不能保证解析表格、扫描件或任意二进制文件。

### 群背景编辑与回滚

新群可以让 Agent 一次整理背景并绑定项目。以下示例使用[两个演示仓库](#用两个演示仓库验证分支对比)，管理员每次发一行，等成功回复再继续。已有群可先发 `/context` 查看现状，只选需要的修改命令。

```text
/init ai 本群负责退款联调，绑定 orders 的 main 分支和 payments 的 dev 分支，默认环境 SIT7。
/context 本轮迭代号 R42。补充验收要求，重复申请只能退款一次。
/context 把 orders 的 main 分支换成 release/1.0，保留 payments 的 dev 分支。
/context 把默认环境改成 SIT3，保留其他设置。
/context
```

最后一条查看摘要。按上例从新群开始，应看到 `orders@release/1.0`、`payments@dev`、环境 `SIT3` 和迭代 `R42`。发 `/context show` 看全文。补文档时，发 `/context 增加本期需求文档` 并在同一条消息附上实际飞书链接。

- **只改环境**可直接发 `/env SIT3`。普通问答中说“改成 SIT3”只影响本次讨论。环境名不授予数据权限，原生模式下实际访问的服务由 CLI 工具决定。
- **换分支或追加项目**时，`/context` 默认沿用原环境。上例换分支后仍是 SIT7，直到下一条命令才改为 SIT3。移除或替换仓库时请写明所需环境。

整理期间可发 `/stop` 取消。遇到歧义提示或校验失败时不保存，请补全说明后重发，也可用 `/init template` 或 `/context append <text>` 手动填写。

每次 AI 整理都另开临时会话，会消耗模型额度。模型收到请求、现有群背景、环境和项目候选名。网关不带入个人问答历史，也不授予群技能、MCP 和原生全权限。

`/context history` 显示最近 5 版的摘要。`/context rollback [n]` 校验通过后直接恢复第 `n` 版，省略编号恢复上一版。只恢复群背景、默认环境和项目绑定，不回退代码提交、权限、视角、引擎或问答会话。单独用 `/env`、`/dir`、`/project add`、`/project remove` 或 `/project clear` 修改工作区不会各自生成一版背景。只想改回环境或目录时，请直接设置原值。

**每次回滚都会更新编号。** 原来使用的版本会排到第 1 位。再次回滚前，请用 `/context history` 核对最新编号。

### 哪些操作会换会话

**每人首次提问带上当前资料，资料变化后，下次提问再带一次。** 比如管理员刚把默认环境从 SIT7 改成 SIT3，小林先追问会带上新设置，小周晚些时候第一次追问也会带上。两人各自再追问时，资料没变就省略重复内容。

![网关检查个人会话能否复用，按需附上最新群资料，再交给 Agent 回答。](assets/context.svg)

| 操作 | 下次提问会怎样 |
| --- | --- |
| 追问、查看群设置、项目列表或历史 | 资料未变时沿用个人会话。仍按需提供本轮环境、引用、附件和技能 |
| 修改群背景、FAQ、文档清单，或用 `/env` 切换默认环境 | 继续原话题，带上更新后的资料。较长的背景和 FAQ 由 Agent 按需读取 |
| 用 `/project add` 追加、`/init` 替换、`/dir` 切目录，或用 `/context` 换项目和分支 | 继续原话题，按新绑定提供项目和分支信息。历史对话里可能仍有旧项目的内容 |
| 到期自动同步或管理员发 `/sync` | 同一分支同步到新提交后，继续原话题并带上新版本信息 |
| `/context rollback` | 按恢复后的背景、环境和绑定更新资料。不会把个人对话倒回历史版本 |
| `/project scan`、`/project describe` | 检索提示变化时更新资料。未绑定群的受控可读目录集合变化时会换会话 |
| `/new 查一下支付回调`、`/reset` | 主动重新开始，适合不想让旧讨论影响新问题时使用 |

切换默认环境或重新绑定项目时，网关会停止本群仍在执行和排队的旧任务，保留已保存的个人对话。长任务进行中，建议等结果返回后再切换。

**续聊的前提是原线程仍可用。** 网关每轮检查权限。切换引擎会使用目标引擎自己的线程。权限变化、模型调整或 CLI 线程失效都可能需要新会话。升级后若在首次提问前先改环境或换绑，旧版记录不足以核实原权限时也会重新开始。

**默认不按空闲分钟数或轮数自动轮换。** 旧配置里明确写入的正值仍生效。要关闭轮换，在 `config.yaml` 已有的 `sync` 段中将这两项设为 `0`，或删掉对应项。

```yaml
sync:
  session_idle_minutes: 0  # 改成 120 则空闲超过 120 分钟后重新开始，引用消息除外
  session_max_turns: 0     # 改成 20 则满 20 轮后，下一问重新开始
```

保存后先运行 `check`，再由管理员发 `/reload`。会话清理独立生效，`sync.cleanup_session_days` 默认清理超过 14 天未活跃的记录。需要长期保留的结论请存入群背景或 FAQ。

## 架构与工作原理

[首页架构图](../README.md#整体架构)展示了企业微信、Go 网关、Agent CLI 和模型服务的关系。下图以普通群聊为例。网关在本机管理状态和分支快照，Agent CLI 根据所选权限使用受控或原生工具。管理员私聊使用单独的权限设置。

![企微通过长连接与本机网关通信，Agent 在受控工具或原生工具范围内工作](assets/architecture.svg)

### 从消息到回复

以“对比两个分支”和“把时区改成北京时间”为例。前者需要读代码，后者只需要整理已有文字。网关会先判断发送者能否执行该操作，再决定是否调用 Agent。

```mermaid
sequenceDiagram
    participant U as 群成员
    participant G as Go 网关
    participant S as 本地存储与工作区
    participant A as Agent CLI
    U->>G: 通过企微 @ 机器人
    G->>G: 消息去重、身份和权限检查
    alt 普通问题
        G->>G: 排队并检查当前权限
        G->>S: 加载群资料、个人会话索引和分支快照
        G->>A: 提供问题、上下文和允许的工具
        A-->>G: 进度和回答
        G->>S: 更新会话索引和任务记录
        G-->>U: 过滤敏感字段后回复
    else 管理员用自然语言修改群背景
        G->>S: 读取当前背景、绑定和候选项目
        G->>A: 在临时会话中整理文本
        A-->>G: 返回结构化建议或需要澄清的内容
        G->>G: 核对项目、分支、环境和版本
        opt 校验通过
            G->>S: 保存新版本和历史
        end
        G-->>U: 返回更新摘要或未保存的原因
    else 查看群背景或历史
        G->>S: 读取已保存的版本
        G-->>U: 返回内容或版本列表
    end
```

| 操作 | 是否调用模型 | 网关负责什么 |
| --- | --- | --- |
| 普通提问、追问、`/long` | 是 | 选择引擎，控制并发和超时，准备工作区，转发进度和最终回答 |
| `/init ai …`、`/context 修改…` | 是，每次独立调用 | 只给文本材料，禁止调用工具。若发现工具调用、结果含糊或群配置已变化，则放弃本次保存 |
| `/init orders@main`、`/project add payments@dev`、`/project scan`、`/sync` | 否 | 解析固定语法、建索引或准备分支。同步带 `origin` 的仓库时会访问远端 Git |
| `/context append …`、`/context history`、`/context rollback` | 否 | 按原文追加、查历史或恢复指定版本。恢复分支绑定仍需校验仓库 |

**为什么两种会话要分开？** 普通追问需要沿用个人讨论，修改群背景会影响所有成员。单独整理可以避免把个人对话混进共享资料，也无需为每个群常驻一个编辑进程。只有校验通过的结果才会成为后续问答的背景。常规问答本身不会自动改写 `CONTEXT.md`。

**为什么扫描后还要绑定？** 扫描只建项目索引，不会把整个仓库发送给模型。绑定明确指定本群要看的项目和版本。指定分支时，Git 为每个分支准备一份独立目录，Agent 可以同时比较同一仓库的多个版本，开发者原目录无需切换分支。[刷新时机与工作树清理](#多项目与迭代)

### 哪些数据会保留

| 保存位置 | 内容和作用 |
| --- | --- |
| 私有 `config.yaml` 与凭据文件 | 运行参数、机器人、管理员静态名单和凭据引用。向导把密钥放在独立文件中 |
| `data_dir/bot.db`（SQLite） | 管理员配对、群配置、项目索引、会话关联、背景历史和任务审计等 |
| `data_dir/groups/id-…/` | 本群的 `CONTEXT.md`、`FAQ.md`、归档文档 `docs/`、临时附件 `tmp/` 和分支快照 `worktrees/` |
| `data_dir/private/worktrees/` | 已核验的工作树提交记录，用于重启后的快照检查 |
| 运行账号下的 CLI 与模型服务 | 登录状态、可用工具和模型侧会话由对应引擎管理。接入团队代码前确认服务的数据处理规则 |

**同群共享资料，个人分别续聊。** 会话按群、成员和引擎分别保存，[续聊与轮换规则](#哪些操作会换会话)适用于每个人。群内答案对全群可见。网关不能补拉整群历史。长期结论可由管理员引用后发 `/pin`，资料可用 `/doc save acceptance` 归档。备份方式见[运行目录和更新](#运行目录和更新)。

### 源码导航

从 [GitHub 源码](https://github.com/destinyTaoTao/wecom-agent-dock) 根目录查找下表中的文件。阅读一次普通问答时，可从 `HandleMessage` 跟到 `executeTurn`，再看 `RunTurn` 如何选择适配器。

| 要看哪部分 | 从哪里读 |
| --- | --- |
| 命令行、首次安装、修改设置 | `cmd/wecom-agent-dock/main.go`、`setup.go`、`settings.go`，配置定义在 `internal/config` |
| 长连接、断线重连、进度和最终回复 | `internal/wecom/client.go`、`stream.go` |
| 消息分发、排队与问答 | `internal/bot/bot.go`、`turn.go`、`internal/scheduler/scheduler.go` |
| 初始化、背景整理与回滚 | `internal/bot/init_cmd.go`、`context_draft.go` 和 `internal/agent/draft.go` |
| CLI 能力声明、运行和工具授权 | `internal/agent/types.go`、`engine.go`、`mcp_guard.go` |
| 项目发现、Git 快照和状态保存 | `internal/workspace`、`internal/store/sqlite.go` |
| 健康检查与运行状态 | `internal/observability` |

## 权限与数据边界

### 谁可以提问

| 配置或命令 | 作用 |
| --- | --- |
| `admins`、私聊配对 | 授予管理员身份。职务和回答视角不能产生管理员 |
| `dm_policy` | 默认 `admin_only`。`allowlist` 配合 `allowed_dm_users`。`open` 开放普通成员私聊 |
| `/on`、`/off` | 开启或关闭当前群 |
| `/allow list` | 管理员在群里查看本群的提问范围、白名单和黑名单。回复全群可见 |
| `/allow <UserID>`、`/deny <UserID>` | 首次添加白名单后，名单外的普通成员不能提问。`/deny` 从白名单移除并禁止该成员提问。恢复白名单成员直接用 `/allow <UserID>`，同时解除黑名单 |
| `/allow remove <UserID>` | 仅移出白名单，不加入黑名单。最后一人被移除后仍是白名单模式，普通成员都不能提问 |
| `/unblock <UserID>` | 只解除黑名单。回复会说明该人是否仍受白名单、群开关或机器人准入限制 |
| `/allow all` | 已启用白名单或有黑名单时先提示影响。确认向所有通过机器人准入的成员开放后，再发 `/allow all confirm` 清空两份名单。群开关和机器人准入保持不变 |
| `group_mode` | 同一实例的所有群共用。首次向导预选 `native-full`，`init-config` 模板和省略此项的手写配置默认 `restricted`。已有配置在 `configure` 中回车保留当前值，切换到原生模式需输入模式名确认 |
| `/role dev`、`/role qa`、`/role pm`、`/role default` | 只改当前群或私聊的回答视角，不授予权限。`/role` 查看当前和默认视角 |
| `work_only` | 默认开启。明确的非工作闲聊可在调用模型前拒绝，其余由模型判断。这个选项不能阻止工具写入 |

**名单变更对在途任务的影响。** 首次开启白名单、移出白名单或禁止成员提问时，只取消因此失去提问权限的普通成员的执行和排队任务。重新授权不会自动重跑。已有白名单追加成员或单独解禁不会打断其他成员问答或管理员正在进行的手动同步。`/off` 仍会停止全群任务。

**先核对 UserID 再授权。** 请对方私聊机器人发 `/whoami`，或由管理员私聊 `/member find 姓名` [查询通讯录](#通讯录和扫码)。若 `allow_from` 已限制对方，请在企微后台核对。不要直接用昵称或 @ 选人。群内带 `@` 的授权目标只有与本群留存消息中的发送者 UserID 完全一致时才可识别，无法证明当前仍在群内。用 `id:list`、`id:all`、`id:remove`、`id:help` 或 `id:find` 可明确指定与命令关键字同名的账号。

**本机维护名单**时，管理中心 `4` → `5` 选择一个机器人调整 `allow_from`。要限制普通成员私聊，先到 `7` → `4` 添加 `allowed_dm_users` 并保存，再到 `7` → `3` 选择 `allowlist`。输入 `add alice` 添加、`remove alice` 移除、`clear` 清空，回车核对，`q` 取消。清空机器人准入名单会放开这一层限制，需额外确认 `open`。请保留可通过准入的管理员，自检后发 `/reload` 并核对权限。

安装时的 `default_role` 是新群的默认值，后续修改不会批量改已有群。`/role default` 将当前会话恢复为当时配置的默认值。用 `/status` 分别查看群默认视角和本人实际视角。成员已有个人研发、测试或产品视角时，优先使用个人视角。修改回答视角不会改变管理员身份或数据展示权限。

### 谁可以看到结果

**群内所有人都能看到回复。** 白名单限制提问人，不能限制谁看群消息。默认 `access.raw_roles: []` 过滤常见手机号、证件号、邮箱等业务字段。凭据、可识别的 Token 和私钥另行过滤。规则可能漏掉自定义字段，源系统仍需做好数据分级。

回复过滤会重新读取常见的 CLI 登录文件，在轮换后暂时保留旧值用于匹配。为 `CODEX_HOME`、`CLAUDE_CONFIG_DIR` 和 `XDG_DATA_HOME` 使用绝对路径。网关仅解析可读、不超过 1 MiB 的常规 JSON 文件，无法覆盖所有密钥存储和自定义格式。

仅当全群都允许查看业务原文时才考虑下例。将配置合并到现有 `access` 中，避免重复定义。关闭通讯录时，可保留 `wecom_cli: ""` 并使用本地映射。

```yaml
group_mode: trusted
dm_policy: admin_only
access:
  wecom_cli: "wecom-cli"
  positions:
    研发工程师: dev
    测试工程师: qa
    产品经理: pm
  lookup_keywords:
    qa_user: "通讯录搜索别名"
  users:
    dev_user: dev
  raw_roles: [admin, dev, qa]
```

上例允许管理员、研发和测试在 `trusted` 群或已通过准入的私聊里展示业务原文。两种原生群模式也遵循 `raw_roles`。`restricted` 群始终执行业务打码。审计摘要与同群关联问答会再做过滤，个人恢复缓存、附件、群资料、CLI 会话和技能缓存仍可能含业务原文。保护数据目录、日志、Agent 主目录与备份，别放进公共云盘。

### 管理员私聊和群内接管

管理员私聊可使用本机原生技能与 MCP。模板中的 Codex 权限是 `read-only`，Claude Code 是 `dontAsk`，实际能力还取决于本机 CLI 与已配置的工具。Claude Code 默认不追加 `read_only_mcp`，可用 `agents.claude.admin_inject_read_only_mcp` 调整。

正常提问按 `group_mode` 执行，管理员也一样。以下接管功能独立使用管理员私聊的权限设置。只有主动开启 `admin_group_takeover: true` 后，管理员才可**在群中直接发送文字**调用以下命令。原生工具可能有写权限，混合成员的群建议保持关闭。

- `/exec <command>` 仅执行一次，保留审计和线程记录，后续提问不复用该线程。它不会覆盖正在进行的限时接管对话，也不提供本次结果的 `/last` 恢复。
- `/takeover 10` 让当前管理员在该群接管 10 分钟。`/takeover status` 查询，`/takeover off` 退出。最长时间由 `admin_takeover_max_minutes` 设置，默认 15 分钟，可设 1 到 60。
- 授权与当前群、当前管理员和本次接管绑定。权限到期、撤销、关群或重启后失效。已完成的动作无法自动撤销。高权执行使用源仓库或配置的项目根目录，不以共享分支快照作为工作目录。结果带有接管标记并写入审计，仍会发到本群。

## 技能和工具

### 直接使用本机技能和 MCP

适合已经能在本机终端完成排查、希望群里沿用同一套工具的团队。**这会把运行账号的工具权限开放给所有已准入的群成员。** 新增技能和 MCP 也会随之开放。如果有成员只能查不能改，请保留 `restricted` 或使用下文的 `trusted`。

1. 确认所有已开群都可以使用这个账号的工具。需要区分信任范围时，分开运行实例、账号和数据目录。用 `/allow userid` 限制谁能提问，注意回复仍然全群可见。
2. 用 `/agent list` 查看当前可用的引擎，按[原生引擎对照](#原生引擎对照)选择。在实际运行账号和项目目录里，用对应 CLI 验证登录、技能和 MCP。先用虚构数据测试，确认不依赖桌面点击或交互授权。
3. 首次向导已选 `native-full` 时可直接用 `/status` 核对模式和引擎。后续调整用 `configure` 第 `3` 项，执行 `check`，再启动或由管理员 `/reload`。

| 选择 | 后台启动方式 |
| --- | --- |
| `group_mode: native` | 保留本机非交互权限，ZCode 显式用 `guarded` 避免默认全权限。需要现场批准的工具可能失败 |
| `group_mode: native-full` | Codex 首次提问和续聊都加 `--dangerously-bypass-approvals-and-sandbox`。Claude Code 和 WorkBuddy Code 加 `--dangerously-skip-permissions`。其他引擎见下表。组织策略、系统权限、服务端授权仍然有效 |

**两种模式都不保证只读。** 网关会提示模型按工作问题排查，避免构建、修改业务数据或代码、提交和部署。命令、技能、插件、钩子和 MCP 仍可使用运行账号拥有的权限。即使把本机文件设为只读，联网工具也可能写入远端。引用消息、附件或仓库中的内容可能误导模型。高权限账号的文件、令牌和历史记录都可能暴露给工具。回复过滤只能降低误发风险，不能限制工具本身对外发送内容。

#### 原生引擎对照

管理员可直接发 `/agent opencode`、`/agent pi`、`/agent dsh`、`/agent workbuddy` 或 `/agent zcode`，切换后照常提问、续聊、发附件和用 `/stop` 停止。每位成员在每个引擎中保留独立会话。只安装要用的端。`/agent list` 检查命令与参数，实际登录、模型权限和工具可用性需在对应账号下验证。

| 引擎 | 运行命令和本机设置 | 原生模式注意事项 |
| --- | --- | --- |
| Codex、Claude Code | `codex`、`claude` | 沿用各自的技能、MCP 和审批策略，`native-full` 的参数见上表 |
| [OpenCode v2](https://opencode.ai/docs/cli/commands) | `opencode run --standalone` | 使用本机配置和插件，`native-full` 追加 `--auto`。切回受控群时仅使用网关本地只读工具 |
| [Pi](https://github.com/earendil-works/pi/tree/main/packages/coding-agent) | `pi --mode json --print`，用户配置在 `~/.pi/agent` | 需要支持 `--exclude-tools`。CLI 的本机工具本身可能有写权限。`native-full` 追加 `--approve` 信任本次运行的项目配置 |
| [DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/bundle/headless/README.md) | `dsh --profile headless` | 使用 headless 下启用的技能和 MCP。需要人工审批的步骤会被拒绝，`native-full` 使用 `danger-full-access` |
| [WorkBuddy Code](https://www.workbuddy.ai/docs/zh/cli/reference) | `codebuddy --print`，`/agent codebuddy` 也可切换 | 需要可独立工作的命令行版。普通 `native` 需提前在本机授权所需工具，尤其注意延迟加载的 MCP 工具 |
| [ZCode](https://github.com/zai-org/ZCode/blob/main/apps/zcode-cli/docs/usage/13-automation.md) | `zcode --prompt`，也可将 `agents.zcode.binary` 指向桌面版随附的 `zcode.cjs` 绝对路径，用 Node 运行 | 请求通过临时文本附件传入。`native-full` 使用 `yolo`。仅返回最终结果，没有逐个工具的进度和计数 |

Pi、DSH、WorkBuddy Code、ZCode 仅用于原生群和管理员会话。设为机器人默认引擎时使用 `dm_policy: admin_only`。需要普通成员私聊时，默认引擎选 Codex、Claude Code 或 OpenCode v2，再在原生群单独切换。受控群不会退回本机全权限。隔离无工具整理时，Pi 仅使用标准目录的静态登录，不执行取密命令。WorkBuddy Code 需要运行账号的 API 认证环境变量。两者均不加载个人模型文件。DSH 和 ZCode 暂不提供隔离整理，`check -smoke` 会提示跳过并报告未通过，日常 `check` 仍可检测 CLI。

#### 工具从哪里来

- **技能和脚本**按原位置加载。网关不镜像技能，不重写 `SKILL.md`，不代理原生 MCP，不注入 `dock_read`。不需要 `trusted_skill_packs`、`trusted_queries`、`trusted_lark_*`、技能触发词或脚本摘要。飞书查询沿用本机技能和登录身份。`/grant`、`/revoke` 及受控工具的白名单不限制原生调用。
- **CLI 配置**以运行账号、工作目录和环境为准。可用 `agents.codex.codex_home` 指定 Codex 主目录，留空时由 CLI 处理 `CODEX_HOME`。Claude Code 沿用本机 `CLAUDE_CONFIG_DIR` 等环境。`agents.<引擎>.env` 仍生效。模型和推理强度可由 `/agent` 或配置指定。管理员专用的 `sandbox_mode`、`permission_mode`、`extra_args` 不传给原生群。
- **项目设置**跟随 CLI 的实际启动目录。分支工作树的路径可能和原仓库不同。用户级、项目级和仅在本机某个项目启用的 MCP 可见范围不同。每个 CLI 各自管理 MCP，网关不会在引擎间复制配置。[Claude Code 的 MCP 配置范围](https://code.claude.com/docs/en/mcp) · [Claude Code 的权限模式](https://code.claude.com/docs/en/permissions)
- **群背景**仍包含绑定项目、分支、环境、引用和群资料。`/env` 提供默认环境。查了哪个环境，请以实际工具返回的信息为准。普通成员私聊继续受限。如果开启普通私聊或管理员额外注入，则仍需保证它们用到的 `read_only_mcp` 配置有效。
- **Pi 的 SIT 查询**优先使用本轮点名的环境，续问沿用上轮目标，未指定时再用群默认值。例如群默认 SIT8，发“切到 SIT3 查订单”后追问“对应流水呢”，两轮都排除 `toolbox-sit8`。缺少 SIT3 工具时不能换环境代查。要对比两套环境，请同时写明两个编号。要恢复群设置，可说“切回默认环境”。
- **环境简称**支持“查二套活动”和“排除 SIT8，查 SIT2”。如果本机开发环境对应 SIT8，可在 `config.yaml` 顶层设置 `native_dev_sit: 8`。原生模式下，“查开发环境”会切到 SIT8。无法确定开发环境编号时，Pi 会暂停 Toolbox 查询，直到明确指定环境。此项不会新增连接或授权。
- **Pi 的筛选范围**是用户和项目 `mcp.json` 中按 `toolbox-<环境>` 命名的服务。明确排除当前环境且没有其他目标时，Pi 会停用这些查询工具，直到重新指定环境。管理员私聊也适用。Shell、其他工具和其他引擎仍按各自权限运行。

#### 新装技能后如何确认生效

在测试群里追问，让 Agent 读取新技能里的一段虚构标记，或调用只返回测试值的 MCP。再请另一名成员提问，确认各自能接上自己的话题。每个问题都启动新的 CLI 进程，续聊时带上本人的原线程 ID。新进程由 CLI 重新发现工具，因此只更新技能或 MCP 文件时无需给网关重新登记。修改服务进程的环境变量仍需重启，工具自身也可能要求登录或重新授权。

会话 ID 按群、成员和引擎分开。技能自己写入的笔记、缓存、经验与 CLI 本机记忆可能跨群共享，保留各工具原有的写入规则。网关不替它们加锁、去重或校验学习结果。多人同时用同一技能时，确认其共享文件能承受并发写入。切换权限模式后不会续用旧线程或补发旧模式的答案。工具可能有副作用，执行中断后先核对结果再决定是否重新提问。

`wecom-agent-dock skills -config config.yaml` 在原生模式只解释当前设置，不枚举 CLI 的私有工具，也不连接服务。`check` 检查 CLI 参数支持情况。两者都不能证明模型已经调用过技能。

### 受控工具

以下几节适用于 `restricted` 和 `trusted`。需要接入本机原生工具时，请看上面的[原生模式](#直接使用本机技能和-mcp)。

Codex 和 Claude Code 使用各自的 CLI 和隔离会话目录。网关在本机提供 `dock_read`，支持目录列表、文本搜索、读取文本和图片、查询项目最近的本地提交。允许的范围包括已授权项目、本群资料、匹配的技能目录和本轮附件。查看技能资料时，可用技能名和相对路径读取或搜索 Markdown、MDX、RST 文档。脚本、登录缓存和连接配置不作为技能文档开放。文本与 Word 正文的读取上限为 4 MiB，图片为 5 MiB。续聊使用同一 CLI 线程时，上一轮附件不会自动变成下一轮的可读入口。

这两种群模式关闭通用 Shell、编辑、构建和推送入口。Claude Code 不向群员提供任意 Bash 或子代理执行。Codex 关闭命令执行并用文件权限约束写入。Windows 的沙箱边界还依赖运行账号已有的系统权限，建议配合 NTFS 权限隔离个人目录。CLI 版本变化会影响实际边界，升级时请重跑[权限验收](#验收清单)。

### 受控 MCP

以下示例只演示字段。`tools` 必须使用实际工具名，禁止通配符。远程用 HTTPS，回环地址允许 HTTP。请在上游服务为网关创建专用只读身份，限制到必要的库、表或文档空间。

```yaml
read_only_mcp:
  docs:
    url: "https://example.invalid/mcp"
    tools: ["search"]
    bearer_token_env_var: DOCS_MCP_TOKEN
  toolbox-stage:
    url: "http://127.0.0.1:8003/mcp"
    scopes: ["stage", "预发布"]
    tools: ["orders-list-tables", "redis-get"]
    disabled_tools: ["redis-set"]
```

- `scopes` 第一项是环境名，其余是别名。未配置时该服务会对所有支持受控 MCP 的受限会话开放，**包括已准入的普通成员私聊**。环境别名不能当作身份授权。
- 先看本轮明确指定的环境，再考虑追问的上轮环境、群默认环境和群背景。引用里的环境名不能自行改变当前路由。已配置编号 SIT 环境时，支持“查五套的日志”“切到第 5 套”等说法，显式配置的别名优先。涉及多个环境，建议写清各自的编号。明确指定了缺少服务的 SIT 编号时，先核对缺口，不要把其他环境当成查询结果。
- `bearer_token_env_var` 只写环境变量名。前缀是服务名转大写并把连字符换成下划线，后缀可用 `_TOKEN`、`_MCP_TOKEN`、`_API_TOKEN` 或 `_BEARER_TOKEN`。令牌由回环代理向上游提供。
- 代理在工具列表和调用时检查名称、禁用项、危险标志与受支持 SQL 的只读规则。工具的描述、名称或 `readOnlyHint` 都不能证明上游没有写权限。[MCP 工具规范](https://modelcontextprotocol.io/specification/2025-11-25/server/tools)
- 验收时用测试环境的已知样本核对工具返回、环境和结果。只看到进度提示不能证明查询成功。

### 参考技能与受控技能

**参考技能**适用于受限场景。在 `<data_dir>/skills/order-guide/SKILL.md` 写入查询说明，按需放置 `references/`。先准备文件，再启用配置。多个规则满足任一条即可，同一条中 `+` 表示同时满足。

```yaml
read_only_skills:
  order-guide: "订单查询"
read_only_skill_triggers:
  order-guide: ["订单+查询", "订单状态"]
```

**受控技能**适合只开放部分工具的团队。开启 `group_mode: trusted` 后，已获准的群成员可读取 Codex 或 Claude Code 的技能说明。网关从运行账号的 `~/.agents/skills`、`~/.codex/skills` 和 `~/.claude/skills` 建立分会话链接，不改写原始 `SKILL.md`。先审查运行账号安装的全部技能，尤其是其中的凭据、参考资料和本地脚本。

```yaml
group_mode: trusted
trusted_skill_exclude_prefixes: ["desktop-", "personal-"]
privileged_skills: ["ops-deploy", "git-push-*"]
delegable_skills: ["incident-lookup-*", "ticket-read"]
trusted_state_dirs: [".skill-state"]
trusted_drop_env_vars: ["INTERNAL_ADMIN_SECRET"]
```

按以下顺序判断技能是否可见。

1. `trusted_skill_exclude_prefixes` 按前缀排除，不能委派。
2. `privileged_skills` 只留给管理员原生环境，不能委派。
3. `delegable_skills` 默认隐藏。管理员发 `/grant ticket-read 30m dev_user` 可授权指定 UserID，省略成员则对本群授权。有效期可用 `30m`、`2h`、`1d` 或 `on`，后者持续到撤销。用 `/grants` 查看，`/revoke ticket-read dev_user` 撤销该成员的授权，`/revoke ticket-read` 或 `/revoke all` 撤销对应范围的授权。授权失效会取消受影响的执行。
4. 其余技能可供受信群成员使用。开放技能不会放开任意命令，也不会将群授权带进普通私聊。受控模式下，OpenCode v2 可通过同一套本地工具读取代码与群资料，不接入外部 MCP 和原生技能镜像。受限会话使用 [v2 权限规则](https://opencode.ai/docs/permissions/) 和 [MCP 配置](https://opencode.ai/docs/mcp-servers/)，不支持 v1。

### 飞书文档

在专用账号安装 `lark-doc` 技能和 `lark-cli`，完成对应身份的登录。确认该身份只能查看允许分享的文档。先测试一份不含业务信息的文档。

```yaml
group_mode: trusted
trusted_lark_docs_as: "bot"
```

`bot` 使用应用身份，`user` 使用运行账号登录的用户身份，后者可能比提问人权限更大。默认空字符串关闭。只允许本轮问题、引用、群背景或 FAQ 中明确出现的飞书或 Lark HTTPS `docx`、`wiki` 链接。网关使用 `lark-cli docs +fetch`。`#share-…` 走飞书选区，普通块锚点显式限制在该块。无法识别的选区、链接参数和路径会被拒绝。整篇链接可以先取目录或关键词，再按标题、块区间和上下文精读。不开放编辑、分享或授权命令。群成员会看到读取结果。

用 `WECOM_AGENT_DOCK_LARK_DRY_RUN=1` 运行 `go test -count=1 -run TestLarkCLI ./internal/agent`，可在临时目录用虚构应用验证已安装 CLI 生成的请求范围。该检查不验证真实文档权限。

#### 文档中的表格

表格单独开启。主配置里的 `trusted_lark_docs_as` 决定身份，默认不读表格。按需要安装 `lark-sheets`、`lark-base`，通过 Wiki 链接打开表格时还要安装 `lark-wiki`。

| `trusted_lark_tables` | 允许打开的表格 |
| --- | --- |
| `""` | 关闭 |
| `links` | 仅本轮问题、引用、群背景或 FAQ 明示的表格链接 |
| `embedded` | 在 `links` 基础上读取已分享文档里的结构化表格对象，限 `bot` 身份 |

分享整份工作簿或 Base 时，成员可以查看其中的工作表或数据表。只想看一部分时，请发送带 `sheet` 和 `range` 的链接，或带 `table` 和 `view` 的链接。网关保留这些限制，遇到未知筛选条件会拒绝读取。单次电子表格查询最多 2,000 个单元格，多维表格每页 20 条。分页结果只能说明已读范围内的情况。

开启 `embedded` 前，请把应用的读取权限限制在允许全群查看的资料内。网关只从已授权的飞书 XML 响应里解析带明确工作表或数据表 ID 的对象。普通文本、文档中的网址和模型提供的裸 token 都不能授权。表格引用仅在当前轮有效。此模式不支持全盘搜索、编辑、分享和下载附件。

### 需要运行脚本的技能

本节仅针对 `trusted`。只读文档或调用已接入的受控 MCP 时，无需登记脚本。技能可以从 `SKILL.md` 跳到 `references/topic.md#heading`，也可以打开已授权的同级技能指南。排查步骤需要 Python 时，可以一次接入一组查询。主配置只引用本机管理员维护的技能包，路径相对主配置文件。不要从群消息、代码仓库或技能说明里自动加载权限。

```yaml
group_mode: trusted
trusted_skill_packs: ["private/diagnostics.yaml"]
```

下面是 `private/diagnostics.yaml` 的示例。假设已安装 `diagnose`，且两个只读 MCP 的 `scopes` 首项分别为 `test1` 和 `test2`。复核脚本、依赖、凭据和缓存位置后，用 `wecom-agent-dock skills -inspect diagnose` 的输出替换示例的 `code_sha256`。

```yaml
version: 1
skills:
  diagnose:
    code_sha256: "<审核后填写本机代码摘要>"
    actions:
      log_page:
        description: 按服务查最近一页日志
        script: adapters/logs/scripts/read.py
        args: ["--env", "{env}", "--service", "{service}", "--limit", "50"]
        params:
          env: {type: environment, values: [test1, test2]}
          service: {type: name}
          level: {flag: --level, values: [WARN, ERROR]}
      trace:
        description: 按跟踪号查调用链
        script: scripts/trace.py
        args: ["--trace-id", "{trace_id}"]
        params:
          trace_id: {type: trace}
        admin_only: true
```

- 用 `wecom-agent-dock skills -config config.yaml` 检查本机安装、入口和 MCP 配置。写入主配置前可以加 `-pack private/diagnostics.yaml` 预检。多个包按依赖顺序重复写 `-pack`，两处重复引用会被拒绝。检查不启动模型、读取企微凭据文件、打开数据库或连接外部服务。
- 例如 `wecom-agent-dock skills -config config.yaml -pack private/diagnostics.yaml -env test1`，会单独列出该环境下普通群员可见的技能工具，不含管理员专用或需要另行授权的入口。列表反映本机策略，仍需核对上方的 MCP 配置和下方的脚本校验结果。
- 同一个包可列多个技能，动作名全局唯一。工具名是 `query_` 加动作名。`args` 里的占位符必填。带 `flag` 的可选参数只在有值时追加。`values` 限定枚举值，`environment` 还要与本轮路由匹配，没选中环境就不开放该动作。`admin_only` 仅允许管理员在受信群调用，群内回答仍对所有人可见。
- 如果脚本同时要求环境名和数字编号，可以写 `args: ["--env", "{env}", "--env-id", "{env.id}"]`，并配置 `env: {type: environment, values: [test1, test2], ids: {test1: "7", test2: "12"}}`。编号必须覆盖全部可选环境，网关自动填入，模型只提交环境名。
- 参数默认为简单标识符。`name` 只接收英文字母、数字、下划线和连字符，适合服务名。只有这种类型可嵌在固定参数内。`trace` 还接受点、冒号和 `^`，`milliseconds` 用毫秒时间戳，`datetime` 用 `YYYY-MM-DD HH:MM:SS`。需要 `--out` 的脚本可设置 `output_json: true`，由网关分配一次性 JSON 输出文件，读取后清理。
- 对于先列实例、再查日志的流程，可以给后一步设置 `pod: {type: name, from_result: instances.name, where: {status: Running}}`。`instances` 是同技能、同版本的查询，返回 JSON 数组。后续查询必须带上完全相同的环境、服务等前置参数。目标必须来自同一行，`private_ip` 只接受已查到的内网 IPv4。结果保留在本轮内存中，最多三分钟，重查失败即失效。引用消息、模型记忆和上一轮结果均不能替代这一步。
- `report_status: true` 可在脚本非零退出时保留预定义的 JSON 状态，如 `needs_selection`、`needs_setup`、`partial`。网关仍标记调用失败，不把报错原文交给模型。链路脚本非零退出时，`trace_received` 表示结果不完整，`trace_not_found` 只代表本次未命中。两者均不能用于记录笔记。
- 每次调用前重新计算技能目录内脚本及常见可执行文件的摘要。辅助模块增删或升级后会暂停相关调用，复核变更后更新摘要并 `/reload`。Markdown 笔记和缓存变动不要求重新登记。摘要不覆盖解释器、外部依赖、连接配置和系统权限。用专用运行账号和只读服务凭据限制这些资源。

只有一两个简单查询时也可沿用 `trusted_queries`，这种写法默认不锁定代码版本。

```yaml
group_mode: trusted
trusted_queries:
  invoice:
    skill: read-invoice
    description: 按发票编号查询测试环境的开票状态
    script: scripts/lookup.py
    args: ["--site", "sandbox", "--id", "{invoice_id}"]
```

此例要求已安装且允许使用 `read-invoice`，脚本位于对应技能的 `scripts/lookup.py`。Windows 调用 `python`，其他平台调用 `python3`。每个占位符独占一个参数，只接收简单标识符。群成员不能选择脚本、命令行开关、工作目录或拼接 SQL。单次执行上限 45 秒，保留输出上限 1 MiB。

**本机脚本以运行账号执行，不具备独立的系统沙箱。** 它可以使用自身的缓存，也可能访问该账号拥有的资源。禁止登记能修改代码、写库、构建或推送的脚本。部署、写库和推送凭据应与运行账号分开。`trusted_drop_env_vars` 可额外剥离变量。`trusted_state_dirs` 只为受信群的 Codex 开放专用状态目录，填主目录下独立的隐藏目录名。不要在里面存凭据、可执行文件或能改变其他会话行为的指令。

#### 个人排查笔记

技能包可以在 `code_sha256` 同级设置 `journal: state/learning/notes.md`。默认关闭。只适用于自带独立 `scripts/knowledge_store.py` 的技能。该脚本须仅依赖 Python 标准库，并接受 `目标文件 草稿文件 --expected-sha 原摘要或missing`。确认目标文件在原脚本支持的路径内。已安装技能的脚本和共享知识文件保持原样。配置为 `journal` 的宿主笔记不会通过 `read_text`、`list_files` 或 `search_text` 开放。其他可见的 Markdown 指南仍会供群内排查使用，安装前请核对内容。

- `read_skill_notes` 按本群、本成员、技能动作、唯一查询环境、查询数据来源及展示权限绑定个人笔记：同一群、同一成员在相同权限与相同查询数据源下切换引擎（例如从 Codex 切到 Claude Code）可共享个人排查线索，读取到的脱敏笔记内容会发往当前所选引擎的模型服务；切换群、成员、环境、查询数据源或收窄展示权限后会严格隔离到不同笔记，未授权的查询也不会因存在历史笔记而恢复访问。同名 MCP 的地址、环境范围或工具授权配置变化后会使用独立笔记。旧版共享笔记若缺少脚本路径或 MCP 来源信息，文件会保留，但不会自动导入，请在对应环境重新核实后记录。旧版按引擎分开且来源一致的笔记仍兼容只读回退，经审核更新 `code_sha256` 后保留原笔记，未审核的脚本变更仍会拒绝写入。跨环境对比时不开放需要唯一环境的笔记。每次调用只取最近的内容，笔记只作为线索。
- 只用 MCP 的技能也能绑定笔记来源。在技能包的 `actions` 下写 `metadata: {mcp_source: test-db}`，其中 `test-db` 必须是已授权的 `read_only_mcp` 名称。这个动作不新增工具权限，也不执行 Python 查询。仅当前轮允许的服务实际返回匹配请求编号的成功结果，才可用 `action=mcp_test-db` 记笔记。工具报错、连接中断及超过 1 MiB 的响应不作为依据。MCP 内容原样转发，笔记中只有摘要和模型提炼的线索。
- `record_skill_note` 明确标为本地写入操作。仅在本轮成功查询后，可记录触发条件、观察和下一步核验。每次查询最多一条，每轮最多三条。不得写入业务原文、链接、个人标识或凭据。工具会拦截常见的敏感格式，无法判断所有业务秘密。
- 网关在 `data_dir/private/skill-journals` 下分开存储，按技能原有目录结构运行经校验的脚本副本，追加前核对旧摘要，写完读回验证。笔记上限 128 KiB，达到上限后保留原内容并停止追加。升级技能、修改动作或权限后可能切换到新笔记。管理员可用 `/pin` 或 `/review pin <id>` 把核实过的结论写入群 FAQ。

## 通讯录和扫码

通讯录是可选功能。使用 [企业微信 CLI](https://github.com/WecomTeam/wecom-cli) 时，先在运行账号下完成初始化。已有登录时先检查当前身份，避免切换其他应用在用的 CLI 身份。

```sh
npm install -g @wecom/cli
wecom-cli auth show
# 仅首次尚未初始化时执行
wecom-cli auth init
```

向导检测到 `wecom-cli` 时可以选择启用，默认关闭。后续用 `configure` 第 `10` 项设置 `access.wecom_cli`，填 `wecom-cli` 或可执行文件的绝对路径，保存后重载。原生群需要网关提示企微 CLI 扫码授权时也要设置这一项。选择工具不会自动登录或发起授权。

**查成员**时，管理员私聊机器人，直接发送纯文字 `/member find 姓名或关键词`。最多展示 5 位候选的姓名和 UserID，结果太多请缩小范围。搜索不会修改名单、后备角色或技能授权。

没有业务原文权限时，姓名或 UserID 中的手机号、邮箱等需要脱敏，机器人会隐藏对应整行，提示隐藏人数，保留其他可见候选。**只看到一人也可能有同名成员。** 若身份信息不完整、UserID 重复或检测到凭据，整批结果都不会展示。授权前请让对方私聊发送 `/whoami` 或在企微后台核对 UserID，再单独发送管理命令。

**按职务识别**还要配置 `access.positions`。程序使用 `contact users search`，只接受与消息发送者 userid 完全相符且唯一的记录。`position` 对应通讯录中的职务，可能留空或只有管理职务。`positions` 逐字映射实际值。按 userid 搜索无结果时，可以用 `lookup_keywords` 为该 userid 提供姓名、拼音或别名，最终仍校验 userid。

**角色优先级**依次为管理员绑定、通讯录职务、`access.users`、管理员私聊 `/member` 的本地绑定、普通成员。查询结果缓存 5 分钟，查询故障时短暂回退。管理员可私聊发送 `/member qa_user qa`，用 `/member qa_user clear` 清除后备绑定。让该成员在目标群 @ 机器人发送 `/whoami`，确认角色来源和当前展示方式。

管理员私聊发 `/member list` 查看本机后备角色，`/member list 2` 翻页。用 `/member qa_user` 核对该账号的生效角色与来源。后备角色与群名单、私聊白名单相互独立。

1. 管理员私聊直接输入 `/auth contact` 检查通讯录。权限有效时会提示无需扫码。
2. 其他企微工具返回受支持的官方授权请求时，在 5 分钟内由管理员私聊**同一个机器人**。只有一项时可直接发 `/auth`。有多项时，`/auth` 会先列出选项，包括通过成员搜索或职务查询发现的通讯录缺权。按提示逐项发送，例如先发 `/auth contact`，处理完再发 `/auth doc`。同一服务保留最新有效请求。`/last` 补发答案时不重复临时授权提醒。过期后请重新发起查询。没有待处理请求时，单发 `/auth` 检查通讯录。
3. 在运行机器人的图形桌面上扫码，核对机器人和所申请的权限。授权链接不在群里发送。窗口关闭后重新发起原查询，程序不会自动重做。
4. 不接受群聊、引用、语音或自带链接的授权指令。CLI 未登录、没有有效官方授权请求、桌面未登录或授权已过期时，先解决对应问题。Windows 使用 PowerShell 与 WinForms，macOS 使用系统 `osascript` 与 AppKit。无图形界面时请使用企业微信中的授权管理入口。

## 日常运维

### 运行目录和更新

建议将源码、程序、数据分开存放。运行目录放解压后的可执行文件、脚本和私有 `config.yaml`。数据目录放数据库、日志、群工作区和会话目录。凭据文件可单独备份，限制访问权限。

**本机管理中心**适用于默认安装。Windows 双击 `manage.cmd` 打开独立的管理窗口，macOS 双击 `manage.command`。希望留在当前终端时，运行 `.\wecom-agent-dock.exe manage` 或 `./wecom-agent-dock manage`。按回车刷新在线数、执行和排队数，`0` 退出菜单。文件设置与运行状态分开显示：实例未运行时明确显示 `已停止（选 1 启动）`；关闭状态端口时仍会通过实例锁识别本机运行态，防止重复启动；端口属于其他安装或旧版没有实例标识时，页面会提示未确认当前实例。

| 序号 | 操作 |
| --- | --- |
| `1`、`2`、`3` | 启动或首次设置、停止、重启。等待执行和排队数归零。重启先自检，失败时保留原实例。已启用登录自启时按原任务启动，需要首位管理员配对时可前台启动。前台按 Ctrl+C 停止并直接返回管理中心 |
| `4`、`5` | `4` 下依次是改名、更新凭据、新增、移除、机器人准入。`5` 下依次是添加静态管理员、移除静态管理员、查看来源、撤销单人配对、重开首次配对 |
| `6`、`7`、`8` | `6` 下依次为默认引擎、模型与思考强度、受控 Claude 设置。`7` 下依次为群权限、项目目录、私聊策略、私聊白名单。遇到跨分组引擎兼容冲突时会自动展开完整设置菜单。`8` 直接调整企微工具 |
| `9`、`10`、`11` | 本机自检（完成后可输入 `smoke` 继续做防互踢企微连接与默认引擎最小推理验收）、登录自启、连接与错误摘要。`11` 按配置编号显示最近一次连接记录、快照时间和可用的错误码，并统计配置日志末尾 64 KiB 中的错误和警告。历史记录可能过期，请与首页实时在线数对照 |
| `12`、`13` | 近 7 天使用统计、本机项目扫描 |

在管理中心保存设置后，可按提示选 `1` 立即自检，选 `2` 自检通过后再确认重启，或直接回车返回首页。重启会中断正在处理的问题，请先核对执行和排队数。

**怎样确认修改已生效？** 首页分别列出静态管理员和配对管理员人数，同一人可能同时计入两项。确认是本目录的运行实例后，首页会根据配置与独立凭据文件的修改时间和大小提示变更。先选 `9` 自检。修改模型或强度后，管理员发 `/reload`，再用 `/model`、`/effort` 核对。若首页仍提示需重启，请等任务归零再选 `3`。文件提示仅供参考，环境变量变化、保持原时间与大小的编辑可能无法识别。

**默认安装可双击维护。** 先在前台完成配对，按 Ctrl+C 退出。双击根目录 `autostart.cmd` 或 `autostart.command`，输入 `1` 安装并立即启动，`2` 移除登录自启并仅停止由该登录任务拉起的后台实例（手动前台运行的实例会保留并提示），回车取消。双击 `stop.cmd` 或 `stop.command` 后输入 `Y` 停止当前实例，保留登录自启。双击入口只管理本目录的 `config.yaml` 和默认任务名或标签。自定义安装用下表脚本并传入对应参数。

后台启动后等待几秒核对企微在线数。若未就绪，用管理中心刷新，再选 `11` 看连接记录。任务已注册或进程已启动，都不能单独证明企微已连接。

**从 0.5 或更早开发版切换时**，请解压到新目录，基于新模板创建配置，指定一个全新的 `data_dir`。本版调整了会话标识、群目录名、权限策略和统计字段，未提供旧数据迁移。保留旧安装和备份供回退，切换前先停旧实例。切勿直接用新程序对旧库执行 `check`、`stats` 或 `run`。

| 操作 | Windows PowerShell | macOS 终端 |
| --- | --- | --- |
| 前台运行 | `.\scripts\run.ps1` | `sh scripts/run.sh` |
| 登录自启并启动 | `.\scripts\install-autostart.ps1 -StartNow` | `sh scripts/install-autostart.sh --start-now` |
| 停止 | `.\scripts\stop.ps1` | `sh scripts/stop.sh` |
| 移除自启 | `.\scripts\install-autostart.ps1 -Uninstall` | `sh scripts/install-autostart.sh --uninstall` |

前台脚本 `run.ps1`、`run.sh` 和登录自启任务都需要已有配置，缺少配置时会退出。首次配对后先退出前台进程再启用自启。Windows 使用当前账号的登录任务，macOS 使用图形会话下的 LaunchAgent。自定义任务名、标签或配置文件时，启停与卸载使用同一组参数。不要将账号密钥写入脚本或 plist。macOS 扫码需要已登录的图形桌面。

普通配置改动先运行 `check`，再由管理员发送 `/reload`，根据回复确认是否生效。更换程序、连接身份、凭据、数据目录、监听端口或进程环境变量时需要重启。

重载期间，新问答等引擎配置更新后再启动。权限发生变化的在途或排队任务可能被取消。升级前的短期答案缓存仍可读取。回退到旧程序时，新增了反馈信息的群答案可能无法补发。

更新前确认在途和排队任务为零，备份私有配置、凭据、数据目录和现有程序。使用 SQLite 在线备份或停稳后完整复制，切勿只复制运行中的 `bot.db`。保留上一版本的程序、配置和数据供回退。更换程序后执行 `version`、`check`，再启动并核对在线状态。回退时避免用旧库覆盖新产生的消息。

### 健康检查与审计

默认监听本机 [healthz](http://127.0.0.1:18900/healthz) 和 [status](http://127.0.0.1:18900/status)。前者检查连接，后者返回版本、在线机器人、正在执行和排队的数量、常驻池与审计状态。`observability.health_addr` 可设为另一个回环地址或 `off`。不要通过公网代理暴露状态页。

管理员可发送 `/stats 7`。本机可运行 `wecom-agent-dock stats -days 7`，Windows 在程序名之前加 `.\`。审计记录包含任务状态、原生模式标记、引擎、用时、CLI 报告的工具调用和交付信息。脚本内部操作和远端实际变更需要结合源系统日志核对。收到重复回调会按消息去重。无法写入任务受理记录时不调用模型。最终答复的送达状态不明时，不自动重放原任务。可在有效期内用 `/last` 恢复。

日志默认在 `<data_dir>/bot.log`。临时附件默认保留 7 天，冷会话和隔离目录默认保留 14 天。已归档的群资料由管理员维护。一个数据目录只允许一个实例，长连接支持断线重连。进程故障后不会自动重跑中断的 Agent 调用。本项目采用单机部署，运行电脑关机或休眠会中断服务。

日志轮转失败后，程序会尝试恢复备份并继续追加，日志可能暂时超过大小限制。遇到轮转告警时检查文件占用和可用空间。若出现 `bot.log.rotating*` 遗留文件，保留并核对它们与现有备份的内容，再决定如何归档。

### 常见问题

| 现象 | 优先检查 |
| --- | --- |
| `check` 提示 CLI 缺参数 | 用运行账号查看本机 CLI 的 `--help`。确认路径和版本，避免 PATH 命中另一份安装 |
| 自检成功但机器人离线 | `check` 只做本机检查。查看前台窗口或 `<data_dir>/status.txt`。订阅被拒绝时核对同一机器人的 ID、Secret 与长连接模式，用 `bots` 检查凭据来源，更新后重启。连接被替换时检查是否重复运行。超时先排查网络和代理 |
| 没看到配对码或已过期 | 先确认没有静态或已配对管理员、机器人订阅成功且 `allow_from` 包含自己。过期后停止原实例再前台启动，或用 `bots` 添加静态管理员后重启 |
| 前台提示“配对码已隐藏” | 输出重定向、管道和部分 Git Bash（mintty）窗口会触发保护。先停止原实例。Windows 用 PowerShell 或双击 `start.cmd`，macOS 用终端或双击 `start.command`，不要把输出转给其他命令或文件 |
| 选择第三方模型后失败 | 先确认运行账号和对应 CLI 的模型 ID、供应商认证和变体。清除强度覆盖再试。受控模式还需核对隔离目录内可用的服务和认证，详见[模型与思考强度](#模型与思考强度) |
| 在线但无回应 | 通过企微 @ 菜单选中机器人，核对带空格的昵称与本机显示名是否一致，再看群开关、提问名单、登录状态、额度和模型 ID |
| 自检通过但配置无法编辑，提示混用换行 | 在文本编辑器中将整份文件行尾统一为 LF 或 CRLF，保存后重新打开管理中心。该提示不会改写原文件 |
| 能在终端问答，后台失败 | 登录任务的账号、PATH、环境变量、符号链接权限和隔离目录的模型认证 |
| 项目未发现 | 用 `/project scan` 刷新，核对重名、扫描范围、目录权限和 `repos` |
| 只看到一个分支或读到旧提交 | `/project list` 核对分支。存在 `origin` 时先确认远端提交，管理员发 `/sync` 后重试。未指定分支时读取本地目录 |
| 原生工具没有出现 | 先看 `/status`。用同一账号在相同工作目录检查 CLI 登录、技能位置、项目授权和 MCP 范围。若命令行也看不到，检查 CLI 配置 |
| 受控工具没有出现 | 核对群模式、引擎能力、`/env`、技能可见性和 MCP 工具名。飞书还需检查链接和应用身份 |
| 业务字段仍然打码 | `/whoami` 检查身份来源，核对 `group_mode`、`raw_roles` 和上游返回值 |
| 扫码窗口没有出现 | 管理员私聊纯文字触发，确认授权请求仍有效，运行账号已登录图形桌面 |

## 验收清单

用专门的测试群、两位测试成员和虚构数据验收。只启用已经验证过的能力。

1. **接入**。核对文件校验值、程序版本和 `check`，确认 `init-config` 不覆盖已有文件。检查长连接在线和配对身份。
2. **隔离**。两人各给一个不同的测试编号，互相穿插追问，再换群。检查自己的线程、显式引用和群背景各自生效。普通成员不能切引擎、关群或调整授权。
3. **并发**。在受控群或未绑定分支的原生群验证五人并行、第六人等待、同人两问按顺序回答。在绑定分支的原生群验证第二人排队、可单独取消、其他群仍能提问，前一轮的临时文件不会进入下一轮。
4. **进度与交付**。把 `background_after_seconds` 暂调为 5，使用耗时超过 5 秒的安全样本，观察转后台通知、完成提醒、`/last` 和超时后的 `/continue`。验证结束恢复原值。
5. **模型与权限**。Codex 和 Claude Code 分别核对文件内容、续聊和切换。让测试工具返回约定标记，确认真实工具结果。受控模式用临时仓库和只读测试库验证写入、构建、提交、推送均被限制。原生模式用临时账号核对工具更新、学习记录共享和新旧权限切换。
6. **资料与授权**。核对截图、引用归档、`/feedback`、`/review` 和 FAQ。仅在启用时测试飞书、技能委派到期和管理员私聊扫码。
7. **恢复**。测试网络中断重连和停机重启，核对配对、群配置、会话和工作树。抽查审计与日志，禁止上传原始凭据、聊天记录和本机配置。

## 开发验证

在 `internal/agent/types.go` 实现 `Adapter`，声明 `Capabilities`，在 `NewEngine` 中注册。同步配置、别名、模型检查和 CLI 事件解析。可选实现 `PersistentAdapter` 与 `ApplyConfig`，常驻进程须按目录、权限、模型等条件复用，每轮重新授权附件和文档。编排层使用能力声明，不按 CLI 名称决定授权。

| 验证范围 | 做法 |
| --- | --- |
| 静态检查和离线测试 | Windows 执行 `.\scripts\build.ps1 -Action check`，macOS 执行 `sh scripts/build.sh check` |
| 完整构建 | 将 `check` 改为 `all`。项目使用 `CGO_ENABLED=0` 和纯 Go SQLite |
| 本机 CLI 回环 | 安装两套 CLI，在临时终端设置 `WECOM_AGENT_DOCK_LOOPBACK_SMOKE=1`，执行 `go test -count=1 -run 'TestScopedCLIWithLoopbackProvider\|TestHostToolsWithLoopback\|TestGateway.*InstalledCLIs' ./internal/agent ./internal/bot`。需 Python。本机模拟模型与企微服务，验证两种 CLI 的五路并发、同人排队、重复回调、线程隔离、技能更新和共享笔记 |
| 原生飞书命令预演 | 安装 lark-cli，在回环开关基础上再设 `WECOM_AGENT_DOCK_LARK_DRY_RUN=1`，执行 `go test -count=1 -run 'TestHostLarkCLIDryRun\|TestLarkCLI.*DryRun' ./internal/agent`。两套 CLI 通过原生 Shell 调用 lark-cli，检查文档和表格的请求参数与进度。使用虚构身份和 `--dry-run`，不读取真实文档 |
| OpenCode 可选回环 | 安装 v2，沿用回环开关，执行 `go test -count=1 -run '^TestOpenCode(Native)?InstalledLoopback$' ./internal/agent`。受控模式验证项目读取与附件隔离。原生模式验证技能加载、MCP 实际调用和原会话续问 |
| 受控工具真实模型抽测 | 仅在同意消耗额度后，在独立终端设置 `WECOM_AGENT_DOCK_NATIVE_SMOKE=1`，执行 `go test -count=1 -run '^TestNativeSkillAndMCP$' ./internal/agent`。使用本机模型登录、虚构技能、Python、回环 MCP 和模拟飞书 CLI，验证双引擎按技能参考文档完成多步查询和原会话续问。不向企微发消息 |
| 原生工具真实模型抽测 | 仅在允许执行真实 Shell 和消耗模型额度的专用测试环境设置 `WECOM_AGENT_DOCK_HOST_SMOKE=1`，执行 `go test -count=1 -run '^TestHostSkillWithLiveModels$' ./internal/agent`。使用临时配置、本机模型登录、虚构技能、回环 MCP 和测试笔记。Claude 用模型设置登录时另设 `WECOM_AGENT_DOCK_TEST_MODEL_SETTINGS=1`。临时目录不限制系统权限 |
| 打包 | Windows 执行 `.\scripts\package.ps1`，macOS 执行 `CGO_ENABLED=0 go run ./scripts` |

打包器从公开文件清单创建副本，再运行检查、测试和跨平台编译。`dist/wecom-agent-dock-版本号/` 包含源码 ZIP、Windows ZIP、两个 macOS tar.gz 和 `SHA256SUMS.txt`。同版本再次打包可用 `-OutputDir` 或 `-out` 指定新父目录。发布前核对许可证、第三方声明、示例与压缩包内容。交叉编译后仍需在目标系统验收。
