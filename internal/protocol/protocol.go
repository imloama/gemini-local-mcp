package protocol

import "encoding/json"

const (
	TypeRegister   = "register"    // Agent -> Server: 上报本地所有可用 MCP 工具
	TypeToolCall   = "tool_call"   // Server -> Agent: 转发 MCP 工具调用
	TypeToolResult = "tool_result" // Agent -> Server: 返回执行结果
)

// Envelope 通用 WebSocket 消息信封
type Envelope struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// ToolDefinition 本地 Agent 上报给云端的 MCP 工具元数据
type ToolDefinition struct {
	Name        string          `json:"name"`
	Category    string          `json:"category"` // fs | skill | other
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type RegisterPayload struct {
	AgentID string           `json:"agent_id"`
	Tools   []ToolDefinition `json:"tools"`
}

type ToolCallPayload struct {
	RequestID string          `json:"request_id"`
	ToolName  string          `json:"tool_name"`
	Arguments json.RawMessage `json:"arguments"`
}

type ToolResultPayload struct {
	RequestID string `json:"request_id"`
	Content   string `json:"content,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
	Error     string `json:"error,omitempty"`
}

func MarshalEnvelope(msgType string, payload any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return json.Marshal(Envelope{
		Type:    msgType,
		Payload: raw,
	})
}
