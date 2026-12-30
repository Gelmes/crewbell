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
    if (/[\u0000-\u001f\u007f\s<>"'`]/.test(trimmed)) return null;
    if (!/^https?:\/\//i.test(trimmed)) return null;
    try {
      const u = new URL(trimmed);
      if (u.protocol !== 'http:' && u.protocol !== 'https:') return null;
      if (!u.hostname) return null;
      return { href: u.href, host: u.hostname.replace(/^www\./i, '') };
    } catch {
      return null;
    }
  }

  // Strip trailing sentence punctuation and unmatched closing brackets from a plain URL.
  function trimPlainURL(raw) {
    let url = raw;
    let trail = '';
    while (url.length > 0) {
      const ch = url[url.length - 1];
      if ('.,;:!?\'">'.includes(ch)) {
        trail = ch + trail;
        url = url.slice(0, -1);
        continue;
      }
      if (ch === ')') {
        const opens = (url.match(/\(/g) || []).length;
        const closes = (url.match(/\)/g) || []).length;
        if (closes > opens) {
          trail = ch + trail;
          url = url.slice(0, -1);
          continue;
        }
      }
      if (ch === ']') {
        const opens = (url.match(/\[/g) || []).length;
        const closes = (url.match(/\]/g) || []).length;
        if (closes > opens) {
          trail = ch + trail;
          url = url.slice(0, -1);
          continue;
        }
      }
      break;
    }
    return { url, trail };
  }

  function shortenURLDisplay(raw) {
    const clean = raw.replace(/^https?:\/\//i, '');
    if (clean.length <= 64) return clean;
    return clean.slice(0, 61) + '…';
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

  // Combined tokenizer: markdown links [label](url) OR plain http(s):// URLs.
  const TOKEN_RE = /\[([^\]\r\n]+)\]\(([^)\s\r\n]+)\)|(https?:\/\/[^\s<>"'`]+)/gi;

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
          const display = shortenURLDisplay(url);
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

  // Prevent tapping an external link from triggering parent card clicks/dismiss/expand.
  if (typeof document !== 'undefined') {
    document.addEventListener('click', function (e) {
      if (e.target && e.target.closest && e.target.closest('a.cb-ext-link')) {
        e.stopPropagation();
      }
    }, false);
  }

  return {
    render: render,
    parseSafeHttpURL: parseSafeHttpURL,
    trimPlainURL: trimPlainURL,
  };
});
