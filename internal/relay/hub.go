package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/imloama/gemini-local-mcp/internal/oauth"
	"github.com/imloama/gemini-local-mcp/internal/protocol"
	"github.com/imloama/gemini-local-mcp/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type AgentSession struct {
	Conn            *websocket.Conn
	Cancel          context.CancelFunc
	AgentID         string
	RemoteAddr      string
	ConnectedAt     time.Time
	RegisteredTools []protocol.ToolDefinition
	LastPongAt      atomic.Int64 // UnixMilli
	LastRTTMs       atomic.Int64
}

type pendingResult struct {
	result    protocol.ToolResultPayload
	respBytes int64
}

type HubStats struct {
	ServerStartedAt  time.Time                 `json:"server_started_at"`
	AgentOnline      bool                      `json:"agent_online"`
	AgentID          string                    `json:"agent_id,omitempty"`
	AgentRemoteAddr  string                    `json:"agent_remote_addr,omitempty"`
	ConnectedAt      string                    `json:"connected_at,omitempty"`
	UptimeSeconds    int64                     `json:"uptime_seconds,omitempty"`
	LastPongAt       string                    `json:"last_pong_at,omitempty"`
	LastRTTMs        int64                     `json:"last_rtt_ms,omitempty"`
	RegisteredTools  []protocol.ToolDefinition `json:"registered_tools"`
	TotalRequests    uint64                    `json:"total_requests"`
	FailedRequests   uint64                    `json:"failed_requests"`
	InFlightRequests int64                     `json:"in_flight_requests"`
	TotalReqBytes    int64                     `json:"total_req_bytes"`
	TotalRespBytes   int64                     `json:"total_resp_bytes"`
}

type Hub struct {
	startedAt      time.Time
	maxMsgBytes    int64
	requestTimeout time.Duration
	pingInterval   time.Duration
	pingTimeout    time.Duration
	logger         *slog.Logger
	store          *store.Store
	mcpServer      *mcp.Server

	mu             sync.RWMutex
	session        *AgentSession
	toolCategories map[string]string

	pending        sync.Map // map[string]chan pendingResult
	reqSeq         atomic.Uint64
	totalRequests  atomic.Uint64
	failedRequests atomic.Uint64
	inFlight       atomic.Int64
	totalReqBytes  atomic.Int64
	totalRespBytes atomic.Int64
}

func NewHub(
	maxMsgBytes int64,
	requestTimeout, pingInterval, pingTimeout time.Duration,
	logger *slog.Logger,
	st *store.Store,
) *Hub {
	return &Hub{
		startedAt:      time.Now(),
		maxMsgBytes:    maxMsgBytes,
		requestTimeout: requestTimeout,
		pingInterval:   pingInterval,
		pingTimeout:    pingTimeout,
		logger:         logger,
		store:          st,
		toolCategories: make(map[string]string),
	}
}

func (h *Hub) BindMCPServer(s *mcp.Server) {
	h.mu.Lock()
	h.mcpServer = s
	h.mu.Unlock()
}

func (h *Hub) setSession(s *AgentSession) {
	h.mu.Lock()
	old := h.session
	var oldToolNames []string
	if old != nil {
		for _, t := range old.RegisteredTools {
			oldToolNames = append(oldToolNames, t.Name)
		}
	}
	h.session = s
	srv := h.mcpServer
	h.mu.Unlock()

	if old != nil {
		if srv != nil && len(oldToolNames) > 0 {
			srv.RemoveTools(oldToolNames...)
		}
		old.Cancel()
		_ = old.Conn.Close(websocket.StatusGoingAway, "replaced by new agent connection")
	}

	h.logger.Info("本地 Agent 已上线", "agent_id", s.AgentID, "remote_addr", s.RemoteAddr)
	if h.store != nil {
		h.store.RecordAgentMetric(store.AgentMetric{
			AgentID:    s.AgentID,
			EventType:  "connected",
			RemoteAddr: s.RemoteAddr,
		})
	}
}

func (h *Hub) clearSession(s *AgentSession) {
	h.mu.Lock()
	cleared := false
	var toolNames []string
	if h.session == s {
		for _, t := range s.RegisteredTools {
			toolNames = append(toolNames, t.Name)
		}
		h.session = nil
		h.toolCategories = make(map[string]string)
		cleared = true
	}
	srv := h.mcpServer
	h.mu.Unlock()

	if cleared {
		if srv != nil && len(toolNames) > 0 {
			srv.RemoveTools(toolNames...)
		}
		h.logger.Info("本地 Agent 已离线，已注销动态工具", "agent_id", s.AgentID, "removed_tools", len(toolNames))
		if h.store != nil {
			h.store.RecordAgentMetric(store.AgentMetric{
				AgentID:    s.AgentID,
				EventType:  "disconnected",
				RemoteAddr: s.RemoteAddr,
			})
		}
	}
}

func (h *Hub) registerTools(sess *AgentSession, tools []protocol.ToolDefinition) {
	h.mu.Lock()
	if h.session != sess {
		h.mu.Unlock()
		return
	}
	var oldNames []string
	for _, t := range sess.RegisteredTools {
		oldNames = append(oldNames, t.Name)
	}
	sess.RegisteredTools = make([]protocol.ToolDefinition, len(tools))
	copy(sess.RegisteredTools, tools)

	h.toolCategories = make(map[string]string, len(tools))
	for _, t := range tools {
		cat := t.Category
		if cat == "" {
			cat = inferCategory(t.Name)
		}
		h.toolCategories[t.Name] = cat
	}
	srv := h.mcpServer
	h.mu.Unlock()

	if srv == nil {
		return
	}
	if len(oldNames) > 0 {
		srv.RemoveTools(oldNames...)
	}

	for _, def := range tools {
		toolDef := def
		schema := toolDef.InputSchema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}

		srv.AddTool(&mcp.Tool{
			Name:        toolDef.Name,
			Description: toolDef.Description,
			InputSchema: schema,
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			rawArgs := req.Params.Arguments
			if len(rawArgs) == 0 {
				rawArgs = json.RawMessage(`{}`)
			}
			content, isToolErr, err := h.CallTool(ctx, toolDef.Name, rawArgs)
			if err != nil {
				return &mcp.CallToolResult{
					IsError: true,
					Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
				}, nil
			}
			return &mcp.CallToolResult{
				IsError: isToolErr,
				Content: []mcp.Content{&mcp.TextContent{Text: content}},
			}, nil
		})
	}

	h.logger.Info("已动态注册本地 MCP 工具", "agent_id", sess.AgentID, "tool_count", len(tools))
}

func (h *Hub) HandleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		h.logger.Error("WebSocket 握手失败", "err", err, "remote_addr", r.RemoteAddr)
		return
	}
	defer conn.CloseNow()

	conn.SetReadLimit(h.maxMsgBytes)

	connCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	agentID := strings.TrimSpace(r.Header.Get("X-Agent-ID"))
	if agentID == "" {
		agentID = "unknown-agent"
	}

	sess := &AgentSession{
		Conn:        conn,
		Cancel:      cancel,
		AgentID:     agentID,
		RemoteAddr:  r.RemoteAddr,
		ConnectedAt: time.Now(),
	}
	sess.LastPongAt.Store(time.Now().UnixMilli())
	h.setSession(sess)
	defer h.clearSession(sess)

	go func() {
		ticker := time.NewTicker(h.pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				start := time.Now()
				pCtx, pCancel := context.WithTimeout(connCtx, h.pingTimeout)
				err := conn.Ping(pCtx)
				pCancel()
				if err != nil {
					h.logger.Warn("Agent 心跳超时，断开连接", "agent_id", sess.AgentID, "err", err)
					cancel()
					return
				}
				rtt := time.Since(start).Milliseconds()
				sess.LastPongAt.Store(time.Now().UnixMilli())
				sess.LastRTTMs.Store(rtt)
				if h.store != nil {
					h.store.RecordAgentMetric(store.AgentMetric{
						AgentID:    sess.AgentID,
						EventType:  "heartbeat",
						RemoteAddr: sess.RemoteAddr,
						RTTMs:      rtt,
					})
				}
			}
		}
	}()

	for {
		_, raw, err := conn.Read(connCtx)
		if err != nil {
			if connCtx.Err() == nil {
				h.logger.Info("WebSocket 读取中断", "agent_id", sess.AgentID, "err", err)
			}
			return
		}

		var env protocol.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			h.logger.Warn("解析 Agent 消息信封失败", "agent_id", sess.AgentID, "err", err)
			continue
		}

		switch env.Type {
		case protocol.TypeRegister:
			var reg protocol.RegisterPayload
			if err := json.Unmarshal(env.Payload, &reg); err != nil {
				h.logger.Warn("解析工具注册载荷失败", "agent_id", sess.AgentID, "err", err)
				continue
			}
			h.registerTools(sess, reg.Tools)

		case protocol.TypeToolResult:
			var res protocol.ToolResultPayload
			if err := json.Unmarshal(env.Payload, &res); err != nil {
				h.logger.Warn("解析工具返回载荷失败", "agent_id", sess.AgentID, "err", err)
				continue
			}
			if chVal, ok := h.pending.Load(res.RequestID); ok {
				select {
				case chVal.(chan pendingResult) <- pendingResult{result: res, respBytes: int64(len(raw))}:
				default:
				}
			}

		default:
			h.logger.Warn("收到未知消息类型", "type", env.Type, "agent_id", sess.AgentID)
		}
	}
}

func (h *Hub) CallTool(ctx context.Context, toolName string, rawArgs json.RawMessage) (string, bool, error) {
	start := time.Now()
	h.totalRequests.Add(1)
	h.inFlight.Add(1)
	defer h.inFlight.Add(-1)

	reqID := fmt.Sprintf("req-%d-%d", time.Now().UnixNano(), h.reqSeq.Add(1))
	agentID := "offline"
	var reqBytes, respBytes int64
	status := "ok"
	errMsg := ""

	h.mu.RLock()
	sess := h.session
	category := h.toolCategories[toolName]
	h.mu.RUnlock()
	if category == "" {
		category = inferCategory(toolName)
	}

	defer func() {
		if status != "ok" {
			h.failedRequests.Add(1)
		}
		h.totalReqBytes.Add(reqBytes)
		h.totalRespBytes.Add(respBytes)

		if h.store != nil {
			h.store.RecordInvocation(store.InvocationRecord{
				RequestID:  reqID,
				AgentID:    agentID,
				ToolName:   toolName,
				Category:   category,
				Status:     status,
				DurationMs: time.Since(start).Milliseconds(),
				ReqBytes:   reqBytes,
				RespBytes:  respBytes,
				ErrorMsg:   errMsg,
			})
		}
	}()

	// 细粒度 Scope 校验（当请求携带 OAuth / SecretURL 上下文时生效）
	if authInfo, ok := oauth.AuthFromContext(ctx); ok {
		if reqScope := oauth.RequiredScopeForTool(toolName); reqScope != "" && !oauth.HasScope(authInfo.Scopes, reqScope) {
			status = "error"
			errMsg = fmt.Sprintf("权限不足：当前授权 (%s) 缺少调用 %s 所需的 Scope (%s)", authInfo.ClientID, toolName, reqScope)
			return "", true, errors.New(errMsg)
		}
	}

	if sess == nil {
		status = "error"
		errMsg = "本地电脑 Agent 当前未在线"
		return "", true, errors.New(errMsg)
	}
	agentID = sess.AgentID

	wireMsg, err := protocol.MarshalEnvelope(protocol.TypeToolCall, protocol.ToolCallPayload{
		RequestID: reqID,
		ToolName:  toolName,
		Arguments: rawArgs,
	})
	if err != nil {
		status = "error"
		errMsg = fmt.Sprintf("序列化工具调用失败: %v", err)
		return "", true, errors.New(errMsg)
	}
	reqBytes = int64(len(wireMsg))

	respCh := make(chan pendingResult, 1)
	h.pending.Store(reqID, respCh)
	defer h.pending.Delete(reqID)

	writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = sess.Conn.Write(writeCtx, websocket.MessageText, wireMsg)
	cancel()
	if err != nil {
		status = "error"
		errMsg = fmt.Sprintf("下发调用到本地失败: %v", err)
		return "", true, errors.New(errMsg)
	}

	timer := time.NewTimer(h.requestTimeout)
	defer timer.Stop()

	select {
	case res := <-respCh:
		respBytes = res.respBytes
		if res.result.Error != "" || res.result.IsError {
			status = "error"
			errMsg = res.result.Error
			if errMsg == "" {
				errMsg = res.result.Content
			}
			return errMsg, true, nil
		}
		return res.result.Content, false, nil

	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			status = "timeout"
		} else {
			status = "error"
		}
		errMsg = ctx.Err().Error()
		return "", true, ctx.Err()

	case <-timer.C:
		status = "timeout"
		errMsg = fmt.Sprintf("等待本地电脑响应超时 (%v)", h.requestTimeout)
		return "", true, errors.New(errMsg)
	}
}

func (h *Hub) Stats() HubStats {
	stats := HubStats{
		ServerStartedAt:  h.startedAt,
		RegisteredTools:  make([]protocol.ToolDefinition, 0),
		TotalRequests:    h.totalRequests.Load(),
		FailedRequests:   h.failedRequests.Load(),
		InFlightRequests: h.inFlight.Load(),
		TotalReqBytes:    h.totalReqBytes.Load(),
		TotalRespBytes:   h.totalRespBytes.Load(),
	}

	h.mu.RLock()
	sess := h.session
	if sess != nil {
		stats.AgentOnline = true
		stats.AgentID = sess.AgentID
		stats.AgentRemoteAddr = sess.RemoteAddr
		stats.ConnectedAt = sess.ConnectedAt.Format(time.RFC3339)
		stats.UptimeSeconds = int64(time.Since(sess.ConnectedAt).Seconds())
		stats.LastPongAt = time.UnixMilli(sess.LastPongAt.Load()).Format(time.RFC3339)
		stats.LastRTTMs = sess.LastRTTMs.Load()
		stats.RegisteredTools = make([]protocol.ToolDefinition, len(sess.RegisteredTools))
		copy(stats.RegisteredTools, sess.RegisteredTools)
	}
	h.mu.RUnlock()

	return stats
}

func inferCategory(toolName string) string {
	switch {
	case strings.HasPrefix(toolName, "fs_"):
		return "fs"
	case strings.HasPrefix(toolName, "skill_"):
		return "skill"
	default:
		return "other"
	}
}
