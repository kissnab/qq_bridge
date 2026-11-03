#!/usr/bin/env bash
# E01 补充：附加请求、输出上限
set -euo pipefail
cd "$(dirname "$0")"
LIB=../lib; OUT=out; WS=${V0_WS:?}
TOKEN=$(python3 -I -c 'import secrets;print(secrets.token_hex(16))')
cat > "$OUT/mcp2.json" <<JSON
{"mcpServers":{"bridge":{"type":"http","url":"http://127.0.0.1:18765/mcp","headers":{"Authorization":"Bearer $TOKEN"},"timeout":120000}}}
JSON
python3 -I $LIB/mcp_server.py --port 18765 --token "$TOKEN" --log "$OUT/server2.jsonl" 2>"$OUT/server2.err" &
SRV=$!; trap 'kill $SRV 2>/dev/null || true' EXIT; sleep 1
COMMON=(--model haiku --system-prompt-file "$PWD/identity.md" --tools "" --strict-mcp-config
        --mcp-config "$PWD/$OUT/mcp2.json" --setting-sources project
        --permission-mode dontAsk --allowedTools "mcp__bridge__*" --max-turns 8)
prompt() { printf '%s' "$1" > "$OUT/$2.prompt.txt"; echo "$OUT/$2.prompt.txt"; }
run() { python3 -I $LIB/run_claude.py --cwd "$WS" --out "$PWD/$OUT/$1" --prompt-file "$2" -- "${@:3}"; }
P='请调用 get_time 一次，然后只回复：完成'
for i in 1 2 3; do run b$i "$(prompt "$P" b$i)" "${COMMON[@]}"; done
for i in 1 2 3; do DISABLE_NON_ESSENTIAL_MODEL_CALLS=1 run c$i "$(prompt "$P" c$i)" "${COMMON[@]}"; done
L='请写一段大约 400 字的中文短文，介绍秋天。不要调用工具。'
run d1 "$(prompt "$L" d1)" "${COMMON[@]}"
CLAUDE_CODE_MAX_OUTPUT_TOKENS=60 run d2 "$(prompt "$L" d2)" "${COMMON[@]}"
