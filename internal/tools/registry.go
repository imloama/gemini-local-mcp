package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	"github.com/imloama/gemini-local-mcp/internal/protocol"
)

type HandlerFunc func(ctx context.Context, args json.RawMessage) (string, error)

type entry struct {
	def     protocol.ToolDefinition
	handler HandlerFunc
}

type Registry struct {
	mu    sync.RWMutex
	tools map[string]entry
}

func NewRegistry() *Registry {
	return &Registry{
		tools: make(map[string]entry),
	}
}

func (r *Registry) Register(def protocol.ToolDefinition, handler HandlerFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[def.Name] = entry{
		def:     def,
		handler: handler,
	}
}

func (r *Registry) Definitions() []protocol.ToolDefinition {
	r.mu.RLock()
	defer r.mu.RUnlock()

	defs := make([]protocol.ToolDefinition, 0, len(r.tools))
	for _, e := range r.tools {
		defs = append(defs, e.def)
	}
	sort.Slice(defs, func(i, j int) bool {
		return defs[i].Name < defs[j].Name
	})
	return defs
}

func (r *Registry) Execute(ctx context.Context, name string, args json.RawMessage) (string, error) {
	r.mu.RLock()
	e, ok := r.tools[name]
	r.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("未注册的本地工具: %s", name)
	}
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	return e.handler(ctx, args)
}
