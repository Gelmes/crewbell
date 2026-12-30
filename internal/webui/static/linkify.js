(function (root, factory) {
  const api = factory();
  if (typeof module === 'object' && module.exports) {
    module.exports = api;
  }
  if (root) {
    root.CrewbellLinks = api;
  }
})(typeof window !== 'undefined' ? window : globalThis, function () {
  function esc(s) {
    return String(s == null ? '' : s).replace(/[&<>"']/g, function (c) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c];
    });
  }

  function parseSafeHttpURL(raw) {
    if (typeof raw !== 'string') return null;
    const trimmed = raw.trim();
    if (!trimmed || trimmed.length > 2048) return null;
    // Refuse truncated URLs (e.g. cut-off titles ending with "…") and control/unsafe chars.
    if (trimmed.includes('\u2026') || /[\u0000-\u001f\u007f\s<>"'`]/.test(trimmed)) return null;
    if (!/^https?:\/\//i.test(trimmed)) return null;
    try {
      const u = new URL(trimmed);
      if (u.protocol !== 'http:' && u.protocol !== 'https:') return null;
      if (!u.hostname) return null;
      return {
        href: u.href,
        host: u.hostname.replace(/^www\./i, ''),
        pathPart: (u.pathname === '/' ? '' : u.pathname) + u.search + u.hash,
      };
    } catch {
      return null;
    }
  }

  // O(n) strip of trailing sentence/markdown punctuation and unmatched closing brackets.
  const TRAIL_CHARS = new Set([
    '.', ',', ';', ':', '!', '?', "'", '"', '>', '*', '_', '~', '`',
    '\u201d', '\u2019', '\u2014', '\u2013', // ” ’ — –
  ]);

  function trimPlainURL(raw) {
    let end = raw.length;
    let openParens = 0, closeParens = 0;
    let openBrackets = 0, closeBrackets = 0;
    for (let i = 0; i < end; i++) {
      const c = raw[i];
      if (c === '(') openParens++;
      else if (c === ')') closeParens++;
      else if (c === '[') openBrackets++;
      else if (c === ']') closeBrackets++;
    }
    while (end > 0) {
      const ch = raw[end - 1];
      if (TRAIL_CHARS.has(ch)) {
        end--;
        continue;
      }
      if (ch === ')' && closeParens > openParens) {
        closeParens--;
        end--;
        continue;
      }
      if (ch === ']' && closeBrackets > openBrackets) {
        closeBrackets--;
        end--;
        continue;
      }
      break;
    }
    return { url: raw.slice(0, end), trail: raw.slice(end) };
  }

  // Always show the full real parsed host first (prevents subdomain/user@host spoofing);
  // only shorten the path/query portion when total length exceeds 64 chars.
  function shortenURLDisplay(parsed) {
    const host = parsed.host;
    const path = parsed.pathPart || '';
    if (!path) return host;
    const full = host + path;
    if (full.length <= 64) return full;
    const avail = Math.max(8, 63 - host.length);
    if (path.length <= avail) return full;
    return host + path.slice(0, avail) + '\u2026';
  }

  function labelDiffersFromDest(label, parsed) {
    const normLabel = label.trim().toLowerCase().replace(/^https?:\/\//, '').replace(/^www\./, '').replace(/\/+$/, '');
    const normHref = parsed.href.toLowerCase().replace(/^https?:\/\//, '').replace(/^www\./, '').replace(/\/+$/, '');
    const normHost = parsed.host.toLowerCase();
    return normLabel !== normHref && normLabel !== normHost;
  }

  function renderPlainSegment(seg, opts) {
    let html = esc(seg);
    if (opts && typeof opts.linkifyIds === 'function') {
      html = opts.linkifyIds(html);
    } else if (typeof window !== 'undefined' && window.CrewbellSchedules && typeof window.CrewbellSchedules.linkify === 'function') {
      html = window.CrewbellSchedules.linkify(html);
    }
    return html;
  }

  // Combined tokenizer: markdown links [label](url) allowing one level of balanced parens in url,
  // OR plain http(s):// URLs (stopping before curly quotes and em/en dashes).
  const TOKEN_RE = /\[([^\]\r\n]+)\]\(((?:[^()\s\r\n]|\([^()\s\r\n]*\))+)\)|(https?:\/\/[^\s<>"'`\u201c\u201d\u2018\u2019\u2014\u2013]+)/gi;

  function render(rawText, opts) {
    const text = String(rawText == null ? '' : rawText);
    if (!text) return '';
    let out = '';
    let lastIndex = 0;
    TOKEN_RE.lastIndex = 0;
    let m;
    while ((m = TOKEN_RE.exec(text)) !== null) {
      if (m.index > lastIndex) {
        out += renderPlainSegment(text.slice(lastIndex, m.index), opts);
      }
      if (m[1] !== undefined && m[2] !== undefined) {
        // Markdown link: [label](url)
        const label = m[1];
        const rawUrl = m[2];
        const parsed = parseSafeHttpURL(rawUrl);
        if (!parsed) {
          out += renderPlainSegment(m[0], opts);
        } else {
          const hostNote = labelDiffersFromDest(label, parsed)
            ? ` <span class="cb-link-host">(${esc(parsed.host)})</span>`
            : '';
          out += `<a class="cb-ext-link" href="${esc(parsed.href)}" target="_blank" rel="noopener noreferrer" title="${esc(parsed.href)}">${esc(label)}</a>${hostNote}`;
        }
      } else if (m[3] !== undefined) {
        // Plain URL
        const { url, trail } = trimPlainURL(m[3]);
        const parsed = parseSafeHttpURL(url);
        if (!parsed) {
          out += renderPlainSegment(m[0], opts);
        } else {
          const display = shortenURLDisplay(parsed);
          out += `<a class="cb-ext-link" href="${esc(parsed.href)}" target="_blank" rel="noopener noreferrer" title="${esc(parsed.href)}">${esc(display)}</a>`;
          if (trail) {
            out += renderPlainSegment(trail, opts);
          }
        }
      }
      lastIndex = TOKEN_RE.lastIndex;
    }
    if (lastIndex < text.length) {
      out += renderPlainSegment(text.slice(lastIndex), opts);
    }
    return out;
  }

  return {
    render: render,
    parseSafeHttpURL: parseSafeHttpURL,
    trimPlainURL: trimPlainURL,
    shortenURLDisplay: shortenURLDisplay,
  };
});
