// Crewbell Inbox History, Decisions view, and FTS5 keyword search UI.
(function (global) {
  let currentTab = 'open';
  let searchTimer = null;
  let knownAgents = [];
  let knownSpaces = [];
  let lastCounts = { open: 0, decisions: 0, answered: 0, expired: 0, all: 0 };

  function esc(s) {
    return String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
  }

  function renderSnippet(raw) {
    if (!raw) return '';
    return esc(raw).replace(/\[\[/g, '<mark>').replace(/\]\]/g, '</mark>');
  }

  function fmtTs(unix) {
    if (!unix) return '—';
    try {
      return new Date(unix * 1000).toLocaleString([], { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' });
    } catch {
      return String(unix);
    }
  }

  function renderControls() {
    const host = document.getElementById('inboxHistoryControls');
    if (!host) return;
    if (!host.dataset.ready) {
      host.dataset.ready = '1';
      host.innerHTML = `
        <div class="seg-toggle" id="inboxTabBar" style="margin-bottom:10px;flex-wrap:wrap">
          <button class="btn primary" data-itab="open">Open (<span data-icnt="open">0</span>)</button>
          <button class="btn" data-itab="decisions">Decisions (<span data-icnt="decisions">0</span>)</button>
          <button class="btn" data-itab="answered">Answered (<span data-icnt="answered">0</span>)</button>
          <button class="btn" data-itab="expired">Expired (<span data-icnt="expired">0</span>)</button>
          <button class="btn" data-itab="all">All (<span data-icnt="all">0</span>)</button>
        </div>
        <div class="card" id="inboxFilterBar" style="margin-bottom:12px;padding:10px 12px">
          <div style="display:flex;gap:8px;flex-wrap:wrap;align-items:center">
            <input id="inboxSearchInput" class="inline-input" style="flex:1;min-width:200px" type="search" placeholder="Search inbox &amp; past decisions (keyword FTS5)…" autocomplete="off">
            <select id="inboxFilterAgent" class="inline-select"><option value="">All agents</option></select>
            <select id="inboxFilterSpace" class="inline-select"><option value="">All spaces</option></select>
            <input id="inboxFilterTask" class="inline-input" style="width:110px" type="text" placeholder="Task ID" autocomplete="off">
            <input id="inboxFilterFrom" class="inline-input" style="width:135px" type="date" title="From date">
            <input id="inboxFilterTo" class="inline-input" style="width:135px" type="date" title="To date">
            <button class="btn subtle" id="inboxFilterClearBtn" type="button">Clear</button>
          </div>
        </div>`;

      host.querySelectorAll('[data-itab]').forEach((btn) => {
        btn.addEventListener('click', () => {
          currentTab = btn.dataset.itab;
          updateTabButtons();
          loadHistory(false);
        });
      });

      const triggerDebounced = () => {
        clearTimeout(searchTimer);
        searchTimer = setTimeout(() => loadHistory(false), 180);
      };
      document.getElementById('inboxSearchInput').addEventListener('input', triggerDebounced);
      document.getElementById('inboxFilterTask').addEventListener('input', triggerDebounced);
      document.getElementById('inboxFilterAgent').addEventListener('change', () => loadHistory(false));
      document.getElementById('inboxFilterSpace').addEventListener('change', () => loadHistory(false));
      document.getElementById('inboxFilterFrom').addEventListener('change', () => loadHistory(false));
      document.getElementById('inboxFilterTo').addEventListener('change', () => loadHistory(false));
      document.getElementById('inboxFilterClearBtn').addEventListener('click', () => {
        document.getElementById('inboxSearchInput').value = '';
        document.getElementById('inboxFilterAgent').value = '';
        document.getElementById('inboxFilterSpace').value = '';
        document.getElementById('inboxFilterTask').value = '';
        document.getElementById('inboxFilterFrom').value = '';
        document.getElementById('inboxFilterTo').value = '';
        loadHistory(false);
      });
    }
    updateTabButtons();
    syncDropdowns();
  }

  function updateTabButtons() {
    document.querySelectorAll('#inboxTabBar [data-itab]').forEach((btn) => {
      btn.classList.toggle('primary', btn.dataset.itab === currentTab);
    });
    for (const k of ['open', 'decisions', 'answered', 'expired', 'all']) {
      const el = document.querySelector(`#inboxTabBar [data-icnt="${k}"]`);
      if (el && lastCounts[k] != null) el.textContent = String(lastCounts[k]);
    }
  }

  function syncDropdowns() {
    const agSel = document.getElementById('inboxFilterAgent');
    if (agSel) {
      const prev = agSel.value;
      const opts = ['<option value="">All agents</option>'].concat(
        knownAgents.map((a) => `<option value="${esc(a.id)}">${esc(a.canonical_name || a.id)}</option>`)
      );
      agSel.innerHTML = opts.join('');
      agSel.value = prev;
    }
    const spSel = document.getElementById('inboxFilterSpace');
    if (spSel) {
      const prev = spSel.value;
      const opts = ['<option value="">All spaces</option>'].concat(
        knownSpaces.map((sp) => `<option value="${esc(sp)}">${esc(sp)}</option>`)
      );
      spSel.innerHTML = opts.join('');
      spSel.value = prev;
    }
  }

  function hasActiveFilter() {
    const ids = ['inboxSearchInput', 'inboxFilterAgent', 'inboxFilterSpace', 'inboxFilterTask', 'inboxFilterFrom', 'inboxFilterTo'];
    return ids.some((id) => {
      const el = document.getElementById(id);
      return el && String(el.value || '').trim() !== '';
    });
  }

  function isHistoryMode() {
    return currentTab !== 'open' || hasActiveFilter();
  }

  function renderHistoryList(items, query) {
    const root = document.getElementById('inboxList');
    if (!root) return;
    if (!items.length) {
      root.innerHTML = `<div class="empty">${query ? `No matches for "${esc(query)}".` : 'No items in this view.'}</div>`;
      return;
    }
    root.innerHTML = items.map((it) => {
      const who = it.agent_name || it.agent_id;
      const whoChip = who && who !== 'user' ? `<span class="chip question">${esc(who)}</span>` : '';
      const avHTML = (who && who !== 'user' && global.CrewbellAvatar)
        ? global.CrewbellAvatar.html({ name: who, agentId: it.agent_id, avatarUrl: it.agent_avatar_url, size: 'sm' })
        : '';
      const viaChip = it.via_peerlink ? '<span class="chip neutral">via peerlink</span>' : '';
      const taskChip = it.task_id ? `<span class="chip neutral" title="${esc(it.task_title || '')}">Task ${esc(it.task_id)}</span>` : '';
      const statusChip = it.status === 'open'
        ? '<span class="chip warning">open</span>'
        : `<span class="chip ok">${esc(it.status)}</span>`;
      const linkSched = (s) => (global.CrewbellSchedules ? global.CrewbellSchedules.linkify(s) : s);
      const rich = (raw) => (global.CrewbellLinks ? global.CrewbellLinks.render(raw, { linkifyIds: linkSched }) : linkSched(esc(raw)));
      const deduped = (global.CrewbellText && global.CrewbellText.dedupeTitleAndBody)
        ? global.CrewbellText.dedupeTitleAndBody(it.title, it.body)
        : { title: it.title || '', body: it.body || '' };
      const resBanner = it.resolution
        ? `<div class="note-banner" style="margin-top:8px"><strong>Decision / Resolution:</strong> ${rich(it.resolution)}</div>`
        : '';
      const snipHTML = it.snippet
        ? `<div style="margin-top:6px;font-size:13px;opacity:.92">${linkSched(renderSnippet(it.snippet))}</div>`
        : (deduped.body ? `<div style="white-space:pre-wrap;margin-top:6px">${rich(deduped.body)}</div>` : '');
      const topTime = global.CrewbellTime ? global.CrewbellTime.badge(it.created_at) : esc(fmtTs(it.created_at));
      const askedBadge = global.CrewbellTime ? global.CrewbellTime.badge(it.created_at, 'Asked') : `Asked: ${esc(fmtTs(it.created_at))}`;
      const answeredBadge = it.resolved_at
        ? (global.CrewbellTime ? ` · ${global.CrewbellTime.badge(it.resolved_at, 'Answered')}` : ` · Answered: ${esc(fmtTs(it.resolved_at))}`)
        : '';
      return `<article class="card ${it.kind === 'fyi' ? 'fyi' : ''}">
        <div class="card-top">
          <div class="meta">
            ${avHTML}
            <span class="chip ${esc(it.kind)}">${esc(it.kind)}</span>
            ${statusChip}
            ${whoChip}
            ${viaChip}
            ${taskChip}
            ${deduped.title ? `<strong>${rich(deduped.title)}</strong>` : ''}
            <span class="chip neutral">${esc(it.space || 'default')}</span>
            <span class="id-tag">${esc(it.id)}</span>
          </div>
          ${topTime}
        </div>
        ${snipHTML}
        ${resBanner}
        <div class="subtitle" style="margin-top:8px">${askedBadge}${answeredBadge}</div>
      </article>`;
    }).join('');
  }

  async function loadHistory(isBackground) {
    renderControls();
    const params = new URLSearchParams({ tab: currentTab });
    const q = (document.getElementById('inboxSearchInput')?.value || '').trim();
    const ag = (document.getElementById('inboxFilterAgent')?.value || '').trim();
    const sp = (document.getElementById('inboxFilterSpace')?.value || '').trim();
    const tk = (document.getElementById('inboxFilterTask')?.value || '').trim();
    const fr = (document.getElementById('inboxFilterFrom')?.value || '').trim();
    const to = (document.getElementById('inboxFilterTo')?.value || '').trim();
    if (q) params.set('q', q);
    if (ag) params.set('agent', ag);
    if (sp) params.set('space', sp);
    if (tk) params.set('task', tk);
    if (fr) params.set('from', fr);
    if (to) params.set('to', to);

    try {
      const data = await global.api('GET', `/v1/inbox/search?${params.toString()}`);
      if (data.counts) {
        lastCounts = data.counts;
        updateTabButtons();
        if (typeof global.updateInboxBadge === 'function') {
          global.updateInboxBadge(data.counts.open);
        }
      }
      if (isHistoryMode()) {
        renderHistoryList(data.items || [], q);
      } else if (typeof global.renderOpenInboxCards === 'function') {
        global.renderOpenInboxCards(data.items || [], isBackground);
      }
    } catch (e) {
      if (!isBackground && typeof global.showToast === 'function') {
        global.showToast(e.message);
      }
    }
  }

  global.CrewbellInboxHistory = {
    init(agents, spaces, openItems, isBackground) {
      knownAgents = agents || [];
      knownSpaces = (spaces || []).map((s) => s.space).filter(Boolean);
      lastCounts.open = (openItems || []).length;
      renderControls();
      if (isHistoryMode()) {
        loadHistory(isBackground);
      } else {
        // Refresh tab counts quietly in background while showing live open cards.
        global.api('GET', '/v1/inbox/search?tab=open&limit=1').then((d) => {
          if (d && d.counts) {
            lastCounts = d.counts;
            updateTabButtons();
          }
        }).catch(() => {});
      }
    },
    isHistoryMode,
    reload: () => loadHistory(false),
  };
})(window);
