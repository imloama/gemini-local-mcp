package fs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSandboxResolveAndGuard(t *testing.T) {
	base := t.TempDir()
	allowed := filepath.Join(base, "allowed")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(allowed, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}

	sb, err := NewSandbox([]string{allowed}, []string{".git"}, false, 1024*1024)
	if err != nil {
		t.Fatalf("NewSandbox failed: %v", err)
	}

	// 1. 允许内部未创建的新文件
	if _, err := sb.Resolve("nested/newfile.txt"); err != nil {
		t.Fatalf("expected nested new file to be allowed, got: %v", err)
	}

	// 2. 拦截 ../ 路径穿越
	if _, err := sb.Resolve("../outside/secret.txt"); err == nil {
		t.Fatalf("expected ../ traversal to be blocked")
	}

	// 3. 拦截指向外部目录的软链接
	secretFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("top-secret"), 0644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(allowed, "escape_link")
	if err := os.Symlink(outside, linkPath); err == nil {
		if _, err := sb.Resolve("escape_link/secret.txt"); err == nil {
			t.Fatalf("expected symlink escape to be blocked")
		}
	}
}
