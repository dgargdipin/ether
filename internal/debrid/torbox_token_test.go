package debrid

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestTorBoxAuthenticatedTokenURL(t *testing.T) {
	key := url.QueryEscape(responseCanary)
	const authority = "nexus-001.wnam.tb-cdn.io"
	base := "https://" + authority + "/asset/"
	var answer string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.torbox.app" || r.Header.Get("Authorization") != "Bearer "+responseCanary || r.URL.Query().Get("token") != responseCanary {
			t.Fatal("requestdl did not use the configured TorBox credential")
		}
		b, _ := json.Marshal(map[string]any{"success": true, "data": answer})
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b)), Request: r}, nil
	})}
	p := newTorBox(responseCanary, ProviderOptions{HTTPClient: client})
	for _, suffix := range []string{"io", "st", "pw", "cx", "earth", "future"} {
		t.Run(suffix, func(t *testing.T) {
			host := "nexus-001.wnam.tb-cdn." + suffix
			answer = "https://" + host + "/asset/?z=b%2Bz&token=" + key + "&order=a"
			dl, err := p.requestDL(t.Context(), "71", "1", 1234)
			if err != nil || dl.torBoxTokenHost != host || dl.URL != "https://"+host+"/asset/?z=b%2Bz&token=&order=a" {
				t.Fatal("authenticated answer did not produce a token-free route")
			}
		})
	}
	for _, tc := range []struct{ name, raw string }{
		{"other parameter", base + "?sig=" + key},
		{"prefix value", base + "?token=extra-" + key},
		{"duplicate", base + "?token=other&token=" + key},
		{"parameter name", base + "?" + key + "=value&token=" + key},
		{"path", base + url.PathEscape(responseCanary) + "?token=" + key},
		{"fragment", base + "?token=" + key + "#" + key},
		{"escape", base + "?token=" + key + "&bad=%zz"},
		{"userinfo", "https://user@" + authority + "/asset?token=" + key},
		{"http", "http://" + authority + "/asset?token=" + key},
		{"port", "https://" + authority + ":8443/asset?token=" + key},
		{"empty port", "https://" + authority + ":/asset?token=" + key},
		{"public ipv4", "https://8.8.8.8/asset?token=" + key},
		{"ipv6", "https://[2001:4860:4860::8888]/asset?token=" + key},
		{"localhost", "https://localhost/asset?token=" + key},
		{"local dns", "https://nexus.local/asset?token=" + key},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer = tc.raw
			dl, err := p.requestDL(t.Context(), "71", "1", 1234)
			if !errors.Is(err, errProviderCredentialEcho) || dl.URL != "" || providerCredentialEcho(responseCanary, err.Error()) {
				t.Fatal("unsafe answer crossed the TorBox link boundary")
			}
		})
	}
}

func TestTorBoxTokenServerRelay(t *testing.T) {
	const host = "first.edge.tb-cdn.future"
	const alternate = "second.edge.tb-cdn.future"
	const path = "/abc/01234567-89ab-cdef-0123-456789abcdef"
	key := url.QueryEscape(responseCanary)
	data := bytes.Repeat([]byte("test bytes\n"), 20_000)
	var logs bytes.Buffer
	var links, sends atomic.Int32
	api := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var answer string
		switch r.URL.Path {
		case "/v1/api/torrents/requestdl":
			links.Add(1)
			b, _ := json.Marshal("https://" + host + path + "?token=" + key)
			answer = fmt.Sprintf(`{"success":true,"data":%s}`, b)
		case "/v1/api/torrents/mylist":
			item := fmt.Sprintf(`{"id":71,"hash":"%s","download_present":true,"download_finished":true,"files":[{"id":1,"name":"Movie.2025.mkv","size":%d}]}`, testHash, len(data))
			if r.URL.Query().Get("id") == "" {
				item = "[" + item + "]"
			}
			answer = `{"success":true,"data":` + item + `}`
		case "/v1/api/torrents/createtorrent":
			answer = `{"success":true,"data":{"torrent_id":71}}`
		case "/v1/api/torrents/checkcached":
			answer = `{"success":true,"data":{}}`
		default:
			t.Errorf("unexpected TorBox API operation %s", r.URL.Path)
			return nil, errors.New("unexpected TorBox API operation")
		}
		if r.URL.Host != "api.torbox.app" || r.Header.Get("Authorization") != "Bearer "+responseCanary {
			t.Error("TorBox API lost account authentication")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(answer))}, nil
	})}
	wire := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sends.Add(1)
		if (r.URL.Host != host && r.URL.Host != alternate) || r.URL.Path != path || r.URL.Query().Get("token") != responseCanary || r.Header.Get("Referer") != "" {
			t.Error("TorBox relay used an unexpected route")
			return nil, errors.New("unexpected media request")
		}
		w := httptest.NewRecorder()
		http.ServeContent(w, r, "Movie.2025.mkv", time.Time{}, bytes.NewReader(data))
		out := w.Result()
		out.Request = r
		return out, nil
	})}
	db := store.OpenTest(t)
	account := config.DebridProvider{ID: "tb", Kind: config.DebridTorBox, Enabled: true, APIKey: responseCanary}
	cfg := config.Debrid{CachedOnly: true, Providers: []config.DebridProvider{account}}
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	opts := Options{DB: db, ProviderLinkKey: []byte("synthetic installation key"), Logger: logger, ProviderOptions: ProviderOptions{HTTPClient: api}}
	svc := NewService(cfg, opts)
	t.Cleanup(svc.Close)
	ctx := core.WithExplicitPlay(t.Context())
	rel := core.Release{ID: "tb-movie", Protocol: core.ProtocolTorrent, Name: "Movie.2025.mkv", InfoHash: testHash}
	raw, err := svc.Acquire(ctx, rel)
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodePayload(raw)
	if err != nil || p.TorBoxTokenHost != host || providerCredentialEcho(responseCanary, string(raw)) || !svc.hasProviderLinkProof(p) {
		t.Fatal("acquisition did not store a credential-free, proven link")
	}
	svc.Close()
	var stored string
	if err := db.QueryRow(`SELECT payload FROM debrid_payloads WHERE release_key=?`, p.Key).Scan(&stored); err != nil ||
		providerCredentialEcho(responseCanary, stored) {
		t.Fatal("TorBox payload did not persist without the credential")
	}

	svc = NewService(cfg, opts)
	t.Cleanup(svc.Close)
	e := NewEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), HTTPClient: wire, HedgeClient: wire, BlockSize: testBlock, Logger: logger})
	t.Cleanup(func() { _ = e.Close() })
	source, err := e.Open(ctx, rel.ID, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if _, ok := source.(core.DirectURLSource).DirectURL(); ok {
		t.Fatal("the TorBox relay source offered a client redirect")
	}
	w := httptest.NewRecorder()
	http.ServeContent(w, httptest.NewRequest(http.MethodGet, "/ether/play", nil), source.Name(), time.Time{}, io.NewSectionReader(source, 0, source.Size()))
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), data) || w.Header().Get("Location") != "" || links.Load() != 1 || sends.Load() == 0 {
		t.Fatalf("relay response status=%d bytes=%d link calls=%d media calls=%d", w.Code, w.Body.Len(), links.Load(), sends.Load())
	}
	if !svc.hasProviderLinkProof(p) || svc.hasProviderLinkProof(Payload{Provider: p.Provider, Kind: p.Kind, URL: p.URL, TorBoxTokenHost: host}) {
		t.Fatal("cold playback accepted or lost provider provenance")
	}
	replayed := svc.replayProviderLink(p, "https://"+alternate+path+"?token=")
	if replayed.URL == "" || !svc.hasProviderLinkProof(replayed) || replayed.TorBoxTokenHost != host {
		t.Fatal("approved edge did not preserve the original authority")
	}
	probeCtx := e.providerMediaContext(ctx, replayed.Provider, replayed.URL)
	probeCtx = svc.withProviderLinkDNS(probeCtx, replayed, replayed.URL)
	if got := e.probeLink(probeCtx, replayed.URL, 0, int64(len(data))); got != probeApproved {
		t.Fatal("approved alternate did not serve bytes")
	}
	known := svc.replayProviderLink(p, "https://nexus-001.tb-cdn.earth"+path+"?token=")
	if known.URL == "" || svc.replayProviderLink(known, "https://foreign.tb-cdn.another"+path+"?token=").URL != "" {
		t.Fatal("a substituted edge conferred permission on an unrelated hostname")
	}
	legacy := p
	legacy.URL = "https://" + host + path + "?token=" + key
	legacy.TorBoxTokenHost = ""
	oldProof := hmac.New(sha256.New, opts.ProviderLinkKey)
	fmt.Fprintf(oldProof, "%q %q %q", legacy.Provider, legacy.Kind, legacy.URL)
	legacy.ProviderLinkProof = hex.EncodeToString(oldProof.Sum(nil))
	if svc.safeProviderPayloadLinks(legacy) {
		t.Fatal("legacy raw token was accepted without a proof")
	}
	if _, err := db.Exec(`UPDATE debrid_payloads SET payload=? WHERE release_key=?`, string(legacy.Encode()), p.Key); err != nil {
		t.Fatal(err)
	}
	if _, ok := svc.storedPayload(ctx, p.Key); ok {
		t.Fatal("a legacy signed row was returned from storage")
	}
	current, err := svc.Refresh(ctx, legacy, false)
	if err != nil || links.Load() != 2 || current.TorBoxTokenHost != host || !svc.safeProviderPayloadLinks(current) {
		t.Fatalf("saved item did not remint one link by file identity: %v", err)
	}
	if current.TorrentID != legacy.TorrentID || current.FileID != legacy.FileID || providerCredentialEcho(responseCanary, string(current.Encode())) {
		t.Fatal("legacy renewal changed the file identity or retained the old token")
	}
	source.Close()
	e.Close()
	rotated := cfg
	rotated.Providers = append([]config.DebridProvider(nil), cfg.Providers...)
	rotated.Providers[0].APIKey = "different-account-canary"
	svc.UpdateConfig(rotated)
	if svc.safeProviderPayloadLinks(p) || svc.safeProviderPayloadLinks(legacy) {
		t.Fatal("a rotated credential retained a saved TorBox route")
	}
	svc.UpdateConfig(config.Debrid{})
	if svc.safeProviderPayloadLinks(p) || svc.safeProviderPayloadLinks(legacy) {
		t.Fatal("a removed account retained a saved TorBox route")
	}
	svc.Close()
	if providerCredentialEcho(responseCanary, logs.String()) {
		t.Fatal("the TorBox credential appeared in diagnostics")
	}
}

func TestTorBoxTokenRedirectBoundary(t *testing.T) {
	const target = "https://origin.tb-cdn.io/file?token="
	for _, tc := range []struct {
		name, location string
		follow         bool
	}{
		{"credential-free redirect", "https://other.tb-cdn.st/new", true},
		{"foreign credential", "https://other.tb-cdn.st/new?token=" + url.QueryEscape(responseCanary), false},
		{"same-host credential", "/new?token=" + url.QueryEscape(responseCanary), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Header.Get("Referer") != "" {
					t.Fatal("media transport forwarded a Referer")
				}
				if calls == 1 {
					if r.URL.Query().Get("token") != responseCanary {
						t.Fatal("initial relay omitted the account token")
					}
					return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {tc.location}}, Body: http.NoBody, Request: r}, nil
				}
				if providerCredentialEcho(responseCanary, r.URL.String()) {
					t.Fatal("redirect forwarded the account token")
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
			})}
			e := NewEngine(nil, EngineOptions{HTTPClient: hc, HedgeClient: hc})
			defer e.Close()
			ctx := context.WithValue(t.Context(), providerMediaCredentialKey{}, responseCanary)
			ctx = context.WithValue(ctx, providerMediaKey{}, mediaRoute{key: config.DebridTorBox})
			ctx = context.WithValue(ctx, torBoxTokenTargetKey{}, target)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := e.doMediaRequest(hc, req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if (calls == 2) != tc.follow || providerCredentialEcho(responseCanary, resp.Request.URL.String()) ||
				providerCredentialEcho(responseCanary, resp.Header.Get("Location")) {
				t.Fatal("unexpected redirect, or secret retained in media response metadata")
			}
		})
	}
}

func TestTorBoxTokenZipInspection(t *testing.T) {
	archiveBytes := buildTestTorBoxZIP(t, []testZipSpec{{name: "Movie.mkv", data: bytes.Repeat([]byte("zip"), 1<<12)}})
	const host = "nexus-001.tb-cdn.future"
	key := url.QueryEscape(responseCanary)
	api := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		b, _ := json.Marshal(map[string]any{"success": true, "data": "https://" + host + "/zip?token=" + key})
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: r, Body: io.NopCloser(bytes.NewReader(b))}, nil
	})}
	var reads int
	media := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		reads++
		if r.URL.Host != host || r.URL.Query().Get("token") != responseCanary {
			t.Fatal("ZIP inspection failed to use the authenticated route")
		}
		w := httptest.NewRecorder()
		http.ServeContent(w, r, "payload.zip", time.Time{}, bytes.NewReader(archiveBytes))
		return w.Result(), nil
	})}
	p := newTorBox(responseCanary, ProviderOptions{HTTPClient: api, MediaHTTPClient: media})
	req := AcquireRequest{InfoHash: testHash, Choose: func(files []File) (File, error) { return files[0], nil }}
	outer := tbFile{ID: json.Number("1"), Name: "payload.zip", Size: int64(len(archiveBytes)), Zipped: true}
	acq, err := p.acquireFromZip(t.Context(), req, "71", "", outer, nil, false, func(claimReason) bool { return false })
	if err != nil || acq.File.Path != "Movie.mkv" || acq.File.Zip == nil || reads == 0 {
		t.Fatalf("ZIP inspection failed: %v", err)
	}
	dl, err := p.Link(t.Context(), Handle{TorrentID: "71", FileID: "1"})
	if err != nil || dl.torBoxTokenHost != host || providerCredentialEcho(responseCanary, dl.URL) {
		t.Fatal("ZIP inspection did not retain the token-free authenticated link for playback")
	}
}
