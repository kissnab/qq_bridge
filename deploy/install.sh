#!/usr/bin/env bash
# 一键安装（Linux / WSL 通用）。在项目根目录运行：
#   bash deploy/install.sh                    # 默认部署 LLBot + PMHQ（有头模式）+ websearch + bridge
#   bash deploy/install.sh --backend napcat   # 如需回退到 NapCat
#   bash deploy/install.sh --update-token     # 更换 Claude 订阅令牌，之后重启 bridge
#   bash deploy/install.sh --no-start         # 只准备目录和配置，不构建、不启动容器
# 支持非交互环境变量：SELF_QQ、MAINT_QQ、PROXY_PORT、PMHQ_AUTH_TOKEN、QQ_BACKEND。
# 可以重复执行：已有的身份、关系网、凭证、配置和数据库都不覆盖，随机令牌不重新生成。
# 不在终端显示任何令牌的值。
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT=$(pwd)
RT=runtime
B=$RT/bridge
L=$RT/llbot
N=$RT/napcat
ENVF=$B/.env
CFG=$B/config.toml
CENV=$RT/compose.env

say()  { printf '\n== %s\n' "$*"; }
warn() { printf '[警告] %s\n' "$*"; }
die()  { printf '[失败] %s\n' "$*" >&2; exit 1; }
rand() { od -An -N24 -tx1 /dev/urandom | tr -d ' \n'; }

DOCKER=(docker)
if ! docker info >/dev/null 2>&1; then
  if sudo -n docker info >/dev/null 2>&1; then
    DOCKER=(sudo docker)
  fi
fi
dc() { "${DOCKER[@]}" compose --env-file deploy/versions.env --env-file "$CENV" "$@"; }

env_get() { [ -f "$ENVF" ] && grep -E "^$1=" "$ENVF" | tail -1 | cut -d= -f2- || true; }
env_set() {
  if ! grep -qE "^$1=" "$ENVF" 2>/dev/null; then printf '%s=%s\n' "$1" "$2" >> "$ENVF"; fi
}
env_replace() {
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

cenv_get() { [ -f "$CENV" ] && grep -E "^$1=" "$CENV" | tail -1 | cut -d= -f2- || true; }
cenv_replace() {
  local tmp; tmp=$(mktemp "$ROOT/$RT/compose.env.XXXXXX"); chmod 600 "$tmp"
  if [ -f "$CENV" ]; then grep -vE "^$1=" "$CENV" > "$tmp" || true; fi
  printf '%s=%s\n' "$1" "$2" >> "$tmp"
  mv "$tmp" "$CENV"
  chmod 600 "$CENV"
}

BACKEND="llbot"
BACKEND_EXPLICIT=0
if [ -n "${QQ_BACKEND:-}" ]; then
  BACKEND="$QQ_BACKEND"
  BACKEND_EXPLICIT=1
fi
NO_START=0
UPDATE_TOKEN=0
while [ $# -gt 0 ]; do
  case "$1" in
    --update-token) UPDATE_TOKEN=1; shift ;;
    --no-start) NO_START=1; shift ;;
    --backend) BACKEND="${2:?缺少 --backend 参数}"; BACKEND_EXPLICIT=1; shift 2 ;;
    --backend=*) BACKEND="${1#*=}"; BACKEND_EXPLICIT=1; shift ;;
    *) die "未知参数：$1" ;;
  esac
done
if [ "$BACKEND_EXPLICIT" = 0 ] && [ -f "$CENV" ]; then
  EXISTING_PROFILE=$(cenv_get COMPOSE_PROFILES)
  if [ -n "$EXISTING_PROFILE" ]; then
    BACKEND="$EXISTING_PROFILE"
  else
    # 既有 NapCat 安装（runtime/compose.env 尚无 COMPOSE_PROFILES）默认迁移为 napcat，避免升级后静默断开 QQ（C05）
    BACKEND="napcat"
  fi
fi
case "$BACKEND" in llbot|napcat) ;; *) die "不支持的 --backend：$BACKEND（可选 llbot 或 napcat）" ;; esac

if [ "$UPDATE_TOKEN" = 1 ]; then
  [ -f "$ENVF" ] || die "还没有安装：先运行 bash deploy/install.sh"
  read_token
  dc restart bridge
  echo "bridge 已重启。在维护者私聊中发 /check 确认令牌可用（P1）"
  exit 0
fi

say "1. 检查环境（后端：$BACKEND）"
case "$ROOT" in /mnt/*) die "项目目录不能在 /mnt 下（概要设计 §1.1），请放在 Linux/WSL 自己的文件系统中";; esac
command -v docker >/dev/null || die "找不到 docker：请安装 Docker 或在 Docker Desktop 中打开 WSL 集成"
"${DOCKER[@]}" info >/dev/null 2>&1 || die "无法连接 Docker：请确认 Docker 正在运行（或当前用户在 docker 组）"
"${DOCKER[@]}" compose version >/dev/null 2>&1 || die "找不到 docker compose"
[ -n "${ANTHROPIC_API_KEY+x}" ] && warn "当前 shell 中有 ANTHROPIC_API_KEY；容器中不会传入，但请确认这是有意的"
echo "通过"

say "2. 目录"
mkdir -p "$B/data" "$B/mind" "$B/identity" "$B/relations/people" "$B/relations/groups" "$R/webui"
if [ "$BACKEND" = "llbot" ]; then
  mkdir -p "$L/qq" "$L/data"
else
  mkdir -p "$N/config" "$N/qq"
fi
chmod 700 "$B/data" "$R/webui"
echo "通过"

say "3. 配置"
if [ ! -f "$CFG" ]; then
  cp deploy/config.example.toml "$CFG"
  if [ -z "${SELF_QQ:-}" ]; then read -rp "她的 QQ 号：" SELF_QQ; fi
  if [ -z "${MAINT_QQ:-}" ]; then read -rp "维护者的 QQ 号：" MAINT_QQ; fi
  [[ "$SELF_QQ" =~ ^[0-9]{5,12}$ && "$MAINT_QQ" =~ ^[0-9]{5,12}$ ]] || die "QQ 号格式不对"
  sed -i "s/^self_qq = 0 .*/self_qq = $SELF_QQ          # 她的 QQ 号/; s/^maintainer_qq = 0 .*/maintainer_qq = $MAINT_QQ    # 维护者的 QQ 号：权限只认这个号码/" "$CFG"
  if [ "$BACKEND" = "napcat" ]; then
    sed -i 's|ws://llbot:3001|ws://napcat:3001|g' "$CFG"
  fi
  echo "已生成 $CFG"
else
  echo "$CFG 已存在，不修改"
fi
SELF_QQ=$(grep -E '^self_qq' "$CFG" | head -1 | sed -E 's/[^0-9]*([0-9]+).*/\1/')
[ -n "$SELF_QQ" ] && [ "$SELF_QQ" != "0" ] || die "$CFG 中的 self_qq 没有填写"

if [ ! -f "$CENV" ]; then
  if [ -z "${PROXY_PORT:-}" ]; then
    read -rp "宿主机代理端口 [10808]：" PROXY_PORT
    PROXY_PORT="${PROXY_PORT:-10808}"
  fi
  (
    umask 077
    if [ "$BACKEND" = "llbot" ]; then
      printf 'COMPOSE_PROFILES=llbot\nPROXY_PORT=%s\nLLBOT_ACCOUNT=%s\nPMHQ_AUTH_TOKEN=%s\n' \
        "$PROXY_PORT" "$SELF_QQ" "${PMHQ_AUTH_TOKEN:-}" > "$CENV"
    else
      printf 'COMPOSE_PROFILES=napcat\nPROXY_PORT=%s\nNAPCAT_ACCOUNT=%s\n' \
        "$PROXY_PORT" "$SELF_QQ" > "$CENV"
    fi
  )
  chmod 600 "$CENV"
  echo "已生成 $CENV（权限 600）"
else
  chmod 600 "$CENV"
  CUR_PROFILE=$(cenv_get COMPOSE_PROFILES)
  CENV_CHANGED=0
  if [ -z "$CUR_PROFILE" ]; then
    cenv_replace COMPOSE_PROFILES "$BACKEND"
    CENV_CHANGED=1
    echo "已为既有 $CENV 补齐 COMPOSE_PROFILES=$BACKEND（保留既有账号与代理设置）"
  elif [ "$BACKEND_EXPLICIT" = 1 ] && [ "$CUR_PROFILE" != "$BACKEND" ]; then
    cenv_replace COMPOSE_PROFILES "$BACKEND"
    CENV_CHANGED=1
    echo "已切换 $CENV 的 COMPOSE_PROFILES：$CUR_PROFILE -> $BACKEND（保留既有账号与凭证）"
  fi

  # 确定最终后端后统一补齐缺失的后端专属字段，保留已有账号与非空令牌（C05）
  if [ "$BACKEND" = "llbot" ]; then
    if [ -z "$(cenv_get LLBOT_ACCOUNT)" ]; then
      cenv_replace LLBOT_ACCOUNT "$SELF_QQ"
      CENV_CHANGED=1
    fi
    if ! grep -qE '^PMHQ_AUTH_TOKEN=' "$CENV" 2>/dev/null; then
      cenv_replace PMHQ_AUTH_TOKEN "${PMHQ_AUTH_TOKEN:-}"
      CENV_CHANGED=1
    elif [ -z "$(cenv_get PMHQ_AUTH_TOKEN)" ] && [ -n "${PMHQ_AUTH_TOKEN:-}" ]; then
      cenv_replace PMHQ_AUTH_TOKEN "$PMHQ_AUTH_TOKEN"
      CENV_CHANGED=1
    fi
  else
    if [ -z "$(cenv_get NAPCAT_ACCOUNT)" ]; then
      cenv_replace NAPCAT_ACCOUNT "$SELF_QQ"
      CENV_CHANGED=1
    fi
  fi
  if [ "$CENV_CHANGED" = 0 ]; then
    echo "$CENV 已存在，不修改（已确保权限 600）"
  fi
fi

# 仅检查 [onebot] 下实际生效的非注释 url 行是否与当前所选后端一致（不匹配模板注释）
if [ -f "$CFG" ]; then
  ONEBOT_URL=$(awk '/^\[onebot\]/{in_ob=1;next} /^\[/{in_ob=0} in_ob && /^[[:space:]]*url[[:space:]]*=/{sub(/#.*/,""); print; exit}' "$CFG")
  if [ "$BACKEND" = "llbot" ] && printf '%s' "$ONEBOT_URL" | grep -qE 'ws://napcat:'; then
    warn "$CFG 中的 [onebot].url 仍指向 ws://napcat:，但当前后端为 llbot；如需切换，请改为 ws://llbot:3001"
  elif [ "$BACKEND" = "napcat" ] && printf '%s' "$ONEBOT_URL" | grep -qE 'ws://llbot:'; then
    warn "$CFG 中的 [onebot].url 仍指向 ws://llbot:，但当前后端为 napcat；如需切换，请改为 ws://napcat:3001"
  fi
fi

say "4. 凭证"
( umask 077; touch "$ENVF" )
chmod 600 "$ENVF"
if [ -z "$(env_get ONEBOT_TOKEN)" ]; then env_set ONEBOT_TOKEN "$(rand)"; echo "已生成 OneBot 令牌（随机，不使用默认值）"; else echo "OneBot 令牌已存在"; fi
if [ -z "$(env_get CLAUDE_CODE_OAUTH_TOKEN)" ]; then
  if [ -t 0 ]; then
    read -rp "现在填入 Claude 订阅令牌吗？P0 不需要，也可以以后用 --update-token 填入 [y/N]：" yn
    [[ "$yn" =~ ^[Yy]$ ]] && read_token
  else
    echo "跳过 Claude 订阅令牌（非交互模式，可稍后用 --update-token 填入）"
  fi
else
  echo "订阅令牌已存在"
fi

say "5. 协议端配置（$BACKEND）"
ONEBOT_TOKEN=$(env_get ONEBOT_TOKEN)
if [ "$BACKEND" = "llbot" ]; then
  LL_INST=$L/data/instances/default
  LL_PLUGINS=$L/data/plugins
  LL_NT_DATA=$L/data/plugin-data/@luckylillia-dev+plugin-nt-protocol
  mkdir -p "$LL_INST" "$LL_PLUGINS" "$LL_NT_DATA"

  if [ ! -d "$LL_PLUGINS/@luckylillia-dev/plugin-onebot11" ]; then
    if [ -f deploy/vendor/llbot-plugins.tar.gz ]; then
      tar -xzf deploy/vendor/llbot-plugins.tar.gz -C "$LL_PLUGINS"
      echo "已解压预置 LLBot 插件包（NTQQ 协议 + OneBot 11）到 $LL_PLUGINS"
    else
      warn "未找到 deploy/vendor/llbot-plugins.tar.gz，启动后需在 LLBot WebUI 插件市场手动安装 NTQQ 和 OneBot 11 插件"
    fi
  else
    echo "LLBot 插件目录已存在，不覆盖"
  fi

  if [ ! -f "$LL_INST/settings.json" ] && [ -f deploy/llbot/settings.json ]; then
    cp deploy/llbot/settings.json "$LL_INST/settings.json"
    echo "已生成 $LL_INST/settings.json"
  fi

  LL_PJ=$LL_INST/plugins.json
  if [ ! -f "$LL_PJ" ]; then
    [ -f deploy/llbot/plugins.json.tmpl ] || die "缺少模板 deploy/llbot/plugins.json.tmpl"
    ( umask 077; sed -e "s/__SELF_QQ__/${SELF_QQ}/g" -e "s/__ONEBOT_TOKEN__/${ONEBOT_TOKEN}/g" \
      deploy/llbot/plugins.json.tmpl > "$LL_PJ" )
    echo "已生成 $LL_PJ（已开启 OneBot 11 正向 WS :3001，array 格式，上报自身消息）"
  else
    grep -q '"messageFormat": *"array"' "$LL_PJ" || warn "$LL_PJ 中 messageFormat 不是 array"
    grep -q '"reportSelfMessage": *true' "$LL_PJ" || warn "$LL_PJ 中 reportSelfMessage 不是 true"
    grep -q "\"token\": *\"${ONEBOT_TOKEN}\"" "$LL_PJ" || warn "$LL_PJ 中的令牌与 $ENVF 中的 ONEBOT_TOKEN 不一致"
    echo "$LL_PJ 已存在，只检查，不覆盖"
  fi

  PMHQ_TOK=$(grep -E '^PMHQ_AUTH_TOKEN=' "$CENV" 2>/dev/null | tail -1 | cut -d= -f2- || true)
  if [ -n "$PMHQ_TOK" ] && [ ! -f "$LL_NT_DATA/auth_token.txt" ]; then
    ( umask 077; printf '%s' "$PMHQ_TOK" > "$LL_NT_DATA/auth_token.txt" )
    echo "已同步 PMHQ_AUTH_TOKEN 到 LLBot NTQQ 插件配置"
  fi
else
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
    echo "已生成 $NC"
  fi
  if [ ! -f "$N/config/webui.json" ]; then
    ( umask 077; printf '{ "host": "::", "port": 6099, "token": "%s", "loginRate": 10 }\n' "$(rand)" > "$N/config/webui.json" )
    echo "已生成扫码页的登录令牌（随机），保存在 $N/config/webui.json"
  fi
fi

if [ "$NO_START" = 1 ]; then echo; echo "已按 --no-start 结束"; exit 0; fi

say "6. 构建和启动"
CLAUDE_VERSION=$(grep -E '^CLAUDE_VERSION=' deploy/versions.env | cut -d= -f2)
mkdir -p deploy/vendor
SRC="$HOME/.local/share/claude/versions/$CLAUDE_VERSION"
if [ -x "$SRC" ]; then
  if [ ! -x deploy/vendor/claude ] || [ "$(deploy/vendor/claude --version 2>/dev/null | cut -d' ' -f1)" != "$CLAUDE_VERSION" ]; then
    cp "$SRC" deploy/vendor/claude
  fi
  echo "Claude Code $CLAUDE_VERSION（已准备）"
elif [ -x deploy/vendor/claude ]; then
  echo "Claude Code $CLAUDE_VERSION（使用已有 deploy/vendor/claude）"
else
  warn "本机未找到 Claude Code $CLAUDE_VERSION（$SRC），将跳过打包 claude CLI"
fi
AGY_SRC="$HOME/.local/bin/agy"
if [ -x "$AGY_SRC" ]; then
  if [ ! -x deploy/vendor/agy ] || ! cmp -s "$AGY_SRC" deploy/vendor/agy; then
    cp "$AGY_SRC" deploy/vendor/agy
  fi
  echo "Antigravity CLI（已准备：$("$AGY_SRC" --version 2>/dev/null | head -n1)）"
elif [ -x deploy/vendor/agy ]; then
  echo "Antigravity CLI（使用已有 deploy/vendor/agy）"
fi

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
if [ "$BACKEND" = "llbot" ]; then
  cat <<TXT
1. 打开 LLBot WebUI：http://127.0.0.1:3080 扫码登录 QQ（如尚未配置 PMHQ_AUTH_TOKEN，可在 $CENV 中填入后执行 docker compose --env-file deploy/versions.env --env-file $CENV up -d pmhq llbot）。
   - 如已放置 deploy/vendor/llbot-plugins.tar.gz，NTQQ 协议插件与 OneBot 11（正向 WS :3001）已自动预装并配好；否则请在插件市场手动安装。
2. 确保 QQ 与腾讯域名直连不走代理，并在手机 QQ 中核对登录地点。
3. 登录后用 ./ctl status、./ctl chats、./ctl allow <编号>、./ctl doctor 管理与自检。
TXT
else
  cat <<TXT
1. 打开 NapCat 扫码页：http://127.0.0.1:6099（令牌在 $N/config/webui.json）。
2. 确保 QQ 与腾讯域名直连不走代理，并在手机 QQ 中核对登录地点。
3. 登录后用 ./ctl status、./ctl chats、./ctl allow <编号>、./ctl doctor 管理与自检。
TXT
fi
