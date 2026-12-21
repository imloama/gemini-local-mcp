package fs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/imloama/gemini-local-mcp/internal/protocol"
	"github.com/imloama/gemini-local-mcp/internal/tools"
)

const categoryFS = "fs"

func RegisterAll(reg *tools.Registry, sb *Sandbox) {
	reg.Register(protocol.ToolDefinition{
		Name:        "fs_read_file",
		Category:    categoryFS,
		Description: "读取本地文本文件内容，支持通过 head 或 tail 参数仅读取前 N 行或后 N 行",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "文件相对或绝对路径"},
				"head": {"type": "integer", "description": "仅返回前 N 行（可选，与 tail 互斥）"},
				"tail": {"type": "integer", "description": "仅返回最后 N 行（可选，与 head 互斥）"}
			},
			"required": ["path"]
		}`),
	}, sb.handleReadFile)

	reg.Register(protocol.ToolDefinition{
		Name:        "fs_read_multiple_files",
		Category:    categoryFS,
		Description: "批量读取多个本地文件，单个文件失败不会中断其余文件读取",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"paths": {"type": "array", "items": {"type": "string"}, "description": "文件路径数组"}
			},
			"required": ["paths"]
		}`),
	}, sb.handleReadMultipleFiles)

	reg.Register(protocol.ToolDefinition{
		Name:        "fs_get_file_info",
		Category:    categoryFS,
		Description: "获取文件或目录的元数据（大小、权限、修改时间、类型、普通文件的 SHA256）",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "文件或目录路径"}
			},
			"required": ["path"]
		}`),
	}, sb.handleGetFileInfo)

	reg.Register(protocol.ToolDefinition{
		Name:        "fs_write_file",
		Category:    categoryFS,
		Description: "创建新文件或完整覆写已有文件，自动创建缺失的父目录",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "目标文件路径"},
				"content": {"type": "string", "description": "写入的完整文本内容"}
			},
			"required": ["path", "content"]
		}`),
	}, sb.handleWriteFile)

	reg.Register(protocol.ToolDefinition{
		Name:        "fs_edit_file",
		Category:    categoryFS,
		Description: "按精确文本片段替换文件内容，支持多处替换和 dry_run 预览（不落盘）",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "目标文件路径"},
				"edits": {
					"type": "array",
					"items": {
						"type": "object",
						"properties": {
							"old_text": {"type": "string", "description": "待替换的原文本（必须精确匹配）"},
							"new_text": {"type": "string", "description": "替换后的新文本"}
						},
						"required": ["old_text", "new_text"]
					}
				},
				"dry_run": {"type": "boolean", "description": "为 true 时仅预览变更摘要，不实际写入磁盘"}
			},
			"required": ["path", "edits"]
		}`),
	}, sb.handleEditFile)

	reg.Register(protocol.ToolDefinition{
		Name:        "fs_create_directory",
		Category:    categoryFS,
		Description: "递归创建目录（类似 mkdir -p）",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "目录路径"}
			},
			"required": ["path"]
		}`),
	}, sb.handleCreateDirectory)

	reg.Register(protocol.ToolDefinition{
		Name:        "fs_move_file",
		Category:    categoryFS,
		Description: "移动或重命名沙箱内的文件或目录",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"source": {"type": "string", "description": "源路径"},
				"destination": {"type": "string", "description": "目标路径"}
			},
			"required": ["source", "destination"]
		}`),
	}, sb.handleMoveFile)

	reg.Register(protocol.ToolDefinition{
		Name:        "fs_delete_file",
		Category:    categoryFS,
		Description: "删除指定文件或空目录（需本地配置 fs.allow_delete=true 才允许执行）",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "待删除路径"},
				"recursive": {"type": "boolean", "description": "是否递归删除非空目录，默认 false"}
			},
			"required": ["path"]
		}`),
	}, sb.handleDeleteFile)

	reg.Register(protocol.ToolDefinition{
		Name:        "fs_list_directory",
		Category:    categoryFS,
		Description: "列出指定目录下的直接文件与子目录信息",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "目录路径，留空表示默认根目录"}
			}
		}`),
	}, sb.handleListDirectory)

	reg.Register(protocol.ToolDefinition{
		Name:        "fs_directory_tree",
		Category:    categoryFS,
		Description: "递归生成目录树 JSON，自动跳过配置中的忽略目录（如 .git、node_modules）",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "起始目录路径，留空表示默认根目录"},
				"max_depth": {"type": "integer", "description": "最大递归深度，默认 4"}
			}
		}`),
	}, sb.handleDirectoryTree)

	reg.Register(protocol.ToolDefinition{
		Name:        "fs_search_files",
		Category:    categoryFS,
		Description: "按文件名匹配（支持通配符或子串）及可选的内容正则检索文件",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "搜索起始目录，留空表示默认根目录"},
				"pattern": {"type": "string", "description": "文件名通配符（如 *.go）或关键字（可选）"},
				"content_regex": {"type": "string", "description": "文件内容正则表达式（可选，类似 grep）"},
				"max_results": {"type": "integer", "description": "最多返回条数，默认 50"}
			}
		}`),
	}, sb.handleSearchFiles)

	reg.Register(protocol.ToolDefinition{
		Name:        "fs_list_allowed_directories",
		Category:    categoryFS,
		Description: "列出当前本地电脑允许访问的沙箱根目录白名单",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {}
		}`),
	}, sb.handleListAllowedDirectories)
}

func (s *Sandbox) readFileCapped(absPath string) ([]byte, error) {
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("目标路径是目录，不能按文件读取: %s", absPath)
	}
	if info.Size() > s.maxFileBytes {
		return nil, fmt.Errorf("文件过大 (%d bytes)，超过配置上限 (%d bytes)", info.Size(), s.maxFileBytes)
	}
	return os.ReadFile(absPath)
}

func (s *Sandbox) handleReadFile(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path string `json:"path"`
		Head int    `json:"head"`
		Tail int    `json:"tail"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if args.Head > 0 && args.Tail > 0 {
		return "", fmt.Errorf("head 与 tail 参数不能同时指定")
	}
	target, err := s.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	data, err := s.readFileCapped(target)
	if err != nil {
		return "", err
	}

	text := string(data)
	if args.Head > 0 {
		lines := strings.Split(text, "\n")
		if args.Head < len(lines) {
			lines = lines[:args.Head]
		}
		return strings.Join(lines, "\n"), nil
	}
	if args.Tail > 0 {
		lines := strings.Split(text, "\n")
		if args.Tail < len(lines) {
			lines = lines[len(lines)-args.Tail:]
		}
		return strings.Join(lines, "\n"), nil
	}
	return text, nil
}

func (s *Sandbox) handleReadMultipleFiles(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Paths []string `json:"paths"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	type fileOut struct {
		Path    string `json:"path"`
		Content string `json:"content,omitempty"`
		Error   string `json:"error,omitempty"`
	}
	results := make([]fileOut, 0, len(args.Paths))
	for _, p := range args.Paths {
		target, err := s.Resolve(p)
		if err != nil {
			results = append(results, fileOut{Path: p, Error: err.Error()})
			continue
		}
		data, err := s.readFileCapped(target)
		if err != nil {
			results = append(results, fileOut{Path: p, Error: err.Error()})
			continue
		}
		results = append(results, fileOut{Path: p, Content: string(data)})
	}
	b, _ := json.MarshalIndent(results, "", "  ")
	return string(b), nil
}

func (s *Sandbox) handleGetFileInfo(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	target, err := s.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(target)
	if err != nil {
		return "", err
	}

	res := map[string]any{
		"path":     target,
		"name":     info.Name(),
		"is_dir":   info.IsDir(),
		"size":     info.Size(),
		"mode":     info.Mode().String(),
		"mod_time": info.ModTime().Format(time.RFC3339),
	}
	if !info.IsDir() && info.Size() <= s.maxFileBytes {
		if f, err := os.Open(target); err == nil {
			h := sha256.New()
			if _, err := io.Copy(h, f); err == nil {
				res["sha256"] = hex.EncodeToString(h.Sum(nil))
			}
			_ = f.Close()
		}
	}
	b, _ := json.MarshalIndent(res, "", "  ")
	return string(b), nil
}

func (s *Sandbox) handleWriteFile(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	target, err := s.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return "", err
	}
	if err := os.WriteFile(target, []byte(args.Content), 0644); err != nil {
		return "", err
	}
	return fmt.Sprintf("成功写入文件: %s (%d bytes)", target, len(args.Content)), nil
}

func (s *Sandbox) handleEditFile(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path  string `json:"path"`
		Edits []struct {
			OldText string `json:"old_text"`
			NewText string `json:"new_text"`
		} `json:"edits"`
		DryRun bool `json:"dry_run"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	target, err := s.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	data, err := s.readFileCapped(target)
	if err != nil {
		return "", err
	}

	updated := string(data)
	var changes []string
	for i, e := range args.Edits {
		if e.OldText == "" {
			return "", fmt.Errorf("第 %d 条编辑的 old_text 不能为空", i+1)
		}
		count := strings.Count(updated, e.OldText)
		if count == 0 {
			return "", fmt.Errorf("第 %d 条编辑未找到匹配的 old_text", i+1)
		}
		if count > 1 {
			return "", fmt.Errorf("第 %d 条编辑在文件中匹配到 %d 处，请提供更长上下文以保证唯一替换", i+1, count)
		}
		updated = strings.Replace(updated, e.OldText, e.NewText, 1)
		changes = append(changes, fmt.Sprintf("Edit #%d:\n--- old\n%s\n+++ new\n%s", i+1, e.OldText, e.NewText))
	}

	if args.DryRun {
		return "[DRY RUN 预览，未修改磁盘]\n" + strings.Join(changes, "\n\n"), nil
	}
	if err := os.WriteFile(target, []byte(updated), 0644); err != nil {
		return "", err
	}
	return fmt.Sprintf("成功应用 %d 处编辑到 %s\n\n%s", len(args.Edits), target, strings.Join(changes, "\n\n")), nil
}

func (s *Sandbox) handleCreateDirectory(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	target, err := s.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(target, 0755); err != nil {
		return "", err
	}
	return fmt.Sprintf("成功创建目录: %s", target), nil
}

func (s *Sandbox) handleMoveFile(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Source      string `json:"source"`
		Destination string `json:"destination"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	src, err := s.Resolve(args.Source)
	if err != nil {
		return "", err
	}
	dst, err := s.Resolve(args.Destination)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return "", err
	}
	if err := os.Rename(src, dst); err != nil {
		return "", err
	}
	return fmt.Sprintf("已移动 %s -> %s", src, dst), nil
}

func (s *Sandbox) handleDeleteFile(_ context.Context, raw json.RawMessage) (string, error) {
	if !s.allowDelete {
		return "", fmt.Errorf("本地 Agent 已禁用删除操作（如需开启请在 agent.yaml 设置 fs.allow_delete: true）")
	}
	var args struct {
		Path      string `json:"path"`
		Recursive bool   `json:"recursive"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	target, err := s.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	for _, root := range s.roots {
		if target == root {
			return "", fmt.Errorf("禁止删除沙箱根目录本身: %s", root)
		}
	}

	if args.Recursive {
		err = os.RemoveAll(target)
	} else {
		err = os.Remove(target)
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("已删除: %s", target), nil
}

func (s *Sandbox) handleListDirectory(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	target, err := s.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return "", err
	}

	type dirItem struct {
		Name    string `json:"name"`
		Type    string `json:"type"`
		Size    int64  `json:"size"`
		ModTime string `json:"mod_time,omitempty"`
	}
	out := make([]dirItem, 0, len(entries))
	for _, e := range entries {
		item := dirItem{Name: e.Name(), Type: "file"}
		if e.IsDir() {
			item.Type = "dir"
		}
		if info, err := e.Info(); err == nil {
			item.Size = info.Size()
			item.ModTime = info.ModTime().Format(time.RFC3339)
		}
		out = append(out, item)
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	return string(b), nil
}

type treeNode struct {
	Name     string     `json:"name"`
	Type     string     `json:"type"`
	Children []treeNode `json:"children,omitempty"`
}

func (s *Sandbox) buildTree(dir string, depth, maxDepth int) ([]treeNode, error) {
	if depth > maxDepth {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	nodes := make([]treeNode, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() && s.IsExcluded(e.Name()) {
			continue
		}
		node := treeNode{Name: e.Name(), Type: "file"}
		if e.IsDir() {
			node.Type = "dir"
			if depth < maxDepth {
				children, err := s.buildTree(filepath.Join(dir, e.Name()), depth+1, maxDepth)
				if err == nil {
					node.Children = children
				}
			}
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

func (s *Sandbox) handleDirectoryTree(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path     string `json:"path"`
		MaxDepth int    `json:"max_depth"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if args.MaxDepth <= 0 {
		args.MaxDepth = 4
	}
	if args.MaxDepth > 10 {
		args.MaxDepth = 10
	}
	target, err := s.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	children, err := s.buildTree(target, 1, args.MaxDepth)
	if err != nil {
		return "", err
	}
	root := treeNode{
		Name:     filepath.Base(target),
		Type:     "dir",
		Children: children,
	}
	b, _ := json.MarshalIndent(root, "", "  ")
	return string(b), nil
}

func (s *Sandbox) handleSearchFiles(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path         string `json:"path"`
		Pattern      string `json:"pattern"`
		ContentRegex string `json:"content_regex"`
		MaxResults   int    `json:"max_results"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if args.MaxResults <= 0 || args.MaxResults > 200 {
		args.MaxResults = 50
	}
	target, err := s.Resolve(args.Path)
	if err != nil {
		return "", err
	}

	var re *regexp.Regexp
	if strings.TrimSpace(args.ContentRegex) != "" {
		re, err = regexp.Compile(args.ContentRegex)
		if err != nil {
			return "", fmt.Errorf("无效的正则表达式: %w", err)
		}
	}

	type matchItem struct {
		Path    string `json:"path"`
		Line    int    `json:"line,omitempty"`
		Snippet string `json:"snippet,omitempty"`
	}
	results := make([]matchItem, 0)
	stopWalk := fmt.Errorf("limit_reached")

	_ = filepath.WalkDir(target, func(p string, d iofs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != target && s.IsExcluded(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}

		if _, err := s.Resolve(p); err != nil {
			return nil
		}

		if pat := strings.TrimSpace(args.Pattern); pat != "" {
			matched, _ := filepath.Match(pat, d.Name())
			if !matched && !strings.Contains(strings.ToLower(d.Name()), strings.ToLower(pat)) {
				return nil
			}
		}

		rel, _ := filepath.Rel(target, p)
		if re == nil {
			results = append(results, matchItem{Path: filepath.ToSlash(rel)})
			if len(results) >= args.MaxResults {
				return stopWalk
			}
			return nil
		}

		data, err := s.readFileCapped(p)
		if err != nil {
			return nil
		}
		lines := strings.Split(string(data), "\n")
		for idx, line := range lines {
			if re.MatchString(line) {
				snippet := strings.TrimSpace(line)
				if len(snippet) > 200 {
					snippet = snippet[:200] + "..."
				}
				results = append(results, matchItem{
					Path:    filepath.ToSlash(rel),
					Line:    idx + 1,
					Snippet: snippet,
				})
				if len(results) >= args.MaxResults {
					return stopWalk
				}
			}
		}
		return nil
	})

	b, _ := json.MarshalIndent(results, "", "  ")
	return string(b), nil
}

func (s *Sandbox) handleListAllowedDirectories(_ context.Context, _ json.RawMessage) (string, error) {
	b, _ := json.MarshalIndent(map[string]any{
		"allowed_dirs": s.AllowedDirs(),
		"allow_delete": s.allowDelete,
	}, "", "  ")
	return string(b), nil
}
