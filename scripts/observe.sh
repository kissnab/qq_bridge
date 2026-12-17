#!/usr/bin/env bash
# OBS-1 只读观测一键入口：通过本地 python:3-slim 只读挂载 runtime/bridge/data 生成 L0/L1 报告。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DAYS="7"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --days) DAYS="$2"; shift 2 ;;
    *) echo "用法: $0 [--days N]  (0 表示全历史，默认 7)" >&2; exit 2 ;;
  esac
done

STAMP="$(date +%Y%m%d-%H%M%S)"
OUT_DIR="$ROOT/runtime/observe/${STAMP}_${DAYS}d"
mkdir -p "$OUT_DIR"

docker run --rm --network none \
  -v "$ROOT/runtime/bridge/data:/data:ro" \
  -v "$ROOT/scripts/observe.py:/observe.py:ro" \
  -v "$OUT_DIR:/out" \
  python:3-slim python3 /observe.py --data-dir /data --out-dir /out --days "$DAYS"

echo "报告目录: $OUT_DIR"
