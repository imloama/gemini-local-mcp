package skill

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/imloama/gemini-local-mcp/internal/protocol"
	"github.com/imloama/gemini-local-mcp/internal/tools"
)

const categorySkill = "skill"

type Manager struct {
	rootDir             string
	allowExec           bool
	execTimeout         time.Duration
	maxOutputBytes      int64
	allowedInterpreters map[string]struct{}
}

type SkillMeta struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Version     string   `json:"version,omitempty"`
	AllowExec   bool     `json:"allow_exec"`
	Scripts     []string `json:"scripts"`
	Files       []string `json:"files"`
}

func NewManager(dir string, allowExec bool, execTimeout time.Duration, maxOutputBytes int64, interpreters []string) (*Manager, error) {
	abs, err := filepath.Abs(strings.TrimSpace(dir))
	if err != nil {
		return nil, fmt.Errorf("解析 skills 目录失败: %w", err)
	}
	if err := os.MkdirAll(abs, 0755); err != nil {
		return nil, fmt.Errorf("初始化 skills 目录失败: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("解析 skills 目录软链接失败: %w", err)
	}
	if execTimeout <= 0 {
		execTimeout = 30 * time.Second
	}
	if maxOutputBytes <= 0 {
		maxOutputBytes = 1 * 1024 * 1024
	}
	interp := make(map[string]struct{}, len(interpreters))
	for _, bin := range interpreters {
		if b := strings.ToLower(strings.TrimSpace(bin)); b != "" {
			interp[b] = struct{}{}
		}
	}

	return &Manager{
		rootDir:             filepath.Clean(realRoot),
		allowExec:           allowExec,
		execTimeout:         execTimeout,
		maxOutputBytes:      maxOutputBytes,
		allowedInterpreters: interp,
	}, nil
}

func (m *Manager) RootDir() string {
	return m.rootDir
}

func RegisterAll(reg *tools.Registry, m *Manager) {
	reg.Register(protocol.ToolDefinition{
		Name:        "skill_list",
		Category:    categorySkill,
		Description: "列出本地 skills 目录下所有可用 Skill 的名称、描述、附属文件及可执行脚本清单",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {}
		}`),
	}, m.handleList)

	reg.Register(protocol.ToolDefinition{
		Name:        "skill_read",
		Category:    categorySkill,
		Description: "读取指定 Skill 的 SKILL.md 指令文档或该 Skill 目录下的附属参考文件",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"name": {"type": "string", "description": "Skill 名称（目录名或 frontmatter name）"},
				"file": {"type": "string", "description": "要读取的相对文件路径，默认 SKILL.md"}
			},
			"required": ["name"]
		}`),
	}, m.handleRead)

	reg.Register(protocol.ToolDefinition{
		Name:        "skill_exec",
		Category:    categorySkill,
		Description: "在严格白名单与超时熔断下执行指定 Skill 的 scripts/ 目录中的脚本（需同时开启本地 skills.allow_exec 与该 Skill 的 allow_exec）",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"name": {"type": "string", "description": "Skill 名称"},
				"script": {"type": "string", "description": "位于该 Skill scripts/ 目录下的脚本相对路径（例如 hello.sh）"},
				"args": {"type": "array", "items": {"type": "string"}, "description": "传递给脚本的命令行参数数组（可选）"},
				"stdin": {"type": "string", "description": "传递给脚本的标准输入内容（可选）"},
				"timeout_seconds": {"type": "integer", "description": "可选自定义超时秒数（不能超过服务端配置上限）"}
			},
			"required": ["name", "script"]
		}`),
	}, m.handleExec)
}

func (m *Manager) resolveSkillDir(skillName string) (string, error) {
	cleanName := strings.TrimSpace(skillName)
	if cleanName == "" || strings.ContainsAny(cleanName, `/\`) || cleanName == "." || cleanName == ".." {
		return "", fmt.Errorf("无效的 Skill 名称: %q", skillName)
	}
	candidate := filepath.Join(m.rootDir, cleanName)
	realPath, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", fmt.Errorf("未找到 Skill %q: %w", cleanName, err)
	}
	realPath = filepath.Clean(realPath)
	if !isWithin(realPath, m.rootDir) || realPath == m.rootDir {
		return "", fmt.Errorf("拒绝访问：Skill 路径超出允许范围")
	}
	info, err := os.Stat(realPath)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("Skill %q 不是有效目录", cleanName)
	}
	return realPath, nil
}

func (m *Manager) inspectSkill(dirPath, fallbackName string) (*SkillMeta, error) {
	skillMD := filepath.Join(dirPath, "SKILL.md")
	data, err := os.ReadFile(skillMD)
	if err != nil {
		return nil, err
	}

	fm := parseFrontmatter(string(data))
	meta := &SkillMeta{
		Name:        fallbackName,
		Description: fm["description"],
		Version:     fm["version"],
		Scripts:     make([]string, 0),
		Files:       make([]string, 0),
	}
	if fm["name"] != "" {
		meta.Name = fm["name"]
	}
	if v, err := strconv.ParseBool(strings.ToLower(fm["allow_exec"])); err == nil {
		meta.AllowExec = v
	}

	_ = filepath.WalkDir(dirPath, func(p string, d iofs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		realP, err := filepath.EvalSymlinks(p)
		if err != nil || !isWithin(realP, dirPath) {
			return nil
		}
		rel, err := filepath.Rel(dirPath, p)
		if err != nil {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		meta.Files = append(meta.Files, slashRel)
		if strings.HasPrefix(slashRel, "scripts/") {
			meta.Scripts = append(meta.Scripts, strings.TrimPrefix(slashRel, "scripts/"))
		}
		return nil
	})

	sort.Strings(meta.Files)
	sort.Strings(meta.Scripts)
	return meta, nil
}

func (m *Manager) handleList(_ context.Context, _ json.RawMessage) (string, error) {
	entries, err := os.ReadDir(m.rootDir)
	if err != nil {
		return "", err
	}

	skills := make([]SkillMeta, 0)
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dirPath, err := m.resolveSkillDir(e.Name())
		if err != nil {
			continue
		}
		meta, err := m.inspectSkill(dirPath, e.Name())
		if err != nil {
			continue
		}
		skills = append(skills, *meta)
	}
	sort.Slice(skills, func(i, j int) bool {
		return skills[i].Name < skills[j].Name
	})

	b, _ := json.MarshalIndent(map[string]any{
		"skills_dir":        m.rootDir,
		"global_allow_exec": m.allowExec,
		"skills":            skills,
	}, "", "  ")
	return string(b), nil
}

func (m *Manager) handleRead(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Name string `json:"name"`
		File string `json:"file"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}

	skillDir, err := m.resolveSkillDir(args.Name)
	if err != nil {
		return "", err
	}
	relFile := strings.TrimSpace(args.File)
	if relFile == "" {
		relFile = "SKILL.md"
	}

	target := filepath.Join(skillDir, filepath.Clean(relFile))
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", fmt.Errorf("读取 Skill 文件失败: %w", err)
	}
	realTarget = filepath.Clean(realTarget)
	if !isWithin(realTarget, skillDir) {
		return "", fmt.Errorf("拒绝访问：目标文件超出 Skill 目录范围")
	}

	info, err := os.Stat(realTarget)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("目标路径是目录而非文件: %s", relFile)
	}
	if info.Size() > m.maxOutputBytes {
		return "", fmt.Errorf("文件过大 (%d bytes)，超过读取限制", info.Size())
	}

	data, err := os.ReadFile(realTarget)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (m *Manager) handleExec(ctx context.Context, raw json.RawMessage) (string, error) {
	if !m.allowExec {
		return "", fmt.Errorf("本地 Agent 已禁用 skill_exec（如需开启请在 agent.yaml 设置 skills.allow_exec: true）")
	}

	var args struct {
		Name           string   `json:"name"`
		Script         string   `json:"script"`
		Args           []string `json:"args"`
		Stdin          string   `json:"stdin"`
		TimeoutSeconds int      `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}

	skillDir, err := m.resolveSkillDir(args.Name)
	if err != nil {
		return "", err
	}
	meta, err := m.inspectSkill(skillDir, args.Name)
	if err != nil {
		return "", fmt.Errorf("读取 Skill 元数据失败: %w", err)
	}
	if !meta.AllowExec {
		return "", fmt.Errorf("Skill %q 未在 SKILL.md frontmatter 中启用 allow_exec: true", args.Name)
	}

	scriptsRoot := filepath.Join(skillDir, "scripts")
	realScriptsRoot, err := filepath.EvalSymlinks(scriptsRoot)
	if err != nil {
		return "", fmt.Errorf("Skill %q 不存在 scripts 目录", args.Name)
	}
	realScriptsRoot = filepath.Clean(realScriptsRoot)
	if !isWithin(realScriptsRoot, skillDir) {
		return "", fmt.Errorf("拒绝执行：scripts 目录软链接越界")
	}

	cleanScript := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(args.Script)), "scripts/")
	if cleanScript == "" {
		return "", fmt.Errorf("script 参数不能为空")
	}
	scriptPath := filepath.Join(realScriptsRoot, filepath.FromSlash(cleanScript))
	realScript, err := filepath.EvalSymlinks(scriptPath)
	if err != nil {
		return "", fmt.Errorf("未找到脚本 %q: %w", args.Script, err)
	}
	realScript = filepath.Clean(realScript)
	if !isWithin(realScript, realScriptsRoot) {
		return "", fmt.Errorf("拒绝执行：脚本路径越界")
	}
	info, err := os.Stat(realScript)
	if err != nil || info.IsDir() {
		return "", fmt.Errorf("脚本路径无效: %s", args.Script)
	}

	bin, cmdArgs, err := m.buildCommand(realScript, args.Args, info)
	if err != nil {
		return "", err
	}

	timeout := m.execTimeout
	if args.TimeoutSeconds > 0 {
		reqTimeout := time.Duration(args.TimeoutSeconds) * time.Second
		if reqTimeout < timeout {
			timeout = reqTimeout
		}
	}

	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(execCtx, bin, cmdArgs...)
	cmd.Dir = skillDir
	if args.Stdin != "" {
		cmd.Stdin = strings.NewReader(args.Stdin)
	}

	stdoutBuf := &limitedBuffer{limit: m.maxOutputBytes}
	stderrBuf := &limitedBuffer{limit: m.maxOutputBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	start := time.Now()
	runErr := cmd.Run()
	durationMs := time.Since(start).Milliseconds()

	exitCode := 0
	timedOut := errors.Is(execCtx.Err(), context.DeadlineExceeded)
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else if timedOut {
			exitCode = -1
		} else {
			return "", fmt.Errorf("启动脚本失败: %w", runErr)
		}
	}

	res := map[string]any{
		"skill":       args.Name,
		"script":      cleanScript,
		"exit_code":   exitCode,
		"timed_out":   timedOut,
		"duration_ms": durationMs,
		"stdout":      stdoutBuf.String(),
		"stderr":      stderrBuf.String(),
		"truncated":   stdoutBuf.truncated || stderrBuf.truncated,
	}
	b, _ := json.MarshalIndent(res, "", "  ")
	return string(b), nil
}

func (m *Manager) buildCommand(realScript string, userArgs []string, info os.FileInfo) (string, []string, error) {
	ext := strings.ToLower(filepath.Ext(realScript))
	var candidates []string

	switch ext {
	case ".sh":
		candidates = []string{"bash", "sh"}
	case ".py":
		candidates = []string{"python3", "python"}
	case ".js", ".mjs":
		candidates = []string{"node"}
	case ".ps1":
		candidates = []string{"pwsh", "powershell"}
	case ".go":
		if _, ok := m.allowedInterpreters["go"]; ok {
			if bin, err := exec.LookPath("go"); err == nil {
				args := append([]string{"run", realScript}, userArgs...)
				return bin, args, nil
			}
		}
		return "", nil, fmt.Errorf("未允许或未找到 go 解释器")
	default:
		// 无扩展名或二进制脚本：仅在 Unix 具备可执行权限时直接执行
		if runtime.GOOS != "windows" && info.Mode()&0111 != 0 {
			return realScript, userArgs, nil
		}
		return "", nil, fmt.Errorf("不支持的脚本类型 %q，仅支持 .sh/.py/.js/.ps1/.go 或带执行权限的脚本", ext)
	}

	for _, name := range candidates {
		if _, ok := m.allowedInterpreters[name]; !ok {
			continue
		}
		if bin, err := exec.LookPath(name); err == nil {
			var cmdArgs []string
			if name == "pwsh" || name == "powershell" {
				cmdArgs = append([]string{"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", realScript}, userArgs...)
			} else {
				cmdArgs = append([]string{realScript}, userArgs...)
			}
			return bin, cmdArgs, nil
		}
	}
	return "", nil, fmt.Errorf("未找到已加入白名单且已安装的解释器来执行 %s (候选: %v)", filepath.Base(realScript), candidates)
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int64
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	remain := l.limit - int64(l.buf.Len())
	if remain <= 0 {
		l.truncated = true
		return origLen, nil
	}
	if int64(len(p)) > remain {
		l.buf.Write(p[:remain])
		l.truncated = true
		return origLen, nil
	}
	l.buf.Write(p)
	return origLen, nil
}

func (l *limitedBuffer) String() string {
	return l.buf.String()
}

func parseFrontmatter(content string) map[string]string {
	out := make(map[string]string)
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return out
	}
	rest := normalized[4:]
	endIdx := strings.Index(rest, "\n---")
	if endIdx < 0 {
		return out
	}
	block := rest[:endIdx]
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.TrimSpace(v)
		val = strings.Trim(val, `"'`)
		out[key] = val
	}
	return out
}

func isWithin(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}
