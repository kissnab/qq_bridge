#!/usr/bin/env bash
# 一键安装（12 §10.1）。在 WSL 中的项目目录运行：bash deploy/install.sh
# 可以重复执行：已有的身份、关系网、凭证、配置和数据库都不覆盖，随机令牌不重新生成。
# 运行时的文件都放在 runtime/ 下：runtime/bridge/、runtime/napcat/ 各是一个容器挂载的内容。
#   --update-token   更换 Claude 订阅令牌（12 §6.3），之后重启 bridge
#   --no-start       只准备目录和配置，不构建、不启动容器
# 不在终端显示任何令牌的值。
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT=$(pwd)
# 运行时的文件都在 runtime/ 下，每个容器一个子目录（12 §8.1）
RT=runtime
B=$RT/bridge
N=$RT/napcat
ENVF=$B/.env
CFG=$B/config.toml
CENV=$RT/compose.env

say()  { printf '\n== %s\n' "$*"; }
warn() { printf '[警告] %s\n' "$*"; }
die()  { printf '[失败] %s\n' "$*" >&2; exit 1; }
dc()   { docker compose --env-file deploy/versions.env --env-file "$CENV" "$@"; }
rand() { od -An -N24 -tx1 /dev/urandom | tr -d ' \n'; }

env_get() { [ -f "$ENVF" ] && grep -E "^$1=" "$ENVF" | tail -1 | cut -d= -f2- || true; }
env_set() { # 只在没有这个键时追加，不改已有的值
  if ! grep -qE "^$1=" "$ENVF" 2>/dev/null; then printf '%s=%s\n' "$1" "$2" >> "$ENVF"; fi
}
env_replace() { # 只用于 --update-token
  local tmp; tmp=$(mktemp "$ROOT/$B/.env.XXXXXX"); chmod 600 "$tmp"
  grep -vE "^$1=" "$ENVF" > "$tmp" || true
  printf '%s=%s\n' "$1" "$2" >> "$tmp"
  mv "$tmp" "$ENVF"
}

read_token() {
  local t
  printf '粘贴 claude setup-token 生成的订阅令牌（不会显示）：'
  IFS= read -rs t; echo
  [ -n "$t" ] || die "没有输入令牌"
  env_replace CLAUDE_CODE_OAUTH_TOKEN "$t"
  env_replace CLAUDE_TOKEN_ISSUED_AT "$(date +%F)"
  echo "已写入 $ENVF，并记下日期 $(date +%F)（用于到期提醒）"
}

if [ "${1:-}" = "--update-token" ]; then
  [ -f "$ENVF" ] || die "还没有安装：先运行 bash deploy/install.sh"
  read_token
  dc restart bridge
  echo "bridge 已重启。在维护者私聊中发 /check 确认令牌可用（P1）"
  exit 0
fi
NO_START=0; [ "${1:-}" = "--no-start" ] && NO_START=1

say "1. 检查环境"
case "$ROOT" in /mnt/*) die "项目目录不能在 /mnt 下（概要设计 §1.1），请放在 WSL 自己的文件系统中";; esac
command -v docker >/dev/null || die "找不到 docker：请在 Docker Desktop 中为这个发行版打开 WSL 集成"
docker info >/dev/null 2>&1 || die "无法连接 Docker：请确认 Docker Desktop 正在运行"
docker compose version >/dev/null 2>&1 || die "找不到 docker compose"
[ -n "${ANTHROPIC_API_KEY+x}" ] && warn "当前 shell 中有 ANTHROPIC_API_KEY；容器中不会传入，但请确认这是有意的"
echo "通过"

say "2. 目录"
mkdir -p "$B/data" "$B/mind" "$B/identity" "$B/relations/people" "$B/relations/groups" "$N/config" "$N/qq"
chmod 700 "$B/data"
echo "通过"

say "3. 配置"
if [ ! -f "$CFG" ]; then
  cp deploy/config.example.toml "$CFG"
  read -rp "她的 QQ 号：" SELF_QQ
  read -rp "维护者的 QQ 号：" MAINT_QQ
  [[ "$SELF_QQ" =~ ^[0-9]{5,12}$ && "$MAINT_QQ" =~ ^[0-9]{5,12}$ ]] || die "QQ 号格式不对"
  sed -i "s/^self_qq = 0 .*/self_qq = $SELF_QQ          # 她的 QQ 号/; s/^maintainer_qq = 0 .*/maintainer_qq = $MAINT_QQ    # 维护者的 QQ 号：权限只认这个号码/" "$CFG"
  echo "已生成 $CFG"
else
  echo "$CFG 已存在，不修改"
fi
SELF_QQ=$(grep -E '^self_qq' "$CFG" | head -1 | sed -E 's/[^0-9]*([0-9]+).*/\1/')
[ -n "$SELF_QQ" ] && [ "$SELF_QQ" != "0" ] || die "$CFG 中的 self_qq 没有填写"
if [ ! -f "$CENV" ]; then
  read -rp "Windows 上代理客户端的端口 [10809]：" PORT
  printf 'PROXY_PORT=%s\nNAPCAT_ACCOUNT=%s\n' "${PORT:-10809}" "$SELF_QQ" > "$CENV"
  echo "已生成 $CENV"
else
  echo "$CENV 已存在，不修改"
fi

say "4. 凭证"
( umask 077; touch "$ENVF" )
chmod 600 "$ENVF"
if [ -z "$(env_get ONEBOT_TOKEN)" ]; then env_set ONEBOT_TOKEN "$(rand)"; echo "已生成 OneBot 令牌（随机，不使用默认值）"; else echo "OneBot 令牌已存在"; fi
if [ -z "$(env_get CLAUDE_CODE_OAUTH_TOKEN)" ]; then
  read -rp "现在填入 Claude 订阅令牌吗？P0 不需要，也可以以后用 --update-token 填入 [y/N]：" yn
  [[ "$yn" =~ ^[Yy]$ ]] && read_token
else
  echo "订阅令牌已存在"
fi

say "5. NapCat 配置"
ONEBOT_TOKEN=$(env_get ONEBOT_TOKEN)
OB=$N/config/onebot11_${SELF_QQ}.json
if [ ! -f "$OB" ]; then
  ( umask 077; cat > "$OB" <<JSON
{
  "network": {
    "httpServers": [], "httpSseServers": [], "httpClients": [],
    "websocketServers": [{
      "name": "bridge", "enable": true, "host": "0.0.0.0", "port": 3001,
      "messagePostFormat": "array", "reportSelfMessage": true,
      "token": "${ONEBOT_TOKEN}", "enableForcePush": true, "debug": false, "heartInterval": 30000
    }],
    "websocketClients": [], "plugins": []
  },
  "musicSignUrl": "", "enableLocalFile2Url": false, "parseMultMsg": false
}
JSON
  )
  echo "已生成 $OB"
else
  grep -q '"messagePostFormat": *"array"' "$OB" || warn "$OB 中 messagePostFormat 不是 array"
  grep -q '"reportSelfMessage": *true' "$OB" || warn "$OB 中 reportSelfMessage 不是 true"
  grep -q "\"token\": *\"${ONEBOT_TOKEN}\"" "$OB" || warn "$OB 中的令牌与 $ENVF 中的 ONEBOT_TOKEN 不一致"
  echo "$OB 已存在，只检查，不覆盖"
fi
NC=$N/config/napcat_${SELF_QQ}.json
if [ ! -f "$NC" ]; then
  cat > "$NC" <<'JSON'
{ "fileLog": false, "consoleLog": true, "fileLogLevel": "debug", "consoleLogLevel": "warn" }
JSON
  echo "已生成 $NC（日志级别 warn：info 会把消息正文打进容器日志，E08）"
else
  grep -q '"consoleLogLevel": *"warn"' "$NC" || warn "$NC 中 consoleLogLevel 不是 warn：info 会把消息正文打进容器日志（E08）"
fi
if [ ! -f "$N/config/webui.json" ]; then
  ( umask 077; printf '{ "host": "::", "port": 6099, "token": "%s", "loginRate": 10 }\n' "$(rand)" > "$N/config/webui.json" )
  echo "已生成扫码页的登录令牌（随机），保存在 $N/config/webui.json"
fi

if [ "$NO_START" = 1 ]; then echo; echo "已按 --no-start 结束"; exit 0; fi

say "6. 构建和启动"
# Claude Code 固定版本：从本机的安装中拷入构建目录（12 §8.3、V0 E11）
CLAUDE_VERSION=$(grep -E '^CLAUDE_VERSION=' deploy/versions.env | cut -d= -f2)
mkdir -p deploy/vendor
SRC="$HOME/.local/share/claude/versions/$CLAUDE_VERSION"
if [ ! -x deploy/vendor/claude ] || [ "$(deploy/vendor/claude --version 2>/dev/null | cut -d' ' -f1)" != "$CLAUDE_VERSION" ]; then
  [ -x "$SRC" ] || die "本机没有 Claude Code $CLAUDE_VERSION（$SRC）。请先安装这个版本，或修改 deploy/versions.env"
  cp "$SRC" deploy/vendor/claude
fi
echo "Claude Code $CLAUDE_VERSION"
dc build bridge
dc up -d
echo "等待 bridge 启动……"
for _ in $(seq 1 30); do
  dc exec -T bridge bridge health -config /srv/config.toml >/dev/null 2>&1 && break
  sleep 2
done

say "7. 自检"
dc exec -T bridge bridge doctor -config /srv/config.toml -env /srv/.env || true

say "8. 还需要你手动完成"
cat <<TXT
1. 在 Windows 浏览器打开 http://127.0.0.1:6099 扫码登录 QQ。
   扫码页的登录令牌在 $N/config/webui.json 的 token 字段（不要发给别人）。
   如果账号刚掉线过，先等一段时间再扫码（E08）。
2. 在 Windows 代理客户端中为 QQ 和腾讯的域名设置直连规则，
   然后用代理客户端的连接日志确认 NapCat 的连接走直连，再在手机 QQ 中看登录地点（T-34）。
3. 登录后在维护者私聊中发 /chats 查看会话，用 /allow <编号> 逐个准入（01 §5.2）。
   本机也可以用：./ctl chats、./ctl allow 3、./ctl status、./ctl doctor
TXT
