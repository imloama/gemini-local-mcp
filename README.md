# gemini-local-mcp

基于 **云端中继（Relay）+ 本地 Agent** 架构的 Pure Go 远程 MCP 网关。通过 WebSocket 长连接将内网个人电脑的本地文件系统和 Skill 能力安全地挂载到公网域名对外提供标准 **MCP (Streamable HTTP)** 服务，内置滚动日志、SQLite 异步调用统计与零外部 CDN 依赖的嵌入式 Web 监控面板。

## 核心特性

- **零 CGO 纯 Go 单二进制**：采用 `modelcontextprotocol/go-sdk`、`coder/websocket`、`chi/v5`、`viper`、`lumberjack.v2` 与 `modernc.org/sqlite`，可直接 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build` 部署到宝塔面板。
- **三角色 API Key 强隔离**：`mcp_api_key`（AI 客户端）、`agent_api_key`（本地电脑接入）、`admin_api_key`（监控面板与统计 API）相互独立，使用恒定时间比对防时序攻击，启动时强制校验密钥强度。
- **本地动态工具注册**：云端作为无状态协议网关，本地 Agent 建连后自动上报全部工具 JSON Schema 并动态挂载到 `mcp.Server`，离线自动注销。
- **全量 12 项文件系统 MCP 能力**：支持多目录白名单与 `EvalSymlinks` 软链接防逃逸，涵盖读取、批量读取、元信息(SHA256)、写入、精确编辑(`dry_run`)、建目录、移动、受控删除、列目录、递归目录树、文件名/内容正则检索。
- **Skill 管理与安全执行**：支持 `skill_list`、`skill_read`、`skill_exec`；执行脚本需同时开启全局 `skills.allow_exec` 与 `SKILL.md` 的 `allow_exec: true`，仅限 `scripts/` 子目录、解释器白名单、超时与 1MB 输出熔断，禁止任意 Shell 拼接。
- **嵌入式 Web 监控面板 (`/dashboard/`)**：通过 `go:embed` 内嵌单页暗黑仪表盘，纯 Canvas 高清图表可视化展示 Agent 状态、心跳 RTT、调用趋势、上下行流量、工具排行与最近审计日志。

## 快速开始

### 1. 拉取依赖与运行测试

```bash
go mod tidy
go test ./...
```

### 2. 准备配置文件

```bash
cp configs/server.yaml.example configs/server.yaml
cp configs/agent.yaml.example configs/agent.yaml
```

使用 `openssl rand -hex 32` 生成 3 组随机密钥并填入 `configs/server.yaml`，并将 `agent_api_key` 与域名同步填入 `configs/agent.yaml`（注意 `.gitignore` 已忽略真实 YAML，切勿提交到仓库）。

### 3. 编译与运行

```bash
# 编译云端 Linux 二进制（用于宝塔面板部署）
make build-server-linux

# 编译本地 Agent
make build-agent

# 本地联调启动
./bin/mcp-server -config ./configs/server.yaml
./bin/mcp-agent  -config ./configs/agent.yaml
```

## 宝塔面板 Nginx 反向代理配置

在宝塔面板创建 Go 项目（启动命令 `./mcp-server-linux-amd64 -config ./configs/server.yaml`，端口 `8080`）并开启 HTTPS 后，在站点配置文件的 `location /` 中补充以下配置（同时支持 `/mcp` 流式与 `/ws` 协议升级）：

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Real-IP $remote_addr;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;

    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";

    proxy_buffering off;
    proxy_cache off;
    chunked_transfer_encoding on;
    proxy_read_timeout 86400s;
    proxy_send_timeout 86400s;
}
```

## MCP 客户端接入配置

```json
{
  "mcpServers": {
    "gemini-local-mcp": {
      "url": "https://mcp.yourdomain.com/mcp",
      "headers": {
        "Authorization": "Bearer YOUR_MCP_API_KEY"
      }
    }
  }
}
```

## Web 监控面板访问

部署完成后直接浏览器打开 `https://mcp.yourdomain.com/dashboard/`，在弹窗中输入 `configs/server.yaml` 中的 `auth.admin_api_key` 即可查看实时连接状态、流量趋势、工具排行、心跳 RTT 曲线与调用审计日志。
