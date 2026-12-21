package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/imloama/gemini-local-mcp/internal/config"
	"github.com/imloama/gemini-local-mcp/internal/logger"
	"github.com/imloama/gemini-local-mcp/internal/protocol"
	"github.com/imloama/gemini-local-mcp/internal/tools"
	"github.com/imloama/gemini-local-mcp/internal/tools/fs"
	"github.com/imloama/gemini-local-mcp/internal/tools/skill"
)

func runSession(parentCtx context.Context, cfg *config.AgentConfig, reg *tools.Registry, log *slog.Logger) error {
	dialCtx, dialCancel := context.WithTimeout(parentCtx, 15*time.Second)
	defer dialCancel()

	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+cfg.Server.APIKey)
	headers.Set("X-Agent-ID", cfg.Agent.ID)

	conn, _, err := websocket.Dial(dialCtx, cfg.Server.WSURL, &websocket.DialOptions{
		HTTPHeader: headers,
	})
	if err != nil {
		return err
	}
	defer conn.CloseNow()

	conn.SetReadLimit(cfg.Agent.MaxMessageBytes)
	log.Info("已连接到云端中继", "url", cfg.Server.WSURL, "agent_id", cfg.Agent.ID)

	// 1. 建连后立即上报本地所有注册的 MCP 工具定义
	defs := reg.Definitions()
	regWire, err := protocol.MarshalEnvelope(protocol.TypeRegister, protocol.RegisterPayload{
		AgentID: cfg.Agent.ID,
		Tools:   defs,
	})
	if err != nil {
		return fmt.Errorf("编码工具注册消息失败: %w", err)
	}
	regCtx, regCancel := context.WithTimeout(parentCtx, 10*time.Second)
	err = conn.Write(regCtx, websocket.MessageText, regWire)
	regCancel()
	if err != nil {
		return fmt.Errorf("上报本地工具失败: %w", err)
	}
	log.Info("已向云端动态注册本地 MCP 工具", "tool_count", len(defs))

	sessCtx, sessCancel := context.WithCancel(parentCtx)
	defer sessCancel()

	// 2. 客户端主动心跳探活
	go func() {
		ticker := time.NewTicker(cfg.Agent.PingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-ticker.C:
				pCtx, pCancel := context.WithTimeout(sessCtx, cfg.Agent.PingTimeout)
				err := conn.Ping(pCtx)
				pCancel()
				if err != nil {
					log.Warn("心跳检测失败，准备重连", "err", err)
					sessCancel()
					return
				}
			}
		}
	}()

	// 3. 持续接收并并发执行云端转发的 MCP 工具调用
	for {
		_, raw, err := conn.Read(sessCtx)
		if err != nil {
			return err
		}

		var env protocol.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			log.Warn("解析云端消息失败", "err", err)
			continue
		}
		if env.Type != protocol.TypeToolCall {
			continue
		}

		var call protocol.ToolCallPayload
		if err := json.Unmarshal(env.Payload, &call); err != nil {
			log.Warn("解析工具调用载荷失败", "err", err)
			continue
		}

		go func(c protocol.ToolCallPayload) {
			start := time.Now()
			log.Info("执行本地 MCP 工具", "request_id", c.RequestID, "tool", c.ToolName)

			content, execErr := reg.Execute(sessCtx, c.ToolName, c.Arguments)
			res := protocol.ToolResultPayload{
				RequestID: c.RequestID,
				Content:   content,
			}
			if execErr != nil {
				res.IsError = true
				res.Error = execErr.Error()
				log.Warn("本地工具执行失败", "request_id", c.RequestID, "tool", c.ToolName, "err", execErr)
			} else {
				log.Info("本地工具执行完成", "request_id", c.RequestID, "tool", c.ToolName, "duration_ms", time.Since(start).Milliseconds())
			}

			outWire, err := protocol.MarshalEnvelope(protocol.TypeToolResult, res)
			if err != nil {
				log.Error("编码执行结果失败", "request_id", c.RequestID, "err", err)
				return
			}
			wCtx, wCancel := context.WithTimeout(sessCtx, 15*time.Second)
			err = conn.Write(wCtx, websocket.MessageText, outWire)
			wCancel()
			if err != nil {
				log.Error("回传结果到云端失败", "request_id", c.RequestID, "err", err)
			}
		}(call)
	}
}

func main() {
	cfgPath := flag.String("config", "./configs/agent.yaml", "Agent YAML 配置文件路径")
	flag.Parse()

	cfg, err := config.LoadAgentConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "配置初始化失败: %v\n", err)
		os.Exit(1)
	}

	log, logCloser, err := logger.Init(cfg.Log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "日志初始化失败: %v\n", err)
		os.Exit(1)
	}
	defer logCloser.Close()

	reg := tools.NewRegistry()

	// 1. 注册全量文件系统 MCP 工具（12项）
	sb, err := fs.NewSandbox(cfg.FS.AllowedDirs, cfg.FS.ExcludedDirs, cfg.FS.AllowDelete, cfg.FS.MaxFileBytes)
	if err != nil {
		log.Error("初始化本地文件沙箱失败", "err", err)
		os.Exit(1)
	}
	fs.RegisterAll(reg, sb)

	// 2. 注册 Skill 能力（skill_list / skill_read / skill_exec）
	if cfg.Skills.Enabled {
		skillMgr, err := skill.NewManager(
			cfg.Skills.Dir,
			cfg.Skills.AllowExec,
			cfg.Skills.ExecTimeout,
			cfg.Skills.MaxOutputBytes,
			cfg.Skills.AllowedInterpreters,
		)
		if err != nil {
			log.Error("初始化 Skill 管理器失败", "err", err)
			os.Exit(1)
		}
		skill.RegisterAll(reg, skillMgr)
		log.Info("Skill 模块已启用", "dir", skillMgr.RootDir(), "allow_exec", cfg.Skills.AllowExec)
	}

	log.Info("本地 MCP 工具装载完毕",
		"allowed_dirs", sb.AllowedDirs(),
		"allow_delete", cfg.FS.AllowDelete,
		"tool_count", len(reg.Definitions()),
	)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	backoff := cfg.Agent.ReconnectMin
	for {
		start := time.Now()
		err := runSession(ctx, cfg, reg, log)
		if ctx.Err() != nil {
			log.Info("收到退出信号，Agent 已停止")
			return
		}

		log.Warn("连接断开，准备重连", "err", err, "retry_after", backoff.String())
		if time.Since(start) > time.Minute {
			backoff = cfg.Agent.ReconnectMin
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}

		backoff *= 2
		if backoff > cfg.Agent.ReconnectMax {
			backoff = cfg.Agent.ReconnectMax
		}
	}
}
