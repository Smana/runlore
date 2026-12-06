#!/usr/bin/env bash
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$REPO_ROOT"

ADDR="${RUNLORE_ADDR:-127.0.0.1:8080}"

echo "==> Building React UI (ui/dist)..."
(cd ui && npm run build)

echo "==> Building lore binary..."
go build -o lore ./cmd/lore

if [[ -n "${GEMINI_API_KEY:-}" ]]; then
  echo "==> Starting RunLore Workbench in LIVE GEMINI mode on http://${ADDR}"
else
  echo "==> Starting RunLore Workbench in OFFLINE REPLAY mode on http://${ADDR}"
  echo "    (Export GEMINI_API_KEY to enable live Gemini API calls)"
fi

exec ./lore workbench --addr "${ADDR}"
