(function () {
  const state = {
    rules: [],
    removedRules: [],
    removedCount: 0,
    spaces: [],
    agentsById: {},
    search: '',
    statusFilter: 'all', // all | active | pending | off | removed
    spaceFilter: 'all',  // all | global | <space>
    topicFilter: 'all',
    expandedIds: new Set(),
    editingIds: new Set(),
    confirmRemoveIds: new Set(),
    historyById: {},     // id -> { open: bool, loading: bool, entries: [] }
    composerOpen: false,
    composerDraft: { title: '', topic: '', space: '*', text: '', status: 'active' },
    editDrafts: {},      // id -> { title, topic, space, text }
    renderedKey: '',
  };

  function esc(s) {
    return String(s == null ? '' : s)
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;')
      .replace(/'/g, '&#39;');
  }

  function deriveShortTitle(rule) {
    if (rule.title && rule.title.trim()) return rule.title.trim();
    const raw = String(rule.text || '').trim();
    if (!raw) return 'Untitled rule';
    // Prefer whichever comes first: a full stop or a leading colon headline.
    const periodIdx = raw.search(/[.!?](?:\s|$)/);
    const colonIdx = raw.indexOf(':');
    const hasPeriod = periodIdx > 6 && periodIdx <= 58;
    const hasColon = colonIdx > 6 && colonIdx <= 54;
    if (hasPeriod && (!hasColon || periodIdx < colonIdx)) {
      return raw.slice(0, periodIdx).trim();
    }
    if (hasColon) {
      return raw.slice(0, colonIdx).trim();
    }
    // Otherwise take the first ~54 chars cleanly on a word boundary.
    if (raw.length <= 56) return raw;
    const cut = raw.slice(0, 56);
    const lastSpace = cut.lastIndexOf(' ');
    return (lastSpace > 24 ? cut.slice(0, lastSpace) : cut).replace(/[,;:\s]+$/, '') + '…';
  }

  function richRuleText(s) {
    const raw = String(s == null ? '' : s);
    if (window.CrewbellLinks && typeof window.CrewbellLinks.render === 'function') {
      return window.CrewbellLinks.render(raw);
    }
    return esc(raw);
  }

  function derivePreviewLine(rule) {
    return String(rule.text || '').trim().replace(/\s+/g, ' ');
  }

  function inferTopic(rule) {
    if (rule.topic && rule.topic.trim()) return rule.topic.trim();
    const t = String(rule.text || '').toLowerCase();
    if (/\binbox\b|\bsend_message\b|\bexpects_reply\b|\bquestion\b|\btldr\b/.test(t)) return 'Inbox';
    if (/\breview\b|\bchecklist\b/.test(t)) return 'Reviews';
    if (/\btoken\b|\befficient\b|\bcontext\b/.test(t)) return 'Efficiency';
    return 'General';
  }

  function formatScope(space) {
    const s = String(space || '').trim();
    if (!s || s === '*') return 'Global';
    return s;
  }

  function formatAgentRef(ref) {
    const r = String(ref || '').trim();
    if (!r) return 'owner';
    if (r === 'owner') return 'Owner';
    const ag = state.agentsById[r];
    if (ag && ag.canonical_name) return `${ag.canonical_name} (${r})`;
    if (r.length > 18 && r.includes('-')) return 'imported';
    return r;
  }

  function formatDate(ts) {
    if (!ts) return '';
    try {
      return new Date(ts * 1000).toLocaleDateString(undefined, { month: 'short', day: 'numeric', year: 'numeric' });
    } catch {
      return '';
    }
  }

  function formatDateTime(ts) {
    if (!ts) return '';
    try {
      return new Date(ts * 1000).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' });
    } catch {
      return '';
    }
  }

  function allSpacesList() {
    const set = new Set();
    state.spaces.forEach((s) => { if (s && s.name) set.add(s.name); });
    state.rules.forEach((r) => {
      const sp = String(r.space || '').trim();
      if (sp && sp !== '*') set.add(sp);
    });
    return Array.from(set).sort();
  }

  function allTopicsList() {
    const set = new Set();
    state.rules.forEach((r) => {
      const tp = inferTopic(r);
      if (tp) set.add(tp);
    });
    return Array.from(set).sort();
  }

  function filteredRules() {
    const source = state.statusFilter === 'removed' ? state.removedRules : state.rules;
    const q = state.search.trim().toLowerCase();
    return source.filter((r) => {
      if (state.statusFilter !== 'all' && state.statusFilter !== 'removed') {
        if (r.status !== state.statusFilter) return false;
      }
      if (state.spaceFilter !== 'all') {
        const sp = String(r.space || '').trim();
        if (state.spaceFilter === 'global') {
          if (sp && sp !== '*') return false;
        } else if (sp.toLowerCase() !== state.spaceFilter.toLowerCase()) {
          return false;
        }
      }
      if (state.topicFilter !== 'all') {
        if (inferTopic(r).toLowerCase() !== state.topicFilter.toLowerCase()) return false;
      }
      if (q) {
        const hay = `${r.id} ${r.title || ''} ${r.topic || ''} ${inferTopic(r)} ${r.space || 'global'} ${r.text || ''}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
      return true;
    });
  }

  function showUndoToast(ruleId) {
    const toast = document.getElementById('toast');
    if (!toast) return;
    toast.innerHTML = `<span>Removed <strong>${esc(ruleId)}</strong></span> <button class="btn subtle toast-undo-btn" id="toastUndoRuleBtn">Undo</button>`;
    toast.classList.add('show');
    const btn = document.getElementById('toastUndoRuleBtn');
    if (btn) {
      btn.addEventListener('click', async () => {
        toast.classList.remove('show');
        try {
          await window.api('POST', `/v1/rules/${encodeURIComponent(ruleId)}/restore`, {});
          if (window.showToast) window.showToast(`Restored ${ruleId}`);
          if (window.refreshAll) window.refreshAll();
        } catch (e) {
          if (window.showToast) window.showToast(e.message || 'Restore failed');
        }
      });
    }
    clearTimeout(window.__ruleUndoTimer);
    window.__ruleUndoTimer = setTimeout(() => toast.classList.remove('show'), 6000);
  }

  async function loadRemovedRules() {
    try {
      const resp = await window.api('GET', '/v1/rules?include_removed=1');
      const all = (resp && resp.rules) || [];
      state.removedRules = all.filter((r) => Number(r.removed_at || 0) > 0);
      state.removedCount = state.removedRules.length;
      render(false);
    } catch (e) {
      if (window.showToast) window.showToast(e.message || 'Could not load removed rules');
    }
  }

  async function toggleRuleHistory(ruleId) {
    const cur = state.historyById[ruleId] || { open: false, loading: false, entries: [] };
    if (cur.open) {
      cur.open = false;
      state.historyById[ruleId] = cur;
      render(false);
      return;
    }
    state.historyById[ruleId] = { open: true, loading: true, entries: cur.entries || [] };
    render(false);
    try {
      const resp = await window.api('GET', `/v1/rules/${encodeURIComponent(ruleId)}/history`);
      state.historyById[ruleId] = { open: true, loading: false, entries: (resp && resp.history) || [] };
    } catch (e) {
      state.historyById[ruleId] = { open: true, loading: false, entries: [], error: e.message || 'Failed to load history' };
    }
    render(false);
  }

  function renderComposer() {
    if (!state.composerOpen) return '';
    const spaces = allSpacesList();
    const d = state.composerDraft;
    return `
      <div class="card rule-composer" id="ruleComposerCard">
        <div class="rule-composer-head">
          <strong>Add Standing Rule</strong>
          <button class="btn subtle" id="closeRuleComposerBtn">Cancel</button>
        </div>
        <div class="rule-form-grid">
          <label class="rule-field">
            <span>Short title <small>(optional)</small></span>
            <input id="newRuleTitle" class="inline-input" type="text" placeholder="e.g. Start Inbox messages with a TLDR" value="${esc(d.title)}">
          </label>
          <label class="rule-field">
            <span>Topic <small>(optional)</small></span>
            <input id="newRuleTopic" class="inline-input" type="text" placeholder="e.g. Inbox, Reviews, Efficiency" value="${esc(d.topic)}">
          </label>
          <label class="rule-field">
            <span>Applies to</span>
            <select id="newRuleSpace" class="inline-select">
              <option value="*"${d.space === '*' || !d.space ? ' selected' : ''}>Global (all spaces)</option>
              ${spaces.map((sp) => `<option value="${esc(sp)}"${d.space === sp ? ' selected' : ''}>${esc(sp)}</option>`).join('')}
            </select>
          </label>
        </div>
        <label class="rule-field" style="margin-top:10px">
          <span>Rule text</span>
          <textarea id="newRuleText" class="rule-textarea" rows="3" placeholder="Write the exact standing rule delivered to agents…">${esc(d.text)}</textarea>
        </label>
        <div class="card-actions" style="justify-content:space-between">
          <label class="rule-check">
            <input type="checkbox" id="newRuleActive"${d.status !== 'off' ? ' checked' : ''}>
            <span>Active immediately</span>
          </label>
          <div style="display:flex;gap:8px">
            <button class="btn" id="cancelNewRuleBtn">Cancel</button>
            <button class="btn primary" id="saveNewRuleBtn">Add Rule</button>
          </div>
        </div>
      </div>
    `;
  }

  function renderRuleCard(r) {
    const isRemoved = Number(r.removed_at || 0) > 0;
    const isExpanded = state.expandedIds.has(r.id);
    const isEditing = state.editingIds.has(r.id);
    const isConfirmingRemove = state.confirmRemoveIds.has(r.id);
    const hist = state.historyById[r.id];

    const title = deriveShortTitle(r);
    const preview = derivePreviewLine(r);
    const topic = inferTopic(r);
    const scope = formatScope(r.space);
    const statusClass = isRemoved ? 'removed' : (r.status || 'pending');
    const statusLabel = isRemoved ? 'Removed' : (r.status === 'active' ? 'Active' : (r.status === 'off' ? 'Paused' : 'Waiting approval'));
    const chipTone = isRemoved ? 'neutral' : (r.status === 'active' ? 'online' : (r.status === 'off' ? 'neutral' : 'warn'));

    if (isEditing) {
      const draft = state.editDrafts[r.id] || {
        title: r.title || '',
        topic: r.topic || '',
        space: r.space || '*',
        text: r.text || '',
      };
      const spaces = allSpacesList();
      return `
        <article class="card rule-card rule-card-editing" data-rule-id="${esc(r.id)}">
          <div class="rule-card-top">
            <div class="meta">
              <span class="rule-id-pill">${esc(r.id)}</span>
              <strong>Edit rule</strong>
            </div>
            <span class="chip ${chipTone}">${statusLabel}</span>
          </div>
          <div class="rule-form-grid" style="margin-top:8px">
            <label class="rule-field">
              <span>Short title <small>(optional)</small></span>
              <input class="inline-input rule-edit-title" type="text" placeholder="${esc(deriveShortTitle({ text: draft.text }))}" value="${esc(draft.title)}">
            </label>
            <label class="rule-field">
              <span>Topic <small>(optional)</small></span>
              <input class="inline-input rule-edit-topic" type="text" placeholder="${esc(inferTopic({ text: draft.text }))}" value="${esc(draft.topic)}">
            </label>
            <label class="rule-field">
              <span>Applies to</span>
              <select class="inline-select rule-edit-space">
                <option value="*"${!draft.space || draft.space === '*' ? ' selected' : ''}>Global (all spaces)</option>
                ${spaces.map((sp) => `<option value="${esc(sp)}"${draft.space === sp ? ' selected' : ''}>${esc(sp)}</option>`).join('')}
              </select>
            </label>
          </div>
          <label class="rule-field" style="margin-top:10px">
            <span>Full rule text <small>(delivered to agents; old text kept in history)</small></span>
            <textarea class="rule-textarea rule-edit-text" rows="5">${esc(draft.text)}</textarea>
          </label>
          <div class="card-actions" style="justify-content:flex-end">
            <button class="btn rule-cancel-edit" data-id="${esc(r.id)}">Cancel</button>
            <button class="btn primary rule-save-edit" data-id="${esc(r.id)}">Save</button>
          </div>
        </article>
      `;
    }

    let rightControl = '';
    if (isRemoved) {
      rightControl = `<button class="btn primary rule-restore-btn" data-id="${esc(r.id)}">Restore</button>`;
    } else if (r.status === 'pending') {
      rightControl = `
        <div class="rule-pending-btns">
          <button class="btn primary rule-approve-btn" data-id="${esc(r.id)}">Approve</button>
          <button class="btn danger rule-decline-btn" data-id="${esc(r.id)}">Decline</button>
        </div>
      `;
    } else {
      const checked = r.status === 'active' ? 'checked' : '';
      rightControl = `
        <label class="rule-switch" title="${r.status === 'active' ? 'Turn rule off' : 'Turn rule on'}">
          <input type="checkbox" class="rule-toggle-input" data-id="${esc(r.id)}" ${checked}>
          <span class="rule-switch-track"><span class="rule-switch-thumb"></span></span>
        </label>
      `;
    }

    let historyHTML = '';
    if (hist && hist.open) {
      if (hist.loading) {
        historyHTML = `<div class="rule-history-box"><div class="subtitle">Loading history…</div></div>`;
      } else if (hist.error) {
        historyHTML = `<div class="rule-history-box"><div class="subtitle">${esc(hist.error)}</div></div>`;
      } else if (!hist.entries.length) {
        historyHTML = `<div class="rule-history-box"><div class="subtitle">No previous edits yet.</div></div>`;
      } else {
        historyHTML = `
          <div class="rule-history-box">
            <div class="rule-history-title">Previous versions (${hist.entries.length})</div>
            ${hist.entries.map((h) => `
              <div class="rule-history-item">
                <div class="meta">
                  <span class="chip neutral">${esc(h.action)}</span>
                  <span class="subtitle">${esc(formatDateTime(h.changed_at))} · ${esc(h.old_status || '')}</span>
                </div>
                ${h.old_title ? `<div style="font-weight:600;margin-top:3px">${esc(h.old_title)}</div>` : ''}
                <div class="rule-history-text">${richRuleText(h.old_text)}</div>
              </div>
            `).join('')}
          </div>
        `;
      }
    }

    return `
      <article class="card rule-card rule-status-${esc(statusClass)}${isExpanded ? ' expanded' : ''}" data-rule-id="${esc(r.id)}">
        <div class="rule-card-header" data-toggle-expand="${esc(r.id)}">
          <div class="rule-card-main">
            <div class="rule-card-title-row">
              <span class="rule-id-pill">${esc(r.id)}</span>
              <span class="rule-title">${esc(title)}</span>
            </div>
            <div class="rule-meta-row">
              <span class="chip ${chipTone}">${statusLabel}</span>
              <span class="chip neutral">${esc(scope)}</span>
              <span class="chip rule-topic-chip">${esc(topic)}</span>
            </div>
          </div>
          <div class="rule-card-control">${rightControl}</div>
        </div>

        ${!isExpanded ? `
          ${r.status === 'pending' && !isRemoved
            ? `<div class="rule-full-text rule-pending-text" data-toggle-expand="${esc(r.id)}">${richRuleText(r.text)}</div>`
            : `<div class="rule-preview-row" data-toggle-expand="${esc(r.id)}"><div class="rule-preview">${esc(preview)}</div><span class="rule-chevron" aria-hidden="true">▾</span></div>`
          }
        ` : `
          <div class="rule-full-text">${richRuleText(r.text)}</div>
          <div class="rule-details-meta">
            <span>Applies to: <strong>${esc(scope)}</strong></span>
            <span>·</span>
            <span>Added by ${esc(formatAgentRef(r.proposed_by))}</span>
            ${r.created_at ? `<span>·</span><span>${esc(formatDate(r.created_at))}</span>` : ''}
            ${r.updated_at ? `<span>·</span><span>Edited ${esc(formatDate(r.updated_at))}</span>` : ''}
          </div>
          <div class="card-actions rule-actions-bar">
            ${!isRemoved ? `<button class="btn rule-edit-btn" data-id="${esc(r.id)}">Edit</button>` : ''}
            ${!isRemoved && r.status === 'pending' ? `<button class="btn primary rule-approve-btn" data-id="${esc(r.id)}">Approve</button><button class="btn danger rule-decline-btn" data-id="${esc(r.id)}">Decline</button>` : ''}
            ${!isRemoved && r.status !== 'pending' ? `<button class="btn rule-pause-btn" data-id="${esc(r.id)}">${r.status === 'active' ? 'Pause' : 'Enable'}</button>` : ''}
            <button class="btn subtle rule-history-btn" data-id="${esc(r.id)}">${hist && hist.open ? 'Hide history' : 'History'}</button>
            <span style="flex:1"></span>
            ${!isRemoved ? (isConfirmingRemove ? `
              <span class="rule-confirm-wrap">
                <span class="subtitle">Remove ${esc(r.id)}?</span>
                <button class="btn danger rule-confirm-remove" data-id="${esc(r.id)}">Confirm</button>
                <button class="btn subtle rule-cancel-remove" data-id="${esc(r.id)}">Cancel</button>
              </span>
            ` : `<button class="btn danger rule-remove-btn" data-id="${esc(r.id)}">Remove</button>`) : ''}
            <button class="btn subtle" data-toggle-expand="${esc(r.id)}">Collapse ▴</button>
          </div>
          ${historyHTML}
        `}
      </article>
    `;
  }

  function render(isBackground) {
    const root = document.getElementById('rulesRoot');
    if (!root) return;
    // Never clobber an active text edit or search input during background refresh.
    if (isBackground && (state.editingIds.size > 0 || state.composerOpen || root.contains(document.activeElement))) {
      return;
    }

    const activeCount = state.rules.filter((r) => r.status === 'active').length;
    const pendingCount = state.rules.filter((r) => r.status === 'pending').length;
    const pausedCount = state.rules.filter((r) => r.status === 'off').length;

    const navBadge = document.getElementById('navRuleCount');
    if (navBadge) {
      navBadge.textContent = String(state.rules.length);
      navBadge.className = pendingCount > 0 ? 'chip warn' : 'chip neutral';
      navBadge.title = pendingCount > 0 ? `${pendingCount} waiting for approval` : `${activeCount} active`;
    }

    const spaces = allSpacesList();
    const topics = allTopicsList();
    const shown = filteredRules();

    const pendingShown = state.statusFilter === 'all' ? shown.filter((r) => r.status === 'pending') : [];
    const restShown = state.statusFilter === 'all' ? shown.filter((r) => r.status !== 'pending') : shown;

    root.innerHTML = `
      <div class="rules-summary-strip">
        <button class="rules-stat-pill${state.statusFilter === 'all' ? ' active' : ''}" data-status-filter="all">
          <strong>${state.rules.length}</strong><span>All rules</span>
        </button>
        <button class="rules-stat-pill${state.statusFilter === 'active' ? ' active' : ''}" data-status-filter="active">
          <strong style="color:var(--green)">${activeCount}</strong><span>Active</span>
        </button>
        <button class="rules-stat-pill${state.statusFilter === 'pending' ? ' active' : ''}${pendingCount > 0 ? ' has-pending' : ''}" data-status-filter="pending">
          <strong style="color:var(--amber)">${pendingCount}</strong><span>Waiting approval</span>
        </button>
        <button class="rules-stat-pill${state.statusFilter === 'off' ? ' active' : ''}" data-status-filter="off">
          <strong>${pausedCount}</strong><span>Paused</span>
        </button>
        <button class="rules-stat-pill${state.statusFilter === 'removed' ? ' active' : ''}" data-status-filter="removed">
          <strong>${state.removedCount}</strong><span>Removed</span>
        </button>
      </div>

      ${renderComposer()}

      <div class="card rules-toolbar">
        <input id="rulesSearchInput" class="inline-input rules-search" type="search" placeholder="Search by ID (r1…), title, or rule text…" value="${esc(state.search)}" autocomplete="off">
        <div class="rules-filter-selects">
          <select id="rulesSpaceFilter" class="inline-select" aria-label="Filter by space">
            <option value="all"${state.spaceFilter === 'all' ? ' selected' : ''}>All spaces</option>
            <option value="global"${state.spaceFilter === 'global' ? ' selected' : ''}>Global only</option>
            ${spaces.map((sp) => `<option value="${esc(sp)}"${state.spaceFilter === sp ? ' selected' : ''}>Space: ${esc(sp)}</option>`).join('')}
          </select>
          <select id="rulesTopicFilter" class="inline-select" aria-label="Filter by topic">
            <option value="all"${state.topicFilter === 'all' ? ' selected' : ''}>All topics</option>
            ${topics.map((tp) => `<option value="${esc(tp)}"${state.topicFilter === tp ? ' selected' : ''}>Topic: ${esc(tp)}</option>`).join('')}
          </select>
        </div>
      </div>

      ${shown.length === 0 ? `
        <div class="card rules-empty">
          <strong>No rules match this filter</strong>
          <div class="subtitle">${state.statusFilter === 'removed' ? 'No removed rules in history.' : 'Try clearing your search or filter, or add a new rule.'}</div>
        </div>
      ` : `
        ${pendingShown.length > 0 ? `
          <div class="rules-group-head">
            <span>Waiting for your approval</span>
            <span class="chip warn">${pendingShown.length}</span>
          </div>
          <div class="rules-grid">
            ${pendingShown.map(renderRuleCard).join('')}
          </div>
        ` : ''}
        ${restShown.length > 0 ? `
          ${pendingShown.length > 0 ? `<div class="rules-group-head"><span>Active &amp; Paused</span><span class="chip neutral">${restShown.length}</span></div>` : ''}
          <div class="rules-grid">
            ${restShown.map(renderRuleCard).join('')}
          </div>
        ` : ''}
      `}
    `;

    bindEvents(root);
  }

  function bindEvents(root) {
    root.querySelectorAll('[data-status-filter]').forEach((btn) => {
      btn.addEventListener('click', () => {
        const next = btn.dataset.statusFilter;
        state.statusFilter = next;
        if (next === 'removed') {
          loadRemovedRules();
        } else {
          render(false);
        }
      });
    });

    const searchInput = root.querySelector('#rulesSearchInput');
    if (searchInput) {
      searchInput.addEventListener('input', (e) => {
        state.search = e.target.value;
        const pos = e.target.selectionStart;
        render(false);
        const again = document.getElementById('rulesSearchInput');
        if (again) {
          again.focus();
          try { again.setSelectionRange(pos, pos); } catch {}
        }
      });
    }

    const spaceSel = root.querySelector('#rulesSpaceFilter');
    if (spaceSel) {
      spaceSel.addEventListener('change', (e) => {
        state.spaceFilter = e.target.value;
        render(false);
      });
    }

    const topicSel = root.querySelector('#rulesTopicFilter');
    if (topicSel) {
      topicSel.addEventListener('change', (e) => {
        state.topicFilter = e.target.value;
        render(false);
      });
    }

    // Composer events — persist every keystroke/change into composerDraft so searching,
    // toggling another rule, or expanding another card never drops typed text.
    const syncComposerDraft = () => {
      state.composerDraft = {
        title: root.querySelector('#newRuleTitle')?.value || '',
        topic: root.querySelector('#newRuleTopic')?.value || '',
        space: root.querySelector('#newRuleSpace')?.value || '*',
        text: root.querySelector('#newRuleText')?.value || '',
        status: root.querySelector('#newRuleActive')?.checked ? 'active' : 'off',
      };
    };
    ['#newRuleTitle', '#newRuleTopic', '#newRuleText'].forEach((sel) => {
      const el = root.querySelector(sel);
      if (el) el.addEventListener('input', syncComposerDraft);
    });
    ['#newRuleSpace', '#newRuleActive'].forEach((sel) => {
      const el = root.querySelector(sel);
      if (el) el.addEventListener('change', syncComposerDraft);
    });
    const closeComposer = () => {
      state.composerOpen = false;
      render(false);
    };
    const closeBtn = root.querySelector('#closeRuleComposerBtn');
    const cancelBtn = root.querySelector('#cancelNewRuleBtn');
    if (closeBtn) closeBtn.addEventListener('click', closeComposer);
    if (cancelBtn) cancelBtn.addEventListener('click', closeComposer);
    const saveNewBtn = root.querySelector('#saveNewRuleBtn');
    if (saveNewBtn) {
      saveNewBtn.addEventListener('click', async () => {
        const title = (root.querySelector('#newRuleTitle')?.value || '').trim();
        const topic = (root.querySelector('#newRuleTopic')?.value || '').trim();
        const space = (root.querySelector('#newRuleSpace')?.value || '*').trim();
        const text = (root.querySelector('#newRuleText')?.value || '').trim();
        const active = Boolean(root.querySelector('#newRuleActive')?.checked);
        state.composerDraft = { title, topic, space, text, status: active ? 'active' : 'off' };
        if (!text) {
          if (window.showToast) window.showToast('Rule text is required');
          return;
        }
        saveNewBtn.disabled = true;
        try {
          const created = await window.api('POST', '/v1/rules', {
            title, topic, space, text, status: active ? 'active' : 'off',
          });
          state.composerOpen = false;
          state.composerDraft = { title: '', topic: '', space: '*', text: '', status: 'active' };
          if (created && created.id) state.expandedIds.add(created.id);
          if (window.showToast) window.showToast(`Added rule ${created.id}`);
          if (window.refreshAll) window.refreshAll();
        } catch (e) {
          saveNewBtn.disabled = false;
          if (window.showToast) window.showToast(e.message || 'Failed to add rule');
        }
      });
    }

    // Expand/collapse
    root.querySelectorAll('[data-toggle-expand]').forEach((el) => {
      el.addEventListener('click', (e) => {
        if (e.target.closest('button, input, label, select, textarea')) return;
        const id = el.dataset.toggleExpand;
        if (state.expandedIds.has(id)) {
          state.expandedIds.delete(id);
          state.confirmRemoveIds.delete(id);
        } else {
          state.expandedIds.add(id);
        }
        render(false);
      });
    });

    // Toggle switch (active <-> off)
    root.querySelectorAll('.rule-toggle-input').forEach((inp) => {
      inp.addEventListener('change', async (e) => {
        e.stopPropagation();
        const id = inp.dataset.id;
        const nextStatus = inp.checked ? 'active' : 'off';
        inp.disabled = true;
        try {
          await window.api('PATCH', `/v1/rules/${encodeURIComponent(id)}`, { status: nextStatus });
          if (window.showToast) window.showToast(`${id} ${nextStatus === 'active' ? 'enabled' : 'paused'}`);
          if (window.refreshAll) window.refreshAll();
        } catch (err) {
          inp.disabled = false;
          inp.checked = !inp.checked;
          if (window.showToast) window.showToast(err.message || 'Update failed');
        }
      });
    });

    // Approve pending rule
    root.querySelectorAll('.rule-approve-btn').forEach((btn) => {
      btn.addEventListener('click', async (e) => {
        e.stopPropagation();
        const id = btn.dataset.id;
        btn.disabled = true;
        try {
          await window.api('PATCH', `/v1/rules/${encodeURIComponent(id)}`, { status: 'active' });
          if (window.showToast) window.showToast(`Approved ${id}`);
          if (window.refreshAll) window.refreshAll();
        } catch (err) {
          btn.disabled = false;
          if (window.showToast) window.showToast(err.message || 'Approve failed');
        }
      });
    });

    // Decline pending rule (moves to Removed with Undo toast)
    root.querySelectorAll('.rule-decline-btn').forEach((btn) => {
      btn.addEventListener('click', async (e) => {
        e.stopPropagation();
        const id = btn.dataset.id;
        btn.disabled = true;
        try {
          await window.api('DELETE', `/v1/rules/${encodeURIComponent(id)}`);
          state.expandedIds.delete(id);
          showUndoToast(id);
          if (window.refreshAll) window.refreshAll();
        } catch (err) {
          btn.disabled = false;
          if (window.showToast) window.showToast(err.message || 'Decline failed');
        }
      });
    });

    // Pause / Enable button inside expanded card
    root.querySelectorAll('.rule-pause-btn').forEach((btn) => {
      btn.addEventListener('click', async (e) => {
        e.stopPropagation();
        const id = btn.dataset.id;
        const cur = state.rules.find((x) => x.id === id);
        if (!cur) return;
        const nextStatus = cur.status === 'active' ? 'off' : 'active';
        btn.disabled = true;
        try {
          await window.api('PATCH', `/v1/rules/${encodeURIComponent(id)}`, { status: nextStatus });
          if (window.showToast) window.showToast(`${id} ${nextStatus === 'active' ? 'enabled' : 'paused'}`);
          if (window.refreshAll) window.refreshAll();
        } catch (err) {
          btn.disabled = false;
          if (window.showToast) window.showToast(err.message || 'Update failed');
        }
      });
    });

    // Edit in place
    root.querySelectorAll('.rule-edit-btn').forEach((btn) => {
      btn.addEventListener('click', (e) => {
        e.stopPropagation();
        const id = btn.dataset.id;
        const cur = state.rules.find((x) => x.id === id);
        if (!cur) return;
        state.editDrafts[id] = {
          title: cur.title || '',
          topic: cur.topic || '',
          space: cur.space || '*',
          text: cur.text || '',
        };
        state.editingIds.add(id);
        state.confirmRemoveIds.delete(id);
        render(false);
      });
    });

    // Persist inline edit fields into editDrafts on every input/change so redraws never drop text.
    root.querySelectorAll('.rule-card-editing').forEach((card) => {
      const id = card.dataset.ruleId;
      if (!id) return;
      const syncEditDraft = () => {
        state.editDrafts[id] = {
          title: card.querySelector('.rule-edit-title')?.value || '',
          topic: card.querySelector('.rule-edit-topic')?.value || '',
          space: card.querySelector('.rule-edit-space')?.value || '*',
          text: card.querySelector('.rule-edit-text')?.value || '',
        };
      };
      ['.rule-edit-title', '.rule-edit-topic', '.rule-edit-text'].forEach((sel) => {
        const el = card.querySelector(sel);
        if (el) el.addEventListener('input', syncEditDraft);
      });
      const spEl = card.querySelector('.rule-edit-space');
      if (spEl) spEl.addEventListener('change', syncEditDraft);
    });

    root.querySelectorAll('.rule-cancel-edit').forEach((btn) => {
      btn.addEventListener('click', () => {
        const id = btn.dataset.id;
        state.editingIds.delete(id);
        delete state.editDrafts[id];
        render(false);
      });
    });

    root.querySelectorAll('.rule-save-edit').forEach((btn) => {
      btn.addEventListener('click', async () => {
        const id = btn.dataset.id;
        const card = btn.closest('.rule-card');
        if (!card) return;
        const title = (card.querySelector('.rule-edit-title')?.value || '').trim();
        const topic = (card.querySelector('.rule-edit-topic')?.value || '').trim();
        const space = (card.querySelector('.rule-edit-space')?.value || '*').trim();
        const text = (card.querySelector('.rule-edit-text')?.value || '').trim();
        if (!text) {
          if (window.showToast) window.showToast('Rule text cannot be empty');
          return;
        }
        btn.disabled = true;
        try {
          await window.api('PATCH', `/v1/rules/${encodeURIComponent(id)}`, { title, topic, space, text });
          state.editingIds.delete(id);
          delete state.editDrafts[id];
          delete state.historyById[id];
          if (window.showToast) window.showToast(`Saved ${id}`);
          if (window.refreshAll) window.refreshAll();
        } catch (err) {
          btn.disabled = false;
          if (window.showToast) window.showToast(err.message || 'Save failed');
        }
      });
    });

    // History toggle
    root.querySelectorAll('.rule-history-btn').forEach((btn) => {
      btn.addEventListener('click', (e) => {
        e.stopPropagation();
        toggleRuleHistory(btn.dataset.id);
      });
    });

    // Remove with inline confirmation + Undo toast
    root.querySelectorAll('.rule-remove-btn').forEach((btn) => {
      btn.addEventListener('click', (e) => {
        e.stopPropagation();
        state.confirmRemoveIds.add(btn.dataset.id);
        render(false);
      });
    });
    root.querySelectorAll('.rule-cancel-remove').forEach((btn) => {
      btn.addEventListener('click', (e) => {
        e.stopPropagation();
        state.confirmRemoveIds.delete(btn.dataset.id);
        render(false);
      });
    });
    root.querySelectorAll('.rule-confirm-remove').forEach((btn) => {
      btn.addEventListener('click', async (e) => {
        e.stopPropagation();
        const id = btn.dataset.id;
        btn.disabled = true;
        try {
          await window.api('DELETE', `/v1/rules/${encodeURIComponent(id)}`);
          state.confirmRemoveIds.delete(id);
          state.expandedIds.delete(id);
          showUndoToast(id);
          if (window.refreshAll) window.refreshAll();
        } catch (err) {
          btn.disabled = false;
          if (window.showToast) window.showToast(err.message || 'Remove failed');
        }
      });
    });

    // Restore from Removed filter
    root.querySelectorAll('.rule-restore-btn').forEach((btn) => {
      btn.addEventListener('click', async (e) => {
        e.stopPropagation();
        const id = btn.dataset.id;
        btn.disabled = true;
        try {
          await window.api('POST', `/v1/rules/${encodeURIComponent(id)}/restore`, {});
          if (window.showToast) window.showToast(`Restored ${id}`);
          await loadRemovedRules();
          if (window.refreshAll) window.refreshAll();
        } catch (err) {
          btn.disabled = false;
          if (window.showToast) window.showToast(err.message || 'Restore failed');
        }
      });
    });
  }

  // Wire header "+ Add Rule" button once DOM is ready
  function wireHeaderBtn() {
    const btn = document.getElementById('newRuleBtn');
    if (btn && !btn.dataset.wired) {
      btn.dataset.wired = '1';
      btn.addEventListener('click', () => {
        state.composerOpen = !state.composerOpen;
        render(false);
        if (state.composerOpen) {
          const inp = document.getElementById('newRuleTitle');
          if (inp) inp.focus();
        }
      });
    }
  }

  window.CrewbellRules = {
    update(rules, spaces, agents, isBackground, removedCount) {
      wireHeaderBtn();
      state.rules = Array.isArray(rules) ? rules : [];
      if (typeof removedCount === 'number' && !Number.isNaN(removedCount)) {
        state.removedCount = removedCount;
      }
      state.spaces = Array.isArray(spaces) ? spaces : [];
      const map = {};
      (agents || []).forEach((a) => { if (a && a.id) map[a.id] = a; });
      state.agentsById = map;
      render(Boolean(isBackground));
    },
    expandRule(id) {
      state.expandedIds.add(id);
      render(false);
    },
    openEdit(id) {
      const cur = state.rules.find((x) => x.id === id);
      if (!cur) return;
      state.expandedIds.add(id);
      state.editDrafts[id] = { title: cur.title || '', topic: cur.topic || '', space: cur.space || '*', text: cur.text || '' };
      state.editingIds.add(id);
      render(false);
    },
  };
})();
