#!/usr/bin/env bash
# Build (optional) and start claude-code-bridge on macOS / Linux.
#
#   ./scripts/start-bridge.sh --build
#   ./scripts/start-bridge.sh --code-model sonnet --effort medium --port 9898
set -euo pipefail

BUILD=0
PORT=9898
CODE_MODEL=opus          # opus | sonnet | haiku | full model ID
EFFORT=high              # low | medium | high | xhigh | max
MAX_TURNS=12

while [ $# -gt 0 ]; do
  case "$1" in
    --build)       BUILD=1; shift ;;
    --port)        PORT="$2"; shift 2 ;;
    --code-model)  CODE_MODEL="$2"; shift 2 ;;
    --effort)      EFFORT="$2"; shift 2 ;;
    --max-turns)   MAX_TURNS="$2"; shift 2 ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
BRIDGE="$ROOT/bridge"

command -v claude >/dev/null 2>&1 || { echo "[fail ] 'claude' CLI not found on PATH. Install Claude Code and sign in first." >&2; exit 1; }

if [ "$BUILD" -eq 1 ] || [ ! -x "$BRIDGE" ]; then
  command -v go >/dev/null 2>&1 || { echo "[fail ] Go 1.26+ is required to build." >&2; exit 1; }
  echo "[start] Building bridge ..."
  ( cd "$ROOT" && go build -o bridge ./cmd/bridge )
  echo "[ ok  ] Built $BRIDGE"
fi

# Stop a previous instance started from this repo.
pkill -f "$BRIDGE -code-mode" 2>/dev/null || true
sleep 0.5

echo "[start] Starting bridge on 0.0.0.0:$PORT (code mode, model=$CODE_MODEL, effort=$EFFORT)..."
"$BRIDGE" -code-mode -addr "0.0.0.0:$PORT" -code-model "$CODE_MODEL" -effort "$EFFORT" -max-turns "$MAX_TURNS" &
PID=$!

# Health check.
ok=0
for _ in $(seq 1 40); do
  if curl -fsS "http://localhost:$PORT/health" >/dev/null 2>&1; then ok=1; break; fi
  sleep 0.7
done

echo
if [ "$ok" -eq 1 ]; then echo "[ ok  ] Bridge healthy, listening on 0.0.0.0:$PORT  (PID $PID)"
else echo "[warn ] Health check timed out (PID $PID); it may still be starting."; fi
echo "  Base URL for clients : http://<this-machine-ip>:$PORT/v1   (model: claude-code)"
echo "  Stop it              : kill $PID"
