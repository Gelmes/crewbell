const $ = (id) => document.getElementById(id);

function esc(s) {
  return String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

function fmtTok(n) {
  if (!n) return '0';
  return n >= 1000 ? `${(n / 1000).toFixed(1)}k` : String(n);
}

let toastTimer;
function showToast(msg) {
  const el = $('toast');
  el.textContent = msg;
  el.classList.add('show');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => el.classList.remove('show'), 3800);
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

// Live terminal side panel state
let activeTermAgentId = null;
let termEventSource = null;

function closeTermStream() {
  if (termEventSource) {
    termEventSource.close();
    termEventSource = null;
  }
}

function openTerminal(agentId, name) {
  $('termPanel').classList.add('open');
  closeTermStream();
  activeTermAgentId = agentId;
  $('termActiveLabel').textContent = `${name} (${agentId})`;
  $('termMeta').textContent = 'connecting…';
  $('termScreen').textContent = 'Connecting to terminal stream…';

  const es = new EventSource(`/v1/agents/${encodeURIComponent(agentId)}/terminal/stream`);
  termEventSource = es;
  es.addEventListener('screen', (ev) => {
    const d = JSON.parse(ev.data);
    $('termMeta').textContent = `${d.terminal || ''} · ${d.status || d.state || 'live'} · turn ${d.turn ?? 0}`;
    const pre = $('termScreen');
    pre.textContent = d.screen || '';
    pre.scrollTop = pre.scrollHeight;
  });
  es.addEventListener('closed', () => {
    $('termMeta').textContent = 'closed';
    closeTermStream();
  });
  es.addEventListener('error', () => {
    $('termMeta').textContent = 'disconnected';
  });
}

async function startAgent(id, forceFresh) {
  try {
    const res = await api('POST', `/v1/agents/${encodeURIComponent(id)}/start`, { force_fresh: !!forceFresh });
    showToast(res.warning ? `Started (${res.mode}) — ${res.warning}` : `Started ${res.name || id} (${res.mode || res.status})`);
    refreshAll();
  } catch (e) { showToast(e.message); }
}

async function sleepAgent(id) {
  try {
    await api('POST', `/v1/agents/${encodeURIComponent(id)}/sleep`, { reason: 'owner_sleep' });
    showToast(`Put ${id} to sleep`);
    if (activeTermAgentId === id) closeTermStream();
    refreshAll();
  } catch (e) { showToast(e.message); }
}

async function retireAgent(id, name) {
  if (!confirm(`Permanently retire ${name} (${id})? Use Sleep instead if you want to wake it later.`)) return;
  try {
    await api('POST', `/v1/agents/${encodeURIComponent(id)}/retire`, {});
    showToast(`Permanently retired ${name}`);
    if (activeTermAgentId === id) closeTermStream();
    refreshAll();
  } catch (e) { showToast(e.message); }
}

async function updateRunStyle(id, runStyle) {
  try {
    await api('PATCH', `/v1/agents/${encodeURIComponent(id)}`, { run_style: runStyle });
    showToast(`Updated ${id} run style -> ${runStyle}`);
    refreshAll();
  } catch (e) { showToast(e.message); }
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
  $('toggleTermPanelBtn').addEventListener('click', () => $('termPanel').classList.toggle('open'));
  $('closeTermPanelBtn').addEventListener('click', () => {
    $('termPanel').classList.remove('open');
    closeTermStream();
  });

  document.querySelectorAll('[data-key]').forEach((b) => {
    b.addEventListener('click', async () => {
      if (!activeTermAgentId) return;
      try {
        await api('POST', `/v1/agents/${encodeURIComponent(activeTermAgentId)}/terminal/keys`, { keys: [b.dataset.key] });
      } catch (e) { showToast(e.message); }
    });
  });

  $('termInputForm').addEventListener('submit', async (ev) => {
    ev.preventDefault();
    if (!activeTermAgentId) return;
    const text = $('termInput').value.trim();
    if (!text) return;
    $('termInput').value = '';
    try {
      await api('POST', `/v1/agents/${encodeURIComponent(activeTermAgentId)}/terminal/input`, { text });
    } catch (e) { showToast(e.message); }
  });

  $('newAgentBtn').addEventListener('click', async () => {
    const name = prompt('Agent canonical name (e.g. api):');
    if (!name) return;
    const space = prompt('Space name (default: default):', 'default') || 'default';
    const cwd = prompt('Working folder:', '') || '';
    const cli = prompt('CLI (claude | agy | mcp):', 'claude') || 'claude';
    try {
      const a = await api('POST', '/v1/agents', { canonical_name: name, space, cwd, cli_kind: cli, run_style: 'workday' });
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

  $('newPipelineBtn').addEventListener('click', async () => {
    const name = prompt('Pipeline name (e.g. draft-and-review):');
    if (!name) return;
    const step1Agent = prompt('Step 1 agent name or id:');
    if (!step1Agent) return;
    const step1Prompt = prompt('Step 1 prompt:');
    if (!step1Prompt) return;
    const step2Agent = prompt('Step 2 agent name or id (leave blank for 1-step):');
    const steps = [{ name: 'Step 1', agent_ref: step1Agent, prompt: step1Prompt }];
    if (step2Agent) {
      const step2Prompt = prompt('Step 2 prompt:') || 'Review and finalize the previous step output.';
      steps.push({ name: 'Step 2', agent_ref: step2Agent, prompt: step2Prompt });
    }
    try {
      const p = await api('POST', '/v1/pipelines', { name, space: 'default', concurrency: 'serial', steps });
      showToast(`Saved pipeline ${p.name} (${p.id})`);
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

function ctxBarHTML(tok, limit, src) {
  const lim = limit || 120000;
  const pct = Math.min(100, Math.round(((tok || 0) / lim) * 100));
  const cls = pct >= 95 ? 'high' : pct >= 70 ? 'warn' : '';
  const est = src === 'estimated' ? ' est.' : '';
  return `<div class="subtitle" style="font-size:11.5px;margin-top:6px">Context: ${fmtTok(tok)}${est} / ${fmtTok(lim)} (${pct}%)</div>
    <div class="ctx-bar"><div class="ctx-fill ${cls}" style="width:${pct}%"></div></div>`;
}

function renderAgents(agents) {
  $('navAgentCount').textContent = String(agents.length);
  const root = $('agentGrid');
  const styles = ['workday', 'always-on', 'wake-on-message', 'scheduled', 'one-shot'];
  if (!agents.length) {
    root.innerHTML = '<div class="empty">No agents registered yet. Click + New Agent to declare one.</div>';
  } else {
    root.innerHTML = agents.map((a) => {
      const online = a.status === 'online';
      const opts = styles.map((st) => `<option value="${st}" ${a.run_style === st ? 'selected' : ''}>${st}</option>`).join('');
      return `<div class="card">
        <div class="card-top">
          <strong>${esc(a.canonical_name)}</strong>
          <span class="chip ${online ? 'online' : 'sleeping'}">${esc(a.status)} · gen ${a.active_generation}</span>
        </div>
        <div class="meta">
          <span class="id-tag">${esc(a.id)}</span>
          <span class="chip neutral">${esc(a.space)}</span>
          <span class="chip neutral">${esc(a.cli_kind)}</span>
          <select class="inline-select" data-runstyle="${esc(a.id)}">${opts}</select>
        </div>
        ${ctxBarHTML(a.context_tokens, a.context_limit_tokens, a.context_source)}
        <div class="subtitle" style="margin-top:6px">${esc(a.summary || a.cwd || 'No summary yet')}</div>
        <div class="card-actions">
          ${online
            ? `<button class="btn primary" data-open="${esc(a.id)}" data-name="${esc(a.canonical_name)}">Open</button>
               <button class="btn" data-sleep="${esc(a.id)}">Sleep</button>`
            : `<button class="btn primary" data-start="${esc(a.id)}">Start</button>
               <button class="btn" data-fresh="${esc(a.id)}">Start Fresh</button>`}
          <button class="btn danger" data-retire="${esc(a.id)}" data-name="${esc(a.canonical_name)}">Retire</button>
        </div>
      </div>`;
    }).join('');
    root.querySelectorAll('[data-runstyle]').forEach((el) => el.addEventListener('change', () => updateRunStyle(el.dataset.runstyle, el.value)));
    root.querySelectorAll('[data-start]').forEach((b) => b.addEventListener('click', () => startAgent(b.dataset.start, false)));
    root.querySelectorAll('[data-fresh]').forEach((b) => b.addEventListener('click', () => startAgent(b.dataset.fresh, true)));
    root.querySelectorAll('[data-open]').forEach((b) => b.addEventListener('click', () => openTerminal(b.dataset.open, b.dataset.name)));
    root.querySelectorAll('[data-sleep]').forEach((b) => b.addEventListener('click', () => sleepAgent(b.dataset.sleep)));
    root.querySelectorAll('[data-retire]').forEach((b) => b.addEventListener('click', () => retireAgent(b.dataset.retire, b.dataset.name)));
  }

  // Also update Terminal Side Panel agent list
  const tList = $('termAgentList');
  if (!agents.length) {
    tList.innerHTML = '<div class="subtitle">No agents yet.</div>';
  } else {
    tList.innerHTML = agents.map((a) => {
      const online = a.status === 'online';
      return `<div class="term-agent-row">
        <div><strong>${esc(a.canonical_name)}</strong> <span class="chip ${online ? 'online' : 'sleeping'}">${esc(a.status)}</span></div>
        <div style="display:flex;gap:5px">
          ${online
            ? `<button class="btn primary" data-topen="${esc(a.id)}" data-name="${esc(a.canonical_name)}">Open</button>
               <button class="btn" data-tsleep="${esc(a.id)}">Sleep</button>`
            : `<button class="btn primary" data-tstart="${esc(a.id)}">Start</button>`}
        </div>
      </div>`;
    }).join('');
    tList.querySelectorAll('[data-topen]').forEach((b) => b.addEventListener('click', () => openTerminal(b.dataset.topen, b.dataset.name)));
    tList.querySelectorAll('[data-tstart]').forEach((b) => b.addEventListener('click', () => startAgent(b.dataset.tstart, false)));
    tList.querySelectorAll('[data-tsleep]').forEach((b) => b.addEventListener('click', () => sleepAgent(b.dataset.tsleep)));
  }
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

function renderPipelines(pipes, runs) {
  $('navPipeCount').textContent = String(pipes.length);
  const pRoot = $('pipelineList');
  if (!pipes.length) {
    pRoot.innerHTML = '<div class="empty">No saved pipelines yet. Click + New Pipeline to create a multi-step workflow.</div>';
  } else {
    pRoot.innerHTML = pipes.map((p) => `<div class="card">
      <div class="card-top">
        <div class="meta"><span class="id-tag">${esc(p.id)}</span><strong>${esc(p.name)}</strong><span class="chip neutral">${esc(p.concurrency)}</span></div>
        <button class="btn primary" data-runpipe="${esc(p.id)}">Run</button>
      </div>
      <div class="subtitle">${(p.steps || []).map((s, i) => `${i + 1}. ${esc(s.name)} (${esc(s.agent_ref)})`).join(' → ')}</div>
    </div>`).join('');
    pRoot.querySelectorAll('[data-runpipe]').forEach((b) => {
      b.addEventListener('click', async () => {
        const input = prompt('Optional run input:') || '';
        try {
          const r = await api('POST', `/v1/pipelines/${encodeURIComponent(b.dataset.runpipe)}/run`, { input });
          showToast(`Pipeline run ${r.id}: ${r.status}`);
          refreshAll();
        } catch (e) { showToast(e.message); }
      });
    });
  }
  const rRoot = $('pipelineRunsList');
  if (!runs.length) {
    rRoot.innerHTML = '<div class="empty">No pipeline runs yet.</div>';
  } else {
    rRoot.innerHTML = runs.map((r) => `<div class="card">
      <div class="card-top">
        <div class="meta"><span class="id-tag">${esc(r.id)}</span><strong>Pipeline ${esc(r.pipeline_id)}</strong></div>
        <span class="chip ${r.status === 'done' ? 'online' : r.status === 'failed' ? 'failed' : 'neutral'}">${esc(r.status)}</span>
      </div>
      <div class="meta">${(r.step_states || []).map((s) => `<span class="chip neutral">${s.step + 1}. ${esc(s.name)}: ${esc(s.status)}</span>`).join('')}</div>
    </div>`).join('');
  }
}

function renderCost(cost) {
  $('navCostRam').textContent = `${cost.total_ram_mb || 0} MB`;
  $('costKpis').innerHTML = `
    <div class="kpi"><strong>${cost.total_ram_mb || 0} MB</strong><span>Live RAM (${cost.live_agents || 0}/${cost.max_live_agents || 12} live)</span></div>
    <div class="kpi"><strong>~${cost.estimated_saved_ram_mb || 0} MB</strong><span>Est. RAM Saved (${cost.sleeping_agents || 0} sleeping)</span></div>
    <div class="kpi"><strong>${fmtTok(cost.total_context_tokens || 0)}</strong><span>Active Context Tokens</span></div>
    <div class="kpi"><strong>${esc(cost.day_end_cutoff || '03:30')}</strong><span>Workday Cutoff</span></div>
  `;
  const rows = cost.agents || [];
  if (!rows.length) {
    $('costTable').innerHTML = '<div class="empty">No agents yet.</div>';
    return;
  }
  $('costTable').innerHTML = `<table class="cost-table">
    <thead><tr><th>Agent</th><th>Style</th><th>Status</th><th>RAM</th><th>Context</th><th>Next Start</th><th>Tokens (In / Out)</th></tr></thead>
    <tbody>${rows.map((a) => `<tr>
      <td><strong>${esc(a.canonical_name)}</strong> <span class="id-tag">${esc(a.agent_id)}</span></td>
      <td>${esc(a.run_style)}</td>
      <td><span class="chip ${a.status === 'online' ? 'online' : 'sleeping'}">${esc(a.status)}</span></td>
      <td>${a.ram_mb ? `${a.ram_mb} MB` : '0 MB'}</td>
      <td>${fmtTok(a.context_tokens)}${a.context_source === 'estimated' ? ' est.' : ''} / ${fmtTok(a.context_limit_tokens)}</td>
      <td><span class="chip ${a.recommended_mode === 'resume' ? 'resume' : 'fresh'}">${esc(a.recommended_mode)}</span></td>
      <td>${fmtTok(a.total_tokens_in)} / ${fmtTok(a.total_tokens_out)}</td>
    </tr>`).join('')}</tbody>
  </table>`;
}

function renderSetup(rules, settings) {
  $('setupBody').innerHTML = `
    <div class="card">
      <strong>On-Demand Workday Policy</strong>
      <div class="subtitle" style="margin-bottom:10px">Agents stay on for the workday (no short idle timeouts) and sleep cleanly at the cutoff when idle.</div>
      <div class="meta">
        <label>Day-end cutoff (HH:MM): <input id="cfgCutoff" class="inline-input" style="width:82px" value="${esc(settings.day_end_cutoff || '03:30')}"></label>
        <label>Max live agents: <input id="cfgCap" class="inline-input" type="number" min="1" style="width:72px" value="${esc(settings.max_live_agents || 12)}"></label>
        <button class="btn primary" id="saveSettingsBtn">Save</button>
      </div>
    </div>
    <div class="card"><strong>Inbox-Safety Policy</strong><div class="subtitle">Minimum fallback default delay: 24h (1 day). Unanswered user items require an explicit reason to close.</div></div>
    <div class="card"><strong>Standing Rules (${rules.length})</strong><div class="subtitle">${rules.length ? rules.map((r) => `${esc(r.id)}: ${esc(r.text)}`).join('<br>') : 'No active standing rules yet.'}</div></div>
  `;
  $('saveSettingsBtn').addEventListener('click', async () => {
    try {
      await api('PUT', '/v1/settings', {
        day_end_cutoff: $('cfgCutoff').value.trim(),
        max_live_agents: Number($('cfgCap').value),
      });
      showToast('Settings saved');
      refreshAll();
    } catch (e) { showToast(e.message); }
  });
}

async function refreshAll() {
  try {
    const [status, inbox, digest, agents, tasks, rules, pipes, runs, cost, settings] = await Promise.all([
      api('GET', '/v1/status'),
      api('GET', '/v1/inbox?status=open'),
      api('GET', '/v1/digest'),
      api('GET', '/v1/agents'),
      api('GET', '/v1/tasks'),
      api('GET', '/v1/rules'),
      api('GET', '/v1/pipelines'),
      api('GET', '/v1/pipeline-runs'),
      api('GET', '/v1/cost'),
      api('GET', '/v1/settings'),
    ]);
    $('hubStatus').textContent = `Hub v${status.version} · Live`;
    $('hubMeta').textContent = `${status.agents} agents · ${status.inbox_open} in Inbox`;
    renderInbox(inbox.items || []);
    renderDigest(digest.spaces || []);
    renderAgents(agents.agents || []);
    renderTasks(tasks.tasks || []);
    renderPipelines(pipes.pipelines || [], runs.runs || []);
    renderCost(cost || {});
    renderSetup(rules.rules || [], settings || {});
  } catch (e) {
    $('hubStatus').textContent = 'Hub offline';
    showToast(e.message);
  }
}

applyTheme(localStorage.getItem('crewbell-theme') || 'light');
initNav();
refreshAll();
setInterval(refreshAll, 10000);
