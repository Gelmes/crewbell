const $ = (id) => document.getElementById(id);

function esc(s) {
  return String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

function fmtTok(n) {
  if (!n) return '0';
  return n >= 1000 ? `${(n / 1000).toFixed(1)}k` : String(n);
}

// Relative + full local date/time helpers for Inbox items and threads
function formatShortTime(unix) {
  if (!unix) return '';
  const nowSec = Math.floor(Date.now() / 1000);
  const diff = nowSec - Number(unix);
  if (diff >= -30 && diff < 60) return 'just now';
  if (diff >= 60 && diff < 3600) return `${Math.floor(diff / 60)}m ago`;
  if (diff >= 3600 && diff < 86400) return `${Math.floor(diff / 3600)}h ago`;
  try {
    const d = new Date(Number(unix) * 1000);
    const sameYear = d.getFullYear() === new Date().getFullYear();
    return d.toLocaleString([], sameYear
      ? { month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit' }
      : { year: 'numeric', month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit' });
  } catch {
    return String(unix);
  }
}

function formatFullTime(unix) {
  if (!unix) return '';
  try {
    return new Date(Number(unix) * 1000).toLocaleString([], {
      weekday: 'short', year: 'numeric', month: 'short', day: 'numeric',
      hour: 'numeric', minute: '2-digit', second: '2-digit',
    });
  } catch {
    return String(unix);
  }
}

function timeBadgeHTML(unix, prefix = '') {
  if (!unix) return '';
  const shortTxt = formatShortTime(unix);
  const fullTxt = formatFullTime(unix);
  const iso = new Date(Number(unix) * 1000).toISOString();
  const label = prefix ? `${prefix} ${shortTxt}` : shortTxt;
  return `<time class="ts-badge" datetime="${esc(iso)}" title="${esc(fullTxt)}" data-short="${esc(shortTxt)}" data-full="${esc(fullTxt)}" data-prefix="${esc(prefix)}">${esc(label)}</time>`;
}

document.addEventListener('click', (ev) => {
  const el = ev.target && ev.target.closest ? ev.target.closest('.ts-badge') : null;
  if (!el) return;
  const expanded = el.classList.toggle('expanded');
  const prefix = el.dataset.prefix || '';
  const val = expanded ? el.dataset.full : el.dataset.short;
  el.textContent = prefix ? `${prefix} ${val}` : val;
});

// Agent avatar helpers (image with deterministic initials + colour fallback)
const AVATAR_PALETTE = [
  '#c84b24', '#0369a1', '#15803d', '#6d28d9',
  '#b45309', '#0f766e', '#4338ca', '#be185d',
  '#1d4ed8', '#166534', '#9a3412', '#7e22ce',
];
let agentAvatarById = {};
let agentAvatarBySlug = {};

function agentSlug(name) {
  return String(name ?? '').trim().toLowerCase().replace(/\s+/g, '-');
}

function updateAgentAvatarIndex(agents) {
  const byId = {};
  const bySlug = {};
  for (const a of (agents || [])) {
    if (!a || !a.avatar_url) continue;
    byId[a.id] = a.avatar_url;
    const sl = agentSlug(a.canonical_name);
    if (sl && !bySlug[sl]) bySlug[sl] = a.avatar_url;
  }
  agentAvatarById = byId;
  agentAvatarBySlug = bySlug;
}

function avatarInitials(name) {
  const clean = String(name ?? '').trim();
  if (!clean) return '?';
  if (clean.toLowerCase() === 'user' || clean.toLowerCase() === 'you') return 'U';
  const parts = clean.split(/[\s\-_]+/).filter(Boolean);
  if (parts.length >= 2) {
    return (parts[0][0] + parts[1][0]).toUpperCase();
  }
  return clean.slice(0, 2).toUpperCase();
}

function avatarColor(seed) {
  const s = String(seed ?? '').trim().toLowerCase();
  if (!s || s === 'user' || s === 'you') return '#4b5563';
  let h = 2166136261;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 16777619);
  }
  return AVATAR_PALETTE[(h >>> 0) % AVATAR_PALETTE.length];
}

function resolveAvatarUrl(agentId, name, explicitUrl) {
  if (explicitUrl) return explicitUrl;
  if (agentId && agentAvatarById[agentId]) return agentAvatarById[agentId];
  const sl = agentSlug(name);
  if (sl && agentAvatarBySlug[sl]) return agentAvatarBySlug[sl];
  return '';
}

function avatarHTML({ name, agentId, avatarUrl, size = 'md', editable = false }) {
  const label = name || agentId || 'Agent';
  const url = resolveAvatarUrl(agentId, name, avatarUrl);
  const bg = avatarColor(name || agentId);
  const init = avatarInitials(label);
  const img = url ? `<img src="${esc(url)}" alt="${esc(label)}" loading="lazy" onerror="this.remove()">` : '';
  const inner = `<span class="avatar avatar-${esc(size)}" style="background:${bg}" title="${esc(label)}"><span>${esc(init)}</span>${img}</span>`;
  if (!editable || !agentId) return inner;
  return `<button type="button" class="avatar-btn" data-upload-avatar="${esc(agentId)}" data-avatar-name="${esc(label)}" title="Upload profile picture for ${esc(label)}">${inner}<span class="avatar-overlay">Edit</span></button>`;
}

let avatarFileInput = null;
let avatarUploadTarget = null;
function triggerAvatarUpload(agentId, name) {
  if (!avatarFileInput) {
    avatarFileInput = document.createElement('input');
    avatarFileInput.type = 'file';
    avatarFileInput.accept = 'image/png,image/jpeg,image/webp,image/gif';
    avatarFileInput.style.display = 'none';
    document.body.appendChild(avatarFileInput);
    avatarFileInput.addEventListener('change', () => {
      const file = avatarFileInput.files && avatarFileInput.files[0];
      avatarFileInput.value = '';
      if (!file || !avatarUploadTarget) return;
      if (file.size > 2 * 1024 * 1024) {
        showToast('Avatar image must be 2 MB or smaller');
        return;
      }
      const target = avatarUploadTarget;
      const reader = new FileReader();
      reader.onload = async () => {
        try {
          await api('PUT', `/v1/agents/${encodeURIComponent(target.id)}/avatar`, { data: String(reader.result || '') });
          showToast(`Updated avatar for ${target.name || target.id}`);
          refreshAll(false);
        } catch (e) { showToast(e.message); }
      };
      reader.readAsDataURL(file);
    });
  }
  avatarUploadTarget = { id: agentId, name };
  avatarFileInput.click();
}

async function deleteAgentAvatar(agentId, name) {
  try {
    await api('DELETE', `/v1/agents/${encodeURIComponent(agentId)}/avatar`);
    showToast(`Removed avatar for ${name || agentId}`);
    refreshAll(false);
  } catch (e) { showToast(e.message); }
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
  if (!res.ok) {
    const err = new Error(data.error || `HTTP ${res.status}`);
    err.status = res.status;
    err.data = data;
    throw err;
  }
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

// Global UI state for config-driven runtime models & workflow chart
let runtimeModels = {};
let allWorkflows = [];
let allWorkflowRuns = [];
let allSchedules = [];
let allSchedulesById = {};
let selectedScheduleId = null;
let selectedWorkflowId = null;
let selectedRunId = null;
let selectedNodeId = null;
let inspectorTab = 'edit';
let agentRestartNotes = {};

function modelsForRuntime(cli) {
  const key = (cli || 'claude').toLowerCase();
  return runtimeModels[key] || { models: [], efforts: ['low', 'medium', 'high'] };
}

async function updateAgentConfig(id, patch) {
  try {
    const res = await api('PATCH', `/v1/agents/${encodeURIComponent(id)}`, patch);
    if (res.restart_needed || res.note) {
      agentRestartNotes[id] = res.note || 'Applies on next start/resume; restart required.';
      showToast(agentRestartNotes[id]);
    } else {
      delete agentRestartNotes[id];
      showToast(`Updated ${id}`);
    }
    refreshAll();
  } catch (e) { showToast(e.message); }
}

async function updateRunStyle(id, runStyle) {
  return updateAgentConfig(id, { run_style: runStyle });
}

function initNav() {
  document.querySelectorAll('.nav-btn').forEach((btn) => {
    btn.addEventListener('click', () => {
      const target = btn.dataset.view;
      document.querySelectorAll('.view').forEach((v) => v.classList.remove('active'));
      $('view-' + target).classList.add('active');
      document.querySelectorAll('.nav-btn').forEach((b) => b.classList.remove('active'));
      btn.classList.add('active');
      if (target === 'workflows') requestAnimationFrame(drawWorkflowEdges);
    });
  });
  window.addEventListener('resize', () => {
    if ($('view-workflows')?.classList.contains('active')) requestAnimationFrame(drawWorkflowEdges);
  });
  document.addEventListener('click', (ev) => {
    const copyBtn = ev.target && ev.target.closest ? ev.target.closest('[data-copy-sched]') : null;
    if (copyBtn) {
      ev.stopPropagation();
      const id = copyBtn.dataset.copySched;
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(id).then(() => showToast(`Copied ${id}`)).catch(() => showToast(id));
      } else {
        showToast(id);
      }
      return;
    }
    const jumpBtn = ev.target && ev.target.closest ? ev.target.closest('[data-jump-sched]') : null;
    if (jumpBtn) {
      ev.preventDefault();
      ev.stopPropagation();
      openScheduleById(jumpBtn.dataset.jumpSched);
    }
  });
  const schedSearch = $('schedSearchInput');
  if (schedSearch) schedSearch.addEventListener('input', () => renderSchedules(allSchedules));
  const schedState = $('schedStateFilter');
  if (schedState) schedState.addEventListener('change', () => renderSchedules(allSchedules));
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

  $('wfModeHowBtn').addEventListener('click', () => {
    $('wfModeHowBtn').classList.add('primary');
    $('wfModeWhoBtn').classList.remove('primary');
    $('wfHowPanel').style.display = '';
    $('wfWhoPanel').style.display = 'none';
    requestAnimationFrame(drawWorkflowEdges);
  });
  $('wfModeWhoBtn').addEventListener('click', () => {
    $('wfModeWhoBtn').classList.add('primary');
    $('wfModeHowBtn').classList.remove('primary');
    $('wfHowPanel').style.display = 'none';
    $('wfWhoPanel').style.display = '';
  });
  $('wfSelect').addEventListener('change', () => {
    selectedWorkflowId = $('wfSelect').value;
    selectedNodeId = null;
    selectedRunId = null;
    renderWorkflows(allWorkflows, allWorkflowRuns);
  });
  $('wfRunSelect').addEventListener('change', () => {
    selectedRunId = $('wfRunSelect').value || null;
    renderWorkflows(allWorkflows, allWorkflowRuns);
  });
  $('runWorkflowBtn').addEventListener('click', async () => {
    if (!selectedWorkflowId) return;
    const topic = prompt('Optional run input (topic):') || '';
    try {
      const r = await api('POST', `/v1/workflows/${encodeURIComponent(selectedWorkflowId)}/run`, { input: topic ? { topic } : {} });
      selectedRunId = r.id;
      showToast(`Workflow run ${r.id}: ${r.status}`);
      refreshAll();
    } catch (e) { showToast(e.message); }
  });
  $('approveWorkflowBtn').addEventListener('click', async () => {
    if (!selectedWorkflowId) return;
    try {
      await api('POST', `/v1/workflows/${encodeURIComponent(selectedWorkflowId)}/approve`, {});
      showToast(`Approved ${selectedWorkflowId}`);
      refreshAll();
    } catch (e) { showToast(e.message); }
  });
  $('wfDiffBtn').addEventListener('click', async () => {
    if (!selectedWorkflowId) return;
    const box = $('wfRevisionsBox');
    if (box.style.display !== 'none') {
      box.style.display = 'none';
      return;
    }
    try {
      const data = await api('GET', `/v1/workflows/${encodeURIComponent(selectedWorkflowId)}/revisions`);
      const revs = data.revisions || [];
      box.style.display = '';
      box.innerHTML = `<div class="card-top"><strong>Revisions (${revs.length})</strong><button class="btn subtle" id="closeRevBoxBtn">Close</button></div>
        <div class="meta" style="margin-bottom:8px">${revs.map((rv) => `<button class="btn" data-revert="${rv.version}">Revert to v${rv.version} (${esc(rv.approved_by || 'unapproved')})</button>`).join('')}</div>
        <div class="subtitle" style="margin-bottom:4px">Latest Unified Diff:</div>
        <pre class="wf-pre">${esc(data.latest_diff || 'No previous revision to diff against.')}</pre>`;
      $('closeRevBoxBtn').addEventListener('click', () => { box.style.display = 'none'; });
      box.querySelectorAll('[data-revert]').forEach((b) => b.addEventListener('click', async () => {
        try {
          await api('POST', `/v1/workflows/${encodeURIComponent(selectedWorkflowId)}/revert`, { version: Number(b.dataset.revert) });
          showToast(`Reverted ${selectedWorkflowId} to v${b.dataset.revert}`);
          refreshAll();
        } catch (e) { showToast(e.message); }
      }));
    } catch (e) { showToast(e.message); }
  });
  $('newWorkflowBtn').addEventListener('click', async () => {
    const name = prompt('Workflow name (e.g. Content Pipeline):');
    if (!name) return;
    const space = prompt('Space:', 'default') || 'default';
    const a1 = prompt('First step agent name or id:');
    if (!a1) return;
    const p1 = prompt('First step prompt:') || 'Draft the initial deliverable.';
    const a2 = prompt('Parallel branch agent (optional, leave blank for serial):') || '';
    const nodes = [{ id: 'step1', name: 'Step 1', type: 'agent', agent: a1, prompt: p1 }];
    if (a2) {
      nodes.push({ id: 'branch_a', name: 'Branch A', type: 'agent', agent: a1, needs: ['step1'], prompt: 'Parallel task A using {{step1.outputs.result}}' });
      nodes.push({ id: 'branch_b', name: 'Branch B', type: 'agent', agent: a2, needs: ['step1'], prompt: 'Parallel task B using {{step1.outputs.result}}' });
      nodes.push({ id: 'approve', name: 'Owner Review', type: 'approval', needs: ['branch_a', 'branch_b'], join: 'all', prompt: 'Approve combined outputs?', options: ['Approve', 'Cancel'] });
    } else {
      nodes.push({ id: 'approve', name: 'Owner Review', type: 'approval', needs: ['step1'], prompt: 'Approve step 1 output?', options: ['Approve', 'Cancel'] });
    }
    try {
      const saved = await api('POST', '/v1/workflows', { name, space, kind: 'known', run_concurrency: 'serial', nodes });
      selectedWorkflowId = saved.id;
      showToast(`Saved workflow ${saved.name} (${saved.id})`);
      refreshAll();
    } catch (e) { showToast(e.message); }
  });
}

let lastOpenInboxItems = [];
let lastOpenInboxCount = 0;
let hasLoadedOnce = false;
let hubDisconnected = false;
const resolvingIds = new Set();
const dismissedPendingIds = new Set();
const inboxDrafts = {}; // itemId -> unsent custom response text (preserved across polls)

function autoGrowTextarea(ta) {
  if (!ta) return;
  ta.style.height = 'auto';
  ta.style.height = `${Math.min(180, Math.max(36, ta.scrollHeight))}px`;
}

function trimWords(s, maxLen) {
  const str = String(s || '').trim();
  if (str.length <= maxLen) return str;
  let cut = maxLen - 1;
  const sp = str.lastIndexOf(' ', cut);
  if (sp >= Math.floor(maxLen / 2)) cut = sp;
  return str.slice(0, cut).replace(/[\s,;:.-]+$/, '') + '…';
}

function extractImagePaths(text) {
  if (!text) return [];
  const found = [];
  const seen = new Set();
  // Strip URLs (http/https/file/ftp/smb) and UNC/double-slash paths before matching so
  // neither https://host/a/x.png nor //host/share/x.png nor \\host\share\x.png ever becomes an <img>.
  const scrubbed = String(text)
    .replace(/\b[a-z][a-z0-9+.-]*:\/\/[^\s"'`<>|]+/gi, ' ')
    .replace(/(?:^|[\s"'`(<])(?:\/\/|\\\\)[^\s"'`<>|]+/g, ' ');
  const re = /(?:^|[\s"'`(])((?:[A-Za-z]:\\[^\r\n"'`<>|]+?\.(?:png|jpe?g|webp|gif))|(?:\/(?!\/)[^\s"'`<>|]+?\.(?:png|jpe?g|webp|gif)))/gi;
  let m;
  while ((m = re.exec(scrubbed)) !== null && found.length < 4) {
    const p = (m[1] || '').replace(/[.,;:)\]]+$/, '');
    if (!p || /^(\/\/|\\\\|\/\\|\\\/)/.test(p) || p.includes('://')) continue;
    if (!seen.has(p)) {
      seen.add(p);
      found.push(p);
    }
  }
  return found;
}

function inboxImageThumbsHTML(it) {
  const paths = extractImagePaths(it.body || '');
  if (!paths.length) return '';
  const ag = it.agent_id || it.agent_name || '';
  return `<div class="inbox-thumbs">${paths.map((p) => {
    const url = `/v1/files/raw?path=${encodeURIComponent(p)}${ag ? `&agent=${encodeURIComponent(ag)}` : ''}`;
    const name = p.split(/[\\/]/).pop() || 'image';
    return `<a class="inbox-thumb" href="${esc(url)}" target="_blank" rel="noopener" title="${esc(p)}"><img src="${esc(url)}" alt="${esc(name)}" loading="lazy" onerror="this.closest('.inbox-thumb').remove()"></a>`;
  }).join('')}</div>`;
}

function dedupeTitleAndBody(rawTitle, rawBody) {
  const title = String(rawTitle || '').trim();
  const body = String(rawBody || '').trim();
  if (!body) return { title: trimWords(title, 90), body: '' };
  if (!title) return { title: '', body };
  // Exact match: if short, show as title; if > 90 chars, show full text as body so links aren't cut off.
  if (body === title) {
    if (body.length > 90) return { title: '', body };
    return { title, body: '' };
  }
  // If title is a truncated prefix of body's start (e.g. "D:\Family Photos fro…"), don't show the cut-off snippet above the full body.
  if (title.endsWith('…')) {
    const prefix = title.slice(0, -1).trim();
    if (prefix.length >= 12 && body.startsWith(prefix)) {
      return { title: '', body };
    }
  }
  // If body starts with the full title followed by newline(s), strip the repeated first line from body.
  if (body.startsWith(title + '\n')) {
    return { title, body: body.slice(title.length + 1).trim() };
  }
  return { title: trimWords(title, 90), body };
}

function prefersReducedMotion() {
  return typeof window !== 'undefined' && window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches;
}

function renderInitialSkeletons() {
  const inbox = $('inboxList');
  if (inbox && !hasLoadedOnce) {
    const skelCard = `<article class="card" aria-hidden="true">
      <div class="card-top">
        <div class="skel-row" style="flex:1">
          <div class="skel skel-circle" style="width:26px;height:26px"></div>
          <div class="skel skel-pill" style="width:66px"></div>
          <div class="skel skel-pill" style="width:94px"></div>
          <div class="skel skel-title" style="width:42%;min-width:120px"></div>
        </div>
        <div class="skel skel-line" style="width:54px"></div>
      </div>
      <div class="stack" style="gap:7px;margin-top:8px">
        <div class="skel skel-line" style="width:92%"></div>
        <div class="skel skel-line" style="width:74%"></div>
      </div>
      <div class="skel-row" style="margin-top:10px;padding-top:8px;border-top:1px solid var(--border)">
        <div class="skel skel-circle" style="width:20px;height:20px"></div>
        <div class="skel skel-line" style="width:60%"></div>
      </div>
      <div class="card-actions">
        <div class="skel skel-btn"></div>
        <div class="skel skel-btn" style="width:76px"></div>
      </div>
    </article>`;
    inbox.innerHTML = skelCard + skelCard + skelCard;
  }
  const agents = $('agentGrid');
  if (agents && !hasLoadedOnce) {
    const skelAgent = `<div class="card" aria-hidden="true">
      <div class="card-top">
        <div class="skel-row">
          <div class="skel skel-circle" style="width:40px;height:40px"></div>
          <div class="skel skel-title" style="width:120px"></div>
        </div>
        <div class="skel skel-pill" style="width:74px"></div>
      </div>
      <div class="skel-row" style="margin-top:6px">
        <div class="skel skel-pill" style="width:56px"></div>
        <div class="skel skel-pill" style="width:82px"></div>
      </div>
      <div class="skel skel-line" style="width:100%;height:6px;margin-top:12px"></div>
      <div class="card-actions">
        <div class="skel skel-btn" style="width:68px"></div>
        <div class="skel skel-btn" style="width:86px"></div>
      </div>
    </div>`;
    agents.innerHTML = skelAgent + skelAgent + skelAgent + skelAgent;
  }
}

function setHubConnectionState(connected, errMsg) {
  const wasDisconnected = hubDisconnected;
  hubDisconnected = !connected;
  document.body.classList.toggle('hub-disconnected', hubDisconnected);
  const banner = $('hubOfflineBanner');
  if (!banner) return;
  if (connected) {
    banner.style.display = 'none';
    banner.innerHTML = '';
    if (wasDisconnected) showToast('Reconnected to Crewbell hub');
    return;
  }
  banner.className = 'reconnect-banner';
  banner.style.display = '';
  banner.innerHTML = `<div class="reconnect-left"><span class="dot-offline"></span><span>Reconnecting… ${esc(errMsg ? `(${errMsg})` : 'Connection to Crewbell hub lost.')} Actions are paused until reconnected.</span></div>
    <button class="btn" id="retryConnectBtn" type="button">Retry now</button>`;
  const retryBtn = $('retryConnectBtn');
  if (retryBtn) retryBtn.addEventListener('click', () => refreshAll(false));
}

function animateCardExit(card, onDone) {
  if (!card || !card.parentNode) {
    if (onDone) onDone();
    return;
  }
  const hadFocus = card.contains(document.activeElement);
  const nextFocusTarget = hadFocus
    ? (card.nextElementSibling?.querySelector('button,input') || card.previousElementSibling?.querySelector('button,input') || $('inboxList'))
    : null;
  const finish = () => {
    if (card.parentNode) card.remove();
    const root = $('inboxList');
    if (root && !root.querySelector('article.card')) {
      root.innerHTML = '<div class="empty">Inbox clear — nothing waiting on you.</div>';
    }
    if (nextFocusTarget && typeof nextFocusTarget.focus === 'function') {
      nextFocusTarget.focus({ preventScroll: true });
    }
    if (onDone) onDone();
  };
  if (prefersReducedMotion()) {
    finish();
    return;
  }
  card.style.maxHeight = `${card.offsetHeight}px`;
  card.style.overflow = 'hidden';
  void card.offsetHeight; // force reflow so transition starts from current height
  card.classList.add('card-exiting');
  setTimeout(finish, 210);
}

function setCardLocked(card, locked, activeBtn) {
  if (!card) return;
  card.classList.toggle('card-pending', locked);
  card.querySelectorAll('button, input, textarea').forEach((el) => {
    el.disabled = locked;
  });
  if (activeBtn) {
    if (locked) {
      if (!activeBtn.dataset.origLabel) activeBtn.dataset.origLabel = activeBtn.textContent;
      activeBtn.textContent = 'Sending…';
    } else if (activeBtn.dataset.origLabel) {
      activeBtn.textContent = activeBtn.dataset.origLabel;
      delete activeBtn.dataset.origLabel;
    }
  }
}

function showCardError(card, msg, onRetry) {
  if (!card) return;
  const prev = card.querySelector('.card-error, .card-closed-notice');
  if (prev) prev.remove();
  const box = document.createElement('div');
  box.className = 'card-error';
  box.innerHTML = `<span>${esc(msg)}</span><span class="card-error-actions"><button class="btn" type="button" data-err-retry>Retry</button><button class="btn subtle" type="button" data-err-dismiss>Dismiss</button></span>`;
  box.querySelector('[data-err-retry]').addEventListener('click', () => {
    box.remove();
    if (onRetry) onRetry();
  });
  box.querySelector('[data-err-dismiss]').addEventListener('click', () => {
    box.remove();
  });
  card.appendChild(box);
}

function formatAlreadyClosedText(resolution) {
  const r = String(resolution || '').trim();
  if (!r) return 'Already closed.';
  if (/^closed by\s+/i.test(r)) {
    return 'Already ' + r;
  }
  return `Already closed: ${r}`;
}

const closedItemResolutionCache = {}; // inbox_id -> resolution text from SSE

function showCardAlreadyClosed(card, id, resolution, typedFallback) {
  if (!card) return;
  const prev = card.querySelector('.card-error, .card-closed-notice');
  if (prev) prev.remove();
  const ta = card.querySelector('.inbox-draft');
  const draftText = String((ta && ta.value) || inboxDrafts[id] || typedFallback || '').trim();
  const agentId = (card.dataset && card.dataset.agentId) || '';
  const agentName = (card.dataset && card.dataset.agentName) || agentId;
  const cardTitle = (card.dataset && card.dataset.cardTitle) || '';
  const effectiveRes = resolution || closedItemResolutionCache[id] || '';

  const box = document.createElement('div');
  box.className = 'card-closed-notice';
  const sendAnywayBtn = (draftText && agentId && agentId !== 'user')
    ? `<button class="btn primary" type="button" data-closed-send>Send to ${esc(agentName)} anyway</button>`
    : '';
  box.innerHTML = `<span>${esc(formatAlreadyClosedText(effectiveRes))}</span><span class="card-error-actions">${sendAnywayBtn}<button class="btn" type="button" data-closed-dismiss>Dismiss</button></span>`;

  const dismissCard = () => {
    delete inboxDrafts[id];
    delete closedItemResolutionCache[id];
    lastOpenInboxItems = lastOpenInboxItems.filter((x) => x.id !== id);
    updateInboxBadge(lastOpenInboxItems.length);
    animateCardExit(card, () => refreshInboxOnly());
  };
  box.querySelector('[data-closed-dismiss]').addEventListener('click', dismissCard);

  const sendBtn = box.querySelector('[data-closed-send]');
  if (sendBtn) {
    sendBtn.addEventListener('click', async () => {
      const textNow = String((ta && ta.value) || draftText || '').trim();
      if (!textNow) { dismissCard(); return; }
      sendBtn.disabled = true;
      const msgText = cardTitle ? `Regarding "${cardTitle}" (${id}): ${textNow}` : textNow;
      try {
        await api('POST', '/v1/messages', {
          to_kind: 'agent',
          to_ref: agentId,
          text: msgText,
          wake: true,
        });
        showToast(`Sent to ${agentName}`);
        dismissCard();
      } catch (err) {
        sendBtn.disabled = false;
        showToast(`Couldn't send: ${err.message}`);
      }
    });
  }
  card.appendChild(box);
}

async function resolveInbox(id, resolution, cardEl, btnEl, itemKind, extraNote) {
  if (hubDisconnected) {
    showToast('Hub disconnected — waiting to reconnect before sending.');
    return;
  }
  if (resolvingIds.has(id)) return;
  resolvingIds.add(id);

  const card = cardEl || document.querySelector(`article.card[data-inbox-id="${CSS.escape(id)}"]`);
  const draftText = extraNote !== undefined ? String(extraNote || '').trim() : String(inboxDrafts[id] || '').trim();
  const isCustomAnswer = extraNote === '__CUSTOM__';
  const noteToSend = isCustomAnswer ? '' : draftText;
  const isDismiss = !isCustomAnswer && !noteToSend && (itemKind === 'fyi' || /^(dismiss|dismissed)$/i.test(String(resolution || '').trim()));

  setCardLocked(card, true, btnEl);

  if (isDismiss) {
    // Optimistic exit for Dismiss: close immediately and save in background; restore with Retry on error.
    dismissedPendingIds.add(id);
    const savedIndex = lastOpenInboxItems.findIndex((x) => x.id === id);
    const savedItem = savedIndex >= 0 ? lastOpenInboxItems[savedIndex] : null;
    if (savedIndex >= 0) {
      lastOpenInboxItems = lastOpenInboxItems.filter((x) => x.id !== id);
      updateInboxBadge(lastOpenInboxItems.length);
    }
    animateCardExit(card);
    try {
      await api('POST', `/v1/inbox/${encodeURIComponent(id)}/resolve`, { resolution });
      delete inboxDrafts[id];
      showToast(`Dismissed ${id}`);
      resolvingIds.delete(id);
      dismissedPendingIds.delete(id);
      refreshInboxOnly();
    } catch (e) {
      resolvingIds.delete(id);
      dismissedPendingIds.delete(id);
      if (e && e.status === 409 && e.data && e.data.already_closed) {
        delete inboxDrafts[id];
        showToast(`Already closed (${id})`);
        refreshInboxOnly();
        return;
      }
      if (savedItem) {
        const next = lastOpenInboxItems.slice();
        next.splice(Math.min(savedIndex, next.length), 0, savedItem);
        lastOpenInboxItems = next;
        renderInbox(lastOpenInboxItems, false);
        const restored = document.querySelector(`article.card[data-inbox-id="${CSS.escape(id)}"]`);
        showCardError(restored, `Couldn't dismiss: ${e.message}`, () => resolveInbox(id, resolution, restored, null, itemKind));
      }
      showToast(`Dismiss failed: ${e.message}`);
    }
    return;
  }

  // Approvals & answers (including button + typed note or custom answer): keep card locked with "Sending..." until server accepts.
  try {
    const payload = noteToSend ? { resolution, note: noteToSend, typed: true } : (isCustomAnswer ? { resolution, typed: true } : { resolution });
    const res = await api('POST', `/v1/inbox/${encodeURIComponent(id)}/resolve`, payload);
    delete inboxDrafts[id];
    lastOpenInboxItems = lastOpenInboxItems.filter((x) => x.id !== id);
    updateInboxBadge(lastOpenInboxItems.length);
    animateCardExit(card, () => {
      resolvingIds.delete(id);
      refreshInboxOnly();
    });
    if (res && res.sent_note) {
      showToast(res.sent_note);
    } else if (res && res.sent_to) {
      showToast(`Sent to ${res.sent_to}`);
    } else {
      showToast(`Resolved ${id}: ${noteToSend ? `${resolution} (+ note)` : resolution}`);
    }
  } catch (e) {
    resolvingIds.delete(id);
    setCardLocked(card, false, btnEl);
    if (e && e.status === 409 && e.data && e.data.already_closed) {
      const typedText = isCustomAnswer ? resolution : noteToSend;
      showCardAlreadyClosed(card, id, e.data.resolution || '', typedText);
      return;
    }
    showCardError(card, `Couldn't send: ${e.message}`, () => resolveInbox(id, resolution, card, btnEl, itemKind, extraNote));
    showToast(e.message);
  }
}

async function askInbox(id, text, cardEl, btnEl) {
  if (hubDisconnected) {
    showToast('Hub disconnected — waiting to reconnect before sending.');
    return;
  }
  const card = cardEl || document.querySelector(`article.card[data-inbox-id="${CSS.escape(id)}"]`);
  setCardLocked(card, true, btnEl);
  try {
    const res = await api('POST', `/v1/inbox/${encodeURIComponent(id)}/ask`, { text });
    delete inboxDrafts[id];
    const ta = card ? card.querySelector('.inbox-draft') : null;
    if (ta) { ta.value = ''; autoGrowTextarea(ta); }
    setCardLocked(card, false, btnEl);
    showToast((res && res.notice) ? res.notice : `Sent question for ${id} (item stays open)`);
    refreshInboxOnly();
  } catch (e) {
    setCardLocked(card, false, btnEl);
    showCardError(card, `Couldn't ask: ${e.message}`, () => askInbox(id, text, card, btnEl));
    showToast(e.message);
  }
}

async function refreshInboxOnly() {
  try {
    const inbox = await api('GET', '/v1/inbox?status=open');
    const filtered = (inbox.items || []).filter((it) => !dismissedPendingIds.has(it.id));
    renderInbox(filtered, true);
  } catch { /* next background poll handles reconnect banner */ }
}

// askInbox is defined alongside resolveInbox above.

function updateInboxBadge(count) {
  const n = Math.max(0, Number(count) || 0);
  $('navInboxCount').textContent = String(n);
  if (typeof navigator !== 'undefined') {
    if (n > 0 && typeof navigator.setAppBadge === 'function') {
      navigator.setAppBadge(n).catch(() => {});
    } else if (n === 0 && typeof navigator.clearAppBadge === 'function') {
      navigator.clearAppBadge().catch(() => {});
    }
  }
}

const lastRenderedInboxHTML = {}; // inbox_id -> last rendered card HTML for careful diffing

function renderInbox(items, isBackground = false) {
  const visibleItems = (items || []).filter((it) => !dismissedPendingIds.has(it.id));
  lastOpenInboxItems = visibleItems;
  lastOpenInboxCount = visibleItems.length;
  updateInboxBadge(visibleItems.length);
  if (window.CrewbellInboxHistory && window.CrewbellInboxHistory.isHistoryMode()) {
    return;
  }
  const root = $('inboxList');
  const hasAnyDraft = Object.values(inboxDrafts).some((v) => String(v || '').trim().length > 0);
  // Careful reconciliation when the owner has any draft text, focus inside the inbox,
  // an in-flight resolve, or an inline error/closed notice: remove untouched closed cards,
  // keep drafted/focused closed cards with an "Already closed" notice, redraw untouched open
  // cards whose content changed, and insert any new cards.
  if (isBackground && root && (hasAnyDraft || root.contains(document.activeElement) || resolvingIds.size > 0 || root.querySelector('.card-error, .card-closed-notice'))) {
    const openById = new Map(visibleItems.map((x) => [x.id, x]));
    const existingIds = new Set();
    root.querySelectorAll('article.card[data-inbox-id]').forEach((card) => {
      const cid = card.dataset.inboxId;
      if (!cid) return;
      existingIds.add(cid);
      if (resolvingIds.has(cid)) return;
      const ta = card.querySelector('.inbox-draft');
      const hasDraft = Boolean((ta && ta.value.trim()) || (inboxDrafts[cid] && String(inboxDrafts[cid]).trim()));
      const isFocused = Boolean((ta && document.activeElement === ta) || card.contains(document.activeElement));
      if (openById.has(cid)) {
        if (!hasDraft && !isFocused && !card.querySelector('.card-closed-notice, .card-error')) {
          const it = openById.get(cid);
          const nextHTML = renderInboxCardHTML(it);
          if (nextHTML !== lastRenderedInboxHTML[cid]) {
            const tmp = document.createElement('div');
            tmp.innerHTML = nextHTML;
            const newCard = tmp.firstElementChild;
            if (newCard) {
              card.replaceWith(newCard);
              wireInboxCardEvents(newCard);
              lastRenderedInboxHTML[cid] = nextHTML;
            }
          }
        }
        return;
      }
      if (hasDraft || isFocused) {
        if (!card.querySelector('.card-closed-notice')) {
          showCardAlreadyClosed(card, cid, closedItemResolutionCache[cid] || 'closed elsewhere');
        }
      } else {
        delete lastRenderedInboxHTML[cid];
        card.remove();
      }
    });
    // Insert any newly arrived open cards so new items appear even while a notice/draft is open.
    const emptyEl = root.querySelector('.empty');
    for (const it of visibleItems) {
      if (existingIds.has(it.id)) continue;
      if (emptyEl) emptyEl.remove();
      const nextHTML = renderInboxCardHTML(it);
      const tmp = document.createElement('div');
      tmp.innerHTML = nextHTML;
      const newCard = tmp.firstElementChild;
      if (newCard) {
        root.appendChild(newCard);
        wireInboxCardEvents(newCard);
        lastRenderedInboxHTML[it.id] = nextHTML;
      }
    }
    return;
  }
  if (!visibleItems.length) {
    for (const k of Object.keys(lastRenderedInboxHTML)) delete lastRenderedInboxHTML[k];
    root.innerHTML = '<div class="empty">Inbox clear — nothing waiting on you.</div>';
    return;
  }
  const htmls = visibleItems.map((it) => {
    const h = renderInboxCardHTML(it);
    lastRenderedInboxHTML[it.id] = h;
    return h;
  });
  root.innerHTML = htmls.join('');
  wireInboxCardEvents(root);
}

function renderInboxCardHTML(it) {
    const opts = (it.options || []).map((o) =>
      `<button class="btn primary" data-resolve="${esc(it.id)}" data-val="${esc(o)}" data-kind="${esc(it.kind)}">${esc(o)}</button>`
    ).join('');
    const isBlockedAlert = String(it.ref_id || '').startsWith('blocked:');
    const who = it.agent_name || it.agent_id;
    const fallback = isBlockedAlert
      ? `${it.agent_id ? `<button class="btn primary" type="button" data-open-blocked="${esc(it.agent_id)}" data-name="${esc(who || it.agent_id)}">Open terminal</button>` : ''}<button class="btn subtle" data-resolve="${esc(it.id)}" data-val="dismissed" data-kind="${esc(it.kind)}">Dismiss</button>`
      : (!opts
        ? `<button class="btn primary" data-resolve="${esc(it.id)}" data-val="${it.kind === 'fyi' ? 'dismissed' : 'approved'}" data-kind="${esc(it.kind)}">${it.kind === 'fyi' ? 'Dismiss' : 'Approve / Done'}</button>`
        : '');
    const whoChip = who && who !== 'user' ? `<span class="chip question">${esc(who)}</span>` : '';
    const viaChip = it.via_peerlink ? '<span class="chip neutral">via peerlink</span>' : '';
    const dupWarn = it.peerlink_active
      ? `<div class="note-banner">Warning: this schedule is still active in peerlink. Pause it in peerlink first to avoid double runs.</div>`
      : '';
    const heldNote = it.agent_held && !it.via_peerlink
      ? `<div class="note-banner">This agent is still on peerlink (held in Crewbell); Crewbell will not wake a second copy.</div>`
      : '';
    const offlinePeerlinkNote = it.peerlink_offline
      ? `<div class="note-banner">${esc(who || 'This agent')} is not currently running in peerlink.</div>`
      : '';
    const threadHTML = (it.thread && it.thread.length)
      ? `<div class="stack" style="margin-top:10px;padding-top:8px;border-top:1px solid var(--border)">${it.thread.map((m) => {
          const isUser = m.from_name === 'user' || m.from_agent_id === 'user';
          const senderName = isUser ? 'You' : (m.from_name || who || 'Agent');
          const av = avatarHTML({
            name: senderName,
            agentId: isUser ? '' : (m.from_agent_id || it.agent_id),
            avatarUrl: isUser ? '' : (m.from_agent_id === it.agent_id ? it.agent_avatar_url : ''),
            size: 'xs',
          });
          return `<div class="thread-msg">${av}<div class="thread-msg-body"><strong>${esc(senderName)}:</strong> ${richText(m.text)} ${m.ts ? timeBadgeHTML(m.ts) : ''}</div></div>`;
        }).join('')}</div>`
      : '';
    const savedDraft = inboxDrafts[it.id] || '';
    const composerHTML = `<div class="inbox-composer" data-composer="${esc(it.id)}" data-kind="${esc(it.kind)}">
        <textarea class="inbox-draft" rows="1" placeholder="Add details, ask ${esc(who || 'the agent')} a question, or write your own answer…">${esc(savedDraft)}</textarea>
        <div class="inbox-composer-actions">
          ${who && who !== 'user' ? `<button class="btn" type="button" data-ask-btn="${esc(it.id)}" title="Ask a follow-up (keeps this card open)" aria-label="Ask (keeps this card open)">Ask</button>` : ''}
          <button class="btn primary" type="button" data-custom-answer="${esc(it.id)}" data-kind="${esc(it.kind)}" title="Send as your answer (closes this card)" aria-label="Send and close (closes this card)">Send &amp; Close</button>
          <span class="inbox-composer-hint">Typing here + tapping a button above sends your note with that choice.</span>
        </div>
      </div>`;
    const cardAvatar = who && who !== 'user'
      ? avatarHTML({ name: who, agentId: it.agent_id, avatarUrl: it.agent_avatar_url, size: 'sm' })
      : '';
    const schedRefChip = (it.ref_id && /^c\d+$/i.test(it.ref_id))
      ? `<button type="button" class="sched-link" data-jump-sched="${esc(it.ref_id)}" title="Open schedule ${esc(it.ref_id)}">${esc(it.ref_id)}</button>`
      : '';
    const timeEl = timeBadgeHTML(it.created_at);
    const { title: displayTitle, body: displayBody } = dedupeTitleAndBody(it.title, it.body);
    return `<article class="card ${it.kind === 'fyi' ? 'fyi' : ''}" data-inbox-id="${esc(it.id)}" data-agent-id="${esc(it.agent_id || '')}" data-agent-name="${esc(who || '')}" data-card-title="${esc(it.title || '')}">
      <div class="card-top">
        <div class="meta">
          ${cardAvatar}
          <span class="chip ${esc(it.kind)}">${isBlockedAlert ? 'Answer in the terminal' : esc(it.kind)}</span>
          ${schedRefChip}
          ${whoChip}
          ${viaChip}
          ${displayTitle ? `<strong>${richText(displayTitle)}</strong>` : ''}
          <span class="chip neutral">${esc(it.space || 'default')}</span>
          <span class="id-tag">${esc(it.id)}</span>
        </div>
        ${timeEl}
      </div>
      ${dupWarn}
      ${heldNote}
      ${offlinePeerlinkNote}
      ${displayBody ? `<div style="white-space:pre-wrap">${richText(displayBody)}</div>` : ''}
      ${inboxImageThumbsHTML(it)}
      ${threadHTML}
      <div class="card-actions">${opts}${fallback}</div>
      ${isBlockedAlert ? '' : composerHTML}
    </article>`;
}

function wireInboxCardEvents(root) {
  root.querySelectorAll('[data-open-blocked]').forEach((b) => {
    b.addEventListener('click', () => openTerminal(b.dataset.openBlocked, b.dataset.name));
  });
  root.querySelectorAll('[data-resolve]').forEach((b) => {
    b.addEventListener('click', () => resolveInbox(b.dataset.resolve, b.dataset.val, b.closest('article.card'), b, b.dataset.kind));
  });
  root.querySelectorAll('.inbox-draft').forEach((ta) => {
    const id = ta.closest('[data-composer]')?.dataset.composer;
    autoGrowTextarea(ta);
    ta.addEventListener('input', () => {
      if (id) inboxDrafts[id] = ta.value;
      autoGrowTextarea(ta);
    });
  });
  root.querySelectorAll('[data-ask-btn]').forEach((b) => {
    b.addEventListener('click', () => {
      const id = b.dataset.askBtn;
      const card = b.closest('article.card');
      const ta = card ? card.querySelector('.inbox-draft') : null;
      const txt = ta ? ta.value.trim() : '';
      if (!txt) { showToast('Type a question first'); if (ta) ta.focus(); return; }
      askInbox(id, txt, card, b);
    });
  });
  root.querySelectorAll('[data-custom-answer]').forEach((b) => {
    b.addEventListener('click', () => {
      const id = b.dataset.customAnswer;
      const card = b.closest('article.card');
      const ta = card ? card.querySelector('.inbox-draft') : null;
      const txt = ta ? ta.value.trim() : '';
      if (!txt) { showToast('Type your answer first'); if (ta) ta.focus(); return; }
      resolveInbox(id, txt, card, b, b.dataset.kind, '__CUSTOM__');
    });
  });
}

const lastAgentLiveStates = {};
const agentPulseUntil = {};
let lastRenderedAgentsList = [];
let agentStateRefreshTimer = null;

function normalizedLiveState(a) {
  if (!a) return 'sleeping';
  const ls = String(a.live_state || '').toLowerCase();
  if (ls === 'working' || ls === 'waiting' || ls === 'idle' || ls === 'sleeping') return ls;
  if (a.status === 'online') return a.busy ? 'working' : 'idle';
  return 'sleeping';
}

function liveStateRank(st) {
  if (st === 'waiting') return 0;
  if (st === 'working') return 1;
  if (st === 'idle') return 2;
  return 3;
}

function formatDurationShort(sinceSec) {
  if (!sinceSec) return '';
  const diff = Math.max(0, Math.floor(Date.now() / 1000) - sinceSec);
  if (diff < 60) return `${Math.max(1, diff)} s`;
  const mins = Math.floor(diff / 60);
  if (mins < 60) return `${mins} min`;
  const hrs = Math.floor(mins / 60);
  if (hrs < 24) return `${hrs} h`;
  return `${Math.floor(hrs / 24)} d`;
}

function liveStateLabel(st, sinceSec) {
  if (st === 'sleeping') return 'sleeping';
  const dur = formatDurationShort(sinceSec);
  if (st === 'waiting') return dur ? `waiting ${dur}` : 'waiting for answer';
  if (st === 'working') return dur ? `working ${dur}` : 'working';
  return dur ? `idle ${dur}` : 'idle';
}

function livePillHTML(agentId, st, sinceSec) {
  const pulse = agentPulseUntil[agentId] && agentPulseUntil[agentId] > Date.now() ? ' pulse-once' : '';
  return `<span class="live-pill ${esc(st)}"><span class="live-dot ${esc(st)}${pulse}"></span>${esc(liveStateLabel(st, sinceSec))}</span>`;
}

function recordLiveStateChange(agentId, nextState) {
  const prev = lastAgentLiveStates[agentId];
  if (prev && prev !== nextState) {
    agentPulseUntil[agentId] = Date.now() + 700;
  }
  lastAgentLiveStates[agentId] = nextState;
}

let agentStateRefreshDeferred = false;
function scheduleAgentStateRefresh() {
  if (agentStateRefreshTimer) return;
  agentStateRefreshTimer = setTimeout(async () => {
    agentStateRefreshTimer = null;
    try {
      const [agents, digest] = await Promise.all([api('GET', '/v1/agents'), api('GET', '/v1/digest')]);
      const agGrid = $('agentGrid');
      const activeEl = document.activeElement;
      const controlFocused = !!(agGrid && activeEl && agGrid.contains(activeEl) && /^(INPUT|SELECT|TEXTAREA|BUTTON)$/i.test(activeEl.tagName));
      if (controlFocused) {
        if (!agentStateRefreshDeferred) {
          agentStateRefreshDeferred = true;
          activeEl.addEventListener('blur', () => {
            agentStateRefreshDeferred = false;
            scheduleAgentStateRefresh();
          }, { once: true });
        }
      } else {
        renderAgents((agents && agents.agents) || []);
      }
      renderDigest((digest && digest.spaces) || []);
    } catch { /* ignore transient error */ }
  }, 150);
}

function renderDigest(spaces) {
  $('navSpaceCount').textContent = String(spaces.length);
  const root = $('digestGrid');
  if (!spaces.length) {
    root.innerHTML = '<div class="empty">No spaces yet. Create an agent or space to see your digest.</div>';
    return;
  }
  root.innerHTML = spaces.map((sp) => {
    const liveSummary = [
      sp.working ? `<span class="live-pill working"><span class="live-dot working"></span>${sp.working} working</span>` : '',
      sp.waiting ? `<span class="live-pill waiting"><span class="live-dot waiting"></span>${sp.waiting} waiting</span>` : '',
    ].filter(Boolean).join(' ');
    const activeRows = (sp.live_agents || []).filter((a) => a.live_state !== 'sleeping').slice(0, 8);
    const liveRowsHTML = activeRows.length
      ? `<div class="digest-agents">${activeRows.map((a) => {
          recordLiveStateChange(a.id, a.live_state);
          return `<div class="digest-agent-row">
            ${livePillHTML(a.id, a.live_state, a.busy_since)}
            <strong>${esc(a.name)}</strong>
            ${a.current_activity ? `<span class="digest-act" title="${esc(a.current_activity)}">${esc(a.current_activity)}</span>` : ''}
          </div>`;
        }).join('')}</div>`
      : '';
    return `<div class="card">
    <div class="card-top">
      <strong>Space: ${esc(sp.space)}</strong>
      <div class="meta">${liveSummary}<span class="chip neutral">${sp.agents} agents</span></div>
    </div>
    <div class="kpi-row">
      <div class="kpi"><strong>${sp.open_tasks}</strong><span>Open Tasks</span></div>
      <div class="kpi"><strong>${sp.inbox_open}</strong><span>Waiting on You</span></div>
      <div class="kpi"><strong>${sp.done_tasks}</strong><span>Done Tasks</span></div>
    </div>
    ${liveRowsHTML}
  </div>`;
  }).join('');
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
  lastRenderedAgentsList = Array.isArray(agents) ? agents.slice() : [];
  const sorted = lastRenderedAgentsList.slice().sort((a, b) => {
    const ra = liveStateRank(normalizedLiveState(a));
    const rb = liveStateRank(normalizedLiveState(b));
    if (ra !== rb) return ra - rb;
    return String(a.canonical_name || '').localeCompare(String(b.canonical_name || ''));
  });
  let workingCnt = 0, waitingCnt = 0, idleCnt = 0;
  for (const a of sorted) {
    const st = normalizedLiveState(a);
    recordLiveStateChange(a.id, st);
    if (st === 'working') workingCnt++;
    else if (st === 'waiting') waitingCnt++;
    else if (st === 'idle') idleCnt++;
  }
  const navCount = $('navAgentCount');
  if (navCount) navCount.textContent = workingCnt > 0 ? `${workingCnt} working` : String(sorted.length);
  const summaryEl = $('agentsLiveSummary');
  if (summaryEl) {
    const pills = [];
    if (workingCnt > 0) pills.push(`<span class="live-pill working"><span class="live-dot working"></span>${workingCnt} working</span>`);
    if (waitingCnt > 0) pills.push(`<span class="live-pill waiting"><span class="live-dot waiting"></span>${waitingCnt} waiting</span>`);
    if (idleCnt > 0) pills.push(`<span class="live-pill idle"><span class="live-dot idle"></span>${idleCnt} idle</span>`);
    summaryEl.innerHTML = pills.join(' ');
  }

  const root = $('agentGrid');
  const styles = ['workday', 'always-on', 'wake-on-message', 'scheduled', 'one-shot'];
  if (!sorted.length) {
    root.innerHTML = '<div class="empty">No agents registered yet. Click + New Agent to declare one.</div>';
  } else {
    root.innerHTML = sorted.map((a) => {
      const online = a.status === 'online';
      const hasTerm = online || a.status === 'stuck';
      const liveSt = normalizedLiveState(a);
      const opts = styles.map((st) => `<option value="${st}" ${a.run_style === st ? 'selected' : ''}>${st}</option>`).join('');
      const cat = modelsForRuntime(a.cli_kind);
      const modelOpts = [`<option value="">(default model)</option>`]
        .concat((cat.models || []).map((m) => `<option value="${esc(m)}" ${a.model === m ? 'selected' : ''}>${esc(m)}</option>`))
        .join('');
      const effortOpts = [`<option value="">(default effort)</option>`]
        .concat((cat.efforts || []).map((ef) => `<option value="${esc(ef)}" ${a.effort === ef ? 'selected' : ''}>${esc(ef)}</option>`))
        .join('');
      const rtOpts = ['claude', 'agy', 'mcp'].map((rt) => `<option value="${rt}" ${a.cli_kind === rt ? 'selected' : ''}>${rt}</option>`).join('');
      const permMode = a.permission_mode === 'full_auto' ? 'full_auto' : 'ask';
      const permOpts = `<option value="ask" ${permMode === 'ask' ? 'selected' : ''}>Permissions: Ask (default)</option><option value="full_auto" ${permMode === 'full_auto' ? 'selected' : ''}>Permissions: Full auto</option>`;
      const fullAutoBadge = permMode === 'full_auto'
        ? '<span class="chip full-auto" title="Runs with --dangerously-skip-permissions">⚠ Full auto</span>'
        : '';
      const note = agentRestartNotes[a.id] ? `<div class="note-banner">${esc(agentRestartNotes[a.id])}</div>` : '';
      const activityLine = a.current_activity
        ? `<div class="live-activity" title="${esc(a.current_activity)}">${esc(a.current_activity)}</div>`
        : '';
      return `<div class="card ${permMode === 'full_auto' ? 'full-auto-card' : ''}">
        <div class="card-top">
          <div class="agent-head">
            ${avatarHTML({ name: a.canonical_name, agentId: a.id, avatarUrl: a.avatar_url, size: 'lg', editable: true })}
            <strong>${esc(a.canonical_name)} ${fullAutoBadge}</strong>
          </div>
          ${livePillHTML(a.id, liveSt, a.busy_since)}
        </div>
        ${activityLine}
        <div class="meta" style="margin-top:6px">
          <span class="id-tag">${esc(a.id)}</span>
          <span class="chip neutral">${esc(a.space)}</span>
          <select class="inline-select" data-cli="${esc(a.id)}" title="Runtime">${rtOpts}</select>
          <select class="inline-select" data-runstyle="${esc(a.id)}" title="Run Style">${opts}</select>
        </div>
        <div class="meta" style="margin-top:6px">
          <select class="inline-select" data-model="${esc(a.id)}" title="Default model">${modelOpts}</select>
          <select class="inline-select" data-effort="${esc(a.id)}" title="Reasoning effort">${effortOpts}</select>
          <select class="inline-select" data-perm="${esc(a.id)}" title="Permissions (owner-only)">${permOpts}</select>
        </div>
        ${note}
        ${ctxBarHTML(a.context_tokens, a.context_limit_tokens, a.context_source)}
        <div class="subtitle" style="margin-top:6px">${richText(a.summary || a.cwd || 'No summary yet')}</div>
        <div class="card-actions">
          ${hasTerm
            ? `<button class="btn primary" data-open="${esc(a.id)}" data-name="${esc(a.canonical_name)}">Open</button>
               <button class="btn" data-sleep="${esc(a.id)}">Sleep</button>`
            : `<button class="btn primary" data-start="${esc(a.id)}">Start</button>
               <button class="btn" data-fresh="${esc(a.id)}">Start Fresh</button>`}
          <button class="btn subtle" data-upload-avatar="${esc(a.id)}" data-avatar-name="${esc(a.canonical_name)}">${a.avatar_url ? 'Change photo' : 'Set photo'}</button>
          ${a.avatar_url ? `<button class="btn subtle" data-clear-avatar="${esc(a.id)}" data-avatar-name="${esc(a.canonical_name)}">Clear photo</button>` : ''}
          <button class="btn danger" data-retire="${esc(a.id)}" data-name="${esc(a.canonical_name)}">Retire</button>
        </div>
      </div>`;
    }).join('');
    root.querySelectorAll('[data-cli]').forEach((el) => el.addEventListener('change', () => updateAgentConfig(el.dataset.cli, { cli_kind: el.value, model: '', effort: '' })));
    root.querySelectorAll('[data-model]').forEach((el) => el.addEventListener('change', () => updateAgentConfig(el.dataset.model, { model: el.value })));
    root.querySelectorAll('[data-effort]').forEach((el) => el.addEventListener('change', () => updateAgentConfig(el.dataset.effort, { effort: el.value })));
    root.querySelectorAll('[data-perm]').forEach((el) => el.addEventListener('change', () => updateAgentConfig(el.dataset.perm, { permission_mode: el.value })));
    root.querySelectorAll('[data-runstyle]').forEach((el) => el.addEventListener('change', () => updateRunStyle(el.dataset.runstyle, el.value)));
    root.querySelectorAll('[data-start]').forEach((b) => b.addEventListener('click', () => startAgent(b.dataset.start, false)));
    root.querySelectorAll('[data-fresh]').forEach((b) => b.addEventListener('click', () => startAgent(b.dataset.fresh, true)));
    root.querySelectorAll('[data-open]').forEach((b) => b.addEventListener('click', () => openTerminal(b.dataset.open, b.dataset.name)));
    root.querySelectorAll('[data-sleep]').forEach((b) => b.addEventListener('click', () => sleepAgent(b.dataset.sleep)));
    root.querySelectorAll('[data-retire]').forEach((b) => b.addEventListener('click', () => retireAgent(b.dataset.retire, b.dataset.name)));
    root.querySelectorAll('[data-upload-avatar]').forEach((b) => b.addEventListener('click', () => triggerAvatarUpload(b.dataset.uploadAvatar, b.dataset.avatarName)));
    root.querySelectorAll('[data-clear-avatar]').forEach((b) => b.addEventListener('click', () => deleteAgentAvatar(b.dataset.clearAvatar, b.dataset.avatarName)));
  }

  // Also update Terminal Side Panel agent list (working/waiting first, with dot + elapsed + activity)
  const tList = $('termAgentList');
  if (!sorted.length) {
    tList.innerHTML = '<div class="subtitle">No agents yet.</div>';
  } else {
    tList.innerHTML = sorted.map((a) => {
      const online = a.status === 'online';
      const liveSt = normalizedLiveState(a);
      return `<div class="term-agent-row">
        <div style="min-width:0;flex:1">
          <div class="agent-head" style="gap:7px">
            ${avatarHTML({ name: a.canonical_name, agentId: a.id, avatarUrl: a.avatar_url, size: 'xs' })}
            <strong>${esc(a.canonical_name)}</strong>
            ${livePillHTML(a.id, liveSt, a.busy_since)}
          </div>
          ${a.current_activity ? `<div class="term-agent-sub" title="${esc(a.current_activity)}">${esc(a.current_activity)}</div>` : ''}
        </div>
        <div style="display:flex;gap:5px;flex-shrink:0">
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

function richText(s) {
  if (window.CrewbellLinks && typeof window.CrewbellLinks.render === 'function') {
    return window.CrewbellLinks.render(s, { linkifyIds: linkifyScheduleIds });
  }
  return linkifyScheduleIds(esc(s));
}

function renderTasks(tasks) {
  $('navTaskCount').textContent = String(tasks.length);
  const root = $('taskList');
  if (!tasks.length) {
    root.innerHTML = '<div class="empty">No tasks tracked yet.</div>';
    return;
  }
  root.innerHTML = tasks.map((t) => `<div class="card" data-task-id="${esc(t.id)}">
    <div class="card-top">
      <div class="meta"><span class="id-tag">${esc(t.id)}</span><strong>${richText(t.title)}</strong></div>
      <span class="chip neutral">${esc(t.status)}</span>
    </div>
    <div class="subtitle">Space: ${esc(t.space)} · Owner: ${esc(t.owner_agent_id || 'unassigned')}</div>
  </div>`).join('');
}

function schedulePlainTitle(sc) {
  const nm = String(sc.name || '').trim();
  if (nm && nm.toLowerCase() !== String(sc.id || '').toLowerCase()) return nm;
  const pr = String(sc.prompt || '').trim();
  if (pr) {
    const first = pr.split(/\r?\n/)[0].trim();
    return first.length > 72 ? first.slice(0, 71) + '…' : first;
  }
  if (sc.prompt_file) {
    const parts = String(sc.prompt_file).split(/[\\/]/);
    return parts[parts.length - 1] || sc.id;
  }
  return sc.cron_expr ? `Cron (${sc.cron_expr})` : (sc.id || 'Schedule');
}

function scheduleStateBadge(state) {
  switch (state) {
    case 'on': return '<span class="chip online">on</span>';
    case 'waiting_approval': return '<span class="chip warn">waiting for approval</span>';
    case 'done': return '<span class="chip neutral">done</span>';
    case 'cancelled': return '<span class="chip neutral">cancelled</span>';
    default: return '<span class="chip sleeping">paused</span>';
  }
}

function fmtLocalScheduleTime(unix) {
  if (!unix) return '—';
  try {
    return new Date(Number(unix) * 1000).toLocaleString([], {
      weekday: 'short', month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit',
    });
  } catch {
    return String(unix);
  }
}

function linkifyScheduleIds(escapedHtml) {
  if (!escapedHtml) return '';
  return String(escapedHtml).replace(/\b(c\d+)\b/g, (m, id) => {
    const key = id.toLowerCase();
    if (!allSchedulesById[key]) return m;
    return `<button type="button" class="sched-link" data-jump-sched="${esc(allSchedulesById[key].id)}" title="Open schedule ${esc(allSchedulesById[key].id)}">${esc(id)}</button>`;
  });
}

function openScheduleById(id) {
  if (!id) return;
  const sc = allSchedulesById[String(id).toLowerCase()];
  selectedScheduleId = sc ? sc.id : id;
  // Ensure the schedule isn't hidden by the state filter
  const flt = $('schedStateFilter');
  if (flt && sc && (sc.state === 'done' || sc.state === 'cancelled') && flt.value === 'active_paused') {
    flt.value = 'all';
  }
  const navBtn = document.querySelector('.nav-btn[data-view="schedules"]');
  if (navBtn) navBtn.click();
  renderSchedules(allSchedules);
  const row = document.querySelector(`[data-sched-id="${CSS.escape(selectedScheduleId)}"]`);
  if (row) row.scrollIntoView({ block: 'nearest' });
}

function renderScheduleDetail(sc) {
  const box = $('scheduleDetail');
  if (!box) return;
  if (!sc) {
    box.innerHTML = '<div class="subtitle">Select a schedule to inspect its ID, next run, prompt, gate command, and controls.</div>';
    return;
  }
  const who = sc.target_name || sc.target_agent_id || 'Unassigned';
  const nextLocal = sc.next_run_unix ? fmtLocalScheduleTime(sc.next_run_unix) : (sc.state === 'done' || sc.state === 'cancelled' ? 'Finished' : '—');
  const spec = sc.kind === 'at' ? `One-off at ${fmtLocalScheduleTime(sc.at_unix)}` : `Cron: ${sc.cron_expr || '—'}`;
  const plWarn = sc.peerlink_active
    ? '<div class="note-banner">Still active in peerlink (~/.peerlink/schedules.json). Cancel/disable it in peerlink before enabling in Crewbell.</div>'
    : '';
  const actions = [];
  if (sc.state === 'waiting_approval') {
    actions.push(`<button class="btn primary" data-sched-approve="${esc(sc.id)}" data-enable="0">Approve (keep paused)</button>`);
    actions.push(`<button class="btn" data-sched-approve="${esc(sc.id)}" data-enable="1">Approve &amp; Turn On</button>`);
  } else if (sc.state === 'paused') {
    actions.push(`<button class="btn primary" data-sched-toggle="${esc(sc.id)}" data-enable="1">Turn On</button>`);
  } else if (sc.state === 'on') {
    actions.push(`<button class="btn" data-sched-toggle="${esc(sc.id)}" data-enable="0">Pause</button>`);
  }
  box.innerHTML = `
    <div class="card-top">
      <div class="meta">
        <button type="button" class="sched-id-btn" data-copy-sched="${esc(sc.id)}" title="Click to copy schedule ID ${esc(sc.id)}">${esc(sc.id)} ⧉</button>
        ${scheduleStateBadge(sc.state)}
      </div>
      <span class="chip neutral">${esc(sc.space || 'default')}</span>
    </div>
    <div><strong>${esc(schedulePlainTitle(sc))}</strong></div>
    <div class="agent-head" style="gap:8px">
      ${avatarHTML({ name: who, agentId: sc.target_agent_id, size: 'xs' })}
      <span>${esc(who)}</span>
      <span class="id-tag">${esc(sc.target_agent_id || '')}</span>
    </div>
    <div class="subtitle"><strong>Next run (local):</strong> ${esc(nextLocal)}</div>
    <div class="subtitle"><strong>Schedule:</strong> ${esc(spec)}</div>
    <div class="subtitle"><strong>Catch-up limit:</strong> ${sc.max_late_minutes > 0 ? `${sc.max_late_minutes} min` : '60 min (default)'}</div>
    ${sc.cwd ? `<div class="subtitle"><strong>Folder:</strong> <code>${esc(sc.cwd)}</code></div>` : ''}
    ${plWarn}
    ${sc.prompt ? `<div class="subtitle"><strong>Prompt:</strong></div><pre class="wf-pre">${richText(sc.prompt)}</pre>` : ''}
    ${sc.prompt_file ? `<div class="subtitle"><strong>Prompt file:</strong> <code>${esc(sc.prompt_file)}</code></div>` : ''}
    ${sc.gate_cmd ? `<div class="subtitle"><strong>Gate command:</strong></div><pre class="wf-pre">${esc(sc.gate_cmd)}</pre>` : ''}
    ${sc.last_run_at || sc.last_status ? `<div class="subtitle">Last run: ${esc(sc.last_status || '—')} ${sc.last_run_at ? `(${fmtLocalScheduleTime(sc.last_run_at)})` : ''} ${sc.last_note ? `· ${richText(sc.last_note)}` : ''}</div>` : ''}
    ${actions.length ? `<div class="card-actions">${actions.join('')}</div>` : ''}
  `;
  box.querySelectorAll('[data-sched-toggle]').forEach((b) => {
    b.addEventListener('click', async () => {
      try {
        await api('PATCH', `/v1/schedules/${encodeURIComponent(b.dataset.schedToggle)}`, { enabled: b.dataset.enable === '1' });
        showToast(`${b.dataset.enable === '1' ? 'Enabled' : 'Paused'} ${b.dataset.schedToggle}`);
        refreshAll(false);
      } catch (e) { showToast(e.message); }
    });
  });
  box.querySelectorAll('[data-sched-approve]').forEach((b) => {
    b.addEventListener('click', async () => {
      try {
        await api('POST', `/v1/schedules/${encodeURIComponent(b.dataset.schedApprove)}/approve`, { enable: b.dataset.enable === '1' });
        showToast(`Approved ${b.dataset.schedApprove}`);
        refreshAll(false);
      } catch (e) { showToast(e.message); }
    });
  });
}

function renderSchedules(schedules) {
  allSchedules = schedules || [];
  allSchedulesById = {};
  for (const sc of allSchedules) {
    if (sc && sc.id) allSchedulesById[String(sc.id).toLowerCase()] = sc;
  }
  const activeCount = allSchedules.filter((s) => s.state !== 'done' && s.state !== 'cancelled').length;
  const cntEl = $('navScheduleCount');
  if (cntEl) cntEl.textContent = String(activeCount);

  const root = $('scheduleList');
  if (!root) return;
  const q = String($('schedSearchInput')?.value || '').trim().toLowerCase();
  const flt = $('schedStateFilter')?.value || 'active_paused';

  const filtered = allSchedules.filter((sc) => {
    if (flt === 'active_paused' && (sc.state === 'done' || sc.state === 'cancelled')) return false;
    if (flt === 'on' && sc.state !== 'on') return false;
    if (flt === 'paused' && sc.state !== 'paused') return false;
    if (flt === 'waiting_approval' && sc.state !== 'waiting_approval') return false;
    if (flt === 'done' && sc.state !== 'done' && sc.state !== 'cancelled') return false;
    if (q) {
      const hay = `${sc.id} ${schedulePlainTitle(sc)} ${sc.target_name || ''} ${sc.target_agent_id || ''} ${sc.prompt || ''} ${sc.gate_cmd || ''} ${sc.state || ''}`.toLowerCase();
      if (!hay.includes(q)) return false;
    }
    return true;
  });

  if (!filtered.length) {
    root.innerHTML = `<div class="empty">${q ? `No schedules matching "${esc(q)}".` : 'No schedules in this view.'}</div>`;
    renderScheduleDetail(selectedScheduleId ? allSchedulesById[String(selectedScheduleId).toLowerCase()] : null);
    return;
  }
  if (!selectedScheduleId || !allSchedulesById[String(selectedScheduleId).toLowerCase()]) {
    selectedScheduleId = filtered[0].id;
  }

  root.innerHTML = filtered.map((sc) => {
    const who = sc.target_name || sc.target_agent_id || 'Unassigned';
    const nextLocal = sc.next_run_unix ? fmtLocalScheduleTime(sc.next_run_unix) : (sc.state === 'done' || sc.state === 'cancelled' ? 'Finished' : '—');
    return `<div class="card sched-row ${selectedScheduleId === sc.id ? 'selected' : ''}" data-sched-id="${esc(sc.id)}">
      <div class="card-top" style="margin-bottom:4px">
        <div class="meta">
          <button type="button" class="sched-id-btn" data-copy-sched="${esc(sc.id)}" title="Copy ${esc(sc.id)}">${esc(sc.id)} ⧉</button>
          <strong>${esc(schedulePlainTitle(sc))}</strong>
        </div>
        ${scheduleStateBadge(sc.state)}
      </div>
      <div class="meta" style="justify-content:space-between">
        <span class="agent-head" style="gap:6px">${avatarHTML({ name: who, agentId: sc.target_agent_id, size: 'xs' })}<span>${esc(who)}</span></span>
        <span class="subtitle" style="margin:0;font-size:12px">Next: <strong>${esc(nextLocal)}</strong></span>
      </div>
    </div>`;
  }).join('');

  root.querySelectorAll('[data-sched-id]').forEach((el) => {
    el.addEventListener('click', () => {
      selectedScheduleId = el.dataset.schedId;
      renderSchedules(allSchedules);
    });
  });
  renderScheduleDetail(allSchedulesById[String(selectedScheduleId).toLowerCase()] || filtered[0]);
}

function drawWorkflowEdges() {
  const svg = $('wfEdgesSvg');
  const canvas = $('wfCanvas');
  if (!svg || !canvas) return;
  const wf = allWorkflows.find((w) => w.id === selectedWorkflowId);
  if (!wf) { svg.innerHTML = ''; return; }
  const cRect = canvas.getBoundingClientRect();
  svg.setAttribute('width', String(canvas.scrollWidth));
  svg.setAttribute('height', String(canvas.scrollHeight));
  const paths = [];
  for (const n of wf.nodes || []) {
    const toEl = canvas.querySelector(`[data-nodeid="${CSS.escape(n.id)}"]`);
    if (!toEl) continue;
    const tr = toEl.getBoundingClientRect();
    const x2 = tr.left - cRect.left + canvas.scrollLeft;
    const y2 = tr.top - cRect.top + tr.height / 2 + canvas.scrollTop;
    for (const dep of n.needs || []) {
      const fromEl = canvas.querySelector(`[data-nodeid="${CSS.escape(dep)}"]`);
      if (!fromEl) continue;
      const fr = fromEl.getBoundingClientRect();
      const x1 = fr.right - cRect.left + canvas.scrollLeft;
      const y1 = fr.top - cRect.top + fr.height / 2 + canvas.scrollTop;
      const mx = (x1 + x2) / 2;
      paths.push(`<path d="M${x1},${y1} C${mx},${y1} ${mx},${y2} ${x2},${y2}" fill="none" stroke="var(--border-strong)" stroke-width="2" />`);
    }
  }
  svg.innerHTML = paths.join('');
}

async function renderNodeInspector(wf, run) {
  const box = $('wfInspector');
  const node = (wf.nodes || []).find((n) => n.id === selectedNodeId);
  if (!node) {
    box.innerHTML = '<div class="subtitle">Click any workflow node to edit its prompt/model or inspect what Crewbell sent.</div>';
    return;
  }
  const st = run && run.node_states ? run.node_states[node.id] : null;
  const allModels = [...new Set(Object.values(runtimeModels).flatMap((c) => c.models || []))];
  const allEfforts = [...new Set(Object.values(runtimeModels).flatMap((c) => c.efforts || []))];
  const mOpts = [`<option value="">(agent default)</option>`].concat(allModels.map((m) => `<option value="${esc(m)}" ${node.model === m ? 'selected' : ''}>${esc(m)}</option>`)).join('');
  const eOpts = [`<option value="">(agent default)</option>`].concat(allEfforts.map((ef) => `<option value="${esc(ef)}" ${node.effort === ef ? 'selected' : ''}>${esc(ef)}</option>`)).join('');

  box.innerHTML = `
    <div class="card-top">
      <strong>${esc(node.name)} <span class="id-tag">${esc(node.id)}</span></strong>
      <div class="seg-toggle">
        <button class="btn ${inspectorTab === 'edit' ? 'primary' : ''}" id="tabEditBtn">Edit</button>
        <button class="btn ${inspectorTab === 'inspect' ? 'primary' : ''}" id="tabInspectBtn">Transparency</button>
      </div>
    </div>
    <div id="wfInspBody"></div>`;
  $('tabEditBtn').addEventListener('click', () => { inspectorTab = 'edit'; renderNodeInspector(wf, run); });
  $('tabInspectBtn').addEventListener('click', () => { inspectorTab = 'inspect'; renderNodeInspector(wf, run); });

  const body = $('wfInspBody');
  if (inspectorTab === 'edit') {
    body.innerHTML = `
      <div class="stack">
        <label class="wf-field">Agent or Role
          <input id="edNodeAgent" value="${esc(node.agent || node.role || '')}" placeholder="agent name/id">
        </label>
        <div class="meta">
          <label class="wf-field" style="flex:1">Model override
            <select id="edNodeModel">${mOpts}</select>
          </label>
          <label class="wf-field" style="flex:1">Effort override
            <select id="edNodeEffort">${eOpts}</select>
          </label>
        </div>
        <div class="meta">
          <label class="wf-field" style="flex:1">Join
            <select id="edNodeJoin"><option value="all" ${node.join !== 'any' ? 'selected' : ''}>all</option><option value="any" ${node.join === 'any' ? 'selected' : ''}>any</option></select>
          </label>
          <label class="wf-field" style="flex:1">When condition
            <input id="edNodeWhen" value="${esc(node.when || '')}" placeholder="approve.decision == 'Ship'">
          </label>
        </div>
        <label class="wf-field">Prompt
          <textarea id="edNodePrompt">${esc(node.prompt || '')}</textarea>
        </label>
        <label class="meta"><input type="checkbox" id="edNodeSideFx" ${node.side_effects ? 'checked' : ''}> Side effects (never auto-retry)</label>
        <button class="btn primary" id="saveNodeBtn">Save &amp; Record Revision</button>
      </div>`;
    $('saveNodeBtn').addEventListener('click', async () => {
      const updated = JSON.parse(JSON.stringify(wf));
      const target = updated.nodes.find((x) => x.id === node.id);
      if (target) {
        const ref = $('edNodeAgent').value.trim();
        if (target.role && !target.agent) target.role = ref; else target.agent = ref;
        target.model = $('edNodeModel').value;
        target.effort = $('edNodeEffort').value;
        target.join = $('edNodeJoin').value;
        target.when = $('edNodeWhen').value.trim();
        target.prompt = $('edNodePrompt').value;
        target.side_effects = $('edNodeSideFx').checked;
      }
      try {
        await api('PUT', `/v1/workflows/${encodeURIComponent(wf.id)}`, updated);
        showToast(`Saved ${wf.id} (new revision recorded)`);
        refreshAll();
      } catch (e) { showToast(e.message); }
    });
    return;
  }

  if (!run || !st) {
    body.innerHTML = '<div class="subtitle">Run this workflow to inspect exact prompts, context packs, and outputs for this step.</div>';
    return;
  }
  body.innerHTML = '<div class="subtitle">Loading transparency view…</div>';
  try {
    const info = await api('GET', `/v1/workflow-runs/${encodeURIComponent(run.id)}/nodes/${encodeURIComponent(node.id)}/inspect`);
    const sent = info.sent_by_crewbell || {};
    const out = info.also_loaded_outside_crewbell || {};
    body.innerHTML = `
      <div class="stack">
        <div><strong>1. Sent by Crewbell (exact)</strong></div>
        <div class="meta">
          <span class="chip neutral">Model: ${esc(sent.model || 'default')}${sent.model_override ? ' (step override)' : ''}</span>
          <span class="chip neutral">Effort: ${esc(sent.effort || 'default')}</span>
          <span class="chip neutral">Context: ${fmtTok(sent.context_tokens)} (${esc(sent.context_source || 'unknown')})</span>
        </div>
        <div class="subtitle">Rendered Prompt:</div>
        <pre class="wf-pre">${esc(sent.rendered_prompt || '(none)')}</pre>
        <div class="subtitle">Start Context Pack (Role + Standing Rules):</div>
        <pre class="wf-pre">${esc(sent.context_pack || '(none)')}</pre>
        <div class="subtitle">Outputs / Decision:</div>
        <pre class="wf-pre">${esc(JSON.stringify(sent.outputs || (sent.decision ? { decision: sent.decision } : {}), null, 2))}</pre>
        <div><strong>2. Also loaded (outside Crewbell)</strong></div>
        <div class="subtitle">${esc(out.note || '')}</div>
        <div class="meta">
          <span class="chip neutral">Runtime: ${esc(out.cli_kind || 'n/a')}</span>
          <span class="chip neutral">Resumed: ${out.resumed_conversation ? 'yes' : 'no'}</span>
        </div>
        <div class="subtitle">Workspace files: ${(out.workspace_rule_files || []).length ? esc(out.workspace_rule_files.join(', ')) : 'none detected'}</div>
      </div>`;
  } catch (e) {
    body.innerHTML = `<div class="subtitle">${esc(e.message)}</div>`;
  }
}

function renderWorkflows(wfs, runs, isBackground = false) {
  allWorkflows = wfs || [];
  allWorkflowRuns = runs || [];
  $('navPipeCount').textContent = String(allWorkflows.length);
  const sel = $('wfSelect');
  const runSel = $('wfRunSelect');
  if (!allWorkflows.length) {
    sel.innerHTML = '<option value="">No workflows yet</option>';
    runSel.innerHTML = '<option value="">No runs</option>';
    $('wfColumns').innerHTML = '<div class="empty">No workflows yet. Click + New Workflow to create a DAG with parallel branches &amp; approval gates.</div>';
    $('wfEdgesSvg').innerHTML = '';
    $('approveWorkflowBtn').style.display = 'none';
    return;
  }
  if (!selectedWorkflowId || !allWorkflows.some((w) => w.id === selectedWorkflowId)) {
    selectedWorkflowId = allWorkflows[0].id;
  }
  sel.innerHTML = allWorkflows.map((w) => `<option value="${esc(w.id)}" ${w.id === selectedWorkflowId ? 'selected' : ''}>${esc(w.name)} (v${w.version})${w.pending_approval ? ' [Pending Approval]' : ''}</option>`).join('');

  const wf = allWorkflows.find((w) => w.id === selectedWorkflowId);
  const wfRuns = allWorkflowRuns.filter((r) => r.workflow_id === wf.id);
  if (!selectedRunId || !wfRuns.some((r) => r.id === selectedRunId)) {
    selectedRunId = wfRuns.length ? wfRuns[0].id : null;
  }
  runSel.innerHTML = [`<option value="">Template view</option>`]
    .concat(wfRuns.map((r) => `<option value="${esc(r.id)}" ${r.id === selectedRunId ? 'selected' : ''}>Run ${esc(r.id)} (${esc(r.status)})</option>`))
    .join('');
  const run = wfRuns.find((r) => r.id === selectedRunId) || null;
  $('approveWorkflowBtn').style.display = wf.pending_approval ? '' : 'none';
  $('wfFileMeta').textContent = `${wf.kind || 'known'} · ${wf.run_concurrency || 'serial'}`;

  const nodeMap = Object.fromEntries((wf.nodes || []).map((n) => [n.id, n]));
  const layers = wf.layers && wf.layers.length ? wf.layers : [(wf.nodes || []).map((n) => n.id)];
  $('wfColumns').innerHTML = layers.map((col) => `<div class="wf-col">${col.map((nid) => {
    const n = nodeMap[nid];
    if (!n) return '';
    const st = run && run.node_states ? run.node_states[nid] : null;
    const statusChip = st ? `<span class="chip ${st.status === 'done' ? 'online' : st.status === 'failed' ? 'failed' : st.status === 'waiting_human' ? 'warn' : 'neutral'}">${esc(st.status)}</span>` : '';
    const modelChip = (n.model || n.effort) ? `<span class="chip proposal">${esc(n.model || 'default')}${n.effort ? ' · ' + esc(n.effort) : ''}</span>` : '';
    const fxChip = n.side_effects ? '<span class="chip fresh">side effects</span>' : '';
    return `<div class="wf-node ${esc(n.type || 'agent')} ${selectedNodeId === nid ? 'selected' : ''}" data-nodeid="${esc(nid)}">
      <div class="wf-node-title">${esc(n.name)}</div>
      <div class="meta">
        <span class="chip neutral">${esc(n.type || 'agent')}</span>
        ${n.agent || n.role ? `<span class="id-tag">${esc(n.agent || ('role:' + n.role))}</span>` : ''}
        ${statusChip}${modelChip}${fxChip}
      </div>
    </div>`;
  }).join('')}</div>`).join('');

  $('wfColumns').querySelectorAll('[data-nodeid]').forEach((el) => {
    el.addEventListener('click', () => {
      selectedNodeId = el.dataset.nodeid;
      renderWorkflows(allWorkflows, allWorkflowRuns);
    });
  });
  requestAnimationFrame(drawWorkflowEdges);
  const insp = $('wfInspector');
  const editingNow = isBackground && inspectorTab === 'edit' && insp && insp.contains(document.activeElement);
  if (!editingNow) renderNodeInspector(wf, run);
}

function renderOrgChart(spaces) {
  const root = $('orgChartGrid');
  if (!spaces || !spaces.length) {
    root.innerHTML = '<div class="empty">No spaces or agents yet.</div>';
    return;
  }
  const renderCard = (a, isLead) => `<div class="card ${isLead ? 'org-lead' : ''}">
    <div class="card-top">
      <div class="agent-head">
        ${avatarHTML({ name: a.canonical_name, agentId: a.id, avatarUrl: a.avatar_url, size: 'md' })}
        <strong>${esc(a.canonical_name)}${isLead ? ' (Lead)' : ''}</strong>
      </div>
      <span class="chip ${a.status === 'online' ? 'online' : 'sleeping'}">${esc(a.status)}</span>
    </div>
    <div class="meta">
      <span class="chip neutral">${esc(a.cli_kind)}</span>
      ${a.model ? `<span class="chip proposal">${esc(a.model)}${a.effort ? ' · ' + esc(a.effort) : ''}</span>` : ''}
      ${a.role ? `<span class="id-tag">${esc(a.role)}</span>` : ''}
    </div>
    <div class="meta" style="margin-top:8px">
      ${(a.workflow_steps || []).length
        ? a.workflow_steps.map((s) => `<button class="btn subtle" data-jumpwf="${esc(s.workflow_id)}" data-jumpnode="${esc(s.node_id)}">${esc(s.workflow_name)}: ${esc(s.node_name)}</button>`).join('')
        : '<span class="subtitle">No workflow steps assigned</span>'}
    </div>
  </div>`;
  root.innerHTML = spaces.map((sp) => `<div class="card">
    <div class="card-top"><strong>Space: ${esc(sp.space)}</strong><span class="chip neutral">${(sp.members || []).length + (sp.lead ? 1 : 0)} agents</span></div>
    ${sp.lead ? renderCard(sp.lead, true) : ''}
    <div class="org-members">${(sp.members || []).map((m) => renderCard(m, false)).join('')}</div>
  </div>`).join('');
  root.querySelectorAll('[data-jumpwf]').forEach((b) => {
    b.addEventListener('click', () => {
      selectedWorkflowId = b.dataset.jumpwf;
      selectedNodeId = b.dataset.jumpnode;
      $('wfModeHowBtn').click();
      renderWorkflows(allWorkflows, allWorkflowRuns);
    });
  });
}

function renderCost(cost) {
  $('navCostRam').textContent = `${cost.total_ram_mb || 0} MB`;
  $('costKpis').innerHTML = `
    <div class="kpi"><strong>${cost.total_ram_mb || 0} MB</strong><span>Live RAM (${cost.live_agents || 0}/${cost.max_live_agents || 12} live)</span></div>
    <div class="kpi"><strong>~${cost.estimated_saved_ram_mb || 0} MB</strong><span>Est. RAM Saved (${cost.sleeping_agents || 0} sleeping)</span></div>
    <div class="kpi"><strong>${fmtTok(cost.total_context_tokens || 0)}</strong><span>Active Context Tokens</span></div>
    <div class="kpi"><strong>${esc(cost.day_end_cutoff || '03:30')}</strong><span>Workday Cutoff</span></div>
  `;
  const byModel = cost.by_model || [];
  $('costByModel').innerHTML = byModel.length
    ? `<strong style="display:block;margin-bottom:8px">Cost &amp; Usage by Model / Effort</strong>
      <table class="cost-table">
        <thead><tr><th>Model</th><th>Effort</th><th>Agents (Live)</th><th>Context Tokens</th><th>Tokens (In / Out)</th></tr></thead>
        <tbody>${byModel.map((m) => `<tr>
          <td><strong>${esc(m.model)}</strong></td>
          <td><span class="chip neutral">${esc(m.effort)}</span></td>
          <td>${m.agents} (${m.live_agents} live)</td>
          <td>${fmtTok(m.context_tokens)}</td>
          <td>${fmtTok(m.total_tokens_in)} / ${fmtTok(m.total_tokens_out)}</td>
        </tr>`).join('')}</tbody>
      </table>`
    : '<div class="subtitle">No model usage data yet.</div>';

  const rows = cost.agents || [];
  if (!rows.length) {
    $('costTable').innerHTML = '<div class="empty">No agents yet.</div>';
    return;
  }
  $('costTable').innerHTML = `<table class="cost-table">
    <thead><tr><th>Agent</th><th>Model / Effort</th><th>Style</th><th>Status</th><th>RAM</th><th>Context</th><th>Next Start</th><th>Tokens (In / Out)</th></tr></thead>
    <tbody>${rows.map((a) => `<tr>
      <td><div class="agent-head" style="gap:8px">${avatarHTML({ name: a.canonical_name, agentId: a.agent_id, size: 'xs' })}<strong>${esc(a.canonical_name)}</strong> <span class="id-tag">${esc(a.agent_id)}</span></div></td>
      <td>${esc(a.model || (a.cli_kind + ' default'))}${a.effort ? ` <span class="chip neutral">${esc(a.effort)}</span>` : ''}</td>
      <td>${esc(a.run_style)}</td>
      <td><span class="chip ${a.status === 'online' ? 'online' : 'sleeping'}">${esc(a.status)}</span></td>
      <td>${a.ram_mb ? `${a.ram_mb} MB` : '0 MB'}</td>
      <td>${fmtTok(a.context_tokens)}${a.context_source === 'estimated' ? ' est.' : ''} / ${fmtTok(a.context_limit_tokens)}</td>
      <td><span class="chip ${a.recommended_mode === 'resume' ? 'resume' : 'fresh'}">${esc(a.recommended_mode)}</span></td>
      <td>${fmtTok(a.total_tokens_in)} / ${fmtTok(a.total_tokens_out)}</td>
    </tr>`).join('')}</tbody>
  </table>`;
}

function renderSetup(rules, settings, isBackground = false) {
  const setupEl = $('setupBody');
  if (isBackground && setupEl && setupEl.contains(document.activeElement)) return;
  setupEl.innerHTML = `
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
    <div class="card">
      <div class="card-top">
        <strong>Standing Rules (${rules.length})</strong>
        <button class="btn" id="openRulesFromSetupBtn">Manage Rules →</button>
      </div>
      <div class="subtitle">Edit, pause, filter, add, or remove standing rules on the Rules screen.</div>
    </div>
  `;
  const openRulesBtn = $('openRulesFromSetupBtn');
  if (openRulesBtn) {
    openRulesBtn.addEventListener('click', () => {
      const nav = document.querySelector('.nav-btn[data-view="rules"]');
      if (nav) nav.click();
    });
  }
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

async function refreshAll(isBackground = false) {
  if (!hasLoadedOnce) renderInitialSkeletons();
  try {
    // Fast core endpoints first — never block Inbox/Agents on /v1/cost!
    const [status, inbox, digest, agents, tasks, schedulesResp, rules, wfs, wfRuns, org, settings, devices] = await Promise.all([
      api('GET', '/v1/status'),
      api('GET', '/v1/inbox?status=open'),
      api('GET', '/v1/digest'),
      api('GET', '/v1/agents'),
      api('GET', '/v1/tasks'),
      api('GET', '/v1/schedules'),
      api('GET', '/v1/rules'),
      api('GET', '/v1/workflows'),
      api('GET', '/v1/workflow-runs'),
      api('GET', '/v1/org'),
      api('GET', '/v1/settings'),
      api('GET', '/v1/devices'),
    ]);
    hasLoadedOnce = true;
    setHubConnectionState(true);
    runtimeModels = (settings && settings.runtime_models) || {};
    updateAgentAvatarIndex(agents.agents || []);
    renderSchedules((schedulesResp && schedulesResp.schedules) || []);
    $('hubStatus').textContent = `Hub v${status.version} · Live`;
    $('hubMeta').textContent = `${status.agents} agents · ${status.inbox_open} in Inbox`;
    renderInbox(inbox.items || [], isBackground);
    if (window.CrewbellInboxHistory) {
      window.CrewbellInboxHistory.init(agents.agents || [], digest.spaces || [], inbox.items || [], isBackground);
    }
    renderDigest(digest.spaces || []);
    renderAgents(agents.agents || []);
    renderTasks(tasks.tasks || []);
    renderWorkflows(wfs.workflows || [], wfRuns.runs || [], isBackground);
    renderOrgChart((org && org.spaces) || []);
    if (window.CrewbellDevices) window.CrewbellDevices.renderDevices(devices || {}, settings || {}, isBackground);
    if (window.CrewbellRules) window.CrewbellRules.update(rules.rules || [], digest.spaces || [], agents.agents || [], isBackground, rules.removed_count);
    renderSetup(rules.rules || [], settings || {}, isBackground);
    // Load Cost & RAM asynchronously so it never blocks Inbox or Agents rendering.
    api('GET', '/v1/cost').then((cost) => renderCost(cost || {})).catch(() => {});
  } catch (e) {
    const msg = String((e && e.message) || e || '');
    if (msg.toLowerCase().includes('owner authentication required')) {
      $('hubStatus').textContent = 'Sign in required';
      $('hubMeta').textContent = 'Run crewbell web';
      if (!isBackground) {
        $('inboxList').innerHTML = `<div class="card"><strong>Owner sign-in required</strong><div class="subtitle" style="margin-top:6px">Opening the hub port directly does not sign you in. Run <code>crewbell web --home ~/.crewbell --port 7901</code> (or click the Crewbell dashboard tile) to open an authenticated tab.</div></div>`;
      }
      return;
    }
    $('hubStatus').textContent = 'Reconnecting…';
    setHubConnectionState(false, msg || 'connection failed');
    if (!isBackground) showToast(msg || 'Hub unreachable — reconnecting…');
  }
}

window.api = api;
window.showToast = showToast;
window.refreshAll = refreshAll;
window.updateInboxBadge = updateInboxBadge;
window.renderOpenInboxCards = renderInbox;
window.CrewbellAvatar = { html: avatarHTML, resolveUrl: resolveAvatarUrl };
window.CrewbellTime = { short: formatShortTime, full: formatFullTime, badge: timeBadgeHTML };
window.CrewbellSchedules = { linkify: linkifyScheduleIds, open: openScheduleById };
window.CrewbellText = { dedupeTitleAndBody: dedupeTitleAndBody };
let inboxEventsES = null;
let inboxEventsDebounce = null;
let inboxSyncChannel = null;
let inboxLeaderRelease = null;
let inboxLeaderPending = false;

function scheduleInboxRefresh() {
  clearTimeout(inboxEventsDebounce);
  inboxEventsDebounce = setTimeout(() => refreshInboxOnly(), 150);
}

function closeInboxEventStream() {
  if (inboxEventsES) {
    try { inboxEventsES.close(); } catch {}
    inboxEventsES = null;
  }
  if (inboxLeaderRelease) {
    const rel = inboxLeaderRelease;
    inboxLeaderRelease = null;
    try { rel(); } catch {}
  }
}

function startSSEAsLeader() {
  if (typeof EventSource === 'undefined' || inboxEventsES || document.hidden) return;
  try {
    const es = new EventSource('/v1/client/events');
    inboxEventsES = es;
    es.addEventListener('inbox', (ev) => {
      try {
        const d = JSON.parse(ev.data || '{}');
        const item = (d && d.payload && typeof d.payload === 'object') ? d.payload : d;
        if (item && item.id && item.status && item.status !== 'open' && item.resolution) {
          closedItemResolutionCache[item.id] = item.resolution;
        }
        if (inboxSyncChannel) inboxSyncChannel.postMessage({ type: 'inbox', item });
      } catch {}
      scheduleInboxRefresh();
    });
    es.addEventListener('update', (ev) => {
      try {
        const d = JSON.parse(ev.data || '{}');
        const upd = (d && d.payload && typeof d.payload === 'object') ? d.payload : d;
        if (upd && upd.agent_id && upd.live_state) {
          recordLiveStateChange(upd.agent_id, upd.live_state);
        }
        if (inboxSyncChannel) inboxSyncChannel.postMessage({ type: 'agent_update', upd });
      } catch {}
      scheduleAgentStateRefresh();
    });
    es.onerror = () => {
      // EventSource reconnects automatically while leader & visible; polling also continues as fallback.
    };
  } catch { /* ignore if unavailable */ }
}

function openInboxEventStream() {
  if (typeof EventSource === 'undefined' || inboxEventsES || inboxLeaderRelease || inboxLeaderPending || document.hidden) return;
  // Elect a single leader tab per browser origin via Web Locks so even 8+ visible tabs share 1 SSE connection.
  if (typeof navigator !== 'undefined' && navigator.locks && typeof navigator.locks.request === 'function') {
    inboxLeaderPending = true;
    navigator.locks.request('crewbell-inbox-sse-leader', () => new Promise((resolve) => {
      inboxLeaderPending = false;
      if (document.hidden) {
        resolve();
        return;
      }
      inboxLeaderRelease = resolve;
      startSSEAsLeader();
    })).catch(() => { inboxLeaderPending = false; });
    return;
  }
  startSSEAsLeader();
}

function initInboxEventStream() {
  if (typeof BroadcastChannel !== 'undefined' && !inboxSyncChannel) {
    try {
      inboxSyncChannel = new BroadcastChannel('crewbell-inbox-sync');
      inboxSyncChannel.onmessage = (ev) => {
        const msg = ev && ev.data;
        if (msg && msg.type === 'inbox') {
          if (msg.item && msg.item.id && msg.item.status && msg.item.status !== 'open' && msg.item.resolution) {
            closedItemResolutionCache[msg.item.id] = msg.item.resolution;
          }
          scheduleInboxRefresh();
        } else if (msg && msg.type === 'agent_update') {
          if (msg.upd && msg.upd.agent_id && msg.upd.live_state) {
            recordLiveStateChange(msg.upd.agent_id, msg.upd.live_state);
          }
          scheduleAgentStateRefresh();
        }
      };
    } catch {}
  }
  document.addEventListener('visibilitychange', () => {
    if (document.hidden) {
      closeInboxEventStream();
    } else {
      openInboxEventStream();
      refreshInboxOnly();
    }
  });
  window.addEventListener('pagehide', closeInboxEventStream);
  window.addEventListener('beforeunload', closeInboxEventStream);
  if (!document.hidden) openInboxEventStream();
}

applyTheme(localStorage.getItem('crewbell-theme') || 'light');
initNav();
if (window.CrewbellDevices) window.CrewbellDevices.initDevicesUI();
refreshAll(false);
initInboxEventStream();
setInterval(() => refreshAll(true), 10000);
