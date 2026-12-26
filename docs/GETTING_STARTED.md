# WeCom Agent Dock 接入、配置与使用指南

一台运行网关的电脑、一个支持长连接的企业微信智能机器人、一个已登录的本地 Agent 即可开始。通讯录、分支工作树、原生技能和 MCP 均可后接。建议先在成员范围可控的测试群跑通一条完整问答。

[首次启动](#首次启动) · [权限与数据边界](#权限与数据边界) · [通讯录和扫码](#通讯录和扫码) · [项目和环境](#项目和环境) · [技能和工具](#技能和工具) · [日常运维](#日常运维) · [验收清单](#验收清单)

## 首次启动

### 1. 选包并校验

| 机器 | 选择的文件名后缀 | 如何识别 |
| --- | --- | --- |
| Windows x64 | `windows-amd64.zip` | 在系统信息中查看系统类型 |
| Apple Silicon Mac | `darwin-arm64.tar.gz` | 芯片为 Apple M 系列 |
| Intel Mac | `darwin-amd64.tar.gz` | 处理器为 Intel |
| 从源码构建 | `source.zip` | 需要 `go.mod` 指定的 Go 工具链 |

校验下载文件的 SHA-256 与同一次发布的 `SHA256SUMS.txt` 一致。Windows 可用 `Get-FileHash -Algorithm SHA256 .\文件名.zip`。macOS 可用 `shasum -a 256 文件名.tar.gz`。核对来源后解压，进入 `wecom-agent-dock` 目录。Mac 用 `tar -xzf 文件名.tar.gz` 可保留执行权限。若系统拦截未签名程序，先确认来源与校验值，也可以直接从源码构建。

使用预编译包可跳过编译。源码版可先执行 `git clone https://github.com/destinyTaoTao/wecom-agent-dock.git`，进入 `wecom-agent-dock` 目录运行以下命令，测试均使用临时目录和模拟服务。只有显式启用的实机冒烟测试才需要自己的 Agent 登录和模型额度。

```powershell
# Windows PowerShell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\scripts\build.ps1 -Action all
```

```sh
# macOS
sh scripts/build.sh all
```

### 2. 准备机器人和 Agent

在企业微信中创建用于 API 长连接的智能机器人，保管好 Bot ID 和 Secret。只有群 Webhook 地址的自定义机器人无法使用本程序。获取凭据可参考[企业微信的机器人说明](https://open.work.weixin.qq.com/help2/pc/cat?doc_id=21677)。每套部署用独立机器人凭据、独立 `data_dir` 和端口，避免两个进程争用同一连接。

选一个 CLI，按官方说明安装并在**运行机器人的系统账号**下启动、登录、完成一次普通问答。以下 npm 示例适用于已安装 Node.js 的环境。按需选择一行。

| 引擎 | 安装示例 | 登录与验证 |
| --- | --- | --- |
| [Claude Code](https://code.claude.com/docs/en/overview) | `npm install -g @anthropic-ai/claude-code` | 启动 `claude`，再用 `claude --version` 核对路径 |
| [Codex](https://developers.openai.com/codex) | `npm install -g @openai/codex` | 启动 `codex`，再运行 `codex --version` |
| [OpenCode](https://opencode.ai/docs/) | `npm install -g @opencode/cli` | 启动 `opencode` 配置模型，再运行 `opencode --version` |

按分支查代码还需安装 Git，并确认运行账号有对应仓库的读取权限。首次接入可不绑定仓库。电脑需要能访问企业微信长连接、模型提供商和所配置的服务。请确认团队允许模型处理相应代码和数据。

### 3. 生成私有配置

Windows 运行 `.\wecom-agent-dock.exe init-config`，macOS 运行 `./wecom-agent-dock init-config`。命令会从 [config.example.yaml](../config.example.yaml) 生成 `config.yaml`，已存在时拒绝覆盖。请使用 UTF-8。Windows 路径可写成 `C:/projects`，或用 YAML 单引号保留反斜杠。

下面是一份使用外部凭据文件的最小配置。可以直接替换生成的模板。已安装的 CLI 如果是 Codex，请把 `default_agent` 改成 `codex`。项目目录改为已有目录，避免指向个人主目录或网关的配置、数据目录。

```yaml
data_dir: "~/.wecom-agent-dock"
project_root: "~/projects"
admins: []
dm_policy: admin_only
group_mode: restricted
default_agent: claude
bots:
  - name: team-assistant
    credentials_file: "~/.wecom-agent-dock/secrets/primary.yaml"
```

新建上面引用的文件，内容仅有以下两项。把示例文字换成真实值。此文件保存字面值，限制为运行账号可读。macOS 可将目录设为 `700`，文件设为 `600`。Windows 在文件属性的“安全”页限制读取权限。

```yaml
bot_id: "替换为机器人 ID"
bot_secret: "替换为机器人密钥"
```

也可以沿用模板中的环境变量引用。此时删掉 `credentials_file`，在同一机器人下使用以下两项，在启动程序的环境中设置对应变量。不要把密钥写在命令行参数、群消息、示例或提交记录中。

```yaml
    bot_id: "${WECOM_BOT_ID}"
    bot_secret: "${WECOM_BOT_SECRET}"
```

- 两种凭据来源互斥。`credentials_file` 的相对路径按主配置所在目录解析。`~/` 指运行账号的主目录。建议把其他数据和仓库路径也写成绝对路径或 `~/` 路径。
- `bots` 可列出多个机器人，`name` 与 ID 分别唯一。每个条目可单独配置 `default_agent` 和 `allow_from: ["user_a", "user_b"]`。此名单还会影响配对，请把管理员包含在内。同进程共享群、会话和管理员数据，隔离不同组织请使用独立部署。
- CLI 位置可在 `agents.claude.binary`、`agents.codex.binary` 或 `agents.opencode.binary` 中写完整路径。CLI 的 `model` 留空可沿用本机选择。无人值守启动时，注意启动账号的 PATH 和凭据来源。

### 4. 自检、配对和首次问答

```powershell
# Windows
.\wecom-agent-dock.exe check -config .\config.yaml
.\wecom-agent-dock.exe run -config .\config.yaml
```

```sh
# macOS
./wecom-agent-dock check -config ./config.yaml
./wecom-agent-dock run -config ./config.yaml
```

`check` 会解析配置、检查 SQLite、仓库与 CLI 版本，不会登录模型或发送企微消息。未使用的引擎可以显示 `[MISS]`，每个机器人的默认引擎必须可用。检查成功后再启动。`run`、`check` 和 `stats` 省略 `-config` 时先读取 `WECOM_AGENT_DOCK_CONFIG`，再使用当前目录的 `config.yaml`。

1. 若已知自己的企业微信 userid，可预先写入 `admins: ["owner_userid"]`。否则保持 `admins: []`，首次前台启动后，**私聊**机器人发送控制台显示的 `/pair 六位码`。不要在群里发配对码。
2. 私聊发送 `/whoami`，确认显示管理员。配对结果保存在本机数据库，修改 `admins` 只管理静态名单。
3. 将机器人添加到测试群，管理员在群内 @ 机器人发送 `/init`。该命令会开启群。如果计划限制提问人，先在可控成员的小群验证，再设置 `/allow`。
4. @ 机器人发送 `/status`。随后用普通工作问题测试引擎，例如“请列出当前项目的入口文件，并说明依据”。收到答案后追问“继续解释第一项”，验证续接。

## 权限与数据边界

先决定谁可以提问，再决定能用哪些工具，最后决定回复展示哪些字段。这三件事分别由不同配置控制。

| 控制项 | 生效范围 |
| --- | --- |
| `admins`、私聊配对 | 最高管理权限。职务和 `/role` 不能产生管理员 |
| `dm_policy` | `admin_only` 默认仅管理员提问，`allowlist` 配合 `allowed_dm_users`，`open` 开放私聊 |
| `/on`、`/off`、`/allow userid`、`/deny userid` | 当前群开关与名单。首次 `/allow` 开启白名单。`/allow all` 会清空白名单和黑名单 |
| `group_mode` | `restricted` 受限，`trusted` 开放受信本机技能。它作用于此实例的所有群 |
| `access.raw_roles` | 哪些身份提问时可在受信群或已获准的私聊里显示业务原文 |
| `/role dev`、`/role qa`、`/role pm` | 改变回答视角，不改变提问人的权限 |

示例适用于**全群都允许查看测试数据**的环境。将片段合并进同一份配置，避免重复定义 `access`。如果只想用本地映射，保持 `wecom_cli: ""` 即可。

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
    qa_user: "通讯录中的搜索别名"
  users:
    qa_user: qa
    dev_user: dev
  raw_roles: [admin, dev, qa]
```

- 管理员、研发和测试的业务手机号、邮箱、证件号可原样展示。上游已经打码的值不会被还原。产品与普通成员的回复继续过滤常见个人字段。`raw_roles: []` 关闭业务原文展示。
- **群回复发给全群。** 提问白名单只限制提问人。混合敏感级别的数据请拆分群和实例。`restricted` 群始终执行网关业务打码。非管理员私聊始终使用受限工具，即使其业务字段获准原样展示。
- 机器人凭据、可识别令牌和私钥的过滤独立执行。规则过滤无法理解每一种业务字段。上游数据源应限制查询范围，勿把网关当作通用数据防泄漏系统。
- 审计摘要和同群引用缓存会再次过滤业务字段。个人答案恢复、附件、群文档、CLI 会话和本机工具缓存可能包含业务原文。限制 `data_dir`、Agent 主目录和备份目录的访问权限，避免同步到公共云盘。
- **Windows 平台 Codex `restricted` 边界：** Windows 非交互/后台运行使用 Codex `unelevated` 沙箱，该模式不支持路径级 `deny-read` 规则。网关仍会隔离 `CODEX_HOME`、禁用网络、剔除敏感环境变量并限制文件只读，但无法阻止进程读取当前运行账号拥有系统读权限的本机文件。在 Windows 上启用 Codex 处理群聊时，建议使用专用的低权限系统账号运行网关，并通过 NTFS ACL 仅授予目标仓库、运行目录和必要配置所需的最小读取权限，与个人目录及无关敏感数据隔离。

## 通讯录和扫码

通讯录是可选功能。使用 [企业微信 CLI](https://github.com/WecomTeam/wecom-cli) 时，先在运行账号下完成初始化。已有登录时先检查当前身份，避免切换其他应用在用的 CLI 身份。

```sh
npm install -g @wecom/cli
wecom-cli auth show
# 仅首次尚未初始化时执行
wecom-cli auth init
```

`access.wecom_cli` 可填 `wecom-cli` 或可执行文件的绝对路径。程序使用 `contact users search`，只接受与消息发送者 userid 完全相符且唯一的记录。`position` 对应通讯录中的职务，可能留空或只有管理职务。`positions` 逐字映射实际值。按 userid 搜索无结果时，可以用 `lookup_keywords` 为该 userid 提供姓名、拼音或别名，最终仍校验 userid。

**角色优先级**依次为管理员绑定、通讯录职务、`access.users`、管理员私聊 `/member` 的本地绑定、普通成员。查询结果缓存 5 分钟，查询故障时短暂回退。管理员可私聊发送 `/member qa_user qa`，用 `/member qa_user clear` 清除后备绑定。让该成员在目标群 @ 机器人发送 `/whoami`，确认角色来源和当前展示方式。

1. 管理员私聊直接输入 `/auth contact` 检查通讯录。权限有效时会提示无需扫码。
2. 其他企微工具返回受支持的官方授权请求时，机器人只在群里提示权限不足。管理员在 5 分钟内私聊直接输入 `/auth`。没有待处理请求时检查通讯录。
3. 在运行机器人的图形桌面上扫码，核对机器人和所申请的权限。授权链接不在群里发送。窗口关闭后重新发起原查询，程序不会自动重做。
4. 不接受群聊、引用、语音或自带链接的授权指令。CLI 未登录、没有有效官方授权请求、桌面未登录或授权已过期时，先解决对应问题。Windows 使用 PowerShell 与 WinForms，macOS 使用系统 `osascript` 与 AppKit。无图形界面时请使用企业微信中的授权管理入口。

## 项目和环境

在私有配置中登记仓库，路径指向本地已有的 Git 工作区。

```yaml
project_root: "~/projects"
repos:
  orders: "~/projects/services/orders"
  web: "~/projects/web"
repo_patterns: ["services/{name}"]
```

| 管理员群命令 | 用途 |
| --- | --- |
| `/init orders main` | 开启群，绑定订单仓库并创建独立的 detached 工作树 |
| `/init orders -- 预发布` | 使用仓库目录，`--` 后为环境说明，避免与分支名混淆 |
| `/项目 添加 web main`、`/项目 列表` | 添加关联项目并检查各项目快照 |
| `/sync`、`/项目 同步` | 手动同步分支。排查运行中时等它结束再同步 |
| `/dir orders`、`/dir reset` | 改用本地目录或恢复默认，切换后开启新会话 |
| `/env stage`、`/env`、`/env clear` | 设置、查看或清空当前群的默认环境 |
| `/context set 内容`、`/context append 内容` | 维护群说明，避免写入密码、令牌等凭据 |

同一群中，每个成员与每种 Agent 的会话分别保存。切换项目会使之前的工作区上下文失效。`/init` 会重设项目绑定，已运行的群调整默认环境请用 `/env`。

## 技能和工具

### 受控 MCP

以下示例地址与工具名需要替换成自己的服务。服务使用只读账号，服务端也需要校验权限。`tools` 填准确的工具名，不能使用通配符。未配置任何服务时保持 `read_only_mcp: {}`。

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

1. `scopes` 首项是环境名，其余是别名。不同环境避免重用同一别名。无 `scopes` 表示始终可用。先匹配本轮明确环境，再考虑追问的上轮环境、群默认环境和群背景。显式指定缺少配置的 SIT 编号时会报告缺口。
2. `bearer_token_env_var` 写变量名，令牌值放进启动环境。变量名前缀是服务名转大写并把连字符转为下划线，再加 `_TOKEN`、`_MCP_TOKEN`、`_API_TOKEN` 或 `_BEARER_TOKEN`。例如 `toolbox-stage` 可用 `TOOLBOX_STAGE_MCP_TOKEN`。
3. 群聊与非管理员私聊由独立回环代理筛选工具，受支持的 MySQL 查询还会校验单条只读语句。`disabled_tools` 不得与允许列表重叠。管理员私聊使用本机 Agent 配置，权限可能更高。
4. 先用 `/env stage` 调用一个无副作用的查询，检查答案中的工具记录和实际结果。再明确指定未配置的 SIT 编号，核对没有误查默认环境。

### 两类技能

受限参考技能在 `<data_dir>/skills/order-guide/SKILL.md` 写入只读查询说明。加入下面的配置，重载前确保文件存在。多个触发规则取任一，单条中的 `+` 表示同时满足。

```yaml
read_only_skills:
  order-guide: "订单查询"
read_only_skill_triggers:
  order-guide: ["订单+查询", "订单状态"]
```

启用 `trusted` 后，Claude Code 和 Codex 还会镜像运行账号的 `~/.agents/skills`、`~/.codex/skills`、`~/.claude/skills`。可用 `trusted_skill_exclude_prefixes: ["desktop-", "personal-"]` 排除技能，用 `trusted_state_dirs: [".skill-state"]` 指定技能自己的状态子目录。推荐先在专用账号下只安装允许全体授权成员使用的技能。

- Claude Code 使用隔离配置和工具名单。允许原生技能与命令执行，群内不开放 Edit/Write。需要使用本机模型配置时可设置 `agents.claude.use_model_settings: true`，只读取支持的模型和认证项。
- Codex 使用独立的 `CODEX_HOME`，按目录授予技能、专用状态和临时文件写权限。项目与群工作树保留只读。Windows 需允许运行账号创建符号链接；同时受限于 Windows `unelevated` 沙箱不支持 `deny-read`，即使在 `restricted` 模式下也需依赖专用低权限账号与 NTFS ACL 限制可读范围（详见[权限与数据边界](#权限与数据边界)）。
- OpenCode 群聊保持隔离，不提供这套受控 MCP 和 trusted 原生技能镜像。切换引擎前先确认所需能力。管理员私聊的模型、额外参数、环境和权限按各自 CLI 配置处理。
- `trusted` 不等于系统级只读沙箱。原生命令和技能可能联网、写入或访问账号现有权限范围内的数据。只在可控团队使用，生产凭据与高权限工具请另行隔离。

## 日常运维

| 场景 | 操作 |
| --- | --- |
| 群员日常 | `/help`、`/status`、`/whoami`、`/faq`、`/doc` |
| 追问与恢复 | 引用消息继续问。`/last` 重发自己的最近答案，`/continue` 继续未完成的会话。`/reset` 或“新问题 …”清上下文 |
| 取消 | `/stop` 停自己的任务。管理员可用 `/stop all` |
| 切换 Agent | 管理员发 `/claude`、`/codex`、`/opencode` 或 `/agent 引擎 模型` |
| 资料沉淀 | 管理员引用回复发 `/pin`，带文件发 `/doc 文件名`，删除用 `/doc 删除 文件名` |
| 调参与统计 | 管理员发 `/reload`、`/stats 7`。本机可运行 `wecom-agent-dock stats -days 7` |

同人同群请求串行，跨人跨群受 `concurrency.max_global` 与 `max_per_group` 限制。`turn_timeout_seconds` 控制单轮时限，`max_warm_sessions: 0` 关闭常驻池，`merge_window_ms: 0` 关闭附件与下一条文本的合并。`sync` 控制工作树同步、会话轮换和临时文件保留。其他字段见[完整模板](../config.example.yaml)。

### 分开源码和运行目录

开发时只在 `wecom-agent-dock` 这个 Git 克隆目录改代码。长期运行时，将通过校验的平台包解压到独立的 `wecom-agent-dock-runtime` 目录。将 `config.yaml` 放在运行目录下，凭据和数据库使用仓库外的固定路径。不要用 `git pull` 直接更新运行程序。

```text
wecom-agent-dock/             Git 克隆，供修改、测试和构建
wecom-agent-dock-runtime/     可执行文件、脚本和私有 config.yaml
~/.wecom-agent-dock/          凭据、数据库、日志和群工作区
```

先在开发目录执行测试和打包，随后停止运行实例、保留私有配置和数据目录、替换平台包中的文件，再执行 `check` 和 `run`。Windows 登录自启任务应指向运行目录中的 `scripts/run.ps1`，避免误用开发目录。若自定义了运行目录，注册和停止任务时使用同一配置路径与任务名。

### 启停和更新

- Windows 前台可运行 `.\scripts\run.ps1`。首次配对完成后，可运行 `.\scripts\install-autostart.ps1 -StartNow` 注册登录启动。已有前台进程时先退出。移除登录任务使用 `.\scripts\install-autostart.ps1 -Uninstall`，停止运行实例使用 `.\scripts\stop.ps1`。自定义任务名或配置路径时保持参数一致。
- macOS 前台运行 `sh scripts/run.sh` 或 `./wecom-agent-dock run`，按 Ctrl+C 停止。脚本也接受一个配置文件路径，建议用绝对路径。授权弹窗要求登录图形桌面。
- 修改普通配置先 `check` 再由管理员 `/reload`。更换机器人凭据、数据目录、系统环境变量、监听端口或程序版本时重启。在 `/status` 或本地状态页确认没有运行或排队任务，备份私有配置、外部凭据与数据目录，停机后再替换程序。不要直接复制运行中单独的 `bot.db`，SQLite 可能仍有 WAL 文件。
- 保留同一 `data_dir` 可继续使用原群配置、管理员绑定和会话索引。一个数据目录只能有一个实例。多台电脑不能共用同一个机器人的长连接。

### 健康检查与排错

默认在运行机器上访问 [healthz](http://127.0.0.1:18900/healthz) 与 [status](http://127.0.0.1:18900/status)。前者检查连接，后者包含版本、在线机器人、调度和热池状态。可修改 `observability.health_addr` 为另一个回环地址或 `off`。日志默认在 `<data_dir>/bot.log`。

| 现象 | 优先检查 |
| --- | --- |
| `check` 失败 | 默认 CLI 是否可执行、变量是否对当前账号可见、凭据文件是否可读、MCP 工具名和本地技能文件是否有效 |
| 自检成功但机器人离线 | 长连接凭据、网络、重复实例和订阅日志。`check` 不验证远端认证 |
| 在线但无回应 | 是否 @ 机器人、群是否 `/init`、名单与提问人身份、模型登录、额度和工作目录 |
| CLI 在终端正常，后台不可用 | 比较任务运行账号和 PATH，改用绝对路径。检查符号链接权限及隔离配置的模型认证 |
| 测试仍看到打码 | 在目标群 `/whoami` 检查职务或后备角色、`group_mode` 和 `raw_roles`。确认上游返回了原文 |
| 扫码窗口没有出现 | 管理员使用私聊纯文本，核对 CLI 身份、待授权请求及图形桌面。无待处理权限时无需扫码 |
| 工具没出现 | 检查引擎能力、`/env`、工具白名单、服务端只读账号和技能排除前缀 |

## 验收清单

1. 在目标系统解压对应包，`version` 与文件名一致，`init-config` 二次执行拒绝覆盖，`check` 成功。
2. 前台启动，`healthz` 返回成功，`status` 显示预期数量在线。再启动同数据目录的第二实例，应拒绝双开。
3. 私聊完成配对。测试群 `/init` 后分别验证普通问答、引用追问、截图、`/stop` 和 `/last`。换一个群和账号，确认看不到其他群的历史。
4. 使用虚构手机号等样本验证管理员、研发、测试、产品四类身份和 `restricted` 群的差异。验证测试成员无法执行 `/off`。不要用真实凭据做回显测试。
5. 按需验证 Claude Code、Codex、OpenCode 的一次问答和续接。对已开启的技能与 MCP 检查实际结果，不能只看进度文字。
6. 若启用通讯录，用 `/auth contact` 检查。遇到真实授权请求时，在 Windows 或 macOS 的运行桌面核对二维码可见、可扫码、关闭后窗口退出。授权完成后手动重试一次。
7. 停机重启，复查管理员、群配置和会话。发布时只从干净的源码包建立仓库，保留 MIT 许可证与第三方声明，并核对组织的代码分享要求。

### 生成可分享的发行文件

在源码根目录完成测试，再执行 Windows 的 `.\scripts\package.ps1` 或 macOS 的 `CGO_ENABLED=0 go run ./scripts`。产物在 `dist/wecom-agent-dock-版本号/`，包括源码 ZIP、Windows ZIP、两个 macOS tar.gz 和 `SHA256SUMS.txt`。重新打包可用 `-OutputDir` 或 `-out` 指定新父目录，避免覆盖一套已验证的文件。

发布器从指定源码目录和公开文件清单创建临时副本，再从副本编译。源码改动后仍需复核差异，尤其是测试样例、注释和配置模板。不要直接上传日常工作区、私有凭据、数据库、群文件、日志或历史审查资料。
