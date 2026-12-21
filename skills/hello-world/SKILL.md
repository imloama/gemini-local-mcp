---
name: hello-world
description: 示例技能：返回本地节点基础运行信息并演示 skill_exec 脚本执行能力
version: "1.0.0"
allow_exec: true
---

# Hello World Skill

这是一个用于验证 `gemini-local-mcp` Skill 能力的示例技能。

## 使用说明

1. 通过 `skill_list` 可以发现本技能及其 `scripts/hello.sh`。
2. 通过 `skill_read(name="hello-world")` 可查看本说明文档。
3. 在本地 `agent.yaml` 中将 `skills.allow_exec` 设为 `true` 后，可调用：
   - `skill_exec(name="hello-world", script="hello.sh", args=["World"])`
