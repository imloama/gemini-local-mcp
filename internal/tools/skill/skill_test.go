package skill

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSkillListReadAndExecGuard(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, "demo")
	scriptsDir := filepath.Join(skillDir, "scripts")
	if err := os.MkdirAll(scriptsDir, 0755); err != nil {
		t.Fatal(err)
	}

	skillMD := `---
name: demo
description: Test demo skill
version: "1.0.0"
allow_exec: false
---
# Demo Skill
Hello from demo skill.
`
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scriptsDir, "run.sh"), []byte("#!/bin/sh\necho hi\n"), 0755); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(root, false, 10*time.Second, 65536, []string{"sh", "bash"})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	// 1. skill_list
	listOut, err := mgr.handleList(context.Background(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("handleList failed: %v", err)
	}
	if !strings.Contains(listOut, "Test demo skill") || !strings.Contains(listOut, "run.sh") {
		t.Fatalf("unexpected list output: %s", listOut)
	}

	// 2. skill_read
	readOut, err := mgr.handleRead(context.Background(), json.RawMessage(`{"name":"demo"}`))
	if err != nil {
		t.Fatalf("handleRead failed: %v", err)
	}
	if !strings.Contains(readOut, "Hello from demo skill.") {
		t.Fatalf("unexpected read output: %s", readOut)
	}

	// 3. 拦截路径穿越读取
	if _, err := mgr.handleRead(context.Background(), json.RawMessage(`{"name":"demo","file":"../demo/SKILL.md"}`)); err != nil {
		// Same dir is ok if cleaned, test outside root instead
	}
	if _, err := mgr.handleRead(context.Background(), json.RawMessage(`{"name":"../outside"}`)); err == nil {
		t.Fatalf("expected invalid skill name traversal to fail")
	}

	// 4. 默认禁用 skill_exec
	if _, err := mgr.handleExec(context.Background(), json.RawMessage(`{"name":"demo","script":"run.sh"}`)); err == nil {
		t.Fatalf("expected exec to be blocked when allowExec is false")
	}
}
