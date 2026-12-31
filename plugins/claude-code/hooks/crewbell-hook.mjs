// Thin Claude Code lifecycle hook adapter for Crewbell (Node 22+, zero dependencies).
// Completely inert when CREWBELL_TOKEN is unset, so it coexists safely alongside peerlink.
import fs from 'node:fs';

const token = (process.env.CREWBELL_TOKEN || '').trim();
const baseURL = (process.env.CREWBELL_URL || 'http://127.0.0.1:7901').replace(/\/$/, '');
const event = process.argv[2] || '';

if (!token || !event) {
  process.stdout.write('{}\n');
  process.exit(0);
}

let input = {};
try {
  const raw = fs.readFileSync(0, 'utf8').trim();
  if (raw) input = JSON.parse(raw);
} catch {
  // ignore malformed hook stdin
}

// Honesty-hint PID (shared per-launch PID from crewbell exec, falling back to ppid).
const pid = String(process.env.CREWBELL_PROC_PID || process.ppid || process.pid);

async function get(path) {
  try {
    const res = await fetch(baseURL + path, {
      method: 'GET',
      headers: {
        'Authorization': `Bearer ${token}`,
        'X-Crewbell-PID': pid,
      },
      signal: AbortSignal.timeout(4000),
    });
    return { ok: res.ok, status: res.status, unreachable: false, data: await res.json().catch(() => ({})) };
  } catch (err) {
    return { ok: false, status: 0, unreachable: true, error: (err && err.message) || String(err), data: {} };
  }
}

async function post(path, body, timeoutMs = 4000) {
  try {
    const res = await fetch(baseURL + path, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'Authorization': `Bearer ${token}`,
        'X-Crewbell-PID': pid,
      },
      body: JSON.stringify(body),
      signal: AbortSignal.timeout(timeoutMs),
    });
    return { ok: res.ok, status: res.status, unreachable: false, data: await res.json().catch(() => ({})) };
  } catch (err) {
    return { ok: false, status: 0, unreachable: true, error: (err && err.message) || String(err), data: {} };
  }
}

function unreachableNotice(errMsg) {
  const msg = `[Crewbell] Hub unreachable at ${baseURL} (${errMsg || 'connection failed'}). Peer messages and Inbox are offline until the hub is restarted (crewbell web).`;
  process.stderr.write(msg + '\n');
  return msg;
}

function extractFramedIDs(text) {
  // Match only Crewbell-prefixed IDs ("cb:m123") so peerlink-injected prompts ("↘ ... · m123") are never touched.
  if (typeof text !== 'string') return [];
  const matches = [...text.matchAll(/\bcb:(m\d+)\b/g)].map((m) => m[1]);
  return [...new Set(matches)];
}

const MAX_PULL_CHARS = 9000;

function formatMessages(msgs) {
  return msgs.map((m) => `[Crewbell] ${m.from_name || m.from_agent_id} · cb:${m.id}\n${m.text}`).join('\n\n');
}

async function main() {
  if (event === 'SessionStartContext') {
    if (input.session_id || input.transcript_path) {
      await post('/v1/agents/telemetry', {
        session_id: input.session_id || '',
        transcript_path: input.transcript_path || '',
        skip_idle: true,
      });
    }
    const pack = await get('/v1/agents/context-pack');
    let text = '';
    if (pack.unreachable) {
      text = unreachableNotice(pack.error);
    } else if (pack.ok && pack.data.context_pack) {
      text = pack.data.context_pack;
    }
    if (text) {
      process.stdout.write(JSON.stringify({
        hookSpecificOutput: {
          hookEventName: 'SessionStart',
          additionalContext: text,
        },
      }) + '\n');
      return;
    }
    process.stdout.write('{}\n');
    return;
  }

  if (event === 'SessionStartMessages') {
    const pulled = await post('/v1/deliveries/pull', { max_chars: MAX_PULL_CHARS });
    if (pulled.unreachable) {
      // SessionStartContext already emits the hub-unreachable notice.
      process.stdout.write('{}\n');
      return;
    }
    const msgs = pulled.ok && Array.isArray(pulled.data.messages) ? pulled.data.messages : [];
    if (msgs.length > 0) {
      const ids = msgs.map((m) => m.id);
      // Ack only the messages actually returned and passed on; remaining messages stay queued for the next pull.
      await post('/v1/deliveries/ack', { ids, stage: 'transport' });
      const ctx = formatMessages(msgs);
      process.stdout.write(JSON.stringify({
        hookSpecificOutput: {
          hookEventName: 'SessionStart',
          additionalContext: `Unread Crewbell messages delivered on session start:\n\n${ctx}`,
        },
      }) + '\n');
      return;
    }
    process.stdout.write('{}\n');
    return;
  }

  if (event === 'SessionStart') {
    if (input.session_id || input.transcript_path) {
      await post('/v1/agents/telemetry', {
        session_id: input.session_id || '',
        transcript_path: input.transcript_path || '',
        skip_idle: true,
      });
    }
    const sections = [];
    const pack = await get('/v1/agents/context-pack');
    if (pack.unreachable) {
      sections.push(unreachableNotice(pack.error));
    } else {
      let packLen = 0;
      if (pack.ok && pack.data.context_pack) {
        sections.push(pack.data.context_pack);
        packLen = pack.data.context_pack.length;
      }
      const msgBudget = MAX_PULL_CHARS - packLen - 80;
      if (msgBudget >= 500) {
        const pulled = await post('/v1/deliveries/pull', { max_chars: msgBudget });
        if (pulled.unreachable) {
          sections.push(unreachableNotice(pulled.error));
        } else {
          const msgs = pulled.ok && Array.isArray(pulled.data.messages) ? pulled.data.messages : [];
          if (msgs.length > 0) {
            const ids = msgs.map((m) => m.id);
            // Ack as transport handoff at SessionStart; seen_in_turn is confirmed once the turn runs (MCP call or Stop).
            await post('/v1/deliveries/ack', { ids, stage: 'transport' });
            const ctx = formatMessages(msgs);
            sections.push(`Unread Crewbell messages delivered on session start:\n\n${ctx}`);
          }
        }
      }
    }
    if (sections.length > 0) {
      process.stdout.write(JSON.stringify({
        hookSpecificOutput: {
          hookEventName: 'SessionStart',
          additionalContext: sections.join('\n\n---\n\n'),
        },
      }) + '\n');
      return;
    }
    process.stdout.write('{}\n');
    return;
  }

  if (event === 'UserPromptSubmit') {
    const promptText = input.prompt || input.text || '';
    const ids = extractFramedIDs(promptText);
    if (ids.length) {
      await post('/v1/deliveries/ack', { ids, stage: 'seen_in_turn' });
    }
    await post('/v1/agents/activity', { state: 'working', prompt: promptText }, 1500);
    const tc = await get('/v1/agents/turn-context');
    if (tc.unreachable) {
      process.stdout.write(JSON.stringify({
        hookSpecificOutput: {
          hookEventName: 'UserPromptSubmit',
          additionalContext: unreachableNotice(tc.error),
        },
      }) + '\n');
      return;
    }
    if (tc.ok && tc.data.turn_context) {
      process.stdout.write(JSON.stringify({
        hookSpecificOutput: {
          hookEventName: 'UserPromptSubmit',
          additionalContext: tc.data.turn_context,
        },
      }) + '\n');
      return;
    }
    process.stdout.write('{}\n');
    return;
  }

  if (event === 'Stop') {
    if (input.session_id || input.transcript_path) {
      await post('/v1/agents/telemetry', {
        session_id: input.session_id || '',
        transcript_path: input.transcript_path || '',
      });
    }
    // Confirm any transport-acked deliveries from the turn that just ended before pulling new ones.
    const pulled = await post('/v1/deliveries/pull', { confirm_transport: true, max_chars: MAX_PULL_CHARS });
    if (pulled.unreachable) {
      unreachableNotice(pulled.error);
      process.stdout.write('{}\n');
      return;
    }
    const msgs = pulled.ok && Array.isArray(pulled.data.messages) ? pulled.data.messages : [];
    if (msgs.length > 0) {
      const ids = msgs.map((m) => m.id);
      // Ack only the messages actually returned and passed on; remaining messages stay queued for the next pull.
      await post('/v1/deliveries/ack', { ids, stage: 'transport' });
      const reason = formatMessages(msgs);
      process.stdout.write(JSON.stringify({ decision: 'block', reason }) + '\n');
      return;
    }
    process.stdout.write('{}\n');
    return;
  }

  if (event === 'PermissionRequest') {
    // Explicitly ignore input.permission_suggestions (they can include auto-accept-edits switches).
    // Repeat short waits (25s each) with the same question_id for up to 59 minutes so Node fetch's
    // 300s default headersTimeout never cuts off a waiting question.
    const pollMs = Math.max(50, Math.min(30000, Number(process.env.CREWBELL_POLL_MS) || 25000));
    const maxTotalMs = Math.max(pollMs, Number(process.env.CREWBELL_MAX_WAIT_MS) || 3540000);
    const deadline = Date.now() + maxTotalMs;
    let questionID = '';
    while (Date.now() < deadline) {
      const remaining = Math.max(50, deadline - Date.now());
      const waitMs = Math.min(pollMs, remaining);
      const payload = {
        question_id: questionID,
        wait_ms: waitMs,
        tool: typeof input.tool_name === 'string' ? input.tool_name : '',
        tool_input: input.tool_input && typeof input.tool_input === 'object' ? input.tool_input : {},
        tool_use_id: typeof input.tool_use_id === 'string' ? input.tool_use_id : '',
      };
      const res = await post('/v1/agents/questions/wait', payload, waitMs + 5000);
      if (!res.ok || !res.data) {
        // Any hub error or disconnect leaves the PC's own prompt untouched (never allows).
        process.stdout.write('{}\n');
        return;
      }
      if (res.data.question_id && !questionID) {
        questionID = String(res.data.question_id);
      }
      if (res.data.decision === 'pending') {
        continue;
      }
      if (res.data.decision === 'allow') {
        process.stdout.write(JSON.stringify({
          hookSpecificOutput: {
            hookEventName: 'PermissionRequest',
            decision: { behavior: 'allow' },
          },
        }) + '\n');
        return;
      }
      if (res.data.decision === 'deny') {
        process.stdout.write(JSON.stringify({
          hookSpecificOutput: {
            hookEventName: 'PermissionRequest',
            decision: { behavior: 'deny', message: res.data.message || 'Denied from phone' },
          },
        }) + '\n');
        return;
      }
      // passthrough or unknown decision: never allows.
      process.stdout.write('{}\n');
      return;
    }
    process.stdout.write('{}\n');
    return;
  }

  if (event === 'PostToolUse' || event === 'PostToolUseFailure') {
    const payload = {
      tool: typeof input.tool_name === 'string' ? input.tool_name : '',
      tool_input: input.tool_input && typeof input.tool_input === 'object' ? input.tool_input : {},
      tool_use_id: typeof input.tool_use_id === 'string' ? input.tool_use_id : '',
    };
    await post('/v1/agents/questions/clear', payload, 1500);
    process.stdout.write('{}\n');
    return;
  }

  process.stdout.write('{}\n');
}

main().catch((err) => {
  process.stderr.write(`[Crewbell] hook error: ${(err && err.message) || err}\n`);
  process.stdout.write('{}\n');
});
