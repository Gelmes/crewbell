package webui

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedWebUIAssets(t *testing.T) {
	h := Handler()
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/", "Crewbell"},
		{"/logo.svg", "<svg"},
		{"/app.css", "--copper"},
		{"/qr.js", "CrewbellQR"},
		{"/linkify.js", "CrewbellLinks"},
		{"/devices.js", "CrewbellDevices"},
		{"/app.js", "/v1/inbox"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("GET %s: code=%d missing %q", tc.path, rec.Code, tc.want)
		}
	}
}

func TestInboxCardActionLabels(t *testing.T) {
	h := Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: code=%d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`title="Ask a follow-up (keeps this card open)" aria-label="Ask (keeps this card open)">Ask</button>`,
		`title="Send as your answer (closes this card)" aria-label="Send and close (closes this card)">Send &amp; Close</button>`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("/app.js missing expected button markup %q", want)
		}
	}
	for _, old := range []string{
		"Ask (keeps open)",
		"Send as my answer (closes)",
	} {
		if strings.Contains(body, old) {
			t.Fatalf("/app.js still contains old button label %q", old)
		}
	}
}

func TestLinkifySafeAndUnsafeCases(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	scriptPath, err := filepath.Abs(filepath.Join("static", "linkify.js"))
	if err != nil {
		t.Fatal(err)
	}
	jsTest := `
const assert = require('node:assert/strict');
const L = require(process.argv[1]);

// 1. Plain http and https links, trailing punctuation NOT swallowed
let out = L.render('Check https://example.com/path?a=1&b=2, and (http://test.example/ok).');
assert.match(out, /href="https:\/\/example\.com\/path\?a=1&amp;b=2"/);
assert.match(out, /target="_blank" rel="noopener noreferrer"/);
assert.match(out, /<\/a>, and \(<a /);
assert.match(out, /href="http:\/\/test\.example\/ok"[^>]*>test\.example\/ok<\/a>\)\./);

// 2. Balanced parentheses inside URLs preserved
out = L.render('See https://en.wikipedia.org/wiki/Go_(programming_language).');
assert.match(out, /href="https:\/\/en\.wikipedia\.org\/wiki\/Go_\(programming_language\)"/);
assert.match(out, /<\/a>\.$/);

// 3. Markdown link shows real host when label differs
out = L.render('Read [the guide](https://docs.example.org/start) now');
assert.match(out, /href="https:\/\/docs\.example\.org\/start"[^>]*>the guide<\/a> <span class="cb-link-host">\(docs\.example\.org\)<\/span>/);

// 4. Spoofed markdown link reveals real destination host
out = L.render('[https://trusted.example](https://evil.example/phish)');
assert.match(out, /href="https:\/\/evil\.example\/phish"/);
assert.match(out, /\(evil\.example\)/);

// 5. Unsafe protocols NEVER become links
for (const bad of [
  '[x](javascript:alert(1))',
  '[x](JAVASCRIPT:alert(1))',
  '[x](data:text/html,<script>alert(1)</script>)',
  '[x](file:///C:/Windows/System32/calc.exe)',
  '[x](vbscript:msgbox(1))',
  '[x](//evil.example/path)',
  'javascript:alert(1)',
  'file:///etc/passwd',
]) {
  const res = L.render(bad);
  assert.ok(!res.includes('<a '), 'unsafe input must not produce <a>: ' + bad + ' => ' + res);
  assert.ok(!res.includes('<script'), 'raw script tag must be escaped: ' + res);
}

// 6. HTML injection in text and markdown labels is always escaped
out = L.render('<script>alert(1)</script> [<b>hi</b>](https://example.com)');
assert.ok(!out.includes('<script>'));
assert.ok(!out.includes('<b>hi</b>'));
assert.ok(out.includes('&lt;script&gt;alert(1)&lt;/script&gt;'));
assert.ok(out.includes('&lt;b&gt;hi&lt;/b&gt;'));

// 7. Long URL display always shows full real parsed host and only shortens path (prevents subdomain/user@host spoofing)
const longUrl = 'https://example.com/' + 'a'.repeat(90);
out = L.render(longUrl);
assert.ok(out.includes('href="' + longUrl + '"'));
assert.ok(out.includes('title="' + longUrl + '"'));
assert.ok(out.includes('…</a>'));

const spoofSub = 'https://accounts.trusted.example.' + 'x'.repeat(50) + '.evil.example/login';
out = L.render(spoofSub);
assert.ok(out.includes('evil.example'), 'full real host must stay visible: ' + out);

const userAt = 'https://trusted.example@evil.example/path';
out = L.render(userAt);
assert.ok(out.includes('>evil.example/path</a>'), 'user@host must display real host only: ' + out);

// 8. Truncated URLs ending in "…" are NOT turned into broken links
out = L.render('Preview https://example.com/preview/…');
assert.ok(!out.includes('<a '), 'truncated URL ending in ellipsis must not link: ' + out);

// 9. Bold markdown **url** strips trailing *, and markdown links with one level of parens work
out = L.render('**https://example.com/b** and [Go](https://en.wikipedia.org/wiki/Go_(lang))');
assert.match(out, /href="https:\/\/example\.com\/b"[^>]*>example\.com\/b<\/a>\*\*/);
assert.match(out, /href="https:\/\/en\.wikipedia\.org\/wiki\/Go_\(lang\)"[^>]*>Go<\/a>/);

// 10. Curly quotes / em-dash trailing punctuation stripped, and O(n) on 20,000 ")"
out = L.render('“https://example.com/q”—done');
assert.match(out, /href="https:\/\/example\.com\/q"[^>]*>example\.com\/q<\/a>\u201d\u2014done/);
const t0 = Date.now();
const many = L.trimPlainURL('https://example.com/x' + ')'.repeat(20000));
assert.equal(many.url, 'https://example.com/x');
assert.ok(Date.now() - t0 < 500, 'trimPlainURL must be O(n), took ' + (Date.now() - t0) + 'ms');

console.log('LINKIFY_TESTS_OK');
`
	cmd := exec.Command(nodePath, "-e", jsTest, scriptPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("linkify.js tests failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "LINKIFY_TESTS_OK") {
		t.Fatalf("unexpected node output: %s", string(out))
	}
}
