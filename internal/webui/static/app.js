const $ = (id) => document.getElementById(id);

function esc(s) {
  return String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

let toastTimer;
function showToast(msg) {
  const el = $('toast');
  el.textContent = msg;
  el.classList.add('show');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => el.classList.remove('show'), 3500);
}

async function api(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: body ? { 'Content-Type': 'application/json' } : {},
    body: body ? JSON.stringify(body) : undefined,
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
  return data;
}

function applyTheme(theme) {
  document.documentElement.dataset.theme = theme;
  localStorage.setItem('crewbell-theme', theme);
  $('themeBtn').textContent = theme === 'dark' ? 'Light Mode' : 'Dark Mode';
}

function initNav() {
  document.querySelectorAll('.nav-btn').forEach((btn) => {
    btn.addEventListener('click', () => {
      const target = btn.dataset.view;
      document.querySelectorAll('.view').forEach((v) => v.classList.remove('active'));
      $('view-' + target).classList.add('active');
      document.querySelectorAll('.nav-btn').forEach((b) => b.classList.remove('active'));
      btn.classList.add('active');
    });
  });
  $('themeBtn').addEventListener('click', () => {
    applyTheme(document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark');
  });
  $('refreshBtn').addEventListener('click', refreshAll);
  $('newAgentBtn').addEventListener('click', async () => {
    const name = prompt('Agent canonical name (e.g. api):');
    if (!name) return;
    const space = prompt('Space name (default: default):', 'default') || 'default';
    const cwd = prompt('Working folder:', '') || '';
    try {
      const a = await api('POST', '/v1/agents', { canonical_name: name, space, cwd, cli_kind: 'claude' });
      showToast(`Created agent ${a.canonical_name} (${a.id})`);
      refreshAll();
    } catch (e) { showToast(e.message); }
  });
  $('newTaskBtn').addEventListener('click', async () => {
    const title = prompt('Task title:');
    if (!title) return;
    const space = prompt('Space:', 'default') || 'default';
    try {
      const t = await api('POST', '/v1/tasks', { title, space });
      showToast(`Created task ${t.id}`);
      refreshAll();
    } catch (e) { showToast(e.message); }
  });
}

async function resolveInbox(id, resolution) {
  try {
    await api('POST', `/v1/inbox/${encodeURIComponent(id)}/resolve`, { resolution });
    showToast(`Resolved ${id}: ${resolution}`);
    refreshAll();
  } catch (e) { showToast(e.message); }
}

function renderInbox(items) {
  $('navInboxCount').textContent = String(items.filter((i) => i.kind !== 'fyi').length);
  const root = $('inboxList');
  if (!items.length) {
    root.innerHTML = '<div class="empty">Inbox clear — nothing waiting on you.</div>';
    return;
  }
  root.innerHTML = items.map((it) => {
    const opts = (it.options || []).map((o) =>
      `<button class="btn primary" data-resolve="${esc(it.id)}" data-val="${esc(o)}">${esc(o)}</button>`
    ).join('');
    const fallback = !opts
      ? `<button class="btn primary" data-resolve="${esc(it.id)}" data-val="${it.kind === 'fyi' ? 'dismissed' : 'approved'}">${it.kind === 'fyi' ? 'Dismiss' : 'Approve / Done'}</button>`
      : '';
    return `<article class="card ${it.kind === 'fyi' ? 'fyi' : ''}">
      <div class="card-top">
        <div class="meta">
          <span class="chip ${esc(it.kind)}">${esc(it.kind)}</span>
          <strong>${esc(it.title)}</strong>
          <span class="chip neutral">${esc(it.space || 'default')}</span>
          <span class="id-tag">${esc(it.id)}</span>
        </div>
      </div>
      ${it.body ? `<div>${esc(it.body)}</div>` : ''}
      <div class="card-actions">${opts}${fallback}</div>
    </article>`;
  }).join('');
  root.querySelectorAll('[data-resolve]').forEach((b) => {
    b.addEventListener('click', () => resolveInbox(b.dataset.resolve, b.dataset.val));
  });
}

function renderDigest(spaces) {
  $('navSpaceCount').textContent = String(spaces.length);
  const root = $('digestGrid');
  if (!spaces.length) {
    root.innerHTML = '<div class="empty">No spaces yet. Create an agent or space to see your digest.</div>';
    return;
  }
  root.innerHTML = spaces.map((sp) => `<div class="card">
    <div class="card-top"><strong>Space: ${esc(sp.space)}</strong><span class="chip neutral">${sp.agents} agents</span></div>
    <div class="kpi-row">
      <div class="kpi"><strong>${sp.open_tasks}</strong><span>Open Tasks</span></div>
      <div class="kpi"><strong>${sp.inbox_open}</strong><span>Waiting on You</span></div>
      <div class="kpi"><strong>${sp.done_tasks}</strong><span>Done Tasks</span></div>
    </div>
  </div>`).join('');
}

function renderAgents(agents) {
  $('navAgentCount').textContent = String(agents.length);
  const root = $('agentGrid');
  if (!agents.length) {
    root.innerHTML = '<div class="empty">No agents registered yet. Click + New Agent to declare one.</div>';
    return;
  }
  root.innerHTML = agents.map((a) => `<div class="card">
    <div class="card-top">
      <strong>${esc(a.canonical_name)}</strong>
      <span class="chip neutral">${esc(a.status)} · gen ${a.active_generation}</span>
    </div>
    <div class="meta">
      <span class="id-tag">${esc(a.id)}</span>
      <span class="chip neutral">${esc(a.space)}</span>
      <span class="chip neutral">${esc(a.cli_kind)}</span>
    </div>
    <div class="subtitle" style="margin-top:8px">${esc(a.summary || a.cwd || 'No summary yet')}</div>
  </div>`).join('');
}

function renderTasks(tasks) {
  $('navTaskCount').textContent = String(tasks.length);
  const root = $('taskList');
  if (!tasks.length) {
    root.innerHTML = '<div class="empty">No tasks tracked yet.</div>';
    return;
  }
  root.innerHTML = tasks.map((t) => `<div class="card">
    <div class="card-top">
      <div class="meta"><span class="id-tag">${esc(t.id)}</span><strong>${esc(t.title)}</strong></div>
      <span class="chip neutral">${esc(t.status)}</span>
    </div>
    <div class="subtitle">Space: ${esc(t.space)} · Owner: ${esc(t.owner_agent_id || 'unassigned')}</div>
  </div>`).join('');
}

function renderSetup(rules) {
  $('setupBody').innerHTML = `
    <div class="card"><strong>Inbox-Safety Policy</strong><div class="subtitle">Minimum fallback default delay: 24h (1 day). Unanswered user items require an explicit reason to close.</div></div>
    <div class="card"><strong>Approvals &amp; Trust</strong><div class="subtitle">Auto-approve spawns: Off by default · Worker cap &amp; night guard configured per space.</div></div>
    <div class="card"><strong>Standing Rules (${rules.length})</strong><div class="subtitle">${rules.length ? rules.map((r) => `${esc(r.id)}: ${esc(r.text)}`).join('<br>') : 'No active standing rules yet.'}</div></div>
  `;
}

async function refreshAll() {
  try {
    const [status, inbox, digest, agents, tasks, rules] = await Promise.all([
      api('GET', '/v1/status'),
      api('GET', '/v1/inbox?status=open'),
      api('GET', '/v1/digest'),
      api('GET', '/v1/agents'),
      api('GET', '/v1/tasks'),
      api('GET', '/v1/rules'),
    ]);
    $('hubStatus').textContent = `Hub v${status.version} · Live`;
    $('hubMeta').textContent = `${status.agents} agents · ${status.inbox_open} in Inbox`;
    renderInbox(inbox.items || []);
    renderDigest(digest.spaces || []);
    renderAgents(agents.agents || []);
    renderTasks(tasks.tasks || []);
    renderSetup(rules.rules || []);
  } catch (e) {
    $('hubStatus').textContent = 'Hub offline';
    showToast(e.message);
  }
}

applyTheme(localStorage.getItem('crewbell-theme') || 'light');
initNav();
refreshAll();
setInterval(refreshAll, 10000);
