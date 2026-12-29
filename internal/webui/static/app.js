'use strict';

const state = {
  activeTab: 'dashboard',
  sysMode: 'form', // 'form' | 'raw'
  docMode: 'edit', // 'edit' | 'preview'
  config: null,
  rawToml: '',
  dialects: [],
  secrets: [],
  docs: [],
  currentDoc: null,
  editingApiName: null, // null 表示新建
  restarting: false,
  models: {}, // { antigravity: [{id,label}], claude: [...], deepseek: [...], ... }
  apiModalFetchedModels: null,
  selectedChat: '',
  selectedAlert: '',
  bridgeOnline: false,
  chats: [],
  manualChats: [],
  chatFilter: 'all', // 'all' | 'group' | 'private'
  allowModes: { attention: 'all', active_send: 'all', plan: 'all' },
  allowSets: { attention: new Set(), active_send: new Set(), plan: new Set() },
};

const $ = (id) => document.getElementById(id);

function escapeHtml(s) {
  return String(s ?? '')
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

function toast(msg, kind = 'ok', ms = 3600) {
  const box = $('toast-container');
  const el = document.createElement('div');
  el.className = `toast ${kind}`;
  el.textContent = msg;
  box.appendChild(el);
  setTimeout(() => {
    el.style.opacity = '0';
    el.style.transition = 'opacity .25s';
    setTimeout(() => el.remove(), 260);
  }, ms);
}

async function api(path, opts = {}) {
  const headers = { 'X-Requested-With': 'webui', ...(opts.headers || {}) };
  const multipart = opts.body instanceof FormData;
  if (!multipart && opts.body !== undefined && !headers['Content-Type']) {
    headers['Content-Type'] = 'application/json';
  }
  const resp = await fetch(path, {
    credentials: 'same-origin',
    ...opts,
    headers,
    body: !multipart && opts.body !== undefined && typeof opts.body !== 'string' ? JSON.stringify(opts.body) : opts.body,
  });
  let data = {};
  try {
    data = await resp.json();
  } catch {
    data = { ok: false, error: `HTTP ${resp.status}` };
  }
  if (resp.status === 401) {
    showLogin();
    throw new Error(data.error || '登录已失效');
  }
  if (!resp.ok || data.ok === false) {
    throw new Error(data.error || `请求失败 (${resp.status})`);
  }
  return data;
}

function showLogin() {
  $('app-view').classList.add('hidden');
  $('login-view').classList.remove('hidden');
  setTimeout(() => $('login-token').focus(), 50);
}

function showApp() {
  $('login-view').classList.add('hidden');
  $('app-view').classList.remove('hidden');
}

const TAB_TITLES = {
  dashboard: '控制台总览',
  brain: '模型库与 API 连接',
  roles: '角色路由（免重启热生效）',
  autonomy: '自主能力与群聊/私聊准入',
  system: '系统参数（config.toml）',
  stickers: '表情包库',
  secrets: '凭证密钥（.env）',
  docs: '身份与关系文档',
};

function switchTab(tab) {
  state.activeTab = tab;
  $('page-title').textContent = TAB_TITLES[tab] || tab;
  document.querySelectorAll('.nav-item').forEach((btn) => {
    btn.classList.toggle('active', btn.dataset.tab === tab);
  });
  document.querySelectorAll('.tab-panel').forEach((sec) => {
    sec.classList.toggle('active', sec.id === `tab-${tab}`);
  });
  $('sidebar').classList.remove('open');
  if (tab === 'dashboard') refreshStatus(true);
  if (tab === 'autonomy') Promise.all([refreshStatus(true), loadConfig()]);
  if (tab === 'brain' || tab === 'roles' || tab === 'system') loadConfig();
  if (tab === 'secrets') loadSecrets();
  if (tab === 'stickers') loadStickers();
  if (tab === 'docs') loadDocs();
}

function updateBanners(restartNeeded, configValid, configErr) {
  $('restart-banner').classList.toggle('hidden', !restartNeeded);
  const errBanner = $('config-err-banner');
  if (configValid === false && configErr) {
    $('config-err-banner-text').textContent = `config.toml 当前校验失败：${configErr}`;
    errBanner.classList.remove('hidden');
  } else {
    errBanner.classList.add('hidden');
  }
}

/* ==================== Dashboard & Live Ops ==================== */

async function refreshStatus(detail = true) {
  try {
    const data = await api(`/api/status${detail ? '?detail=1' : ''}`);
    updateBanners(data.restart_needed, data.config_valid, data.config_error);

    const badge = $('sidebar-bridge-badge');
    const st = data.status || {};
    const ch = st.channel || {};
    const br = st.brain || {};
    const td = st.today || {};
    const chats = st.chats || {};
    const q = st.queue || {};
    const al = st.alerts || {};
    const chState = ch.state || '';
    const chHealthy = data.bridge_online && chState === 'online';

    const chBanner = $('channel-err-banner');
    if (data.bridge_online && data.has_status && chState && chState !== 'online') {
      let msg = `通道当前异常（${chState}）`;
      if (chState === 'account_offline') {
        msg = `QQ 账号当前已离线（account_offline）${ch.reason ? '：' + ch.reason : ''}。若网络已恢复仍卡死，可重启 llbot 容器尝试免扫码恢复，或打开 LLBot WebUI 重新扫码。`;
      } else if (chState === 'auth_failed') {
        msg = `OneBot 鉴权失败（auth_failed）${ch.reason ? '：' + ch.reason : ''}，请检查 .env 中的 ONEBOT_TOKEN。`;
      } else if (chState === 'wrong_account') {
        msg = `登录账号与配置不符（wrong_account）${ch.reason ? '：' + ch.reason : ''}。`;
      } else if (ch.reason) {
        msg += `：${ch.reason}`;
      }
      $('channel-err-banner-text').textContent = msg;
      chBanner.classList.remove('hidden');
    } else {
      chBanner.classList.add('hidden');
    }

    if (!data.bridge_online) {
      badge.innerHTML = '<span style="color:#dc2626">● bridge 离线</span>';
    } else if (chState && chState !== 'online') {
      const shortLbl = chState === 'account_offline' ? 'QQ 离线' : chState;
      badge.innerHTML = `<span style="color:#dc2626">● bridge 在线 · ${escapeHtml(shortLbl)}</span>`;
    } else {
      badge.innerHTML = '<span style="color:#16a34a">● bridge 在线</span>';
    }

    const chValEl = $('st-channel');
    if (data.has_status) {
      const chLabel = chState === 'account_offline' ? 'QQ 离线 (account_offline)' : (chState || '—');
      chValEl.textContent = `${data.bridge_online ? '在线' : '离线'} / ${chLabel}`;
      chValEl.style.color = chHealthy ? '#15803d' : '#dc2626';
      $('st-channel-sub').textContent = ch.since ? `自 ${formatTime(ch.since)}${ch.reason ? ' · ' + ch.reason : ''}` : (data.bridge_error || '—');

      $('st-brain').textContent = br.provider || '—';
      $('st-brain-sub').textContent = br.provider
        ? `gen=${br.gen ?? 0} · ${br.state || '—'} · ${br.model_chat || '—'}`
        : '—';

      const digProv = br.digest_provider || br.provider || '—';
      $('st-digest').textContent = digProv;
      $('st-digest-sub').textContent = `${br.digest_model || '—'}${br.digest_independent ? ' · 独立概要' : ' · 复用主驱动'}`;

      $('st-today').textContent = `收 ${td.received ?? 0} / 发 ${td.sent_by_self ?? 0}`;
      $('st-chats-sub').textContent = `待发 ${q.outbox ?? 0} · 准入 ${chats.active ?? 0} · 待审 ${chats.pending ?? 0} · 告警 ${al.open ?? 0}`;
    } else {
      chValEl.textContent = data.bridge_online ? '在线' : '离线';
      chValEl.style.color = data.bridge_online ? '' : '#dc2626';
      $('st-channel-sub').textContent = data.bridge_error || '暂无状态快照';
    }

    const overrideBanner = $('dash-legacy-override-banner');
    if (overrideBanner) {
      const ov = br.runtime;
      if (data.bridge_online && br.has_legacy_override && ov && ov.provider) {
        $('dash-legacy-override-text').textContent = `当前存在旧的临时切脑覆盖（${ov.provider}${ov.model_chat ? ' / ' + ov.model_chat : ''}），会压过角色路由配置。`;
        overrideBanner.classList.remove('hidden');
      } else {
        overrideBanner.classList.add('hidden');
      }
    }

    if (detail) {
      state.bridgeOnline = !!data.bridge_online;
      state.chats = data.bridge_online ? parseChatsText(data.chats_text || '') : [];
      $('dash-brain-text').textContent = data.bridge_online ? (data.brain_text || '（无输出）') : 'bridge 当前离线';
      renderChatsList(data.bridge_online, data.chats_text || '');
      renderAlertsList(data.bridge_online, data.alerts_text || '');
      renderAutonomyChatsTable();
    }
    return data;
  } catch (e) {
    toast(e.message, 'err');
    return null;
  }
}

function parseChatsText(text) {
  const lines = String(text || '').split('\n').map((l) => l.trim()).filter(Boolean);
  const out = [];
  for (const line of lines) {
    // 格式：#1 qq:g:1028979025 active 最近 12-09 11:41 残星会驻非洲大使馆
    // 或：#1 qq:p:1760861481 active 最近 12-09 11:37（维护者）
    const m = line.match(/^#(\d+)\s+(\S+)\s+(\S+)\s+最近\s+((?:\d{2}-\d{2}\s+\d{2}:\d{2})|—)(.*)$/);
    if (!m) continue;
    let rest = (m[5] || '').trim();
    const isMaint = rest.includes('（维护者）');
    rest = rest.replace(/（维护者）/g, '').trim();
    const key = m[2];
    const kind = key.startsWith('qq:g:') ? '群聊' : key.startsWith('qq:p:') ? '私聊' : '会话';
    out.push({
      index: m[1],
      key,
      status: m[3],
      last: m[4],
      name: rest || (isMaint ? '维护者私聊' : key),
      kind,
      isMaint,
    });
  }
  return out;
}

function chatStatusBadge(st) {
  switch (st) {
    case 'active': return '<span class="badge badge-green">已准入</span>';
    case 'pending': return '<span class="badge badge-warn">待审核</span>';
    case 'disabled': return '<span class="badge badge-gray">已停用</span>';
    case 'left': return '<span class="badge badge-red">已退出</span>';
    default: return `<span class="badge badge-gray">${escapeHtml(st)}</span>`;
  }
}

function renderChatsList(online, text) {
  const wrap = $('dash-chats-list');
  if (!online) {
    wrap.innerHTML = '<div class="select-empty">bridge 当前离线</div>';
    return;
  }
  const items = parseChatsText(text);
  if (items.length === 0) {
    wrap.innerHTML = `<div class="select-empty">${escapeHtml(text || '没有会话')}</div>`;
    return;
  }
  const cur = ($('chat-quick-id').value || state.selectedChat || '').trim();
  wrap.innerHTML = items.map((it) => {
    const selected = cur === it.key || cur === it.index || cur === `#${it.index}`;
    return `
      <button type="button" class="select-row ${selected ? 'selected' : ''}" data-chat-key="${escapeHtml(it.key)}" data-chat-index="${escapeHtml(it.index)}">
        <div class="select-row-main">
          <div class="select-row-title">
            <span class="badge badge-gray">#${escapeHtml(it.index)}</span>
            <span>${escapeHtml(it.name)}</span>
            ${it.isMaint ? '<span class="badge badge-blue">维护者</span>' : `<span class="badge badge-gray">${it.kind}</span>`}
          </div>
          <div class="select-row-sub">${escapeHtml(it.key)} · 最近 ${escapeHtml(it.last)}</div>
        </div>
        <div class="select-row-right">
          ${chatStatusBadge(it.status)}
          <span class="select-check">✓</span>
        </div>
      </button>
    `;
  }).join('');

  wrap.querySelectorAll('.select-row').forEach((row) => {
    row.addEventListener('click', () => {
      const key = row.dataset.chatKey;
      state.selectedChat = key;
      $('chat-quick-id').value = key;
      wrap.querySelectorAll('.select-row').forEach((r) => r.classList.toggle('selected', r === row));
    });
  });
}

function parseAlertsText(text) {
  const lines = String(text || '').split('\n').map((l) => l.trim()).filter(Boolean);
  const out = [];
  for (const line of lines) {
    // 格式：alt_01M9... token_issued_unknown ×1 自 12-07 20:41（已不再提醒）
    const m = line.match(/^(\S+)\s+(\S+)\s+×(\d+)\s+自\s+((?:\d{2}-\d{2}\s+\d{2}:\d{2})|—)(.*)$/);
    if (!m) continue;
    const rest = (m[5] || '').trim();
    out.push({
      id: m[1],
      type: m[2],
      count: m[3],
      since: m[4],
      acked: rest.includes('已不再提醒'),
    });
  }
  return out;
}

function renderAlertsList(online, text) {
  const wrap = $('dash-alerts-list');
  if (!online) {
    wrap.innerHTML = '<div class="select-empty">bridge 当前离线</div>';
    return;
  }
  const items = parseAlertsText(text);
  if (items.length === 0) {
    wrap.innerHTML = `<div class="select-empty">${escapeHtml(text || '没有未解决的告警')}</div>`;
    return;
  }
  const cur = ($('alert-ack-id').value || state.selectedAlert || '').trim();
  wrap.innerHTML = items.map((it) => {
    const selected = cur === it.id;
    return `
      <button type="button" class="select-row ${selected ? 'selected' : ''}" data-alert-id="${escapeHtml(it.id)}">
        <div class="select-row-main">
          <div class="select-row-title">
            <span class="badge badge-warn">${escapeHtml(it.type)}</span>
            <span class="small muted">×${escapeHtml(it.count)} · 自 ${escapeHtml(it.since)}</span>
            ${it.acked ? '<span class="badge badge-gray">已不再提醒</span>' : ''}
          </div>
          <div class="select-row-sub">${escapeHtml(it.id)}</div>
        </div>
        <div class="select-row-right">
          <span class="select-check">✓</span>
        </div>
      </button>
    `;
  }).join('');

  wrap.querySelectorAll('.select-row').forEach((row) => {
    row.addEventListener('click', () => {
      const id = row.dataset.alertId;
      state.selectedAlert = id;
      $('alert-ack-id').value = id;
      wrap.querySelectorAll('.select-row').forEach((r) => r.classList.toggle('selected', r === row));
    });
  });
}

async function runCtlWithAutoConfirm(command) {
  const res = await runCtl(command);
  if (!res || !res.text) return;
  const m = res.text.match(/\/confirm\s+(\d{6})/);
  if (m) {
    if (confirm(`${res.text}\n\n是否立即发送确认码 ${m[1]} 完成操作？`)) {
      await runCtl(`confirm ${m[1]}`);
    }
  }
}

function formatTime(iso) {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit' });
}

async function runCtl(command, showInConsole = true) {
  try {
    const res = await api('/api/ctl', { method: 'POST', body: { command } });
    if (showInConsole) {
      $('ctl-output').textContent = `$ /${command.replace(/^\/+/, '')}\n\n${res.text || '（执行成功，无文本输出）'}`;
    }
    toast(`已执行 /${command.replace(/^\/+/, '').split(/\s+/)[0]}`, 'ok');
    refreshStatus(true);
    return res;
  } catch (e) {
    if (showInConsole) {
      $('ctl-output').textContent = `$ /${command.replace(/^\/+/, '')}\n\n错误：${e.message}`;
    }
    toast(e.message, 'err');
    return null;
  }
}

async function triggerRestartBridge() {
  if (state.restarting) return;
  if (!confirm('确认优雅重启 bridge 吗？\n重启约需 2~5 秒，正在进行的思考和发送会先收尾再退出，QQ 协议端不受影响。')) {
    return;
  }
  state.restarting = true;
  const btns = [$('btn-restart-bridge'), $('btn-banner-restart')];
  btns.forEach((b) => { b.disabled = true; b.textContent = '重启中...'; });
  try {
    const res = await api('/api/bridge/restart', { method: 'POST', body: {} });
    const prevMtime = res.previous_sock_mtime || '';
    toast(res.text || '正在优雅重启 bridge...', 'warn', 5000);

    // 轮询等待 bridge 重新拉起且 ctl.sock 更新
    let recovered = false;
    for (let i = 0; i < 30; i++) {
      await new Promise((r) => setTimeout(r, 1000));
      try {
        const st = await api('/api/status');
        if (st.bridge_online && st.sock_mtime && st.sock_mtime !== prevMtime) {
          recovered = true;
          break;
        }
      } catch {
        // 重启瞬间可能连接短暂失败，继续等待
      }
    }
    await refreshStatus(true);
    if (recovered) {
      toast('bridge 已重启并恢复在线', 'ok');
    } else {
      toast('已发出重启指令，请稍候点击刷新确认状态', 'warn', 5000);
    }
  } catch (e) {
    toast(e.message, 'err', 5000);
  } finally {
    state.restarting = false;
    $('btn-restart-bridge').disabled = false;
    $('btn-restart-bridge').textContent = '重启 bridge';
    $('btn-banner-restart').disabled = false;
    $('btn-banner-restart').textContent = '立即优雅重启';
  }
}

/* ==================== Config & Brain ==================== */

async function loadConfig() {
  try {
    const [cfgData, secData, modData] = await Promise.all([
      api('/api/config'),
      api('/api/secrets').catch(() => ({ items: [] })),
      api('/api/models').catch(() => ({ catalog: {} })),
    ]);
    state.config = cfgData.config;
    state.stickerUploadLimit = cfgData.sticker_upload_max_bytes;
    state.migration = cfgData.roles_migration_preview;
    state.legacyView = state.migration ? cfgData.resolved_roles : null;
    state.rawToml = cfgData.raw || '';
    state.dialects = cfgData.dialects || [];
    state.secrets = secData.items || [];
    if (modData.catalog) {
      state.models = { ...modData.catalog, ...state.models };
      // 确保内置预设不会覆盖已拉取到的最新列表，但缺失键补齐
      for (const [k, list] of Object.entries(modData.catalog)) {
        if (!state.models[k] || state.models[k].length === 0) state.models[k] = list;
      }
    }
    updateBanners(cfgData.restart_needed, cfgData.valid, cfgData.validation_error);
    renderConfigToUI();
  } catch (e) {
    toast(e.message, 'err');
  }
}

function getModelOptionsFor(source) {
  if (source === 'antigravity') return state.models.antigravity || [];
  if (source === 'claude') return state.models.claude || [];
  if (source === 'api-modal') {
    if (state.apiModalFetchedModels && state.apiModalFetchedModels.length > 0) {
      return state.apiModalFetchedModels;
    }
    const dialect = $('api-dialect')?.value || 'openai';
    return state.models[dialect] || state.models.custom || [];
  }
  if (source === 'digest') {
    const target = $('cfg-brain-digest-provider')?.value || $('cfg-brain-provider')?.value || '';
    if (target === 'antigravity') return state.models.antigravity || [];
    if (target === 'claude') return state.models.claude || [];
    if (target.startsWith('api:')) {
      const name = target.slice(4);
      const ep = state.config?.brain?.api?.[name];
      const baseList = (ep && state.models[ep.dialect]) || state.models.custom || [];
      const epModels = [ep?.model_chat, ep?.model_chat_low, ep?.model_digest, ep?.model_check]
        .filter(Boolean)
        .map((id) => ({ id, label: '当前端点配置' }));
      return mergeModelOptions(epModels, baseList);
    }
    return mergeModelOptions(state.models.antigravity || [], state.models.claude || []);
  }
  return [];
}

function mergeModelOptions(...lists) {
  const seen = new Set();
  const out = [];
  for (const list of lists) {
    for (const item of list || []) {
      const id = typeof item === 'string' ? item : item?.id;
      if (!id || seen.has(id)) continue;
      seen.add(id);
      out.push(typeof item === 'string' ? { id, label: '' } : item);
    }
  }
  return out;
}

let openComboMenu = null;

function closeActiveCombo() {
  if (openComboMenu) {
    openComboMenu.classList.add('hidden');
    openComboMenu = null;
  }
}

function mountModelCombobox(inputId, source) {
  const input = $(inputId);
  if (!input || input.dataset.comboMounted === '1') return;
  input.dataset.comboMounted = '1';

  const wrap = document.createElement('div');
  wrap.className = 'combo-wrap';
  input.parentNode.insertBefore(wrap, input);
  wrap.appendChild(input);

  const toggle = document.createElement('button');
  toggle.type = 'button';
  toggle.className = 'combo-toggle';
  toggle.title = '展开可选模型列表';
  toggle.textContent = '▾';
  wrap.appendChild(toggle);

  const menu = document.createElement('div');
  menu.className = 'combo-menu hidden';
  wrap.appendChild(menu);

  const renderMenu = (filterText) => {
    const opts = getModelOptionsFor(source);
    const cur = input.value.trim();
    const q = (filterText || '').trim().toLowerCase();
    const filtered = q
      ? opts.filter((o) => o.id.toLowerCase().includes(q) || (o.label || '').toLowerCase().includes(q))
      : opts;

    if (filtered.length === 0) {
      menu.innerHTML = `<div class="combo-empty">无匹配预设，可直接输入自定义模型名</div>`;
      return;
    }
    menu.innerHTML = filtered.map((o) => `
      <button type="button" class="combo-option ${o.id === cur ? 'active' : ''}" data-val="${escapeHtml(o.id)}">
        <span class="combo-option-id">${escapeHtml(o.id)}</span>
        ${o.label ? `<span class="combo-option-label">${escapeHtml(o.label)}</span>` : ''}
      </button>
    `).join('');

    menu.querySelectorAll('.combo-option').forEach((btn) => {
      btn.addEventListener('mousedown', (ev) => {
        // 用 mousedown 避免在 blur 前丢失点击
        ev.preventDefault();
        input.value = btn.dataset.val;
        input.dispatchEvent(new Event('change', { bubbles: true }));
        closeActiveCombo();
      });
    });
  };

  const openMenu = (filterText) => {
    if (openComboMenu && openComboMenu !== menu) openComboMenu.classList.add('hidden');
    renderMenu(filterText);
    menu.classList.remove('hidden');
    openComboMenu = menu;
  };

  toggle.addEventListener('click', (e) => {
    e.stopPropagation();
    if (!menu.classList.contains('hidden')) {
      closeActiveCombo();
    } else {
      // 点击箭头始终展示完整模型列表，不因输入框已有值而隐藏其他选项
      openMenu('');
      input.focus();
    }
  });

  input.addEventListener('focus', () => openMenu(''));
  input.addEventListener('input', () => openMenu(input.value));
  input.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') closeActiveCombo();
  });
}

function setupModelComboboxes() {
  mountModelCombobox('cfg-brain-digest-model', 'digest');
  mountModelCombobox('cfg-agy-model-chat', 'antigravity');
  mountModelCombobox('cfg-agy-model-low', 'antigravity');
  mountModelCombobox('cfg-agy-model-digest', 'antigravity');
  mountModelCombobox('cfg-agy-model-check', 'antigravity');
  mountModelCombobox('cfg-claude-model-chat', 'claude');
  mountModelCombobox('cfg-claude-model-low', 'claude');
  mountModelCombobox('cfg-claude-model-digest', 'claude');
  mountModelCombobox('cfg-claude-model-check', 'claude');
  mountModelCombobox('api-model-chat', 'api-modal');
  mountModelCombobox('api-model-low', 'api-modal');
  mountModelCombobox('api-model-digest', 'api-modal');
  mountModelCombobox('api-model-check', 'api-modal');

  document.addEventListener('click', (e) => {
    if (openComboMenu && !openComboMenu.parentNode.contains(e.target)) {
      closeActiveCombo();
    }
  });
}

function publicationToast(res) {
  if (!res.brain_reloaded) {
    toast(`已保存，${res.brain_reload_msg || '热发布尚未确认'}（${res.op_id}）`, 'warn', 7000);
  } else if (res.restart_needed) {
    toast(`大脑热生效（gen=${res.gen}），待重启冷字段 ${res.cold_fields.join('、')}`, 'warn', 6500);
  } else {
    toast(`已免重启热生效（gen=${res.gen}），QQ 未断开`, 'ok', 5000);
  }
}

async function fetchAgyModels() {
  const btn = $('btn-fetch-agy-models');
  btn.disabled = true;
  btn.textContent = '拉取中...';
  try {
    const res = await api('/api/models/fetch', {
      method: 'POST',
      body: { provider: 'antigravity' },
    });
    if (res.models && res.models.length > 0) {
      state.models.antigravity = res.models;
      toast(`已拉取 ${res.models.length} 个 Antigravity 可用模型`, 'ok');
    }
  } catch (e) {
    toast(e.message, 'err', 5000);
  } finally {
    btn.disabled = false;
    btn.textContent = '拉取最新模型';
  }
}

async function fetchApiModels() {
  const btn = $('btn-fetch-api-models');
  btn.disabled = true;
  btn.textContent = '拉取中...';
  try {
    const res = await api('/api/models/fetch', {
      method: 'POST',
      body: {
        provider: 'api',
        dialect: $('api-dialect').value,
        base_url: $('api-base-url').value.trim(),
        proxy: getApiProxyValue(),
        connection: 'api:' + $('api-name').value.trim(),
        allow_lan: $('api-dialect').value === 'custom' && getApiProxyValue() === 'direct',
        api_key: $('api-inline-secret').value.trim(),
      },
    });
    if (res.models && res.models.length > 0) {
      state.apiModalFetchedModels = res.models;
      previewModels($('api-pool-preview'), res.models, $('api-pool'));
      toast(`已从上游拉取 ${res.models.length} 个模型，点击下方下拉箭头即可选择`, 'ok');
    }
  } catch (e) {
    toast(e.message, 'err', 5000);
  } finally {
    btn.disabled = false;
    btn.textContent = '拉取上游模型 (/models)';
  }
}

function secretPresentMap() {
  const m = {};
  for (const it of state.secrets || []) {
    m[it.key] = !!it.present;
  }
  return m;
}

const roleLabels = {
  chat: '主聊', chat_low: '低档', chat_check: '群注意力巡群', healthcheck: '/check 自检',
  digest: '同步积压概要', summary: '后台会话摘要', reflection: '完整复盘',
  reflection_compact: '压缩复盘', free_time: '内部自由时间', media_analysis: '媒体解析（视频/音频）',
};
const roleKeys = Object.keys(roleLabels);
const hasTarget = t => !!(t?.provider || t?.model);
const targetText = t => t?.source === 'disabled' ? '未启用' : hasTarget(t) ? [t.provider, t.model].join(' / ') : '—';
const poolLines = value => [...new Set(value.split(/\r?\n/).map(s => s.trim()).filter(Boolean))];
const poolOwner = (brain, p) => p.startsWith('api:') ? brain.api[p.slice(4)] : brain[p];

function previewModels(box, list, input) {
  box.replaceChildren();
  if (!list?.length) return;
  const select = document.createElement('select');
  for (const m of list) select.add(new Option(m.id, m.id));
  const add = document.createElement('button');
  add.type = 'button';
  add.className = 'btn btn-outline btn-sm';
  add.textContent = '加入清单';
  add.onclick = () => {
    input.value = poolLines(input.value + '\n' + select.value).join('\n');
    input.dispatchEvent(new Event('input'));
  };
  box.append(select, add);
}

function renderPools() {
  const brain = state.config.brain;
  const pools = $('model-pools');
  pools.replaceChildren();
  for (const p of ['claude', 'antigravity', ...Object.keys(brain.api || {}).sort().map(n => 'api:' + n)]) {
    const owner = poolOwner(brain, p);
    const card = document.createElement('div');
    card.className = 'sub-card';
    card.innerHTML = '<label class="field"><span></span><textarea rows="3" placeholder="每行一个模型 ID"></textarea></label><div class="pool-preview"></div>';
    card.querySelector('span').textContent = p;
    const input = card.querySelector('textarea');
    input.value = (owner.models || []).join('\n');
    input.oninput = () => {
      owner.models = poolLines(input.value);
      renderRoleSelects();
    };
    const choices = card.querySelector('.pool-preview');
    previewModels(choices, state.models[owner.dialect || p], input);
    const button = document.createElement('button');
    button.type = 'button';
    button.className = 'btn btn-outline btn-sm';
    button.textContent = p === 'claude' ? '刷新内置候选' : '拉取模型';
    button.onclick = async () => {
      button.disabled = true;
      try {
        let models;
        if (p === 'claude') {
          models = (await api('/api/models')).catalog.claude;
        } else {
          const body = p === 'antigravity'
            ? { provider: p }
            : { provider: 'api', dialect: owner.dialect, base_url: owner.base_url,
                connection: p, proxy: owner.proxy };
          models = (await api('/api/models/fetch', { method: 'POST', body })).models;
        }
        if (!models?.length) throw new Error('未发现可用模型');
        previewModels(choices, models, input);
        toast('候选已更新，选择后可加入清单', 'ok');
      } catch (e) {
        toast(e.message, 'err');
      } finally {
        button.disabled = false;
      }
    };
    card.append(button);
    pools.append(card);
  }
}

let routeRevision = 0;
function showResolved(roles, error = '') {
  $('route-error').textContent = error;
  for (const key of roleKeys) {
    const v = roles?.[key];
    const hint = $('hint-' + key);
    const source = v?.source === 'disabled' ? '不开放 view_video' : v?.inherited_from ? '继承 ' + v.inherited_from : v?.source;
    hint.textContent = v ? [targetText(v), source, ...(v.warnings || [])].filter(Boolean).join(' · ') : '待配置';
    hint.classList.toggle('route-warning', !!v?.warnings?.length);
  }
}

// 与保存共用服务端解析器。迟到的旧响应不得覆盖新选择。
async function previewRoutes() {
  const revision = ++routeRevision;
  const explicit = $('use-roles').checked;
  if (!explicit && state.legacyView) {
    showResolved(state.legacyView);
    return;
  }
  try {
    const config = structuredClone(state.config);
    config.brain.roles = explicit ? state.roleDraft : {};
    config.brain.claude.allow_prod = $('cfg-claude-allow-prod').checked;
    config.brain.antigravity.allow_prod = $('cfg-agy-allow-prod').checked;
    if (explicit && !roleKeys.some(k => hasTarget(state.roleDraft[k]))) {
      showResolved(null, '启用角色路由时请选择主聊模型');
      return;
    }
    const data = await api('/api/config/validate', { method: 'POST', body: { mode: 'structured', config } });
    if (revision === routeRevision) showResolved(data.resolved_roles, data.error);
  } catch (e) {
    if (revision === routeRevision) showResolved(null, e.message);
  }
}

function renderRoleSelects() {
  const brain = state.config.brain;
  const options = [];
  for (const p of ['claude', 'antigravity', ...Object.keys(brain.api || {}).sort().map(n => 'api:' + n)]) {
    for (const model of poolOwner(brain, p).models || []) options.push({ provider: p, model });
  }
  const explicit = $('use-roles').checked;
  $('role-routes').replaceChildren();
  for (const key of roleKeys) {
    const row = document.createElement('label');
    row.className = 'route-row';
    const title = document.createElement('span');
    title.textContent = roleLabels[key] + ' · ' + key;
    const sel = document.createElement('select');
    sel.disabled = !explicit;
    sel.add(new Option(key === 'media_analysis' ? '未启用（不开放 view_video）' : !explicit ? '兼容模式' : key === 'chat' ? '请选择主聊（必填）' : '留空继承', ''));
    const current = state.roleDraft[key];
    for (const t of options) {
      const selected = current?.provider === t.provider && current?.model === t.model;
      sel.add(new Option(targetText(t), JSON.stringify(t), false, selected));
    }
    if (hasTarget(current) && !sel.value) {
      sel.add(new Option(targetText(current) + '（清单外）', JSON.stringify(current), false, true));
    }
    sel.onchange = () => {
      state.roleDraft[key] = sel.value ? JSON.parse(sel.value) : {};
      previewRoutes();
    };
    const hint = document.createElement('small');
    hint.id = 'hint-' + key;
    row.append(title, sel, hint);
    $('role-routes').append(row);
  }
  previewRoutes();
}

function renderRouting() {
  $('isolated-chats').value = (state.config.brain.chat_check_isolated_chats || []).join('\n');
  state.roleDraft = structuredClone(state.config.brain.roles || {});
  $('use-roles').checked = roleKeys.some(k => hasTarget(state.roleDraft[k]));
  $('use-roles').onchange = renderRoleSelects;
  $('cfg-agy-allow-prod').onchange = previewRoutes;
  $('cfg-claude-allow-prod').onchange = previewRoutes;
  const p = state.migration;
  $('migration').hidden = !p;
  if (p) {
    $('migration-rows').replaceChildren();
    for (const key of roleKeys) {
      const row = $('migration-rows').insertRow();
      row.insertCell().textContent = key;
      for (const view of [p.disk, p.runtime, p.resolved_roles]) {
        row.insertCell().textContent = targetText(view?.[key]);
      }
    }
    $('migration-notes').textContent = p.notes.join('\n');
    $('apply-migration').onclick = () => {
      state.roleDraft = structuredClone(p.suggested);
      for (const t of Object.values(state.roleDraft)) {
        if (!t.provider || !t.model) continue;
        const owner = poolOwner(state.config.brain, t.provider);
        if (owner) owner.models = [...new Set([...(owner.models || []), t.model])];
      }
      $('use-roles').checked = true;
      renderPools();
      renderRoleSelects();
    };
  }
  renderPools();
  renderRoleSelects();
}

function renderConfigToUI() {
  const c = state.config;
  if (!c) return;

  // 驱动下拉框
  const apiNames = Object.keys(c.brain.api || {}).sort();
  const providers = ['claude', 'antigravity', ...apiNames.map((n) => `api:${n}`)];

  const provSel = $('cfg-brain-provider');
  provSel.innerHTML = providers.map((p) => `<option value="${escapeHtml(p)}">${escapeHtml(p)}</option>`).join('');
  if (providers.includes(c.brain.provider)) provSel.value = c.brain.provider;

  const digSel = $('cfg-brain-digest-provider');
  digSel.innerHTML = `<option value="">（跟随主驱动）</option>` + providers.map((p) => `<option value="${escapeHtml(p)}">${escapeHtml(p)}</option>`).join('');
  digSel.value = c.brain.digest_provider || '';

  $('cfg-brain-digest-model').value = c.brain.digest_model || '';
  $('cfg-brain-slots').value = c.brain.slots ?? 2;

  // Antigravity
  $('cfg-agy-allow-prod').checked = c.brain.antigravity.allow_prod === true;
  $('cfg-agy-bin').value = c.brain.antigravity.bin || 'agy';
  $('cfg-agy-auth-mode').value = c.brain.antigravity.auth_mode || 'oauth';
  $('cfg-agy-model-chat').value = c.brain.antigravity.model_chat || '';
  $('cfg-agy-model-low').value = c.brain.antigravity.model_chat_low || '';
  $('cfg-agy-model-digest').value = c.brain.antigravity.model_digest || '';
  $('cfg-agy-model-check').value = c.brain.antigravity.model_check || '';
  $('cfg-agy-probe-url').value = c.brain.antigravity.probe_url || '';

  // Claude
  $('cfg-claude-allow-prod').checked = c.brain.claude.allow_prod !== false;
  $('cfg-claude-bin').value = c.brain.claude.bin || c.brain.claude_bin || 'claude';
  $('cfg-claude-model-chat').value = c.brain.claude.model_chat || c.brain.model_chat || '';
  $('cfg-claude-model-low').value = c.brain.claude.model_chat_low || c.brain.model_chat_low || '';
  $('cfg-claude-model-digest').value = c.brain.claude.model_digest || '';
  $('cfg-claude-model-check').value = c.brain.claude.model_check || '';

  renderApiList();
  renderRouting();

  // System tab
  $('cfg-id-self').value = c.identity.self_qq || '';
  $('cfg-id-maint').value = c.identity.maintainer_qq || '';
  $('cfg-id-tz').value = c.identity.timezone || 'Asia/Shanghai';
  $('cfg-id-names').value = (c.identity.names || []).join(', ');

  $('cfg-ob-url').value = c.onebot.url || '';
  $('cfg-ob-timeout').value = c.onebot.action_timeout || '10s';
  $('cfg-ob-rmin').value = c.onebot.reconnect_min || '1s';
  $('cfg-ob-rmax').value = c.onebot.reconnect_max || '1m0s';
  $('cfg-ob-down').value = c.onebot.down_alert_after || '5m0s';
  $('cfg-router-ignored').value = (c.router.ignored_senders || []).join(', ');

  $('cfg-search-url').value = c.search.url || '';
  $('cfg-stickers-enabled').checked = c.stickers?.enabled ?? false;
  $('cfg-stickers-count').value = c.stickers?.max_count ?? 300;
  $('cfg-stickers-reply').value = c.stickers?.max_per_reply ?? 1;
  $('cfg-stickers-bytes').value = c.stickers?.max_bytes ?? 2097152;
  $('cfg-search-limit').value = c.search.daily_limit ?? 100;
  $('cfg-search-engines').value = (c.search.engines || []).join(', ');
  $('cfg-fetch-enabled').checked = c.search.fetch_enabled ?? true;
  $('cfg-fetch-limit').value = c.search.fetch_daily_limit ?? 60;
  $('cfg-fetch-timeout').value = c.search.fetch_timeout || '15s';
  $('cfg-fetch-proxy').value = c.search.fetch_proxy || 'inherit';

  $('cfg-bf-maxmsg').value = c.backfill.max_messages ?? 300;
  $('cfg-bf-maxage').value = c.backfill.max_age || '24h0m0s';
  $('cfg-bf-page').value = c.backfill.page ?? 50;
  $('cfg-bf-overlap').value = c.backfill.overlap ?? 20;

  $('cfg-send-gap').value = c.send.min_gap || '1s';
  $('cfg-send-pm-chat').value = c.send.per_minute_chat ?? 20;
  $('cfg-send-pm-global').value = c.send.per_minute_global ?? 40;
  $('cfg-ops-interval').value = c.ops.status_interval || '30s';

  $('cfg-path-data').value = c.paths.data || '';
  $('cfg-path-id').value = c.paths.identity || '';
  $('cfg-path-rel').value = c.paths.relations || '';
  $('cfg-ing-max').value = c.ingest.text_max ?? 5000;
  $('cfg-ing-head').value = c.ingest.text_keep_head ?? 4000;
  $('cfg-ing-tail').value = c.ingest.text_keep_tail ?? 500;
  $('cfg-ing-img').value = c.ingest.images_max ?? 4;
  $('cfg-ops-reply').value = c.ops.reply_max ?? 500;
  $('cfg-ops-ttl').value = c.ops.confirm_ttl || '2m0s';

  const disclosure = c.memory_disclosure || {};
  $('cfg-familiarity-hints').checked = !!disclosure.familiarity_hints_enabled;
  $('cfg-cross-chat-shared').checked = !!disclosure.cross_chat_shared_enabled;
  $('cfg-auto-evolve').checked = !!disclosure.auto_evolve_enabled;
  $('cfg-evolve-l2').value = disclosure.evolve_min_days_l2 || 3;
  $('cfg-evolve-l3').value = disclosure.evolve_min_days_l3 || 7;
  syncEvolutionGuide();
  $('familiarity-output').textContent = '点击刷新查看已生效的档位与来源。';
  renderLevels('cfg-person-familiarity', disclosure.person_familiarity, disclosure.locked_people);
  renderLevels('cfg-chat-max-level', disclosure.chat_max_level);

  // Autonomy & Schedule tab
  const au = c.autonomy || {};
  const sc = c.schedule || {};
  const lim = c.usage?.limits || {};
  const rf = c.reflect || {};
  $('cfg-summary-extract-memories').checked = !!rf.summary_extract_memories;

  $('cfg-auto-enabled').checked = au.enabled === true;
  $('cfg-auto-attention').checked = au.attention_enabled === true;
  $('cfg-auto-active-send').checked = au.active_send_enabled === true;
  $('cfg-auto-plans').checked = au.plans_enabled === true;
  $('cfg-auto-free-time').checked = au.free_time_enabled === true;
  $('cfg-auto-approval').checked = au.approval_enabled === true;
  $('cfg-reflect-brief').checked = rf.daily_brief_to_maintainer === true;
  $('cfg-reflect-brief-time').value = rf.daily_brief_time || '';
  syncAutonomySubCardsState();

  $('cfg-sched-enabled').checked = sc.enabled === true;
  $('cfg-sched-quiet').value = sc.quiet_hours || '23:30-07:30';
  $('cfg-sched-quiet-mentions').checked = sc.quiet_allow_mentions === true;
  $('cfg-sched-slots').value = (sc.free_time_slots || []).join(', ');

  $('cfg-auto-as-chat').value = au.active_send_per_chat_daily ?? 3;
  $('cfg-auto-as-global').value = au.active_send_global_daily ?? 8;
  $('cfg-auto-plan-chat').value = au.plan_daily_per_chat ?? 2;
  $('cfg-auto-plan-global').value = au.plan_daily_global ?? 6;
  $('cfg-auto-chk-def').value = au.check_default_interval || '1h0m0s';
  $('cfg-auto-chk-chat').value = au.check_per_chat_daily ?? 12;
  $('cfg-auto-chk-global').value = au.check_global_daily ?? 40;
  $('cfg-auto-chk-cd').value = au.check_speak_cooldown || '30m0s';

  $('cfg-auto-chk-min').value = au.check_min_interval || '15m0s';
  $('cfg-auto-chk-max').value = au.check_max_interval || '6h0m0s';
  $('cfg-auto-plan-noreply').value = au.plan_no_reply_limit ?? 2;
  $('cfg-auto-plan-max').value = au.plan_max_active ?? 30;
  $('cfg-auto-plan-max-chat').value = au.plan_max_per_chat ?? 5;
  $('cfg-auto-apv-days').value = au.approval_expire_days ?? 7;

  $('cfg-limit-check').value = lim.check ?? 1000000;
  $('cfg-limit-check-floor').value = lim.check_floor ?? 150000;
  $('cfg-limit-plan').value = lim.plan ?? 250000;
  $('cfg-limit-free-time').value = lim.free_time ?? 200000;

  syncAllowStateFromConfig(au);
  renderAutonomyChatsTable();

  $('cfg-raw-editor').value = state.rawToml;
}

function readNonNegInt(id, fallback) {
  const raw = $(id)?.value?.trim();
  if (raw === '' || raw === undefined) return fallback;
  const n = parseInt(raw, 10);
  return Number.isNaN(n) ? fallback : n;
}

function formatLevelDisplayKey(person, key) {
  const s = (key || '').trim();
  if (person) return s.replace(/^qq:(?:p:)?/, '');
  return s.replace(/^qq:g:/, '');
}

function normalizeLevelKey(person, raw) {
  const s = (raw || '').trim();
  if (!s) return '';
  if (person) {
    if (/^[1-9]\d*$/.test(s)) return `qq:${s}`;
    if (/^qq:[1-9]\d*$/.test(s)) return s;
    if (/^qq:p:[1-9]\d*$/.test(s)) return `qq:${s.slice(5)}`;
    return null;
  }
  if (/^[1-9]\d*$/.test(s)) return `qq:g:${s}`;
  if (/^qq:g:[1-9]\d*$/.test(s)) return s;
  return null;
}

function lookupDisclosureLabel(person, canonicalKey) {
  if (!canonicalKey) return '';
  const all = buildCombinedChatRows();
  if (person) {
    const qq = canonicalKey.replace(/^qq:/, '');
    const maintQQ = state.config?.identity?.maintainer_qq;
    const priv = all.find((it) => it.key === `qq:p:${qq}`);
    if (maintQQ && String(maintQQ) === qq) {
      return priv?.name && priv.name !== priv.key ? `${priv.name} · 维护者` : '维护者';
    }
    if (priv?.name && priv.name !== priv.key) return priv.name;
    return '';
  }
  const grp = all.find((it) => it.key === canonicalKey);
  if (grp?.name && grp.name !== grp.key) return grp.name;
  return '';
}

function updateLevelRowHint(row, person) {
  const input = row.querySelector('input');
  const hint = row.querySelector('[data-level-hint]');
  if (!input || !hint) return;
  const canonical = normalizeLevelKey(person, input.value);
  const label = canonical ? lookupDisclosureLabel(person, canonical) : '';
  hint.textContent = label;
  hint.style.display = label ? '' : 'none';
}

function refreshDisclosureSuggestions() {
  const all = buildCombinedChatRows();
  const dlPeople = $('dl-known-people');
  if (dlPeople) {
    dlPeople.replaceChildren();
    const seen = new Set();
    const addPersonOpt = (qq, name) => {
      if (!qq || seen.has(qq)) return;
      seen.add(qq);
      const opt = document.createElement('option');
      opt.value = qq;
      if (name) opt.label = name;
      dlPeople.append(opt);
    };
    const maintQQ = state.config?.identity?.maintainer_qq;
    if (maintQQ) addPersonOpt(String(maintQQ), '维护者');
    for (const ch of all) {
      if (!ch.key.startsWith('qq:p:')) continue;
      const qq = ch.key.slice(5);
      addPersonOpt(qq, ch.name && ch.name !== ch.key ? ch.name : '');
    }
  }

  const groups = all.filter((it) => it.key.startsWith('qq:g:'));
  const dlGroups = $('dl-known-groups');
  if (dlGroups) {
    dlGroups.replaceChildren();
    for (const g of groups) {
      const gid = g.key.slice(5);
      const opt = document.createElement('option');
      opt.value = gid;
      if (g.name && g.name !== g.key) opt.label = g.name;
      dlGroups.append(opt);
    }
  }

  const picker = $('pick-chat-level');
  if (picker) {
    const prev = picker.value;
    picker.replaceChildren(new Option('从已拉取群聊快捷添加...', ''));
    for (const g of groups) {
      const gid = g.key.slice(5);
      const label = g.name && g.name !== g.key ? `${g.name} (${gid})` : gid;
      picker.add(new Option(label, gid));
    }
    if ([...picker.options].some((o) => o.value === prev)) picker.value = prev;
  }

  for (const [id, person] of [['cfg-person-familiarity', true], ['cfg-chat-max-level', false]]) {
    const container = $(id);
    if (!container) continue;
    for (const row of container.children) {
      updateLevelRowHint(row, person);
    }
  }
}

function syncEvolutionGuide() {
  const status = $('cfg-auto-evolve').checked ? '保存后按以下门槛演进。' : '自动演进已关闭，可提前设置门槛。';
  $('cfg-evolve-guide').textContent = status + '按不同自然日统计发言，升 L2 至少有 1 天在同一会话互动，升 L3 至少有 2 天。L3 门槛不能低于 L2。';
}

function addLevelRow(id, key = '', level = '', locked = false) {
  const person = id === 'cfg-person-familiarity';
  const row = document.createElement('div');
  row.className = 'inline-form';
  row.style.flexWrap = 'wrap';
  const input = document.createElement('input');
  input.type = 'text';
  input.className = 'grow';
  input.setAttribute('list', person ? 'dl-known-people' : 'dl-known-groups');
  input.placeholder = person ? 'QQ 号，如 123456' : '群号，如 123456';
  input.setAttribute('aria-label', person ? '人员 QQ 号' : '群聊群号');
  input.value = formatLevelDisplayKey(person, key);
  const hint = document.createElement('span');
  hint.className = 'badge badge-gray';
  hint.dataset.levelHint = '1';
  hint.style.display = 'none';
  const select = document.createElement('select');
  select.style.width = 'auto';
  select.setAttribute('aria-label', person ? '人员熟悉度' : '群聊披露上限');
  const labels = person ? ['L1 初识', 'L2 认识', 'L3 常聊熟人'] : ['L1', 'L2 普通群默认', 'L3 熟人群'];
  labels.forEach(label => select.add(new Option(label, label.slice(0, 2))));
  select.value = level || (person ? 'L1' : 'L2');
  const remove = document.createElement('button');
  remove.type = 'button';
  remove.className = 'btn btn-outline btn-sm';
  remove.textContent = '删除';
  remove.addEventListener('click', () => row.remove());
  input.addEventListener('input', () => updateLevelRowHint(row, person));
  row.append(input, hint, select);
  if (person) {
    const label = document.createElement('label');
    const lock = document.createElement('input');
    lock.type = 'checkbox';
    lock.checked = locked;
    label.append(lock, '🔒锁定');
    row.append(label);
    if (locked && !level) row.dataset.lockOnly = '1';
  }
  row.append(remove);
  $(id).append(row);
  updateLevelRowHint(row, person);
  if (!key) input.focus();
}

function renderLevels(id, levels, lockedPeople) {
  $(id).replaceChildren();
  const locked = new Set(lockedPeople || []);
  const keys = new Set([...Object.keys(levels || {}), ...locked]);
  for (const key of keys) addLevelRow(id, key, levels?.[key], locked.has(key));
  refreshDisclosureSuggestions();
}

function collectLevels(id, lockedPeople) {
  const seen = new Set();
  const person = id === 'cfg-person-familiarity';
  const levels = Object.create(null);
  for (const row of $(id).children) {
    const input = row.querySelector('input');
    const raw = input.value.trim();
    const key = normalizeLevelKey(person, raw);
    if (!raw || key === null) {
      input.focus();
      throw new Error(person
        ? `人员 QQ 号无效：${raw || '不能为空'}（请直接填纯数字 QQ 号或 qq:<QQ号>）`
        : `群号无效：${raw || '不能为空'}（请直接填纯数字群号或 qq:g:<群号>）`);
    }
    if (seen.has(key)) {
      input.focus();
      throw new Error('请删除重复的熟悉度配置：' + formatLevelDisplayKey(person, key));
    }
    seen.add(key);
    if (person && row.querySelector('input[type="checkbox"]').checked) lockedPeople.push(key);
    const level = row.querySelector('select').value;
    if (!row.dataset.lockOnly || level !== 'L1') levels[key] = level;
  }
  return levels;
}

function syncAutonomySubCardsState() {
  const on = $('cfg-auto-enabled')?.checked === true;
  document.querySelectorAll('[data-auto-sub="1"]').forEach((el) => {
    el.classList.toggle('muted-card', !on);
  });
}

function syncAllowStateFromConfig(au) {
  const att = Array.isArray(au.attention_allow_chats) ? au.attention_allow_chats : [];
  const act = Array.isArray(au.active_send_allow_chats) ? au.active_send_allow_chats : [];
  const pln = Array.isArray(au.plan_allow_chats) ? au.plan_allow_chats : [];

  state.allowSets.attention = new Set(att);
  state.allowSets.active_send = new Set(act);
  state.allowSets.plan = new Set(pln);

  state.allowModes.attention = att.length > 0 ? 'selected' : 'all';
  state.allowModes.active_send = act.length > 0 ? 'selected' : 'all';
  state.allowModes.plan = pln.length > 0 ? 'selected' : 'all';

  $('cfg-allow-mode-attention').value = state.allowModes.attention;
  $('cfg-allow-mode-active-send').value = state.allowModes.active_send;
  $('cfg-allow-mode-plan').value = state.allowModes.plan;
  updateAllowModeBadges();
}

function updateAllowModeBadges() {
  const cfg = [
    ['attention', 'allow-count-attention', '全部已准入群'],
    ['active_send', 'allow-count-active-send', '全部已准入会话'],
    ['plan', 'allow-count-plan', '全部已准入会话'],
  ];
  for (const [kind, badgeId, allLabel] of cfg) {
    const el = $(badgeId);
    if (!el) continue;
    if (state.allowModes[kind] === 'all') {
      el.className = 'badge badge-gray';
      el.textContent = allLabel;
    } else {
      const n = state.allowSets[kind].size;
      el.className = n > 0 ? 'badge badge-blue' : 'badge badge-warn';
      el.textContent = `已选 ${n} 个`;
    }
  }
}

function buildCombinedChatRows() {
  const byKey = new Map();
  for (const ch of state.chats || []) {
    byKey.set(ch.key, { ...ch, known: true });
  }
  const extraKeys = [
    ...state.allowSets.attention,
    ...state.allowSets.active_send,
    ...state.allowSets.plan,
    ...state.manualChats,
  ];
  const maintQQ = state.config?.identity?.maintainer_qq;
  for (const key of extraKeys) {
    if (!key || byKey.has(key)) continue;
    const isGroup = key.startsWith('qq:g:');
    const isPrivate = key.startsWith('qq:p:');
    const isMaint = isPrivate && maintQQ && key === `qq:p:${maintQQ}`;
    byKey.set(key, {
      index: '',
      key,
      status: 'unknown',
      last: '—',
      name: isMaint ? '维护者私聊' : key,
      kind: isGroup ? '群聊' : isPrivate ? '私聊' : '会话',
      isMaint,
      known: false,
    });
  }

  const statusOrder = { active: 0, pending: 1, disabled: 2, left: 3, unknown: 4 };
  const all = [...byKey.values()];
  all.sort((a, b) => {
    if (a.isMaint !== b.isMaint) return a.isMaint ? -1 : 1;
    const sa = statusOrder[a.status] ?? 9;
    const sb = statusOrder[b.status] ?? 9;
    if (sa !== sb) return sa - sb;
    return a.key.localeCompare(b.key);
  });
  return all;
}

function renderAllowCheckCell(item, kind) {
  if (kind === 'attention' && !item.key.startsWith('qq:g:')) {
    return '<span class="muted small">—（仅群聊）</span>';
  }
  const mode = state.allowModes[kind];
  const checked = mode === 'selected' && state.allowSets[kind].has(item.key);
  const hint = mode === 'all' ? '默认允许' : (checked ? '已允许' : '未允许');
  return `
    <label class="access-check-cell" title="${mode === 'all' ? '当前为全部已准入会话；勾选任意一项将自动切为仅限勾选模式' : '勾选表示加入白名单'}">
      <input type="checkbox" data-allow-kind="${kind}" data-chat-key="${escapeHtml(item.key)}" ${checked ? 'checked' : ''} />
      <span class="access-check-hint">${hint}</span>
    </label>
  `;
}

function renderChatRowHTML(item) {
  const statusHtml = item.status === 'unknown'
    ? '<span class="badge badge-gray">未在会话列表</span>'
    : chatStatusBadge(item.status);
  let opsHtml = '';
  if (state.bridgeOnline) {
    if (item.status !== 'active') {
      opsHtml += `<button type="button" class="btn btn-success btn-sm" data-row-ctl="allow" data-chat-key="${escapeHtml(item.key)}">准入</button>`;
    } else {
      opsHtml += `<button type="button" class="btn btn-outline btn-sm" data-row-ctl="mute" data-chat-key="${escapeHtml(item.key)}">静音1h</button>`;
      opsHtml += `<button type="button" class="btn btn-outline btn-sm" data-row-ctl="unmute" data-chat-key="${escapeHtml(item.key)}">解禁</button>`;
      if (!item.isMaint) {
        opsHtml += `<button type="button" class="btn btn-danger btn-sm" data-row-ctl="deny" data-chat-key="${escapeHtml(item.key)}">停用</button>`;
      }
    }
  } else {
    opsHtml = '<span class="muted small">bridge 离线</span>';
  }
  return `
    <tr>
      <td>
        <div class="access-chat-title">
          ${item.index ? `<span class="badge badge-gray">#${escapeHtml(item.index)}</span>` : ''}
          <span>${escapeHtml(item.name)}</span>
          ${item.isMaint ? '<span class="badge badge-blue">维护者</span>' : `<span class="badge badge-gray">${escapeHtml(item.kind)}</span>`}
        </div>
        <div class="access-chat-sub">${escapeHtml(item.key)}${item.last && item.last !== '—' ? ` · 最近 ${escapeHtml(item.last)}` : ''}</div>
      </td>
      <td>
        <div class="access-ops">
          ${statusHtml}
          ${opsHtml}
        </div>
      </td>
      <td class="col-center">${renderAllowCheckCell(item, 'attention')}</td>
      <td class="col-center">${renderAllowCheckCell(item, 'active_send')}</td>
      <td class="col-center">${renderAllowCheckCell(item, 'plan')}</td>
    </tr>
  `;
}

function renderAutonomyChatsTable() {
  refreshDisclosureSuggestions();
  const tbody = $('autonomy-chats-tbody');
  if (!tbody) return;
  updateAllowModeBadges();

  const all = buildCombinedChatRows();
  const groups = all.filter((it) => it.key.startsWith('qq:g:'));
  const privates = all.filter((it) => it.key.startsWith('qq:p:'));
  const others = all.filter((it) => !it.key.startsWith('qq:g:') && !it.key.startsWith('qq:p:'));

  const chunks = [];
  if (state.chatFilter === 'all' || state.chatFilter === 'group') {
    if (groups.length > 0) {
      chunks.push(`<tr class="access-group-sep"><td colspan="5">群聊（${groups.length}）</td></tr>`);
      chunks.push(...groups.map(renderChatRowHTML));
    }
  }
  if (state.chatFilter === 'all' || state.chatFilter === 'private') {
    if (privates.length > 0) {
      chunks.push(`<tr class="access-group-sep"><td colspan="5">私聊（${privates.length}）</td></tr>`);
      chunks.push(...privates.map(renderChatRowHTML));
    }
  }
  if (state.chatFilter === 'all' && others.length > 0) {
    chunks.push(`<tr class="access-group-sep"><td colspan="5">其他会话（${others.length}）</td></tr>`);
    chunks.push(...others.map(renderChatRowHTML));
  }

  if (chunks.length === 0) {
    tbody.innerHTML = '<tr><td colspan="5" class="select-empty">暂无匹配的会话，可在下方手动输入群号或 QQ 号添加。</td></tr>';
    return;
  }
  tbody.innerHTML = chunks.join('');

  tbody.querySelectorAll('input[data-allow-kind]').forEach((cb) => {
    cb.addEventListener('change', () => {
      const kind = cb.dataset.allowKind;
      const key = cb.dataset.chatKey;
      if (state.allowModes[kind] === 'all') {
        state.allowModes[kind] = 'selected';
        state.allowSets[kind] = new Set();
        const selId = kind === 'attention' ? 'cfg-allow-mode-attention'
          : kind === 'active_send' ? 'cfg-allow-mode-active-send' : 'cfg-allow-mode-plan';
        $(selId).value = 'selected';
      }
      if (cb.checked) {
        state.allowSets[kind].add(key);
      } else {
        state.allowSets[kind].delete(key);
      }
      renderAutonomyChatsTable();
    });
  });

  tbody.querySelectorAll('button[data-row-ctl]').forEach((btn) => {
    btn.addEventListener('click', () => {
      const op = btn.dataset.rowCtl;
      const key = btn.dataset.chatKey;
      if (op === 'allow') runCtl(`allow ${key}`);
      else if (op === 'mute') runCtl(`mute ${key} 1h`);
      else if (op === 'unmute') runCtl(`unmute ${key}`);
      else if (op === 'deny') runCtlWithAutoConfirm(`deny ${key}`);
    });
  });
}

function parseManualChatInput() {
  const raw = ($('manual-chat-id').value || '').trim();
  if (!raw) {
    toast('请先输入群号、QQ 号或完整的 qq:g:... / qq:p:...', 'warn');
    return '';
  }
  if (/^qq:[gp]:\d+$/.test(raw)) {
    return raw;
  }
  if (/^\d+$/.test(raw)) {
    const t = $('manual-chat-type').value === 'p' ? 'p' : 'g';
    return `qq:${t}:${raw}`;
  }
  toast('格式无效：请输入纯数字群号/QQ号，或 qq:g:<群号> / qq:p:<QQ号>', 'err');
  return '';
}

function renderApiList() {
  const wrap = $('api-list');
  const apis = state.config?.brain?.api || {};
  const names = Object.keys(apis).sort();
  const secMap = secretPresentMap();

  if (names.length === 0) {
    wrap.innerHTML = `<div class="api-empty">尚未配置 OpenAI 兼容 API 端点。点击右上角「+ 新增 API 端点」即可添加 DeepSeek / OpenRouter / Gemini / 自定义中转。</div>`;
    return;
  }

  wrap.innerHTML = names.map((name) => {
    const a = apis[name];
    const keyEnv = a.api_key_env || '';
    const keyOk = keyEnv ? !!secMap[keyEnv] : true;
    const prod = a.allow_prod === true;
    return `
      <div class="api-card">
        <div class="api-card-top">
          <div class="api-name">api:${escapeHtml(name)}</div>
          <div class="btn-row">
            <span class="badge badge-blue">${escapeHtml(a.dialect || 'openai')}</span>
            <span class="badge ${prod ? 'badge-green' : 'badge-warn'}">${prod ? '允许生产' : '仅回放/测试'}</span>
          </div>
        </div>
        <div class="api-meta">地址：<code>${escapeHtml(a.base_url || '')}</code></div>
        <div class="api-meta">模型：chat=<code>${escapeHtml(a.model_chat || '—')}</code> · proxy=<code>${escapeHtml(a.proxy || 'inherit')}</code></div>
        <div class="api-meta">
          密钥：${keyEnv ? `<code>${escapeHtml(keyEnv)}</code> <span class="badge ${keyOk ? 'badge-green' : 'badge-red'}">${keyOk ? '已设置' : '未设置'}</span>` : '<span class="muted">无需密钥</span>'}
        </div>
        <div class="btn-row" style="margin-top:4px">
          <button class="btn btn-outline btn-sm" data-api-edit="${escapeHtml(name)}">编辑</button>
          <button class="btn btn-danger btn-sm" data-api-del="${escapeHtml(name)}">删除</button>
        </div>
      </div>
    `;
  }).join('');

  wrap.querySelectorAll('[data-api-edit]').forEach((btn) => {
    btn.addEventListener('click', () => openApiModal(btn.dataset.apiEdit));
  });
  wrap.querySelectorAll('[data-api-del]').forEach((btn) => {
    btn.addEventListener('click', () => deleteApiEndpoint(btn.dataset.apiDel));
  });
}

function collectConfigFromForms() {
  const c = structuredClone(state.config);
  c.brain.chat_check_isolated_chats = poolLines($('isolated-chats').value);
  c.brain.roles = $('use-roles').checked ? structuredClone(state.roleDraft) : {};
  if ($('use-roles').checked && !hasTarget(c.brain.roles.chat)) throw new Error('请选择主聊模型');
  c.brain.provider = $('cfg-brain-provider').value;
  c.brain.digest_provider = $('cfg-brain-digest-provider').value;
  c.brain.digest_model = $('cfg-brain-digest-model').value.trim();
  c.brain.slots = parseInt($('cfg-brain-slots').value, 10) || 2;

  c.brain.antigravity.allow_prod = $('cfg-agy-allow-prod').checked;
  c.brain.antigravity.bin = $('cfg-agy-bin').value.trim();
  c.brain.antigravity.auth_mode = $('cfg-agy-auth-mode').value;
  c.brain.antigravity.model_chat = $('cfg-agy-model-chat').value.trim();
  c.brain.antigravity.model_chat_low = $('cfg-agy-model-low').value.trim();
  c.brain.antigravity.model_digest = $('cfg-agy-model-digest').value.trim();
  c.brain.antigravity.model_check = $('cfg-agy-model-check').value.trim();
  c.brain.antigravity.probe_url = $('cfg-agy-probe-url').value.trim();

  c.brain.claude.allow_prod = $('cfg-claude-allow-prod').checked;
  c.brain.claude.bin = $('cfg-claude-bin').value.trim();
  c.brain.claude.model_chat = $('cfg-claude-model-chat').value.trim();
  c.brain.claude.model_chat_low = $('cfg-claude-model-low').value.trim();
  c.brain.claude.model_digest = $('cfg-claude-model-digest').value.trim();
  c.brain.claude.model_check = $('cfg-claude-model-check').value.trim();

  c.identity.self_qq = parseInt($('cfg-id-self').value, 10) || 0;
  c.identity.maintainer_qq = parseInt($('cfg-id-maint').value, 10) || 0;
  c.identity.timezone = $('cfg-id-tz').value.trim();
  c.identity.names = $('cfg-id-names').value.split(/[,，\n]/).map((s) => s.trim()).filter(Boolean);

  c.onebot.url = $('cfg-ob-url').value.trim();
  c.onebot.action_timeout = $('cfg-ob-timeout').value.trim();
  c.onebot.reconnect_min = $('cfg-ob-rmin').value.trim();
  c.onebot.reconnect_max = $('cfg-ob-rmax').value.trim();
  c.onebot.down_alert_after = $('cfg-ob-down').value.trim();

  c.router.ignored_senders = $('cfg-router-ignored').value
    .split(/[,，\s]+/)
    .map((s) => s.trim())
    .filter(Boolean)
    .map((s) => parseInt(s, 10))
    .filter((n) => !Number.isNaN(n) && n > 0);

  c.search.url = $('cfg-search-url').value.trim();
  c.stickers = {
    enabled: $('cfg-stickers-enabled').checked,
    max_count: Number($('cfg-stickers-count').value),
    max_per_reply: Number($('cfg-stickers-reply').value),
    max_bytes: Number($('cfg-stickers-bytes').value),
  };
  c.search.daily_limit = parseInt($('cfg-search-limit').value, 10) || 0;
  c.search.engines = $('cfg-search-engines').value.split(/[,，\s]+/).map((s) => s.trim()).filter(Boolean);
  c.search.fetch_enabled = $('cfg-fetch-enabled').checked;
  c.search.fetch_daily_limit = Number($('cfg-fetch-limit').value);
  c.search.fetch_timeout = $('cfg-fetch-timeout').value.trim();
  c.search.fetch_proxy = $('cfg-fetch-proxy').value.trim();

  c.backfill.max_messages = parseInt($('cfg-bf-maxmsg').value, 10) || 300;
  c.backfill.max_age = $('cfg-bf-maxage').value.trim();
  c.backfill.page = parseInt($('cfg-bf-page').value, 10) || 50;
  c.backfill.overlap = parseInt($('cfg-bf-overlap').value, 10) || 0;

  c.send.min_gap = $('cfg-send-gap').value.trim();
  c.send.per_minute_chat = parseInt($('cfg-send-pm-chat').value, 10) || 20;
  c.send.per_minute_global = parseInt($('cfg-send-pm-global').value, 10) || 40;
  c.ops.status_interval = $('cfg-ops-interval').value.trim();

  c.paths.data = $('cfg-path-data').value.trim();
  c.paths.identity = $('cfg-path-id').value.trim();
  c.paths.relations = $('cfg-path-rel').value.trim();

  c.ingest.text_max = parseInt($('cfg-ing-max').value, 10) || 5000;
  c.ingest.text_keep_head = parseInt($('cfg-ing-head').value, 10) || 4000;
  c.ingest.text_keep_tail = parseInt($('cfg-ing-tail').value, 10) || 500;
  c.ingest.images_max = parseInt($('cfg-ing-img').value, 10) || 4;
  c.ops.reply_max = parseInt($('cfg-ops-reply').value, 10) || 500;
  c.ops.confirm_ttl = $('cfg-ops-ttl').value.trim();

  const lockedPeople = [];
  const l2 = $('cfg-evolve-l2');
  const l3 = $('cfg-evolve-l3');
  if (!l2.checkValidity() || !l3.checkValidity() || l3.valueAsNumber < l2.valueAsNumber) {
    throw new Error('升 L2 需 1–90 天，升 L3 需 2–180 天且不能少于 L2');
  }
  c.memory_disclosure = {
    auto_evolve_enabled: $('cfg-auto-evolve').checked,
    evolve_min_days_l2: l2.valueAsNumber,
    evolve_min_days_l3: l3.valueAsNumber,
    familiarity_hints_enabled: $('cfg-familiarity-hints').checked,
    cross_chat_shared_enabled: $('cfg-cross-chat-shared').checked,
    person_familiarity: collectLevels('cfg-person-familiarity', lockedPeople),
    locked_people: lockedPeople,
    chat_max_level: collectLevels('cfg-chat-max-level'),
  };

  // Autonomy, Schedule, Usage Limits & Reflect Brief
  const allowErrs = [];
  const allowLabel = { attention: '注意力巡群白名单', active_send: '主动发言白名单', plan: '主动计划白名单' };
  for (const kind of ['attention', 'active_send', 'plan']) {
    if (state.allowModes[kind] === 'selected' && state.allowSets[kind].size === 0) {
      allowErrs.push(`${allowLabel[kind]}选择了「仅限下方勾选」，但尚未勾选任何会话`);
    }
  }
  if (allowErrs.length > 0) {
    throw new Error(allowErrs.join('；') + '。请至少勾选一项，或切换为「全部已准入会话」（若需关闭功能请取消下方对应开关）。');
  }

  c.autonomy = c.autonomy || {};
  c.autonomy.enabled = $('cfg-auto-enabled').checked;
  c.autonomy.attention_enabled = $('cfg-auto-attention').checked;
  c.autonomy.active_send_enabled = $('cfg-auto-active-send').checked;
  c.autonomy.plans_enabled = $('cfg-auto-plans').checked;
  c.autonomy.free_time_enabled = $('cfg-auto-free-time').checked;
  c.autonomy.approval_enabled = $('cfg-auto-approval').checked;
  c.autonomy.attention_allow_chats = state.allowModes.attention === 'selected' ? [...state.allowSets.attention] : [];
  c.autonomy.active_send_allow_chats = state.allowModes.active_send === 'selected' ? [...state.allowSets.active_send] : [];
  c.autonomy.plan_allow_chats = state.allowModes.plan === 'selected' ? [...state.allowSets.plan] : [];

  c.autonomy.active_send_per_chat_daily = readNonNegInt('cfg-auto-as-chat', 3);
  c.autonomy.active_send_global_daily = readNonNegInt('cfg-auto-as-global', 8);
  c.autonomy.plan_daily_per_chat = readNonNegInt('cfg-auto-plan-chat', 2);
  c.autonomy.plan_daily_global = readNonNegInt('cfg-auto-plan-global', 6);
  c.autonomy.check_default_interval = $('cfg-auto-chk-def').value.trim();
  c.autonomy.check_per_chat_daily = readNonNegInt('cfg-auto-chk-chat', 12);
  c.autonomy.check_global_daily = readNonNegInt('cfg-auto-chk-global', 40);
  c.autonomy.check_speak_cooldown = $('cfg-auto-chk-cd').value.trim();
  c.autonomy.check_min_interval = $('cfg-auto-chk-min').value.trim();
  c.autonomy.check_max_interval = $('cfg-auto-chk-max').value.trim();
  c.autonomy.plan_no_reply_limit = readNonNegInt('cfg-auto-plan-noreply', 2);
  c.autonomy.plan_max_active = readNonNegInt('cfg-auto-plan-max', 30);
  c.autonomy.plan_max_per_chat = readNonNegInt('cfg-auto-plan-max-chat', 5);
  c.autonomy.approval_expire_days = readNonNegInt('cfg-auto-apv-days', 7);

  c.schedule = c.schedule || {};
  c.schedule.enabled = $('cfg-sched-enabled').checked;
  c.schedule.quiet_hours = $('cfg-sched-quiet').value.trim();
  c.schedule.quiet_allow_mentions = $('cfg-sched-quiet-mentions').checked;
  c.schedule.free_time_slots = $('cfg-sched-slots').value
    .split(/[,，\s]+/)
    .map((s) => s.trim())
    .filter(Boolean);

  c.usage = c.usage || {};
  c.usage.limits = { ...(c.usage.limits || {}) };
  c.usage.limits.check = readNonNegInt('cfg-limit-check', 1000000);
  c.usage.limits.check_floor = readNonNegInt('cfg-limit-check-floor', 150000);
  c.usage.limits.plan = readNonNegInt('cfg-limit-plan', 250000);
  c.usage.limits.free_time = readNonNegInt('cfg-limit-free-time', 200000);

  c.reflect = c.reflect || {};
  c.reflect.summary_extract_memories = $('cfg-summary-extract-memories').checked;
  c.reflect.daily_brief_to_maintainer = $('cfg-reflect-brief').checked;
  c.reflect.daily_brief_time = $('cfg-reflect-brief-time').value.trim();

  return c;
}

async function validateOrSaveConfig(save, forceMode = null) {
  const mode = forceMode || (state.activeTab === 'system' && state.sysMode === 'raw' ? 'raw' : 'structured');
  let payload;
  try {
    payload = mode === 'raw'
      ? { mode: 'raw', raw: $('cfg-raw-editor').value }
      : { mode: 'structured', config: collectConfigFromForms() };
  } catch (e) {
    toast(e.message, 'warn', 6500);
    return false;
  }

  try {
    if (!save) {
      const res = await api('/api/config/validate', { method: 'POST', body: payload });
      if (res.valid) {
        toast('配置校验通过 ✓', 'ok');
      } else {
        toast(`校验失败：${res.error}`, 'err', 6000);
      }
      return res.valid;
    }
    const res = await api('/api/config', { method: 'PUT', body: payload });
    state.config = res.config;
    state.rawToml = res.raw;
    await loadConfig();
    updateBanners(res.restart_needed, true, '');
    publicationToast(res);
    refreshStatus(false);
    return true;
  } catch (e) {
    toast(e.message, 'err', 6000);
    return false;
  }
}

/* ==================== API Endpoint Modal ==================== */

function setApiProxyValue(val) {
  const v = (val || '').trim();
  const modeSel = $('api-proxy-mode');
  const customInp = $('api-proxy-custom');
  if (v === '' || v === 'inherit') {
    modeSel.value = 'inherit';
    customInp.value = '';
    customInp.classList.add('hidden');
  } else if (v === 'direct') {
    modeSel.value = 'direct';
    customInp.value = '';
    customInp.classList.add('hidden');
  } else {
    modeSel.value = 'custom';
    customInp.value = v;
    customInp.classList.remove('hidden');
  }
}

function getApiProxyValue() {
  const mode = $('api-proxy-mode').value;
  if (mode === 'direct') return 'direct';
  if (mode === 'inherit') return 'inherit';
  return $('api-proxy-custom').value.trim();
}

const GEMINI_SAFETY_OPTIONS = [
  ['', '默认（不传）'],
  ['OFF', '完全关闭 (OFF)'],
  ['BLOCK_NONE', '不拦截 (BLOCK_NONE)'],
  ['BLOCK_ONLY_HIGH', '仅拦截高风险 (BLOCK_ONLY_HIGH)'],
  ['BLOCK_MEDIUM_AND_ABOVE', '拦截中高风险 (BLOCK_MEDIUM_AND_ABOVE)'],
  ['BLOCK_LOW_AND_ABOVE', '最严格 (BLOCK_LOW_AND_ABOVE)'],
];

function initGeminiSafetySelects() {
  const html = GEMINI_SAFETY_OPTIONS.map(([v, label]) => `<option value="${v}">${label}</option>`).join('');
  document.querySelectorAll('[data-gem-safety]').forEach((sel) => {
    if (!sel.options.length) sel.innerHTML = html;
  });
}

function updateGeminiSectionVisibility() {
  const show = $('api-dialect').value === 'gemini-native';
  $('api-gemini-section').classList.toggle('hidden', !show);
}

function loadGeminiFieldsToModal(gem) {
  initGeminiSafetySelects();
  const g = gem || {};
  $('api-gem-media-res').value = g.media_resolution || '';
  $('api-gem-thinking-budget').value = g.thinking_budget !== undefined && g.thinking_budget !== null ? String(g.thinking_budget) : '';
  $('api-gem-stop-seq').value = (g.stop_sequences || []).join(', ');
  $('api-gem-include-thoughts').checked = g.include_thoughts === true;
  const ss = g.safety_settings || {};
  document.querySelectorAll('[data-gem-safety]').forEach((sel) => {
    sel.value = ss[sel.dataset.gemSafety] || '';
  });
  updateGeminiSectionVisibility();
}

function collectGeminiFieldsFromModal() {
  if ($('api-dialect').value !== 'gemini-native') {
    return {};
  }
  const safety = {};
  document.querySelectorAll('[data-gem-safety]').forEach((sel) => {
    if (sel.value) safety[sel.dataset.gemSafety] = sel.value;
  });
  const stops = $('api-gem-stop-seq').value
    .split(/[,，\n]/)
    .map((s) => s.trim())
    .filter(Boolean);
  const out = {
    media_resolution: $('api-gem-media-res').value,
    safety_settings: Object.keys(safety).length ? safety : undefined,
    stop_sequences: stops.length ? stops : undefined,
  };
  const tbRaw = $('api-gem-thinking-budget').value.trim();
  if (tbRaw !== '') {
    const tb = parseInt(tbRaw, 10);
    if (!Number.isNaN(tb)) out.thinking_budget = tb;
  }
  if ($('api-gem-include-thoughts').checked) {
    out.include_thoughts = true;
  }
  return out;
}

function openApiModal(editName = null) {
  state.editingApiName = editName;
  $('api-pool').value = editName ? (state.config.brain.api[editName].models || []).join('\n') : '';
  $('api-pool-preview').replaceChildren();
  state.apiModalFetchedModels = null;
  const sel = $('api-dialect');
  sel.innerHTML = state.dialects
    .map((d) => `<option value="${escapeHtml(d.id)}">${escapeHtml(d.label)} (${escapeHtml(d.id)})</option>`)
    .join('');

  $('api-modal-title').textContent = editName ? `编辑 API 端点：api:${editName}` : '新增 API 端点';
  const nameInput = $('api-name');
  nameInput.disabled = !!editName;
  $('api-inline-secret').value = '';

  if (editName) {
    const a = state.config.brain.api[editName];
    nameInput.value = editName;
    sel.value = a.dialect || 'openai';
    $('api-base-url').value = a.base_url || '';
    $('api-probe-url').value = a.probe_url || '';
    $('api-key-env').value = a.api_key_env || '';
    setApiProxyValue(a.proxy || 'inherit');
    $('api-model-chat').value = a.model_chat || '';
    $('api-model-low').value = a.model_chat_low || '';
    $('api-model-digest').value = a.model_digest || '';
    $('api-model-check').value = a.model_check || '';
    $('api-max-out').value = a.max_output_tokens ?? 0;
    $('api-allow-prod').checked = a.allow_prod === true;
    $('api-compat-maxfield').value = a.compat?.max_tokens_field || '';
    $('api-compat-sysrole').value = a.compat?.system_role || '';
    $('api-compat-effort').value = a.compat?.reasoning_effort || '';
    $('api-compat-stream-usage').checked = a.compat?.stream_include_usage !== false;
    $('api-compat-strip-reason').checked = a.compat?.strip_reasoning_content !== false;
    $('api-extra-headers').value = a.extra_headers && Object.keys(a.extra_headers).length ? JSON.stringify(a.extra_headers, null, 2) : '';
    $('api-extra-body').value = a.compat?.extra_body && Object.keys(a.compat.extra_body).length ? JSON.stringify(a.compat.extra_body, null, 2) : '';
    loadGeminiFieldsToModal(a.gemini);
  } else {
    nameInput.value = '';
    sel.value = 'deepseek';
    applyDialectPreset('deepseek');
    $('api-probe-url').value = '';
    $('api-max-out').value = 0;
    $('api-allow-prod').checked = true;
    $('api-compat-maxfield').value = '';
    $('api-compat-sysrole').value = '';
    $('api-compat-effort').value = '';
    $('api-compat-stream-usage').checked = true;
    $('api-compat-strip-reason').checked = true;
    $('api-extra-headers').value = '';
    $('api-extra-body').value = '';
    loadGeminiFieldsToModal(null);
  }
  $('api-modal').classList.remove('hidden');
}

function applyDialectPreset(id) {
  const p = state.dialects.find((d) => d.id === id);
  if (!p) return;
  const presetNames = new Set(['', 'relay', 'gemini', ...state.dialects.map((d) => d.id)]);
  if (!$('api-name').disabled && presetNames.has($('api-name').value.trim())) {
    $('api-name').value = p.id === 'custom' ? 'relay' : p.id === 'gemini-native' ? 'gemini' : p.id;
  }
  $('api-base-url').value = p.base_url;
  $('api-key-env').value = p.api_key_env;
  setApiProxyValue(p.default_proxy);
  $('api-model-chat').value = p.default_chat;
  $('api-model-low').value = p.default_low;
  $('api-model-digest').value = p.default_low;
  $('api-model-check').value = p.default_low;
}

function closeApiModal() {
  $('api-modal').classList.add('hidden');
}

async function saveApiModal() {
  const name = $('api-name').value.trim();
  if (!/^[a-z0-9_-]+$/.test(name)) {
    toast('端点名称只允许小写字母、数字、下划线和连字符', 'err');
    return;
  }
  let extraHeaders = {};
  const ehRaw = $('api-extra-headers').value.trim();
  if (ehRaw) {
    try {
      extraHeaders = JSON.parse(ehRaw);
      if (typeof extraHeaders !== 'object' || Array.isArray(extraHeaders) || !extraHeaders) {
        throw new Error('必须是 JSON 对象');
      }
    } catch (e) {
      toast(`extra_headers JSON 无效：${e.message}`, 'err');
      return;
    }
  }
  let extraBody = {};
  const ebRaw = $('api-extra-body').value.trim();
  if (ebRaw) {
    try {
      extraBody = JSON.parse(ebRaw);
      if (typeof extraBody !== 'object' || Array.isArray(extraBody) || !extraBody) {
        throw new Error('必须是 JSON 对象');
      }
    } catch (e) {
      toast(`compat.extra_body JSON 无效：${e.message}`, 'err');
      return;
    }
  }

  if ($('api-proxy-mode').value === 'custom' && !$('api-proxy-custom').value.trim()) {
    toast('选择自定义代理时，请填写代理 URL（如 http://host.docker.internal:7890）', 'err');
    $('api-proxy-custom').focus();
    return;
  }

  const endpoint = {
    models: poolLines($('api-pool').value),
    dialect: $('api-dialect').value,
    base_url: $('api-base-url').value.trim(),
    probe_url: $('api-probe-url').value.trim(),
    api_key_env: $('api-key-env').value.trim(),
    allow_prod: $('api-allow-prod').checked,
    proxy: getApiProxyValue(),
    max_output_tokens: parseInt($('api-max-out').value, 10) || 0,
    model_chat: $('api-model-chat').value.trim(),
    model_chat_low: $('api-model-low').value.trim(),
    model_digest: $('api-model-digest').value.trim(),
    model_check: $('api-model-check').value.trim(),
    extra_headers: Object.keys(extraHeaders).length ? extraHeaders : undefined,
    compat: {
      max_tokens_field: $('api-compat-maxfield').value,
      system_role: $('api-compat-sysrole').value,
      stream_include_usage: $('api-compat-stream-usage').checked,
      reasoning_effort: $('api-compat-effort').value,
      strip_reasoning_content: $('api-compat-strip-reason').checked,
      extra_body: Object.keys(extraBody).length ? extraBody : undefined,
    },
    gemini: collectGeminiFieldsFromModal(),
  };

  let nextCfg;
  try { nextCfg = collectConfigFromForms(); } catch (e) { toast(e.message, 'err'); return; }
  if (!nextCfg.brain.api) nextCfg.brain.api = {};
  nextCfg.brain.api[name] = endpoint;

  // 若用户在弹窗里填了 API Key，与配置成对提交
  const inlineSecret = $('api-inline-secret').value.trim();
  if (inlineSecret) {
    if (!endpoint.api_key_env) {
      toast('填写密钥值前，请先填写 api_key_env 变量名', 'err');
      return;
    }
  }

  try {
    const updates = inlineSecret ? [{key: endpoint.api_key_env, action: 'set', value: inlineSecret}] : [];
    const res = await api('/api/config', { method: 'PUT', body: { mode: 'structured', config: nextCfg, updates } });
    state.config = res.config;
    state.rawToml = res.raw;
    closeApiModal();
    await loadConfig();
    publicationToast(res);
  } catch (e) {
    toast(e.message, 'err', 6000);
  }
}

async function deleteApiEndpoint(name) {
  if (!confirm(`确认删除 API 端点 api:${name} 吗？（.env 中的密钥不会被自动删除）`)) return;
  let nextCfg;
  try { nextCfg = collectConfigFromForms(); } catch (e) { toast(e.message, 'err'); return; }
  // 保留所有绑定，由后端根据本次提交的最终角色检查引用。
  if (hasTarget(nextCfg.brain.roles.chat)) {
    if (nextCfg.brain.provider === 'api:' + name) nextCfg.brain.provider = nextCfg.brain.roles.chat.provider;
    if (nextCfg.brain.digest_provider === 'api:' + name) {
      nextCfg.brain.digest_provider = '';
      nextCfg.brain.digest_model = '';
    }
  }
  delete nextCfg.brain.api[name];
  try {
    const res = await api('/api/config', { method: 'PUT', body: { mode: 'structured', config: nextCfg } });
    state.config = res.config;
    state.rawToml = res.raw;
    await loadConfig();
    updateBanners(res.restart_needed, true, '');
    publicationToast(res);
  } catch (e) {
    toast(e.message, 'err');
  }
}

/* ==================== Secrets (.env) ==================== */

async function loadSecrets() {
  try {
    const data = await api('/api/secrets');
    state.secrets = data.items || [];
    const warn = $('secrets-perm-warn');
    if (data.perm_warning) {
      warn.textContent = data.perm_warning;
      warn.classList.remove('hidden');
    } else {
      warn.classList.add('hidden');
    }
    renderSecrets();
  } catch (e) {
    toast(e.message, 'err');
  }
}

function renderSecrets() {
  const wrap = $('secrets-list');
  wrap.innerHTML = state.secrets.map((it) => {
    const refs = (it.referenced_by || []).map((r) => `<span class="badge badge-blue">${escapeHtml(r)}</span>`).join(' ');
    const badge = it.present
      ? '<span class="badge badge-green">已设置</span>'
      : '<span class="badge badge-gray">未设置</span>';
    const inputEl = it.kind === 'date'
      ? `<input type="date" data-secret-input="${escapeHtml(it.key)}" data-orig="${escapeHtml(it.value || '')}" value="${escapeHtml(it.value || '')}" />`
      : `<input type="password" data-secret-input="${escapeHtml(it.key)}" placeholder="${it.present ? '已设置（留空保持不变，填写新值覆盖）' : '输入新密钥值'}" autocomplete="new-password" />`;
    const delBtn = it.present && it.key !== 'ONEBOT_TOKEN'
      ? `<button class="btn btn-outline btn-sm" data-secret-del="${escapeHtml(it.key)}">清除</button>`
      : '';
    return `
      <div class="secret-row">
        <div>
          <div class="secret-key-line">
            <span class="secret-key">${escapeHtml(it.key)}</span>
            ${badge}
            ${refs}
          </div>
          <div class="secret-desc">${escapeHtml(it.description || '')}</div>
        </div>
        <div>${inputEl}</div>
        <div class="btn-row">${delBtn}</div>
      </div>
    `;
  }).join('');

  wrap.querySelectorAll('[data-secret-del]').forEach((btn) => {
    btn.addEventListener('click', async () => {
      const key = btn.dataset.secretDel;
      if (!confirm(`确认从 .env 中移除 ${key} 吗？`)) return;
      try {
        const res = await api('/api/secrets', { method: 'PUT', body: { updates: [{ key, action: 'delete' }] } });
        publicationToast(res);
        updateBanners(res.restart_needed);
        loadSecrets();
      } catch (e) {
        toast(e.message, 'err');
      }
    });
  });
}

async function saveChangedSecrets() {
  const updates = [];
  document.querySelectorAll('[data-secret-input]').forEach((inp) => {
    const key = inp.dataset.secretInput;
    const val = inp.value.trim();
    if (inp.type === 'date') {
      const orig = inp.dataset.orig || '';
      if (val !== orig) {
        updates.push(val ? { key, action: 'set', value: val } : { key, action: 'delete' });
      }
    } else if (val !== '') {
      updates.push({ key, action: 'set', value: val });
    }
  });
  if (updates.length === 0) {
    toast('没有待保存的新密钥值', 'warn');
    return;
  }
  try {
    const res = await api('/api/secrets', { method: 'PUT', body: { updates } });
    publicationToast(res);
    updateBanners(res.restart_needed);
    loadSecrets();
  } catch (e) {
    toast(e.message, 'err', 5000);
  }
}

async function addCustomSecret() {
  const key = $('new-secret-key').value.trim().toUpperCase();
  const value = $('new-secret-val').value.trim();
  if (!key || !value) {
    toast('请填写变量名和密钥值', 'err');
    return;
  }
  try {
    const res = await api('/api/secrets', { method: 'PUT', body: { updates: [{ key, action: 'set', value }] } });
    $('new-secret-key').value = '';
    $('new-secret-val').value = '';
    publicationToast(res);
    updateBanners(res.restart_needed);
    loadSecrets();
  } catch (e) {
    toast(e.message, 'err', 5000);
  }
}

/* ==================== Identity & Relations Docs ==================== */

async function loadDocs(selectPath = null) {
  try {
    const data = await api('/api/docs');
    state.docs = data.items || [];
    renderDocsTree();
    const target = selectPath || state.currentDoc?.path || 'identity/base.md';
    await openDoc(target);
  } catch (e) {
    toast(e.message, 'err');
  }
}

function renderDocsTree() {
  const groups = [
    { key: 'identity', title: '基础身份' },
    { key: 'readme', title: '关系网说明' },
    { key: 'people', title: '人物关系 (people)' },
    { key: 'groups', title: '群聊关系 (groups)' },
  ];
  const cur = state.currentDoc?.path;
  $('docs-tree').innerHTML = groups.map((g) => {
    const list = state.docs.filter((d) => d.category === g.key);
    const itemsHtml = list.length
      ? list.map((d) => `
          <button class="doc-item ${d.path === cur ? 'active' : ''}" data-doc-path="${escapeHtml(d.path)}">
            <span>${escapeHtml(d.name)}</span>
            <span class="small muted">${d.exists ? `${d.size}B` : '新建'}</span>
          </button>
        `).join('')
      : '<div class="small muted" style="padding:4px 10px">暂无文档</div>';
    return `<div><div class="doc-group-title">${g.title}</div>${itemsHtml}</div>`;
  }).join('');

  $('docs-tree').querySelectorAll('[data-doc-path]').forEach((btn) => {
    btn.addEventListener('click', () => openDoc(btn.dataset.docPath));
  });
}

async function openDoc(path) {
  try {
    const data = await api(`/api/docs/file?path=${encodeURIComponent(path)}`);
    state.currentDoc = data;
    $('doc-current-path').textContent = data.path;
    const tip = data.path === 'identity/base.md'
      ? '核心人设正文：保存前会自动备份 base.md.bak，下一次唤醒即时生效。'
      : '关系笔记：下一次唤醒即时生效，无需重启 bridge。';
    $('doc-current-meta').textContent = `${tip}${data.updated_at ? ' · 更新于 ' + formatTime(data.updated_at) : ''}`;
    $('doc-textarea').value = data.content || '';
    $('btn-delete-doc').classList.toggle('hidden', !data.deletable);
    renderDocsTree();
    if (state.docMode === 'preview') renderMarkdownPreview();
  } catch (e) {
    toast(e.message, 'err');
  }
}

async function saveCurrentDoc() {
  if (!state.currentDoc) return;
  const content = $('doc-textarea').value;
  try {
    await api('/api/docs/file', {
      method: 'PUT',
      body: { path: state.currentDoc.path, content },
    });
    toast(`已保存 ${state.currentDoc.path}（即时热生效）`, 'ok');
    await loadDocs(state.currentDoc.path);
  } catch (e) {
    toast(e.message, 'err', 5000);
  }
}

async function deleteCurrentDoc() {
  if (!state.currentDoc || !state.currentDoc.deletable) return;
  if (!confirm(`确认删除关系文档 ${state.currentDoc.path} 吗？`)) return;
  try {
    await api(`/api/docs/file?path=${encodeURIComponent(state.currentDoc.path)}`, { method: 'DELETE' });
    toast(`已删除 ${state.currentDoc.path}`, 'ok');
    state.currentDoc = null;
    await loadDocs('identity/base.md');
  } catch (e) {
    toast(e.message, 'err');
  }
}

async function createNewRelationDoc() {
  const cat = $('new-doc-cat').value;
  let name = $('new-doc-name').value.trim();
  if (!name) {
    toast('请输入 QQ 号或群号', 'err');
    return;
  }
  if (!name.endsWith('.md')) name += '.md';
  const relPath = `relations/${cat}/${name}`;
  const template = cat === 'people'
    ? `# ${name.replace(/\.md$/, '')}\n\n- 称呼：\n- 关系：\n- 备注：\n`
    : `# 群 ${name.replace(/\.md$/, '')}\n\n- 群定位：\n- 互动风格：\n- 注意事项：\n`;
  try {
    await api('/api/docs/file', { method: 'PUT', body: { path: relPath, content: template } });
    $('doc-modal').classList.add('hidden');
    $('new-doc-name').value = '';
    toast(`已创建 ${relPath}`, 'ok');
    await loadDocs(relPath);
  } catch (e) {
    toast(e.message, 'err', 5000);
  }
}

function renderMarkdownPreview() {
  const raw = $('doc-textarea').value;
  // 轻量安全 Markdown 渲染（先 HTML 转义再做基础格式化，杜绝 XSS）
  const lines = escapeHtml(raw).split('\n');
  const html = [];
  let inCode = false;
  let inList = false;
  const inlineFmt = (s) => s
    .replace(/`([^`]+)`/g, '<code>$1</code>')
    .replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>');

  for (const line of lines) {
    if (line.startsWith('```')) {
      if (inList) { html.push('</ul>'); inList = false; }
      html.push(inCode ? '</code></pre>' : '<pre><code>');
      inCode = !inCode;
      continue;
    }
    if (inCode) {
      html.push(line + '\n');
      continue;
    }
    if (/^###\s+/.test(line)) {
      if (inList) { html.push('</ul>'); inList = false; }
      html.push(`<h3>${inlineFmt(line.replace(/^###\s+/, ''))}</h3>`);
    } else if (/^##\s+/.test(line)) {
      if (inList) { html.push('</ul>'); inList = false; }
      html.push(`<h2>${inlineFmt(line.replace(/^##\s+/, ''))}</h2>`);
    } else if (/^#\s+/.test(line)) {
      if (inList) { html.push('</ul>'); inList = false; }
      html.push(`<h1>${inlineFmt(line.replace(/^#\s+/, ''))}</h1>`);
    } else if (/^[-*]\s+/.test(line)) {
      if (!inList) { html.push('<ul>'); inList = true; }
      html.push(`<li>${inlineFmt(line.replace(/^[-*]\s+/, ''))}</li>`);
    } else if (line.trim() === '') {
      if (inList) { html.push('</ul>'); inList = false; }
    } else {
      if (inList) { html.push('</ul>'); inList = false; }
      html.push(`<p>${inlineFmt(line)}</p>`);
    }
  }
  if (inList) html.push('</ul>');
  if (inCode) html.push('</code></pre>');
  $('doc-preview').innerHTML = html.join('') || '<p class="muted">（空文档）</p>';
}

/* ==================== Event Binding & Init ==================== */

let stickerRequest = 0;
async function loadStickers() {
  const current = ++stickerRequest;
  const grid = $('sticker-grid');
  try {
    const data = await api('/api/stickers?q=' + encodeURIComponent($('sticker-query').value.trim()));
    if (current !== stickerRequest) return;
    const items = data.items || [];
    $('sticker-count').textContent = items.length + ' 张';
    grid.textContent = items.length ? '' : '暂无匹配的表情包';
    for (const item of items) {
      const url = '/api/stickers/' + encodeURIComponent(item.stk_id);
      const card = document.createElement('form');
      card.className = 'sub-card sticker-card';
      card.innerHTML = `
        <img loading="lazy" alt="" />
        <div class="muted small"></div>
        <label class="field"><span>含义</span><input required name="meaning" maxlength="80" /></label>
        <label class="field"><span>标签</span><input name="tags" maxlength="80" /></label>
        <label class="field"><span>图上文字</span><input name="ocr_text" maxlength="120" /></label>
        <div class="btn-row"><button class="btn btn-outline btn-sm">保存</button>
          <button type="button" class="btn btn-danger btn-sm">删除</button></div>`;
      const img = card.querySelector('img');
      img.src = url + '/image';
      img.alt = item.meaning;
      card.querySelector('.muted').textContent = (item.source === 'agent' ? '自主收藏' : '维护者上传') + ' · 使用 ' + item.use_count + ' 次';
      for (const key of ['meaning', 'tags', 'ocr_text']) card.elements[key].value = item[key] || '';
      card.onsubmit = async (event) => {
        event.preventDefault();
        try {
          await api(url, { method: 'PATCH', body: Object.fromEntries(new FormData(card)) });
          toast('表情包已更新');
          await loadStickers();
        } catch (err) { toast(err.message, 'err'); }
      };
      card.querySelector('[type=button]').onclick = async () => {
        if (!confirm('删除表情包「' + item.meaning + '」？')) return;
        try {
          await api(url, { method: 'DELETE' });
          await loadStickers();
        } catch (err) { toast(err.message, 'err'); }
      };
      grid.appendChild(card);
    }
  } catch (err) {
    if (current === stickerRequest) grid.textContent = err.message;
  }
}

function bindEvents() {
  $('sticker-search').onsubmit = (event) => { event.preventDefault(); loadStickers(); };
  $('sticker-new').onclick = () => $('sticker-dialog').showModal();
  $('sticker-cancel').onclick = () => $('sticker-dialog').close();
  $('sticker-upload').onsubmit = async (event) => {
    event.preventDefault();
    const form = event.currentTarget;
    const body = new FormData(form);
    if (body.get('file').size > (state.stickerUploadLimit || 2097152)) {
      alert('图片不能超过 2 MiB');
      return;
    }
    try {
      await api('/api/stickers', { method: 'POST', body });
      $('sticker-dialog').close();
      form.reset();
      $('sticker-query').value = '';
      await loadStickers();
    } catch (err) { alert(err.message); }
  };
  $('login-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const errEl = $('login-error');
    errEl.classList.add('hidden');
    $('login-btn').disabled = true;
    try {
      await api('/api/auth/login', { method: 'POST', body: { token: $('login-token').value } });
      $('login-token').value = '';
      showApp();
      await Promise.all([refreshStatus(true), loadConfig()]);
    } catch (err) {
      errEl.textContent = err.message;
      errEl.classList.remove('hidden');
    } finally {
      $('login-btn').disabled = false;
    }
  });

  $('btn-logout').addEventListener('click', async () => {
    try { await api('/api/auth/logout', { method: 'POST' }); } catch {}
    showLogin();
  });

  document.querySelectorAll('.nav-item').forEach((btn) => {
    btn.addEventListener('click', () => switchTab(btn.dataset.tab));
  });

  $('open-sidebar-btn').addEventListener('click', () => $('sidebar').classList.add('open'));
  $('close-sidebar-btn').addEventListener('click', () => $('sidebar').classList.remove('open'));

  $('btn-refresh-all').addEventListener('click', () => {
    refreshStatus(true);
    if (state.activeTab === 'brain' || state.activeTab === 'system' || state.activeTab === 'autonomy') loadConfig();
    if (state.activeTab === 'secrets') loadSecrets();
    if (state.activeTab === 'stickers') loadStickers();
    if (state.activeTab === 'docs') loadDocs();
  });

  $('btn-restart-bridge').addEventListener('click', triggerRestartBridge);
  $('btn-banner-restart').addEventListener('click', triggerRestartBridge);

  // Dashboard
  $('btn-goto-brain-tab')?.addEventListener('click', () => switchTab('roles'));
  $('btn-brain-goto-roles')?.addEventListener('click', () => switchTab('roles'));
  $('btn-roles-goto-brain')?.addEventListener('click', () => switchTab('brain'));
  $('btn-roles-validate')?.addEventListener('click', () => validateOrSaveConfig(false, 'structured'));
  $('btn-roles-save')?.addEventListener('click', () => validateOrSaveConfig(true, 'structured'));
  $('btn-clear-legacy-override')?.addEventListener('click', () => runCtl('brain reset'));
  document.querySelectorAll('[data-ctl]').forEach((btn) => {
    btn.addEventListener('click', () => runCtl(btn.dataset.ctl));
  });
  $('ctl-form').addEventListener('submit', (e) => {
    e.preventDefault();
    const cmd = $('ctl-input').value.trim();
    if (!cmd) return;
    runCtl(cmd);
    $('ctl-input').value = '';
  });
  $('btn-chat-allow').addEventListener('click', () => {
    const id = $('chat-quick-id').value.trim();
    if (!id) { toast('请先点击下方列表选中一个会话', 'warn'); return; }
    runCtl(`allow ${id}`);
  });
  $('btn-chat-mute').addEventListener('click', () => {
    const id = $('chat-quick-id').value.trim();
    if (!id) { toast('请先点击下方列表选中一个会话', 'warn'); return; }
    runCtl(`mute ${id} 1h`);
  });
  $('btn-chat-unmute').addEventListener('click', () => {
    const id = $('chat-quick-id').value.trim();
    if (!id) { toast('请先点击下方列表选中一个会话', 'warn'); return; }
    runCtl(`unmute ${id}`);
  });
  $('btn-chat-reset').addEventListener('click', () => {
    const id = $('chat-quick-id').value.trim();
    if (!id) { toast('请先点击下方列表选中一个会话', 'warn'); return; }
    runCtl(`reset ${id}`);
  });
  $('btn-chat-deny').addEventListener('click', () => {
    const id = $('chat-quick-id').value.trim();
    if (!id) { toast('请先点击下方列表选中一个会话', 'warn'); return; }
    runCtlWithAutoConfirm(`deny ${id}`);
  });
  $('chat-quick-id').addEventListener('input', (e) => {
    const val = e.target.value.trim();
    state.selectedChat = val;
    document.querySelectorAll('#dash-chats-list .select-row').forEach((r) => {
      r.classList.toggle('selected', val === r.dataset.chatKey || val === r.dataset.chatIndex || val === `#${r.dataset.chatIndex}`);
    });
  });

  $('btn-alert-trace').addEventListener('click', () => {
    const id = $('alert-ack-id').value.trim();
    if (!id) { toast('请先点击下方列表选中一条告警', 'warn'); return; }
    runCtl(`trace ${id}`);
  });
  $('btn-alert-ack').addEventListener('click', () => {
    const id = $('alert-ack-id').value.trim();
    if (!id) { toast('请先点击下方列表选中一条告警', 'warn'); return; }
    runCtl(`ack ${id}`);
  });
  $('alert-ack-id').addEventListener('input', (e) => {
    const val = e.target.value.trim();
    state.selectedAlert = val;
    document.querySelectorAll('#dash-alerts-list .select-row').forEach((r) => {
      r.classList.toggle('selected', val === r.dataset.alertId);
    });
  });

  $('cfg-auto-evolve').addEventListener('change', syncEvolutionGuide);
  $('btn-refresh-familiarity').addEventListener('click', async () => {
    const res = await runCtl('familiarity', false);
    $('familiarity-output').textContent = res?.text || '未能读取当前熟悉度。';
  });
  $('btn-add-person-level').addEventListener('click', () => addLevelRow('cfg-person-familiarity'));
  $('btn-add-chat-level').addEventListener('click', () => addLevelRow('cfg-chat-max-level'));
  $('btn-pick-chat-level').addEventListener('click', () => {
    const gid = ($('pick-chat-level')?.value || '').trim();
    if (!gid) {
      toast('请先从下拉框选择一个群聊', 'warn');
      return;
    }
    const existing = [...$('cfg-chat-max-level').children].some(
      (row) => normalizeLevelKey(false, row.querySelector('input')?.value) === `qq:g:${gid}`
    );
    if (existing) {
      toast(`群 ${gid} 已在列表中`, 'warn');
      return;
    }
    addLevelRow('cfg-chat-max-level', gid, 'L3');
  });

  // Brain, Autonomy & System
  $('btn-brain-validate').addEventListener('click', () => validateOrSaveConfig(false, 'structured'));
  $('btn-brain-save').addEventListener('click', () => validateOrSaveConfig(true, 'structured'));
  $('btn-autonomy-validate-top').addEventListener('click', () => validateOrSaveConfig(false, 'structured'));
  $('btn-autonomy-save-top').addEventListener('click', () => validateOrSaveConfig(true, 'structured'));
  $('btn-autonomy-validate').addEventListener('click', () => validateOrSaveConfig(false, 'structured'));
  $('btn-autonomy-save').addEventListener('click', () => validateOrSaveConfig(true, 'structured'));
  $('btn-autonomy-refresh-chats').addEventListener('click', () => refreshStatus(true));
  $('cfg-auto-enabled').addEventListener('change', syncAutonomySubCardsState);

  document.querySelectorAll('[data-chat-filter]').forEach((btn) => {
    btn.addEventListener('click', () => {
      state.chatFilter = btn.dataset.chatFilter;
      document.querySelectorAll('[data-chat-filter]').forEach((b) => {
        b.classList.toggle('active', b === btn);
      });
      renderAutonomyChatsTable();
    });
  });

  [
    ['cfg-allow-mode-attention', 'attention'],
    ['cfg-allow-mode-active-send', 'active_send'],
    ['cfg-allow-mode-plan', 'plan'],
  ].forEach(([selId, kind]) => {
    $(selId).addEventListener('change', (e) => {
      state.allowModes[kind] = e.target.value;
      if (state.allowModes[kind] === 'all') {
        state.allowSets[kind].clear();
      }
      renderAutonomyChatsTable();
    });
  });

  $('btn-manual-chat-add').addEventListener('click', () => {
    const key = parseManualChatInput();
    if (!key) return;
    if (!state.manualChats.includes(key)) state.manualChats.push(key);
    $('manual-chat-id').value = '';
    renderAutonomyChatsTable();
    toast(`已加入列表：${key}，现在可勾选对应白名单并保存`, 'ok');
  });

  $('btn-manual-chat-allow').addEventListener('click', async () => {
    const key = parseManualChatInput();
    if (!key) return;
    if (!state.manualChats.includes(key)) state.manualChats.push(key);
    $('manual-chat-id').value = '';
    await runCtl(`allow ${key}`);
  });

  $('btn-sys-validate').addEventListener('click', () => validateOrSaveConfig(false));
  $('btn-sys-save').addEventListener('click', () => validateOrSaveConfig(true));
  $('btn-add-api').addEventListener('click', () => openApiModal(null));
  $('btn-fetch-agy-models').addEventListener('click', fetchAgyModels);
  $('btn-fetch-api-models').addEventListener('click', fetchApiModels);

  $('mode-form-btn').addEventListener('click', () => {
    state.sysMode = 'form';
    $('mode-form-btn').classList.add('active');
    $('mode-raw-btn').classList.remove('active');
    $('sys-form-wrap').classList.remove('hidden');
    $('sys-raw-wrap').classList.add('hidden');
  });
  $('mode-raw-btn').addEventListener('click', async () => {
    state.sysMode = 'raw';
    $('mode-raw-btn').classList.add('active');
    $('mode-form-btn').classList.remove('active');
    $('sys-form-wrap').classList.add('hidden');
    $('sys-raw-wrap').classList.remove('hidden');
    // 将当前表单内容预览为最新 TOML
    try {
      const res = await api('/api/config/validate', {
        method: 'POST',
        body: { mode: 'structured', config: collectConfigFromForms() },
      });
      if (res.toml) $('cfg-raw-editor').value = res.toml;
    } catch {}
  });

  document.querySelectorAll('[data-fill-ob]').forEach((btn) => {
    btn.addEventListener('click', () => { $('cfg-ob-url').value = btn.dataset.fillOb; });
  });
  document.querySelectorAll('[data-fill-search]').forEach((btn) => {
    btn.addEventListener('click', () => { $('cfg-search-url').value = btn.dataset.fillSearch; });
  });

  // API Modal
  $('api-dialect').addEventListener('change', (e) => {
    state.apiModalFetchedModels = null;
    if (!state.editingApiName) applyDialectPreset(e.target.value);
    updateGeminiSectionVisibility();
  });
  $('btn-gemini-safety-none').addEventListener('click', () => {
    document.querySelectorAll('[data-gem-safety]').forEach((sel) => { sel.value = 'BLOCK_NONE'; });
  });
  $('btn-gemini-safety-reset').addEventListener('click', () => {
    document.querySelectorAll('[data-gem-safety]').forEach((sel) => { sel.value = ''; });
  });
  $('api-proxy-mode').addEventListener('change', (e) => {
    const isCustom = e.target.value === 'custom';
    $('api-proxy-custom').classList.toggle('hidden', !isCustom);
    if (isCustom) $('api-proxy-custom').focus();
  });
  $('api-modal-close').addEventListener('click', closeApiModal);
  $('api-modal-cancel').addEventListener('click', closeApiModal);
  $('api-modal-save').addEventListener('click', saveApiModal);

  // Secrets
  $('btn-save-secrets').addEventListener('click', saveChangedSecrets);
  $('btn-add-secret').addEventListener('click', addCustomSecret);

  // Docs
  $('btn-save-doc').addEventListener('click', saveCurrentDoc);
  $('btn-delete-doc').addEventListener('click', deleteCurrentDoc);
  $('btn-new-doc').addEventListener('click', () => $('doc-modal').classList.remove('hidden'));
  $('doc-modal-close').addEventListener('click', () => $('doc-modal').classList.add('hidden'));
  $('doc-modal-cancel').addEventListener('click', () => $('doc-modal').classList.add('hidden'));
  $('doc-modal-create').addEventListener('click', createNewRelationDoc);

  $('doc-edit-btn').addEventListener('click', () => {
    state.docMode = 'edit';
    $('doc-edit-btn').classList.add('active');
    $('doc-preview-btn').classList.remove('active');
    $('doc-textarea').classList.remove('hidden');
    $('doc-preview').classList.add('hidden');
  });
  $('doc-preview-btn').addEventListener('click', () => {
    state.docMode = 'preview';
    $('doc-preview-btn').classList.add('active');
    $('doc-edit-btn').classList.remove('active');
    $('doc-textarea').classList.add('hidden');
    $('doc-preview').classList.remove('hidden');
    renderMarkdownPreview();
  });
}

async function init() {
  bindEvents();
  setupModelComboboxes();
  try {
    const me = await api('/api/auth/me');
    if (me.authenticated) {
      showApp();
      await Promise.all([refreshStatus(true), loadConfig()]);
    } else {
      showLogin();
    }
  } catch {
    showLogin();
  }
}

init();
