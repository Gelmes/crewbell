// Isolated end-to-end live-binary trial for Crewbell (port 7905, home trial/.crewbell-trial).
// Never touches live peerlink (port 7899, ~/.peerlink) or ~/.crewbell.
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';

const root = process.cwd();
const bin = path.join(root, 'bin', 'crewbell.exe');
const trialDir = path.join(root, 'trial');
const homeDir = path.join(trialDir, '.crewbell-trial');
const claudeDir = path.join(trialDir, 'claude-agent');
const agyDir = path.join(trialDir, 'agy-agent');
const port = 7905;
const base = `http://127.0.0.1:${port}`;

fs.rmSync(homeDir, { recursive: true, force: true });
fs.mkdirSync(claudeDir, { recursive: true });
fs.mkdirSync(agyDir, { recursive: true });

const results = [];
function assert(name, cond, detail = '') {
  if (!cond) throw new Error(`FAIL [${name}]: ${detail}`);
  results.push({ name, ok: true, detail });
  console.log(`PASS  ${name}${detail ? ' — ' + detail : ''}`);
}

const hub = spawn(bin, ['serve', '--port', String(port), '--home', homeDir], { stdio: 'pipe' });
const waitHealth = async () => {
  for (let i = 0; i < 40; i++) {
    try {
      const r = await fetch(`${base}/v1/health`);
      if (r.ok) return await r.json();
    } catch {}
    await new Promise((r) => setTimeout(r, 150));
  }
  throw new Error('hub did not start');
};

async function req(method, p, body, headers = {}) {
  const r = await fetch(base + p, {
    method,
    headers: { ...(body !== undefined ? { 'Content-Type': 'application/json' } : {}), ...headers },
    body: body !== undefined ? JSON.stringify(body) : undefined,
    redirect: 'manual',
  });
  let data = {};
  try { data = await r.json(); } catch {}
  return { status: r.status, headers: r.headers, data };
}

try {
  const health = await waitHealth();
  assert('1. Isolated hub boot (port 7905)', health.ok === true && health.protocol === 1, `v${health.version}`);
  const hubKey = fs.readFileSync(path.join(homeDir, 'hub.key'), 'utf8').trim();

  // 2. One-time login link -> HttpOnly SameSite=Strict cookie; replay rejected 401
  const link = await req('POST', '/v1/auth/link', {}, { 'X-Crewbell-Key': hubKey });
  const login = await req('GET', link.data.path);
  const cookie = (login.headers.get('set-cookie') || '').split(';')[0];
  const replay = await req('GET', link.data.path);
  assert('2. One-time login cookie & replay guard', login.status === 302 && cookie.startsWith('crewbell_session=') && replay.status === 401, `replay=${replay.status}`);

  // 3. Create space + two agents in separate folders + unique name check
  await req('POST', '/v1/spaces', { name: 'trial', description: 'Isolated trial space' }, { Cookie: cookie });
  const aClaude = await req('POST', '/v1/agents', { canonical_name: 'claude-trial', space: 'trial', cwd: claudeDir, cli_kind: 'claude' }, { Cookie: cookie });
  const aAgy = await req('POST', '/v1/agents', { canonical_name: 'agy-trial', space: 'trial', cwd: agyDir, cli_kind: 'agy' }, { Cookie: cookie });
  const dup = await req('POST', '/v1/agents', { canonical_name: 'CLAUDE-TRIAL', space: 'trial', cwd: claudeDir }, { Cookie: cookie });
  assert('3. Separate-folder agents & unique names', aClaude.status === 201 && aAgy.status === 201 && dup.status === 409, `${aClaude.data.id}, ${aAgy.data.id}, dup=${dup.status}`);

  // 4. Mint gen=1 launch tokens
  const lClaude = await req('POST', `/v1/agents/${aClaude.data.id}/launches`, { intent: 'launch' }, { Cookie: cookie });
  const lAgy = await req('POST', `/v1/agents/${aAgy.data.id}/launches`, { intent: 'launch' }, { Cookie: cookie });
  assert('4. Mint gen=1 launch tokens', lClaude.data.generation === 1 && lAgy.data.generation === 1);

  // 5. Messaging via MCP + real Claude hook (inert without token, cb:m framing, transport->seen_in_turn)
  const inertOut = execFileSync('node', [path.join(root, 'plugins/claude-code/hooks/crewbell-hook.mjs'), 'Stop'], {
    env: { ...process.env, CREWBELL_TOKEN: '', CREWBELL_URL: '' }, encoding: 'utf8',
  }).trim();
  assert('5a. Claude hook inert without CREWBELL_TOKEN', inertOut === '{}');

  const mcpSend = await req('POST', '/v1/mcp', {
    jsonrpc: '2.0', id: 1, method: 'tools/call',
    params: { name: 'send_message', arguments: { to: 'claude-trial', text: 'Ping from agy-trial', expects_reply: true } },
  }, { Authorization: `Bearer ${lAgy.data.token}`, 'X-Crewbell-PID': '4100' });
  assert('5b. agy sends message via canonical /v1/mcp', mcpSend.status === 200 && !mcpSend.data.result.isError, mcpSend.data.result.content[0].text);

  const stopOut = JSON.parse(execFileSync('node', [path.join(root, 'plugins/claude-code/hooks/crewbell-hook.mjs'), 'Stop'], {
    env: { ...process.env, CREWBELL_TOKEN: lClaude.data.token, CREWBELL_URL: base }, encoding: 'utf8',
  }));
  assert('5c. Claude Stop hook delivers [Crewbell] cb:m1 (transport ack only)', stopOut.decision === 'block' && stopOut.reason.includes('cb:m1'), stopOut.reason.split('\n')[0]);

  // Confirm seen_in_turn via UserPromptSubmit (ignoring peerlink-framed IDs)
  execFileSync('node', [path.join(root, 'plugins/claude-code/hooks/crewbell-hook.mjs'), 'UserPromptSubmit'], {
    input: JSON.stringify({ prompt: stopOut.reason }),
    env: { ...process.env, CREWBELL_TOKEN: lClaude.data.token, CREWBELL_URL: base }, encoding: 'utf8',
  });
  const pullAfter = await req('POST', '/v1/deliveries/pull', {}, { Authorization: `Bearer ${lClaude.data.token}`, 'X-Crewbell-PID': String(process.pid) });
  // Note: hook bound token to node's ppid (= this process.pid)!
  assert('5d. UserPromptSubmit confirmed seen_in_turn (0 due left)', pullAfter.status === 200 && pullAfter.data.messages.length === 0);

  // 6. Tasks + Inbox question with buttons + 24h Inbox-safety policy + audited close_thread
  const task = await req('POST', '/v1/tasks', { title: 'Trial task', owner_agent_id: aAgy.data.id, space: 'trial' }, { Cookie: cookie });
  const badDef = await req('POST', '/v1/messages', {
    to_kind: 'user', to_ref: 'user', text: 'Short default?', expects_reply: true, options: ['A', 'B'],
    default_value: 'A', default_at: Math.floor(Date.now() / 1000) + 1800,
  }, { Authorization: `Bearer ${lAgy.data.token}`, 'X-Crewbell-PID': '4100' });
  const okQ = await req('POST', '/v1/messages', {
    to_kind: 'user', to_ref: 'user', text: 'Ship trial?', expects_reply: true, options: ['Yes', 'No'], default_value: 'Yes',
  }, { Authorization: `Bearer ${lAgy.data.token}`, 'X-Crewbell-PID': '4100' });
  const badClose = await req('POST', '/v1/threads/close', { ids: [okQ.data.id], reason: '' }, { Authorization: `Bearer ${lAgy.data.token}`, 'X-Crewbell-PID': '4100' });
  const inbox = await req('GET', '/v1/inbox?status=open', undefined, { Cookie: cookie });
  const resolved = await req('POST', `/v1/inbox/${inbox.data.items[0].id}/resolve`, { resolution: 'Yes' }, { Cookie: cookie });
  assert('6. Tasks, Inbox buttons, 24h policy & audited close',
    task.status === 201 && badDef.status === 400 && okQ.status === 201 && badClose.status === 400 && resolved.data.status === 'resolved',
    `task=${task.data.id}, 30m=${badDef.status}, emptyClose=${badClose.status}, resolved=${resolved.data.resolution}`);

  // 7. Fork / runtime continuation: old gen=1 gets 409, new gen=2 keeps exact name (no -2 suffix, no duplicates)
  const cont = await req('POST', `/v1/agents/${aClaude.data.id}/continue`, { intent: 'continue', pid: 5200, proc_start: 777 }, {
    Authorization: `Bearer ${lClaude.data.token}`, 'X-Crewbell-PID': String(process.pid),
  });
  const oldCall = await req('POST', '/v1/deliveries/pull', {}, { Authorization: `Bearer ${lClaude.data.token}`, 'X-Crewbell-PID': String(process.pid) });
  const newCall = await req('POST', '/v1/deliveries/pull', {}, { Authorization: `Bearer ${cont.data.token}`, 'X-Crewbell-PID': '5200' });
  const agentsNow = await req('GET', '/v1/agents?space=trial', undefined, { Cookie: cookie });
  const names = agentsNow.data.agents.map((a) => a.canonical_name);
  assert('7. Continuation fences old gen=1 (409) & keeps exact name (no -2)',
    cont.status === 201 && cont.data.generation === 2 && oldCall.status === 409 && newCall.status === 200 && names.length === 2 && names.includes('claude-trial'),
    `old=${oldCall.status}, newGen=${cont.data.generation}, agents=${names.join(',')}`);

  // 8. Graceful `crewbell stop`
  const stopMsg = execFileSync(bin, ['stop', '--port', String(port), '--home', homeDir], { encoding: 'utf8' }).trim();
  assert('8. Graceful crewbell stop', stopMsg.includes('Stopped Crewbell hub'), stopMsg);
} finally {
  try { hub.kill(); } catch {}
  fs.rmSync(homeDir, { recursive: true, force: true });
}
console.log(`\nALL ${results.length} LIVE TRIAL CHECKS PASSED.`);
