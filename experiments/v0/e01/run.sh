#!/usr/bin/env bash
# E01 完整配置跑通。用法：bash run.sh
set -euo pipefail
cd "$(dirname "$0")"
LIB=../lib
OUT=out
WS=${V0_WS:?需要设置 V0_WS 为一个空的工作目录}
mkdir -p "$OUT"
TOKEN=$(python3 -I -c 'import secrets;print(secrets.token_hex(16))')
cat > "$OUT/mcp.json" <<JSON
{"mcpServers":{"bridge":{"type":"http","url":"http://127.0.0.1:18765/mcp","headers":{"Authorization":"Bearer $TOKEN"},"timeout":120000}}}
JSON
: > "$OUT/server.jsonl"
python3 -I $LIB/mcp_server.py --port 18765 --token "$TOKEN" --log "$OUT/server.jsonl" 2>"$OUT/server.err" &
SRV=$!
trap 'kill $SRV 2>/dev/null || true' EXIT
sleep 1

COMMON=(--model haiku --system-prompt-file "$PWD/identity.md" --tools "" --strict-mcp-config
        --mcp-config "$PWD/$OUT/mcp.json" --setting-sources project
        --permission-mode dontAsk --allowedTools "mcp__bridge__*" --max-turns 8)

prompt() { printf '%s' "$1" > "$OUT/$2.prompt.txt"; echo "$OUT/$2.prompt.txt"; }
run() { python3 -I $LIB/run_claude.py --cwd "$WS" --out "$PWD/$OUT/$1" --prompt-file "$2" -- "${@:3}"; }
sid() { python3 -I -c 'import json,sys;print(json.load(open(sys.argv[1]))["session_id"])' "$OUT/$1.meta.json"; }

run a1 "$(prompt '请调用 note 工具记下“测试一”。完成后只回复一个字：好' a1)" "${COMMON[@]}"
run a2 "$(prompt '请依次调用 get_time 三次，每次单独调用，然后只回复：完成' a2)" "${COMMON[@]}" --resume "$(sid a1)"
run a3 "$(prompt '请依次调用 get_time 三次，每次单独调用，然后只回复：完成' a3)" "${COMMON[@]}"
run a4 "$(prompt '请调用 slow 工具，seconds 设为 40，完成后只回复：好' a4)" "${COMMON[@]}"
CLAUDE_CODE_MAX_OUTPUT_TOKENS=300 run a5 "$(prompt '只回复一个字：好' a5)" "${COMMON[@]}"
# 不带认证的请求应被拒绝
curl -s -o /dev/null -w 'unauth_status=%{http_code}\n' --noproxy '*' -X POST http://127.0.0.1:18765/mcp -d '{}' || true
