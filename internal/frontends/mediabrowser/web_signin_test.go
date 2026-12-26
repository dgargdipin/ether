package mediabrowser

import (
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

func TestWebSigninPageReplacesDeviceIDOutsideGrantLimits(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to execute the sign-in script")
	}
	rec := httptest.NewRecorder()
	webSigninPage(rec, httptest.NewRequest("GET", "/web/ether-signin", nil))
	_, start, ok := strings.Cut(rec.Body.String(), "<script ")
	_, start, opened := strings.Cut(start, ">")
	script, _, closed := strings.Cut(start, "</script>")
	if !ok || !opened || !closed {
		t.Fatal("missing sign-in script")
	}

	cmd := exec.Command(node, "-e", `
const assert = require('node:assert/strict');
const vm = require('node:vm');
const fs = require('node:fs');
const {webcrypto} = require('node:crypto');
const script = fs.readFileSync(0, 'utf8');
(async () => {
 for (const [stored, succeeds, replace] of [
  ['', true, true],
  ['a'.repeat(15), true, true],
  ['a'.repeat(16), true, false],
  ['a'.repeat(128), true, false],
  ['a'.repeat(156), true, true],
  ['é'.repeat(65), true, true],
  ['a'.repeat(156), false, true],
 ]) {
  const storage = new Map([['_deviceId2', stored]]);
  const status = {};
  let sent, redirect;
  await vm.runInNewContext(script, {
   URL, URLSearchParams, TextEncoder, crypto: webcrypto,
   localStorage: {getItem: k => storage.get(k), setItem: (k, v) => storage.set(k, v)},
   document: {getElementById: () => status},
   history: {replaceState() {}},
   location: {origin: 'https://player.example', pathname: '/jellyfin/web/ether-signin', hash: '#code=token', replace: url => { redirect = url; }},
   fetch: async (_url, req) => {
    sent = JSON.parse(req.body).Browser;
    assert.equal(storage.get('_deviceId2'), stored);
    return {ok: succeeds, json: async () => ({Id: 'server', AccessToken: 'token'})};
   },
  });
  if (replace) assert.match(sent, /^[a-f0-9]{48}$/);
  else assert.equal(sent, stored);
  assert.equal(storage.get('_deviceId2'), succeeds ? sent : stored);
  assert.equal(redirect, succeeds ? 'https://player.example/jellyfin/web/#/home.html' : undefined);
  assert.equal(storage.has('jellyfin_credentials'), succeeds);
  if (!succeeds) assert.match(status.textContent, /could not finish/);
 }
 for (const [hash, want] of [
  ['#code=token&item=0123456789abcdef0123456789ABCDEF', 'https://player.example/jellyfin/web/#/details?id=0123456789abcdef0123456789ABCDEF&serverId=server'],
  ['#code=token&item=../../evil', 'https://player.example/jellyfin/web/#/home.html'],
 ]) {
  let redirect;
  await vm.runInNewContext(script, {
   URL, URLSearchParams, TextEncoder, crypto: webcrypto,
   localStorage: {getItem: () => undefined, setItem() {}},
   document: {getElementById: () => ({})},
   history: {replaceState() {}},
   location: {origin: 'https://player.example', pathname: '/jellyfin/web/ether-signin', hash, replace: url => { redirect = url; }},
   fetch: async () => ({ok: true, json: async () => ({Id: 'server', AccessToken: 'token'})}),
  });
  assert.equal(redirect, want);
 }
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sign-in script: %v\n%s", err, out)
	}
}
