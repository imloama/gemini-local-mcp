package oauth

import (
	"context"
	"strings"
)

const (
	ScopeFSRead    = "mcp:fs:read"
	ScopeFSWrite   = "mcp:fs:write"
	ScopeSkillRead = "mcp:skill:read"
	ScopeSkillExec = "mcp:skill:exec"
)

var AllScopes = []string{
	ScopeFSRead,
	ScopeFSWrite,
	ScopeSkillRead,
	ScopeSkillExec,
}

type AuthInfo struct {
	UserID     string
	ClientID   string
	AuthMethod string // "oauth" | "api_key" | "secret_url"
	Scopes     []string
}

type ctxKey struct{}

func ContextWithAuth(ctx context.Context, info AuthInfo) context.Context {
	return context.WithValue(ctx, ctxKey{}, info)
}

func AuthFromContext(ctx context.Context) (AuthInfo, bool) {
	v, ok := ctx.Value(ctxKey{}).(AuthInfo)
	return v, ok
}

func HasScope(scopes []string, required string) bool {
	if required == "" {
		return true
	}
	for _, s := range scopes {
		if s == "*" || s == required {
			return true
		}
	}
	return false
}

// RequiredScopeForTool 返回调用指定 MCP 工具所需的最小 Scope
func RequiredScopeForTool(toolName string) string {
	switch toolName {
	case "fs_read_file", "fs_read_multiple_files", "fs_get_file_info",
		"fs_list_directory", "fs_directory_tree", "fs_search_files",
		"fs_list_allowed_directories":
		return ScopeFSRead
	case "fs_write_file", "fs_edit_file", "fs_create_directory",
		"fs_move_file", "fs_delete_file":
		return ScopeFSWrite
	case "skill_list", "skill_read":
		return ScopeSkillRead
	case "skill_exec":
		return ScopeSkillExec
	default:
		if strings.HasPrefix(toolName, "fs_") {
			return ScopeFSWrite
		}
		if strings.HasPrefix(toolName, "skill_") {
			return ScopeSkillExec
		}
		return ""
	}
}

func NormalizeScopes(raw string) []string {
	parts := strings.Fields(raw)
	if len(parts) == 0 {
		return append([]string(nil), AllScopes...)
	}
	valid := make(map[string]struct{}, len(AllScopes))
	for _, s := range AllScopes {
		valid[s] = struct{}{}
	}
	seen := make(map[string]struct{})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if _, ok := valid[p]; ok {
			if _, dup := seen[p]; !dup {
				seen[p] = struct{}{}
				out = append(out, p)
			}
		}
	}
	if len(out) == 0 {
		return append([]string(nil), AllScopes...)
	}
	return out
}
