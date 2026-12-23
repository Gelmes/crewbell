// Devices view: phone pairing (QR + code + 10m countdown) and paired device management.
(function (global) {
  'use strict';

  let activePair = null;
  let pairCountdownTimer = null;
  let knownReachableHosts = [];
  let selectedPairHost = '';

  function formatCountdown(expiresAtSec) {
    const rem = Math.max(0, Math.floor(expiresAtSec - Date.now() / 1000));
    const m = Math.floor(rem / 60);
    const s = rem % 60;
    return {
      expired: rem <= 0,
      label: `${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`,
    };
  }

  function formatTimestamp(ts) {
    if (!ts) return 'never';
    try {
      return new Date(ts * 1000).toLocaleString();
    } catch {
      return String(ts);
    }
  }

  function permissionLevel(caps) {
    const list = Array.isArray(caps) ? caps : [];
    if (list.includes('full_owner')) return { label: 'Owner', cls: 'warn' };
    if (list.includes('drive')) return { label: 'Drive (legacy)', cls: 'warn' };
    if (list.includes('inbox:resolve') || list.includes('messages:send')) {
      return { label: 'Standard (Inbox & Messages)', cls: 'online' };
    }
    return { label: 'Read-only', cls: 'neutral' };
  }

  function copyText(text, label) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(
        () => global.showToast(`Copied ${label}`),
        () => global.showToast(`Copy failed — select and copy manually`),
      );
      return;
    }
    global.showToast(`Copy manually: ${text}`);
  }

  function stopPairTimer() {
    if (pairCountdownTimer) {
      clearInterval(pairCountdownTimer);
      pairCountdownTimer = null;
    }
  }

  function startPairTimer() {
    stopPairTimer();
    const tick = () => {
      const el = document.getElementById('pairCountdown');
      if (!el || !activePair) {
        stopPairTimer();
        return;
      }
      const cd = formatCountdown(activePair.expires_at);
      if (cd.expired) {
        el.textContent = 'Expired';
        el.className = 'chip failed';
        stopPairTimer();
      } else {
        el.textContent = `Expires in ${cd.label}`;
        el.className = 'chip question';
      }
    };
    tick();
    pairCountdownTimer = setInterval(tick, 1000);
  }

  function renderPairCard() {
    const box = document.getElementById('pairBox');
    if (!box) return;
    if (!activePair) {
      box.style.display = 'none';
      box.innerHTML = '';
      stopPairTimer();
      return;
    }
    const esc = global.esc;
    let qrMarkup = '';
    try {
      qrMarkup = global.CrewbellQR.renderQRSVG(activePair.pair_url, 188);
    } catch {
      qrMarkup = '<div class="subtitle">QR unavailable for this URL length.</div>';
    }
    box.style.display = '';
    box.innerHTML = `
      <div class="card pair-card">
        <div class="card-top">
          <strong>Pair a phone</strong>
          <div class="meta">
            <span class="chip question" id="pairCountdown">Expires in 10:00</span>
            <button class="btn subtle" id="closePairCardBtn">Dismiss</button>
          </div>
        </div>
        <div class="pair-grid">
          <div style="display:flex;flex-direction:column;gap:6px;max-width:206px">
            <div class="qr-box">${qrMarkup}</div>
            <div class="subtitle" style="font-size:12px">Scan or paste this in the phone app (Add a machine). Don't open it in the phone's browser.</div>
          </div>
          <div class="pair-details">
            <div class="subtitle">One-time pairing code &amp; URL (valid for 10 minutes):</div>
            <div class="pair-code-row">
              <span class="pair-code">${esc(activePair.code)}</span>
              <button class="btn" id="copyPairCodeBtn">Copy code</button>
            </div>
            <div class="pair-url-row">
              <code class="pair-url">${esc(activePair.pair_url)}</code>
              <button class="btn" id="copyPairUrlBtn">Copy URL</button>
            </div>
            <div class="subtitle" style="margin-top:8px">
              Permissions granted: <strong>Standard</strong> (${(activePair.capabilities || []).map(esc).join(', ')}).
              Terminal <code>drive</code> is disabled while WebAuthn is not implemented.
            </div>
          </div>
        </div>
      </div>
    `;
    document.getElementById('closePairCardBtn').addEventListener('click', () => {
      activePair = null;
      renderPairCard();
    });
    document.getElementById('copyPairCodeBtn').addEventListener('click', () => copyText(activePair.code, 'pairing code'));
    document.getElementById('copyPairUrlBtn').addEventListener('click', () => copyText(activePair.pair_url, 'pair URL'));
    startPairTimer();
  }

  async function mintPairCode() {
    const hostInput = document.getElementById('pairHostSelect');
    const customInput = document.getElementById('pairHostCustom');
    let host = '';
    if (customInput && customInput.value.trim()) {
      host = customInput.value.trim();
    } else if (hostInput && hostInput.value.trim()) {
      host = hostInput.value.trim();
    }
    selectedPairHost = host;
    try {
      const body = host ? { host } : {};
      activePair = await global.api('POST', '/v1/devices/pair-code', body);
      if (Array.isArray(activePair.reachable_hosts) && activePair.reachable_hosts.length) {
        knownReachableHosts = activePair.reachable_hosts;
      }
      renderPairCard();
      global.showToast(`Minted 10-minute pairing code ${activePair.code}`);
    } catch (e) {
      global.showToast(e.message);
    }
  }

  async function revokeDevice(id, name) {
    if (!confirm(`Revoke access for ${name} (${id})? Its token will stop working immediately.`)) return;
    try {
      await global.api('POST', `/v1/devices/${encodeURIComponent(id)}/revoke`, {});
      global.showToast(`Revoked device ${name}`);
      global.refreshAll();
    } catch (e) {
      global.showToast(e.message);
    }
  }

  function renderHostBar(hosts, isBackground) {
    const bar = document.getElementById('pairHostBar');
    if (!bar) return;
    if (isBackground && bar.contains(document.activeElement)) return;
    const esc = global.esc;
    const list = Array.isArray(hosts) ? hosts : [];
    const options = [
      `<option value=""${selectedPairHost === '' ? ' selected' : ''}>Hub loopback (default for phone-companion)</option>`,
      ...list.map((h) => `<option value="${esc(h)}"${h === selectedPairHost ? ' selected' : ''}>${esc(h)}</option>`),
    ].join('');
    bar.innerHTML = `
      <div class="meta">
        <label>Pair URL host:
          <select id="pairHostSelect" class="inline-select">${options}</select>
        </label>
        <input id="pairHostCustom" class="inline-input" style="min-width:220px" placeholder="Or custom proxy/Tailscale URL (optional)" value="${esc(list.includes(selectedPairHost) ? '' : selectedPairHost)}">
      </div>
    `;
  }

  function renderDevices(data, isBackground = false) {
    const devs = (data && data.devices) || [];
    const hosts = (data && data.reachable_hosts) || knownReachableHosts;
    if (Array.isArray(hosts) && hosts.length) knownReachableHosts = hosts;

    const active = devs.filter((d) => !d.revoked_at);
    const revoked = devs.filter((d) => !!d.revoked_at);
    const badge = document.getElementById('navDeviceCount');
    if (badge) badge.textContent = String(active.length);

    renderHostBar(knownReachableHosts, isBackground);

    const root = document.getElementById('deviceList');
    if (!root) return;
    const esc = global.esc;
    if (!devs.length) {
      root.innerHTML = '<div class="empty">No paired devices yet. Click "Pair a phone" to generate a 10-minute QR code.</div>';
      return;
    }

    const renderCard = (d) => {
      const perm = permissionLevel(d.capabilities);
      const isRevoked = !!d.revoked_at;
      const caps = (d.capabilities || []).map((c) => `<span class="chip neutral">${esc(c)}</span>`).join('');
      return `<div class="card${isRevoked ? ' fyi' : ''}">
        <div class="card-top">
          <div class="meta">
            <strong>${esc(d.name || 'Unnamed device')}</strong>
            <span class="id-tag">${esc(d.id)}</span>
            <span class="chip ${isRevoked ? 'failed' : perm.cls}">${isRevoked ? 'Revoked' : esc(perm.label)}</span>
          </div>
          ${isRevoked ? '' : `<button class="btn danger" data-revoke="${esc(d.id)}" data-devname="${esc(d.name || d.id)}">Revoke</button>`}
        </div>
        <div class="meta">${caps || '<span class="subtitle">No capabilities</span>'}</div>
        <div class="subtitle" style="margin-top:6px">
          Paired: ${esc(formatTimestamp(d.created_at))} · Last seen: ${esc(formatTimestamp(d.last_seen_at))}
          ${isRevoked ? ` · Revoked: ${esc(formatTimestamp(d.revoked_at))}` : ''}
        </div>
      </div>`;
    };

    root.innerHTML = [
      ...active.map(renderCard),
      ...(revoked.length ? [`<div class="section-title">Revoked (${revoked.length})</div>`, ...revoked.map(renderCard)] : []),
    ].join('');

    root.querySelectorAll('[data-revoke]').forEach((btn) => {
      btn.addEventListener('click', () => revokeDevice(btn.dataset.revoke, btn.dataset.devname));
    });
  }

  function initDevicesUI() {
    const btn = document.getElementById('pairPhoneBtn');
    if (btn) btn.addEventListener('click', mintPairCode);
  }

  global.CrewbellDevices = { initDevicesUI, renderDevices, mintPairCode };
})(typeof window !== 'undefined' ? window : globalThis);
