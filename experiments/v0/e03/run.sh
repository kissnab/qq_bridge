#!/usr/bin/env bash
# E03 MCP 返回图片。用法：V0_WS=<空目录> bash run.sh
set -euo pipefail
cd "$(dirname "$0")"
LIB=../lib; OUT=out; WS=${V0_WS:?}
printf '%s' '你是 c小姐，一个 AI。这是一次技术测试，请严格按指示回答。' > "$OUT/identity.md"
P='请调用 view_image 工具看一张图，然后回答：红色圆形有几个、蓝色正方形有几个、绿色三角形有几个、图中的数字是多少。只用一行回答，格式：红圆=?, 蓝方=?, 绿三角=?, 数字=?'
printf '%s' "$P" > "$OUT/prompt.txt"
for case in ctrl 800 1024 2000; do
  TOKEN=$(python3 -I -c 'import secrets;print(secrets.token_hex(16))')
  printf '{"mcpServers":{"bridge":{"type":"http","url":"http://127.0.0.1:18766/mcp","headers":{"Authorization":"Bearer %s"}}}}' "$TOKEN" > "$OUT/mcp_$case.json"
  IMG=(); [ "$case" != ctrl ] && IMG=(--image "$OUT/img_$case.png")
  python3 -I $LIB/mcp_server.py --port 18766 --token "$TOKEN" --log "$OUT/server_$case.jsonl" "${IMG[@]}" 2>/dev/null &
  SRV=$!; sleep 1
  python3 -I $LIB/run_claude.py --cwd "$WS" --out "$PWD/$OUT/r_$case" --prompt-file "$OUT/prompt.txt" -- \
    --model sonnet --system-prompt-file "$PWD/$OUT/identity.md" --tools "" --strict-mcp-config \
    --mcp-config "$PWD/$OUT/mcp_$case.json" --setting-sources project --permission-mode dontAsk \
    --allowedTools "mcp__bridge__*" --max-turns 4
  kill $SRV; wait $SRV 2>/dev/null || true
done
