// LLBot 健康检查与离线自愈脚本（挂载至 /usr/local/bin/llbot-healthcheck.mjs:ro）。
//
// 职责：
// 1. 探测 LLBot WebUI（http://127.0.0.1:3080/）可达性。
// 2. 若已存在保存的 QQ 会话文件且启用了 OneBot11 正向 WS，则调用 get_status 检查 QQ 账号是否在线。
// 3. 若连续离线达到阈值（默认 180s），在每小时重启配额内（默认最多 3 次、冷却 300s）向 PID 1 发送 SIGTERM，
//    交由 Docker `restart: unless-stopped` 自动拉起容器，重新初始化签名客户端并恢复本地会话。
// 4. 若尚未保存会话（首次扫码）或配额已耗尽（会话真过期需人工扫码），不杀进程，保持 WebUI 稳定供扫码，
//    同时返回非零退出码让 Docker 如实标为 unhealthy。

import fs from "node:fs";
import path from "node:path";

const WEBUI_URL = `http://127.0.0.1:${process.env.LLBOT_WEBUI_PORT || "3080"}/`;
const DATA_DIR = "/app/llbot/data";
const SESSION_DIR = path.join(DATA_DIR, "plugin-data", "@luckylillia-dev+plugin-nt-protocol");
const PLUGINS_FILE = path.join(DATA_DIR, "instances", "default", "plugins.json");
const OFFLINE_SINCE_FILE = "/tmp/llbot-offline-since";
const RESTART_STATE_FILE = path.join(DATA_DIR, ".watchdog-restarts.json");

const OFFLINE_RESTART_SEC = Number(process.env.LLBOT_OFFLINE_RESTART_SEC || 180);
const MAX_RESTARTS_PER_HOUR = Number(process.env.LLBOT_MAX_RESTARTS_PER_HOUR || 3);
const RESTART_COOLDOWN_SEC = Number(process.env.LLBOT_RESTART_COOLDOWN_SEC || 300);
const STABLE_ONLINE_RESET_SEC = 120;

const nowSec = () => Math.floor(Date.now() / 1000);

async function checkWebUI() {
  const ac = new AbortController();
  const timer = setTimeout(() => ac.abort(), 3000);
  try {
    const res = await fetch(WEBUI_URL, { signal: ac.signal });
    return res.ok;
  } catch {
    return false;
  } finally {
    clearTimeout(timer);
  }
}

function hasSavedSession() {
  try {
    const files = fs.readdirSync(SESSION_DIR);
    return files.some((f) => /^qq-session-\d+\.json$/.test(f));
  } catch {
    return false;
  }
}

function loadOneBotWsConfig() {
  try {
    const raw = JSON.parse(fs.readFileSync(PLUGINS_FILE, "utf8"));
    const entry = (raw.entries || []).find(
      (e) => e.name === "@luckylillia-dev/plugin-onebot11" && !e.disabled
    );
    const ws = (entry?.config?.connect || []).find((c) => c.enable && c.type === "ws");
    if (!ws || !ws.port) return null;
    return { port: ws.port, token: ws.token || "" };
  } catch {
    return null;
  }
}

function checkOneBotOnline(wsCfg) {
  return new Promise((resolve) => {
    const qs = wsCfg.token ? `?access_token=${encodeURIComponent(wsCfg.token)}` : "";
    const url = `ws://127.0.0.1:${wsCfg.port}/${qs}`;
    let settled = false;
    let ws;

    const done = (result) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      try {
        ws?.close();
      } catch {}
      resolve(result);
    };

    const timer = setTimeout(() => done({ online: false, reason: "ws_timeout" }), 4000);

    try {
      ws = new WebSocket(url);
    } catch (err) {
      done({ online: false, reason: `ws_init:${err?.message || err}` });
      return;
    }

    ws.onopen = () => {
      try {
        ws.send(JSON.stringify({ action: "get_status", params: {}, echo: "hc" }));
      } catch (err) {
        done({ online: false, reason: `ws_send:${err?.message || err}` });
      }
    };

    ws.onmessage = (ev) => {
      try {
        const msg = JSON.parse(typeof ev.data === "string" ? ev.data : String(ev.data));
        if (msg.echo !== "hc") return;
        const online = Boolean(msg?.data?.online);
        const startupTime = Number(msg?.data?.stat?.startup_time || 0);
        done({
          online,
          startupTime,
          reason: online ? "ok" : "status_offline",
        });
      } catch {
        // 忽略非目标事件帧
      }
    };

    ws.onerror = () => done({ online: false, reason: "ws_error" });
    ws.onclose = () => done({ online: false, reason: "ws_closed" });
  });
}

function readOfflineSince() {
  try {
    const v = Number(fs.readFileSync(OFFLINE_SINCE_FILE, "utf8").trim());
    return Number.isFinite(v) && v > 0 ? v : 0;
  } catch {
    return 0;
  }
}

function writeOfflineSince(ts) {
  try {
    fs.writeFileSync(OFFLINE_SINCE_FILE, String(ts), "utf8");
  } catch {}
}

function clearOfflineSince() {
  try {
    fs.unlinkSync(OFFLINE_SINCE_FILE);
  } catch {}
}

function readRecentRestarts(now) {
  try {
    const arr = JSON.parse(fs.readFileSync(RESTART_STATE_FILE, "utf8"));
    if (!Array.isArray(arr)) return [];
    return arr.filter((t) => Number.isFinite(t) && now - t < 3600);
  } catch {
    return [];
  }
}

function writeRecentRestarts(arr) {
  try {
    fs.writeFileSync(RESTART_STATE_FILE, JSON.stringify(arr), "utf8");
  } catch {}
}

function clearRecentRestarts() {
  try {
    fs.unlinkSync(RESTART_STATE_FILE);
  } catch {}
}

async function main() {
  if (!(await checkWebUI())) {
    console.error("[llbot-hc] WebUI unreachable");
    process.exit(1);
  }

  // 尚未登录过（无本地会话文件）时，处于等待首次扫码状态，不做离线重启
  if (!hasSavedSession()) {
    clearOfflineSince();
    process.exit(0);
  }

  const wsCfg = loadOneBotWsConfig();
  if (!wsCfg) {
    clearOfflineSince();
    process.exit(0);
  }

  const status = await checkOneBotOnline(wsCfg);
  const now = nowSec();

  if (status.online) {
    clearOfflineSince();
    // 稳定在线超过 2 分钟后清空重启计数，避免历史重启占用后续配额
    if (status.startupTime > 0 && now - status.startupTime >= STABLE_ONLINE_RESET_SEC) {
      clearRecentRestarts();
    }
    process.exit(0);
  }

  let since = readOfflineSince();
  if (!since) {
    since = now;
    writeOfflineSince(since);
  }
  const offlineFor = now - since;

  if (offlineFor >= OFFLINE_RESTART_SEC) {
    const recent = readRecentRestarts(now);
    const lastRestart = recent.length > 0 ? recent[recent.length - 1] : 0;
    const withinBudget = recent.length < MAX_RESTARTS_PER_HOUR;
    const cooledDown = lastRestart === 0 || now - lastRestart >= RESTART_COOLDOWN_SEC;

    if (withinBudget && cooledDown) {
      recent.push(now);
      writeRecentRestarts(recent);
      console.error(
        `[llbot-hc] QQ offline (${status.reason}) for ${offlineFor}s >= ${OFFLINE_RESTART_SEC}s; ` +
          `sending SIGTERM to PID 1 (${recent.length}/${MAX_RESTARTS_PER_HOUR} in last 1h)`
      );
      try {
        process.kill(1, "SIGTERM");
      } catch (err) {
        console.error(`[llbot-hc] failed to signal PID 1: ${err?.message || err}`);
      }
    } else {
      console.error(
        `[llbot-hc] QQ offline (${status.reason}) for ${offlineFor}s; ` +
          `auto-restart paused (${recent.length}/${MAX_RESTARTS_PER_HOUR} in last 1h, keep WebUI alive for QR login)`
      );
    }
  } else {
    console.error(
      `[llbot-hc] QQ offline (${status.reason}) for ${offlineFor}s/${OFFLINE_RESTART_SEC}s`
    );
  }

  process.exit(1);
}

main();
