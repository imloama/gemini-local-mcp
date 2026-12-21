#!/usr/bin/env bash
set -euo pipefail

NAME="${1:-MCP User}"
echo "Hello, ${NAME}!"
echo "Host: $(hostname)"
echo "Date: $(date -Iseconds 2>/dev/null || date)"
echo "Workdir: $(pwd)"
