#!/usr/bin/env bash
# V0-b：构建并启动实验容器。用法：bash run.sh
set -euo pipefail
cd "$(dirname "$0")"
mkdir -p out/data
cp -L ~/.local/bin/claude out/claude
[ -f out/embed_secret ] || python3 -I -c 'import secrets;print(secrets.token_hex(16))' > out/embed_secret
export EMBED_SECRET=$(cat out/embed_secret)
docker compose build bridge
docker compose up -d
docker compose ps
