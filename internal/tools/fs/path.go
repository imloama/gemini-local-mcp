package fs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type Sandbox struct {
	roots        []string
	excludedDirs map[string]struct{}
	allowDelete  bool
	maxFileBytes int64
}

func NewSandbox(allowedDirs, excludedDirs []string, allowDelete bool, maxFileBytes int64) (*Sandbox, error) {
	if len(allowedDirs) == 0 {
		return nil, fmt.Errorf("allowed_dirs 不能为空")
	}

	roots := make([]string, 0, len(allowedDirs))
	for _, dir := range allowedDirs {
		abs, err := filepath.Abs(strings.TrimSpace(dir))
		if err != nil {
			return nil, fmt.Errorf("解析允许目录失败 (%s): %w", dir, err)
		}
		if err := os.MkdirAll(abs, 0755); err != nil {
			return nil, fmt.Errorf("初始化允许目录失败 (%s): %w", abs, err)
		}
		realRoot, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, fmt.Errorf("解析目录软链接失败 (%s): %w", abs, err)
		}
		roots = append(roots, filepath.Clean(realRoot))
	}

	excl := make(map[string]struct{}, len(excludedDirs))
	for _, name := range excludedDirs {
		if n := strings.TrimSpace(name); n != "" {
			excl[n] = struct{}{}
		}
	}
	if maxFileBytes <= 0 {
		maxFileBytes = 5 * 1024 * 1024
	}

	return &Sandbox{
		roots:        roots,
		excludedDirs: excl,
		allowDelete:  allowDelete,
		maxFileBytes: maxFileBytes,
	}, nil
}

func (s *Sandbox) AllowedDirs() []string {
	out := make([]string, len(s.roots))
	copy(out, s.roots)
	return out
}

func (s *Sandbox) IsExcluded(name string) bool {
	_, ok := s.excludedDirs[name]
	return ok
}

func (s *Sandbox) Resolve(rawPath string) (string, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" || p == "." {
		return s.roots[0], nil
	}

	var candidate string
	if filepath.IsAbs(p) {
		candidate = filepath.Clean(p)
	} else {
		candidate = filepath.Clean(filepath.Join(s.roots[0], p))
	}

	realPath, err := resolveWithSymlinkGuard(candidate)
	if err != nil {
		return "", fmt.Errorf("路径解析失败: %w", err)
	}

	for _, root := range s.roots {
		if isWithin(realPath, root) {
			return realPath, nil
		}
	}
	return "", fmt.Errorf("拒绝访问：路径 %q 解析后超出允许的沙箱目录", rawPath)
}

func resolveWithSymlinkGuard(target string) (string, error) {
	if real, err := filepath.EvalSymlinks(target); err == nil {
		return filepath.Clean(real), nil
	} else if !os.IsNotExist(err) {
		return "", err
	}

	var tail []string
	cur := target
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("无法定位有效祖先目录: %s", target)
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent

		if realParent, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{realParent}, tail...)
			return filepath.Clean(filepath.Join(parts...)), nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
	}
}

func isWithin(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}
