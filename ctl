#!/usr/bin/env bash
# 本机命令（12 §2.3）：把命令交给运行中的 bridge。例如 ./ctl status、./ctl chats、./ctl allow 3
# 自检：./ctl doctor（bridge 运行时为在线方式，不另开连接）
set -euo pipefail
cd "$(dirname "$0")"
DOCKER=(docker)
if ! docker info >/dev/null 2>&1 && sudo -n docker info >/dev/null 2>&1; then
  DOCKER=(sudo docker)
fi
dc() { "${DOCKER[@]}" compose --env-file deploy/versions.env --env-file runtime/compose.env "$@"; }
if [ "${1:-}" = "doctor" ]; then
  dc exec -T bridge bridge doctor -config /srv/config.toml -env /srv/.env
  exit $?
fi
dc exec -T bridge bridge ctl -config /srv/config.toml "$@"
