# Doubao Work · CLIProxyAPI 原生插件

这是一个独立维护的开源插件，目前为候选版本，不是豆包官方产品。目标宿主是 CPA v8.1.11 的 Linux amd64 构建。插件 ID 和 Provider 都是 `doubaowork`。宿主负责认证、路由、客户端权限、HTTP 传输和协议转换；没有独立服务、浏览器自动化或服务端工具执行器。

**与 `omc-doubaowork-oauth` 互斥。** 两者提供同一渠道，不能在一个进程里同时加载。不要把发行包直接解压到生产扫描目录。测试通过只说明列明的场景，不代表已经切换生产。

## 原生工具通道（0.3.0-rc.3，`native_tools`）

在配置中显式开启 `native_tools: true` 后，插件通过纯 HTTPS 原生协议（`runtime_type=2`、`agents_md` 与 `localConnectors[].mcpToolsList`）对接 DSH 等 Agent 客户端，无需运行独立 MCP 进程或桌面客户端：

- **三协议兼容**：支持 `/v1/responses`、`/v1/chat/completions` 与 `/v1/messages`，兼容 `store:false`、无自定义会话 Header、`system`/`developer` 指令及标准 JSON Schema 工具。
- **跨请求持久双流**：依赖 CPA v8.1.11 `host.http.do_stream` 在“吐出 `tool_call` → 客户端执行 → 回传 `tool_result`”期间保持上游 `/chat/completion` 与 `/alice/office/tool_local/chunk_stream` 不断连，并支持 `FETCH_STREAM` 异步续流。
- **会话自动清理**：默认 `auto_delete_conversations: true`，每轮对话结束（或异常中断/超时关闭）后自动调用 `/im/conversation/batch_del_user_conv`（`Content-Type: application/json; encoding=utf-8`）清理本次新建的单个会话（显式传 `store:true` 时保留）。
- **边界防护**：自动发现或创建占位连接器（默认 `CPA Tool Bridge`），自动拒绝豆包自带的 `Bash`/`Read` 等非声明工具与高风险系统命令。

## 给其他客户端调用（0.2.0-rc.4）

**状态：rc.4 是纯聊天候选。跨重启续聊仅通过合成上游验证，未以真实账号验收。** Work 是云端工作会话，不是通用模型 API。首轮 `store:true` 表示同意创建可能在侧栏显示的会话；不要全局注入该字段。保留原账号、模型和思考档位，不模拟工具、不删会话。DSH 默认 Agent 不适用，不能靠丢弃指令、工具或覆盖 `store:false` 来接入。

### 1. 隔离启动 Work（不改现有 CPA）

以下命令在已校验并解压的 Linux 候选包中执行。先用测试宿主做下文离线验收。只有获准联网、使用账号且服务条款允许的情况下再启动真实配置。宿主、登录凭据和密钥均不在包内。

```sh
umask 077
CPA=/absolute/path/to/cli-proxy-api
D="$HOME/cpa-work-private"  # 必须是全新目录
python3 -I scripts/relay_config.py "$D" 2
install -m 600 doubaowork.so "$D/plugins/doubaowork.so"
# 只在获授权的原主机上，放入一份已授权的 Work 账号副本到 $D/auths，权限 0600；不挂载生产目录。
# 也可以启动后由管理员在本机插件面板单独授权。不要在其他人的设备登录。
(cd "$D" && "$CPA" --config "$D/config.yaml" --local-model --no-browser)
```

另开终端，在同一个解压目录执行：

```sh
D="$HOME/cpa-work-private"
python3 -I scripts/client.py "$D/client-1.key"    # 只查 /v1/models，不发生成请求
# 明确同意扣额度和创建可能可见的会话后才执行；每行一次，不重试，空行退出：
python3 -I scripts/client.py "$D/client-1.key" --create-work-chat doubao-auto
```

使用实际返回的模型 ID。若目录为空，检查插件加载、账号权限和授权状态，不能用测试模型代替。配置生成器只创建文件，不启动进程或读取已有凭据。默认仅 `127.0.0.1:18317`，关闭服务发现、请求日志中间件和生成重试。Work 启用会话亲和，禁止已绑定会话自动切号。生成的 `admin.key` 仅供本机管理员使用。不要把管理密钥、上游密钥、配置、状态、账号或日志给客户端。

**分发方式**：每个调用方只发一把不同的 `client-N.key`，不要共享同一密钥。默认两把都能用本实例全部模型和同一上游额度，独立密钥不等于独立账单或账号隔离。不信任的用户不要共享 Work 账号：上游可能有账号级记忆、文件或已授权的云工具。跨机只通过受控 TLS 入口，放行 `GET /v1/models` 和必要的推理 POST 路径；拒绝其他路径，尤其 `/v0/*`。禁用日志正文、缓冲与自动重试，保留 `X-Session-Id`。限流、预算和模型权限由宿主或入口控制。撤销时从 CPA 的 `access.api-keys` 删除对应密钥并验证失效，仅删除客户端文件无效。

### 2. Work 请求合同

客户端 Base URL 为 `http://127.0.0.1:18317/v1`。用 OpenAI Chat Completions，关闭 SDK 自动重试。每个新聊天生成一个不同的随机 ID；同一聊天每轮使用相同密钥、模型和 ID。示例（占位符不可直接用）：

```http
POST /v1/chat/completions HTTP/1.1
Authorization: Bearer <独立客户端密钥>
X-Session-Id: <本次聊天的随机 UUID>
Content-Type: application/json

{"model":"doubao-auto","store":true,"stream":false,"messages":[{"role":"user","content":"我选蓝色。"}]}
```

续轮把真实上一轮的回答和新问题追加到原数组，`store` 可以省略。`stream:true` 为 SSE。插件不读取或删除其他聊天，不连接本机，不把历史、工具或系统指令编进用户原文。向 Work `/chat/completion` 仅发送新问题，通过已确认的上游会话、分段和助手消息位置续聊。客户端不能指定豆包会话 ID。

| 条件 | 行为 |
|---|---|
| 首轮只有一条 user，显式 `store:true`，有会话标识和 CPA 调用身份 | 建立一条普通 Work 会话，**可能显示在侧栏** |
| `store:false`、首轮没同意、缺标识、系统指令、启用工具、图像、结构化输出或不支持的采样参数 | 400，不发聊天；明确 `tool_choice:"none"` 时不转发工具目录 |
| 只读 | 403，不生成 |
| 错历史、截短、重复首轮、跨身份续聊、并发冲突或上一轮结果不明确 | 409，不重建、不分叉 |
| 目录容量用尽、上游限流 | 429，停止请求 |
| 错 ACK、无有效助手位置、设备命令、工具调用、只有 `MsgFinish` 摘要或断流 | 报错；流已开始时不能改 HTTP 状态，不将部分文本当成功，不能盲重试 |

#### CPA 重启后继续同一条聊天

新建的隔离 Work 配置显式开启 `persist_conversations: true`。旧配置默认关闭：只在内存留摘要和游标，空闲 30 分钟失效，不能恢复旧进程中的聊天。切换存储模式时不要重用之前的会话标识。

1. 客户端必须保留会话标识、相同的独立客户端密钥和完整的交替文本。CPA 重启后仍向同一路径发续轮，而不是重发首轮。示例 `client.py` 只在进程内保存历史；每次重新启动它都是新聊天，不是续聊客户端。
2. 继续使用同一份 CPA 配置、账号、凭证和私有状态目录。调用方与会话标识定位一条绑定；账号、登录会话、机器人、模型、模式及历史均须匹配。重新登录、经插件禁用或重新导入账号会使旧绑定失效。更换登录 Cookie、压缩上下文、编辑历史或更换调用身份也可能中止续聊。插件无法感知宿主外部移除后原样放回的同一份凭证。
3. 每次成功完成后重新计时，**空闲满 7 天停止续接**。到期后不删除 Work 侧栏记录。可写实例在下一次绑定或每分钟巡检时清除过期游标、绑定和历史摘要；停机或只读期间不做磁盘清理。仅保留已用的调用方与会话组合哈希，防止旧首轮再次创建。最多 2048 条活跃或未确认映射，每个状态库累计最多 65536 个标识，达到任一限制时拒绝新建，不挤掉别的会话。
4. 每次生成先落盘标记未确认，清除可用的上一轮游标。校验 ACK、助手位置和结束事件后，普通回复在返回宿主前提交，流式回复在宿主接收末帧后提交。无法保证终端实际收到，也不保证上游留存。中断、写盘失败、历史不符或结果不明时不要自动重试、切号或改发新首轮；遇到 409 先核实状态。只有用户明确要另开聊天时才使用新标识。

**存储与恢复边界。** 开启前须准备服务用户拥有的 0700 专用绝对路径 `state_dir`，使用支持排他文件锁和原子重命名的本机文件系统。同一目录只允许一个可写实例。首次启用时插件在其下创建空标记 `work-sessions.initialized` 和 0700 子目录 `work-sessions`；子目录中的 `vault.key` 和 `sessions.enc` 分别保存 AES-256-GCM 密钥和认证密文，权限均为 0600。会话库不存正文、思考过程、原始客户端标识或凭据，不写入管理快照或签到记录。

目录路径参与认证；标记、子目录或密钥缺失，权限异常或密文损坏时拒绝加载或停止生成，不自动降级。不要移动、清空、共享、回滚旧副本或将整个目录放进普通备份。能读取密钥和密文的本机用户仍能解密；整个 `state_dir` 丢失或被回滚后，插件无法可靠识别旧标识，不能靠它恢复历史或去重。

rc.2 的隔离诊断收到了上游正文，但在 `SSE_REPLY_END` 阶段报错。rc.3 仅在确认 `ReplyFinish` 后忽略不改变内容或游标的已知结束通知；不把 `MsgFinish`、`AnswerFinish` 或摘要当作完整回复。合成测试覆盖重复及迟到的通知，真实事件的具体顺序未记录。

### 3. 可选：独立的豆包模型 API，非 Work 权益

若需要由客户端全量提供上下文、系统消息和原生函数调用，可单独使用 CPA 已有的 `openai-compatibility`。这条路由使用[方舟模型 API](https://www.volcengine.com/docs/82379/1298454?lang=zh)，需要另行开通、授权和计费，**不会自动启用，也不是 Work 失败回退**。不会在 Work 侧栏创建聊天，不代表方舟不留存请求。不要拿 Work 凭据调用。选用支持相应功能的已开通豆包模型 ID 或接入点 ID。

```sh
umask 077
A="$HOME/cpa-ark-private"
python3 -I scripts/relay_config.py "$A" 2 --ark-model "$MODEL_ID"  # 交互隐藏输入 Ark 密钥，或从 ARK_API_KEY 读取
unset ARK_API_KEY
(cd "$A" && "$CPA" --config "$A/config.yaml" --local-model --no-browser)
# 另一个终端，在解压目录内，获准计费后才调用：
python3 -I scripts/client.py "$HOME/cpa-ark-private/client-1.key" --ark-chat
```

两种独立示例默认占用同一回环端口，择一启动。已有 CPA 也可只合并 `api-keys.openai-compatibility` 的新条目，避免覆盖其他配置；必须单独限制哪些密钥能用新增的付费模型。对外模型名 `ark-doubao-seed`，上游固定 `https://ark.cn-beijing.volces.com/api/v3/chat/completions`。独立配置不加载 Work 插件。

| 客户端 | 入口 | 鉴权 |
|---|---|---|
| OpenAI Chat | `/v1/chat/completions` | `Authorization: Bearer ...` |
| OpenAI Responses | `/v1/responses` | 同上，传完整 `input`，不依赖 `previous_response_id` |
| Claude Messages | `/v1/messages` | `x-api-key: ...` 和 `anthropic-version: 2023-06-01` |

CPA 将以上协议转成 Chat。流结束分别检查 `[DONE]`、`response.completed` 和 `message_stop`。工具由客户端校验、授权和执行；下一轮带回原调用和匹配的 `tool_call_id`、`call_id` 或 `tool_use_id`。本地验证覆盖转换，不保证所有模型、参数或工具都可用，也不代表所有 SDK 特性都能无损转换。

## 构建与离线验证

使用原生 Linux amd64、Go 1.27.1、CGO、GCC、binutils、Node 22+、Python 3.11+ 和 OpenSSL 3。源码和依赖来源见 `NOTICE.md`、`go.mod` 和 `go.sum`。无需 npm 运行时依赖。用干净工作树执行：

```sh
export CGO_ENABLED=1
go mod verify
go vet ./...
go test -race -shuffle=on ./...
node tests/panel.mjs
python3 scripts/package.py
```

脚本再次执行检查，构建 C 共享库并验证 ABI，按白名单输出私有包 `dist/<commit前12位>/doubaowork_<版本>_linux_amd64.zip`，同目录包含 `.zip.sha256` 和离线目录记录 `catalog.json`。版本唯一来源为 `doubaowork/assets/omc.json`。包内有库、资源、说明、来源、许可证及 `SHA256SUMS`。不上传商店或公开 Release。

### 版本与 Tag

- Tag 名必须是 `v<omc.json plugin_version>`，例如 `v0.3.0-rc.3`。Tag 当前版本只指向 **递增 `plugin_version` 的提交**，后续修复或文档提交沿用同一版本，不重复打 Tag。
- 每个版本创建 annotated tag：`git tag -a v<版本> <commit> -m "doubaowork <版本>"`。Tag 只放在 `main` 的已发布版本提交上；历史实验分支不补 Tag。
- 发布顺序：先在 `doubaowork/assets/omc.json` 更新 `plugin_version`，验证并打包，再创建 Tag，最后推送 `git push github main` 与 `git push github v<版本>`；同步 `origin`（`cpa` 服务器仓库）后，用 `git ls-remote --tags github` 和 `origin` 核对 tag 指向。
- Tag 仅作版本索引，不附公开二进制或公开 GitHub Release；制品哈希以 `catalog.json` 与包的 `SHA256SUMS` 为准。

当前 `main` 的版本 Tag：

| Tag | 提交 | 说明 |
|---|---|---|
| `v0.3.0-rc.3` | `255003d` | 原生工具、自动清理及 IM 删除修复；当前线上版本 |
| `v0.3.0-rc.2` | `a15c9e7` | native_tools 会话自动清理 |
| `v0.3.0-rc.1` | `300bc31` | 纯 HTTPS 原生工具通道与 agents_md |
| `v0.2.0-rc.4` | `6cba30f` | 原生 Work 聊天与加密续聊 |
| `v0.1.0-rc.2` | `91176c2` | 清理会话并整合账号面板 |
| `v0.1.0-rc.1` | `2c4618d` | 拒绝不完整响应与历史 |

`0.1.0-dev.1` 是开发快照，不作为发布 Tag；`0.1.0-rc.3` 至 `0.1.0-rc.5` 只存在于历史实验分支，不在 `main` 发布线上，不补 Tag。

```sh
# 先到上面的 dist 目录校验外层，再在全新的私有目录解压，校验每一个条目
sha256sum -c *.zip.sha256
umask 077
work=$(mktemp -d)
unzip -q ./*.zip -d "$work"
(cd "$work" && sha256sum -c SHA256SUMS)
# 在非生产目录运行；变量均为绝对路径，指向已审计的可执行文件/动态库
python3 -I "$work/tests/host.py" "$CPA" "$work/doubaowork.so"
# 另选：完整升级/回退套件，需另外两个插件：
python3 tests/host.py "$CPA" "$work/doubaowork.so" "$KEY_MODEL_ACCESS" "$OMC"
```

双参数实验用临时密钥、合成凭证和不转发请求的本地 HTTPS 测试端，分别验证 Work 文本与可选模型路由，使用宿主真实 HTTP 入口。四参数套件另查旧插件、权限、重载、只读、回退和模拟签到。Linux 需 `/proc`；证书仅传给测试子进程，不改系统信任。严禁传入真实凭据或生产配置。macOS 默认信任库不同，此次本地联测使用仅在测试宿主进程内加载临时根的 CPA 构建，未修改转发逻辑。

双参数测试还会对独立临时宿主做两次正常重启，分别在普通、流式回复后检查续接；另在模拟上游收到请求但尚未回复时强制结束该测试子进程，确认重启后拒绝重发。仅本地 macOS 源码实验可另运行 `python3 -I tests/dsh_resume.py`：要求相邻的已固定摘要的 `relay-build/cpa-fixture`、匹配的 DSH SDK 和 Desktop 运行时环境。它用合成消息、独立临时目录与回环地址，不载入用户配置，不启动 GUI，不安装 DSH 插件；不是用户聊天入口。

## 接入

先在隔离宿主中仅加载 `doubaowork.so`。将下列字段合并到**已有**配置中，不要替换其他插件或共用其他实例的状态目录：

```yaml
plugins:
  enabled: true
  configs:
    doubaowork:
      enabled: true
      max_concurrency: 1
      max_prompt_kib: 224
      state_dir: /var/lib/cpa/doubaowork
      persist_conversations: true  # 仅在明确启用本地加密续接时添加，默认 false
      native_tools: false          # 开启纯 HTTPS 原生工具通道（0.3.0-rc.3）
      auto_delete_conversations: true
      bridge_connector_name: CPA Tool Bridge
      bridge_connector_id: ""
      tool_turn_timeout_sec: 180
      read_only: false
      exclude_models: []
```

- `state_dir` 须为专用绝对路径，服务用户拥有，权限 0700，不放在 auths、plugins 或源码树，默认是工作目录下的 `.doubaowork-state`。保存面板偏好、凭证别名、思考强度、额度暂停和签到记录，账号按哈希索引。损坏或权限不正确时拒绝加载，不能通过清空状态来重试领奖。
- `read_only: true` 禁止推理、扫码、导入、禁用、刷新凭证、自动任务、签到和设置写入，仍允许目录与额度查询。它不代替客户端鉴权。宿主可规范化认证元数据；隔离验证一律只用副本。
- `max_concurrency` 为单账号聊天上限（1–10，默认 1）。`exclude_models` 可按 ID 或上游键排除。`public_base_url` 可配置可信反向代理前缀，默认同源相对路径。`client_version` 默认 `2.38.4`。
- 在 CPA 插件菜单打开 **Doubao Work**，或访问同源 `/v0/resource/plugins/doubaowork/panel`。只通过受信 HTTPS 或私有回环访问；密钥手工输入，页面内存持有，断开或重载即丢弃。页面本身公开，不含账号；所有业务路由走 `/v0/management/plugins/doubaowork/` 的宿主鉴权。扫码页另行鉴权。不要在 URL、日志、截图或工单中传递密钥、二维码或 Cookie。
- 连接成功后先显示快照，再自动分批刷新可用账号的额度和签到活动，不触发领取。「同步面板」仅读快照。「刷新额度」和「全部签到」针对所有符合条件的账号，不受筛选影响。总余额只汇总筛选范围内启用账号的有效余额，不叠加订阅、活动、企业窗口或次数卡。仅在月度用量和总额齐全、多个启用账号的订阅周期起止一致时显示合计进度，否则分账号查看。
- 点账号名旁的铅笔重命名，留空恢复默认。别名最多 32 个字，可用于搜索，只改变插件中的显示名，不改凭证文件名、登录身份或禁用状态。
- 从账号卡片切换模型目录。点击模型 ID 展开上游键和可选档位，勾选「完整参数」展开全部。拖动手柄、聚焦后按 ↑ / ↓ 或点击展开行内的移动按钮排序。隐藏和排序对所有账号生效。
- 在「思考强度」列设置当前账号、当前模型的默认值，选择模型原有默认档位或在展开行点「跟随模型」即可恢复。请求显式指定的档位优先：Chat Completions 用 `{"reasoning_effort":"high"}`，Responses 用 `{"reasoning":{"effort":"high"}}`。可选值来自该账号的模型目录。目录变动后，不再支持的偏好不生效，显式请求不支持的档位会报错。
- 账号复用 OMC 格式 `type=doubaowork`。首次解析保留文件名、禁用状态、前缀和代理。重复导入跳过，不会解除禁用；仅接受本渠道 JSON（1–40 条、请求总长 ≤2 MiB），新记录只带受管字段与禁用位，不采纳导入文件指定的代理或路由。写入归宿主，批量导入不是跨文件事务，异常时先刷新核对。重新扫码合并同 UID 记录。
- 目录只接受该账号工作模式的上游返回，不植入测试模型。正常缓存 5 分钟；短时传输失败可保留同账号旧数据最多 24 小时，拒绝授权、冲突及空目录不做回落。面板可隐藏、排序、恢复。执行限制即时应用；宿主公开目录在下次重新注册后更新，最终顺序还受 CPA 的别名、权限和 model-registry 控制。不要单凭 `doubao` 前缀判断归属。
- 额度按订阅、活动及企业窗口展示，未返回的值不是零。不确定状态不自动解禁。确认余额耗尽后暂停，手动查询确认恢复只解开自身暂停。登录失效或人工验证需在官方渠道处理，再授权；限流时停止请求。上游不提供准确计数时返回估算 token 用量，不代表账单。
- 签到前查询当前活动，只识别被选中的签到按钮或完成回执，不根据文字或赠送余额推断。无活动可点「检查活动」；旧版当日无活动记录不再阻止手动确认，也不会自动补签。自动签到默认关闭，计划使用上海时间。到点后若未发现活动，后台复查间隔至少 30 分钟，缺少客户端标识或账号不可用时跳过。先持久化意图再提交；结果不明确时只查额度，显示未验证。已完成、发奖失败或结果不明时当日不重发。只应在用户明确同意且服务允许时启用。

## 协议边界

- 工作请求保留模型、思考档位、`agent_mode=1`、`runtime_type=1`。仅创建普通会话时设置 Office 的 `conversation_mode=2`，续聊不发送这个字段。不绑定本地电脑或共享目录。
- `max_prompt_kib` 限制规范化输入的 UTF-8 字节数，默认 224 KiB，可设 1–2048。超限返回 `context_length_exceeded`，不裁掉历史。调大此值不会扩大模型窗口。`max_tokens` / `max_completion_tokens` 作为请求字段发送，不保证上游严格执行。不要把它们当作费用上限。
- 普通文本中的标签或 JSON 不会转换成调用。流缺少结束信号会报错，不补 `[DONE]`。插件不重发生成请求；CPA 自身的重试配置须另行管理。
- Work 不声明图像能力，也不会在拒绝请求前下载或上传附件。真实登录、生成、奖励与多账号上游行为须分别验收，不能从合成数据推断上线可用。

## 私有切换和回退

1. 完成离线验证并比对交付库哈希。真机验收仅限原主机私有临时目录，复制一份 0600 的本渠道记录，不挂载生产目录；新建临时密钥、日志及状态。禁用后台刷新和所有自动重试，先查目录、额度，再按审批的生成上限测试，出现重登录、人工验证、服务限制或异常扣费即停。绝不自动领真实奖励。退出清理副本，不能写回生产。
2. 使用相同客户端重采 `(id,owned_by)`、顺序及权限，另查受限身份。核实无配置/制品漂移、没有在途请求且维护窗口获准。整机 CPA 重启会短暂中断其他渠道。将旧库、配置、本渠道凭证保存在扫描范围外的私有目录并校验哈希。
3. 停止 CPA，移出旧库及其配置块，仅放入已验收的新库和上文单渠道配置，保留并发 1。确认只有一个实现，启动后复核监听、旧账号、模型、权限、排序和其他插件。仅在还有明确预算且已关闭重试时做一次极小复核。未通过则回退，不能发布为稳定版。
4. 回退时先停候选，移出新库，原位恢复已校验的旧库和原配置，确认权限和哈希后重启。只有能证明本渠道凭证被破坏、并排除其他合法更新时才定向恢复；禁止还原整个认证目录。重新确认 OMC 版本、服务与原授权基线。不要删除签到记录。
