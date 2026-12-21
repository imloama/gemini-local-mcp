# `gemini-local-mcp` 系统设计与实现说明

本文档详细说明 `gemini-local-mcp` 的整体架构、通信协议、网络容错机制、安全隔离策略以及当前版本的实现边界，用于部署前核对与后续架构演进参考。

---

## 1. 整体架构与数据链路

系统采用 **云端中继网关（`cmd/server`）+ 本地执行节点（`cmd/agent`）** 架构。全量依赖均为 Pure Go（零 CGO），支持单二进制交叉编译并直接部署至 Linux/宝塔面板环境。

```text
+------------------+     HTTPS (Streamable HTTP)     +-------------------------------+
|  Remote AI /     | ------------------------------> |  Cloud Relay Server           |
|  MCP Client      |   POST/GET/DELETE /mcp          |  (cmd/server)                 |
| (Cursor/Claude)  |   Auth: mcp_api_key             |                               |
+------------------+                                 |  - chi HTTP Router            |
                                                     |  - Dynamic mcp.Server         |
+------------------+     HTTPS (Admin API & UI)      |  - relay.Hub (WS Pool)        |
|  Web Browser     | ------------------------------> |  - modernc SQLite (WAL)       |
|  (/dashboard/)   |   Auth: admin_api_key           |  - go:embed Dashboard         |
+------------------+                                 +---------------+---------------+
                                                                     ^
                                                                     | WSS (/ws)
                                                                     | Auth: agent_api_key
                                                                     | 反向主动建连（免公网IP）
                                                                     |
                                                     +---------------+---------------+
                                                     |  Local PC Agent               |
                                                     |  (cmd/agent)                  |
                                                     |                               |
                                                     |  - tools.Registry             |
                                                     |  - fs Sandbox (12 tools)      |
                                                     |  - skill Runner (3 tools)     |
                                                     +---------------+---------------+
                                                                     |
                                                                     v
                                                     +-------------------------------+
                                                     |  Local Disk & Allowed Skills  |
                                                     +-------------------------------+
```

### 核心调用流转步骤

1. **反向建连**：内网本地电脑的 `mcp-agent` 主动向云端 `wss://<domain>/ws` 发起 WebSocket 长连接，请求头携带 `Authorization: Bearer <agent_api_key>` 与 `X-Agent-ID`。
2. **动态注册**：握手完成后，`mcp-agent` 立即发送 `type: "register"` 帧，将本地装载的全部 MCP 工具元数据（`name`、`category`、`description`、`input_schema`）上报给云端 `relay.Hub`。
3. **动态挂载**：云端 `relay.Hub` 调用 `mcpServer.AddTool` 动态注册工具，并将每个工具的执行回调统一绑定至 `hub.CallTool`。
4. **远程调用**：远程 AI 客户端携带 `mcp_api_key` 访问 `https://<domain>/mcp`，通过 `tools/list` 获取工具列表，通过 `tools/call` 发起调用。
5. **异步匹配与透传**：云端生成唯一 `RequestID` 并在 `sync.Map` 注册结果通道，封装 `type: "tool_call"` 下发至本地；本地并发执行后携带相同 `RequestID` 回传 `type: "tool_result"`，云端唤醒对应请求并返回结果。
6. **异步埋点**：每次调用的耗时、状态、上下行字节数，以及 Agent 连接生命周期与心跳 RTT，均通过非阻塞内存队列投递给后台 SQLite 协程批量落盘。

---

## 2. 网络稳定性与 WebSocket 生命周期机制

针对家庭宽带波动、NAT 静默超时与个人电脑休眠唤醒场景，系统内置以下容错机制：

* **指数退避自动重连**：`cmd/agent` 外层为常驻守护循环（仅响应 `SIGINT`/`SIGTERM` 退出）。连接断开后默认从 `reconnect_min`（`2s`）起步，每次失败翻倍直至 `reconnect_max`（`30s`）；若某次连接稳定持续超过 1 分钟，下次断线自动重置退避时间为 `2s`。
* **双向 Ping/Pong 心跳探活**：
  * **云端侧**：每 `20s`（`websocket.ping_interval`）向本地发送 Ping，超时 `10s`（`websocket.ping_timeout`）无响应则主动断开会话并记录 `disconnected`。
  * **本地侧**：每 `25s`（`agent.ping_interval`）主动向云端发 Ping，超时 `10s` 触发断线重连，确保电脑休眠唤醒或网络中断后可在 35 秒内快速恢复。
* **僵尸连接自动顶替**：本地电脑快速重启建立新连接时，若云端旧连接尚未超时，`Hub.setSession` 会立即撤销旧会话挂载的工具、关闭旧连接（`StatusGoingAway`）并无缝切换至新会话。
* **大帧与超时保护**：WebSocket 单帧读取上限默认调整为 `16MB`（覆盖 `coder/websocket` 默认的 32KB 限制）；单次 MCP 工具调用默认超时 `30s`（`server.request_timeout`），超时自动释放通道并记为 `timeout`。

---

## 3. 动态 MCP 服务发现机制

云端不硬编码任何业务工具，仅作为动态协议代理运行：

* **上线即注册**：本地 Agent 每次建连（含断线重连）都会发送 `register` 帧。云端先清理旧工具再批量调用 `mcpServer.AddTool`，MCP SDK 会自动向已连接的客户端广播工具变更通知。
* **离线即注销**：当 WebSocket 断开或心跳超时，`Hub.clearSession` 立即调用 `mcpServer.RemoveTools` 下线该节点注册的所有工具。
* **热更新边界**：
  * 本地 `./skills/` 目录中增删改 Skill 文件夹或脚本，**无需重启 Agent**，`skill_list` / `skill_read` 每次调用实时扫描磁盘。
  * 修改 `configs/agent.yaml`（如调整 `allowed_dirs`、`allow_delete`、`skills.allow_exec`），**需要重启本地 Agent**。

---

## 4. 接口路由、MCP 协议与内置工具清单

### 4.1 服务端 HTTP 路由与鉴权矩阵

受保护接口均同时支持 `Authorization: Bearer <KEY>` 与 `X-API-Key: <KEY>`，内部使用 `crypto/subtle.ConstantTimeCompare` 防止时序攻击：

| 路径 | HTTP 方法 | 所需凭证 | 说明 |
| :--- | :--- | :--- | :--- |
| `/` | `GET` | 无 | 302 重定向至 `/dashboard/` |
| `/dashboard/*` | `GET` | 静态壳无鉴权（数据需 `admin_api_key`） | `go:embed` 内嵌单页暗黑监控面板，零外部 CDN 依赖 |
| `/healthz` | `GET` | 无 | 存活探针，固定返回 `{"status":"ok"}` |
| `/ws` | `GET` (WS 升级) | `agent_api_key` | 本地 Agent 接入端点（需附带 `X-Agent-ID` 请求头） |
| `/mcp` | `POST` / `GET` / `DELETE` | `mcp_api_key` | 对外标准 MCP（Streamable HTTP）端点 |
| `/api/v1/status` | `GET` | `admin_api_key` | 实时连接快照、RTT、累计字节与当前动态注册工具清单 |
| `/api/v1/stats/overview` | `GET` | `admin_api_key` | 指定时段（`1h`/`24h`/`7d`/`30d`）KPI 总览与实时状态 |
| `/api/v1/stats/timeseries` | `GET` | `admin_api_key` | 按时间分桶的调用量、异常数、上下行流量趋势 |
| `/api/v1/stats/tools` | `GET` | `admin_api_key` | 各 MCP 工具调用频次、异常数、平均耗时与总流量排行 |
| `/api/v1/stats/invocations` | `GET` | `admin_api_key` | 最近调用审计记录（支持 `limit`、`tool`、`status` 筛选） |
| `/api/v1/stats/agents` | `GET` | `admin_api_key` | Agent 连接事件与历史心跳 RTT 曲线数据 |

### 4.2 `/mcp` 端口支持的协议方法

服务端挂载官方 `mcp.NewStreamableHTTPHandler`，遵循 MCP Streamable HTTP 规范：

* **HTTP 层**：
  * `POST /mcp`：接收 JSON-RPC 2.0 请求与通知，按需返回标准 JSON 或 SSE 流式响应。
  * `GET /mcp`：建立服务端向客户端的单向 SSE 长连接，用于接收 `notifications/tools/list_changed` 等异步通知。
  * `DELETE /mcp`：由客户端主动终止当前 `Mcp-Session-Id` 会话。
* **MCP JSON-RPC 层**：
  * 会话与探活：`initialize`、`notifications/initialized`、`ping`。
  * 工具能力：`tools/list`、`tools/call`。

### 4.3 本地 Agent 默认暴露的 15 项 MCP 工具

| 分类 | 工具名 | 核心能力与安全约束 |
| :--- | :--- | :--- |
| **文件系统（12 项）** | `fs_read_file` | 读取文本文件，支持 `head`/`tail` 行数截断；受 `max_file_bytes`（默认 5MB）限制 |
| | `fs_read_multiple_files` | 批量读取多个文件，单文件失败不中断其余文件读取 |
| | `fs_get_file_info` | 返回大小、权限、修改时间、类型及普通文件的 SHA256 |
| | `fs_write_file` | 创建或完整覆写文件，自动创建缺失父目录 |
| | `fs_edit_file` | 精确片段替换（要求唯一匹配防误改），支持 `dry_run` 仅预览变更 |
| | `fs_create_directory` | 递归创建目录（`mkdir -p`） |
| | `fs_move_file` | 沙箱内移动或重命名文件/目录 |
| | `fs_delete_file` | 删除文件或目录；**默认禁用**（需 `fs.allow_delete: true`），严禁删除沙箱根目录 |
| | `fs_list_directory` | 列出单层目录内容 |
| | `fs_directory_tree` | 递归 JSON 目录树（默认深度 4、上限 10），自动跳过 `.git`、`node_modules` 等忽略目录 |
| | `fs_search_files` | 文件名通配符/子串匹配 + 内容正则搜索（类 `grep`，默认上限 50 条） |
| | `fs_list_allowed_directories` | 返回当前放行的目录白名单及删除开关状态 |
| **Skill（3 项）** | `skill_list` | 扫描 `skills.dir` 解析各 `SKILL.md` Frontmatter、附属文件与脚本清单 |
| | `skill_read` | 读取指定 Skill 的 `SKILL.md` 或目录内附属文件（防越权） |
| | `skill_exec` | 执行 `skills/<name>/scripts/` 下脚本；**默认禁用**，需全局与单技能双开关同时开启 |

---

## 5. 安全隔离与可观测性设计

### 5.1 权限与沙箱安全
* **三角色密钥强校验**：`mcp_api_key`、`agent_api_key`、`admin_api_key` 严格隔离；启动时校验长度不少于 16 位且不得以 `CHANGE_ME` 开头，支持 `MCP_RELAY_*` / `MCP_AGENT_*` 环境变量覆盖。
* **防路径穿越与软链接逃逸**：`Sandbox.Resolve` 对已存在路径直接 `filepath.EvalSymlinks` 还原真实路径，对尚未创建的新文件逐级向上定位最近存在的父目录并还原软链接，阻断 `../` 与符号链接逃逸。
* **Skill 执行五重护栏**：
  1. 需同时开启 `agent.yaml` 的 `skills.allow_exec: true` 与对应 `SKILL.md` 的 `allow_exec: true`；
  2. 脚本路径严格锁定在 `skills/<name>/scripts/` 目录内；
  3. 禁止任意 Shell 拼接，按扩展名（`.sh`/`.py`/`.js`/`.ps1`/`.go`）匹配 `allowed_interpreters` 白名单并以 `exec.CommandContext` 参数数组调用；
  4. 强制超时控制（默认 30 秒，请求自定义超时不可超过配置上限）；
  5. `stdout` 与 `stderr` 各自受 `limitedBuffer` 限制（默认 1MB），超出自动截断并标记 `truncated: true`。

### 5.2 日志与异步统计
* **滚动日志**：两端均使用 `log/slog` + `lumberjack.v2`，支持按单文件体积切割、保留份数/天数限制与旧日志自动 gzip 压缩。
* **SQLite 异步统计**：云端使用 `modernc.org/sqlite` 开启 WAL 模式（`busy_timeout=5000`），通过带缓冲队列（调用队列 2048、指标队列 1024）每 `2s` 批量事务落盘，每 6 小时自动清理超出 `retention_days`（默认 90 天）的历史记录。

---

## 6. 实现边界与已知限制

以下为当前版本明确划定的边界，部署与使用时请确认符合预期：

| 边界项 | 当前实现行为 | 影响说明与后续演进方向 |
| :--- | :--- | :--- |
| **1. 单 Agent 在线槽位** | `Hub` 仅维护单个活跃 `session`，新 Agent 连入会顶替旧连接 | 适合“单台主用电脑”场景；多台电脑同时在线需升级为按 `agent_id` 路由的多会话池 |
| **2. 断线无宽限期** | Agent 断开瞬间立即调用 `RemoveTools` 注销工具 | 几秒级网络闪断期间，AI 客户端看到的工具列表会短暂清空再恢复；后续可增加 15–30s 下线宽限期 |
| **3. 断线不自动重试在途调用** | 执行中的工具若遇 WS 断开，等待至超时返回错误 | 刻意避免对 `fs_write_file` / `skill_exec` 等非幂等操作重复执行产生副作用 |
| **4. 仅支持 Streamable HTTP** | 仅暴露 `/mcp`，未挂载早期规范的 `/sse` + `/messages` 双端点 | 主流新版客户端均已支持；若需兼容旧版仅支持 SSE 的客户端，需额外补挂 SSE Handler |
| **5. 仅代理 MCP Tools 原语** | 支持 `tools/list` 与 `tools/call`，暂未实现 `resources` 与 `prompts` | 文件与技能操作均已封装为工具，覆盖绝大多数 Agent 调用场景 |
| **6. 文本文件与体积上限** | `fs_read_file` 按文本返回，单文件上限 5MB，WS 单帧上限 16MB | 不适合读写超大日志或图片/压缩包等二进制文件 |
| **7. Skill 仅限非交互式脚本** | `skill_exec` 仅支持 `args` / `stdin` 一次性传参，不支持交互式 TTY | 遇到等待终端输入密码或 `y/n` 确认的脚本会阻塞直至超时被强杀 |
| **8. 未开启 CORS 跨域头** | `/mcp` 与 `/api/v1/*` 未挂载 CORS 中间件 | 桌面端/服务端 MCP 客户端及同源访问 `/dashboard/` 正常；第三方网页跨域直连需补充 CORS 白名单 |
| **9. 监控页采用定时轮询** | `/dashboard/` 默认每 10 秒轮询 `/api/v1/stats/*`（可调 30s 或关闭） | 个人低频监控开销极低；密钥仅存 `sessionStorage`，关闭标签页需重新认证 |