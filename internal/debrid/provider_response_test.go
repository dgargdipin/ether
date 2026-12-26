package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const responseCanary = "secret-canary+test/hidden"

func TestProviderAccountCredentialEcho(t *testing.T) {
	for _, kind := range config.DebridKinds {
		t.Run(kind, func(t *testing.T) {
			var logs bytes.Buffer
			keyOnWire := url.QueryEscape(responseCanary)
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body := obsAccounts[r.URL.Path]
				switch kind {
				case config.DebridPremiumize:
					body = `{"status":"success","customer_id":"owner"}`
				case config.DebridDebridge:
					body = `{"customer_id":"owner","byo_upstreams":[{"label":"owner","enabled":true,"cooldown":true},{"label":"ready","enabled":true}]}`
				case config.DebridEasyDebrid, config.DebridDebrider:
					body = `{"id":"owner"}`
				}
				if body == "" {
					t.Errorf("missing account fixture for %s", r.URL.Path)
				}
				body = strings.ReplaceAll(body, "owner", keyOnWire)
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			cfg := config.DebridProvider{ID: "account", Kind: kind, Enabled: true, APIKey: responseCanary, BaseURL: "https://api.example"}
			svc := NewService(config.Debrid{Providers: []config.DebridProvider{cfg}}, Options{
				Logger:          slog.New(slog.NewTextHandler(&logs, nil)),
				ProviderOptions: ProviderOptions{BaseURL: "https://api.example", HTTPClient: client},
			})
			defer svc.Close()
			err := svc.Test(t.Context(), cfg)
			if !errors.Is(err, errProviderCredentialEcho) {
				t.Fatalf("unsafe account metadata was accepted or given the wrong classification")
			}
			status, err := json.Marshal(svc.Status())
			if err != nil {
				t.Fatal(err)
			}
			if providerCredentialEcho(responseCanary, logs.String()+string(status)) {
				t.Fatal("account credential appeared in logs or status")
			}
		})
	}
}

type credentialLinkProvider struct {
	Provider
	link DirectLink
	err  error
}

func (p *credentialLinkProvider) Link(context.Context, Handle) (DirectLink, error) {
	return p.link, p.err
}

func TestProviderLinkCredentialEcho(t *testing.T) {
	for _, kind := range config.DebridKinds {
		t.Run(kind, func(t *testing.T) {
			cfg := config.DebridProvider{Kind: kind, APIKey: responseCanary, BaseURL: "https://api.example"}
			p, err := NewProvider(cfg, ProviderOptions{})
			if err != nil {
				t.Fatal(err)
			}
			fake := &credentialLinkProvider{Provider: p}
			e := newEntry(cfg, 1)
			e.p = fake
			for _, raw := range []string{
				"https://nexus-001.wnam.tb-cdn.io/file?token=" + url.QueryEscape(responseCanary),
				"https://cdn.example/stream?" + url.Values{"signed": {responseCanary}}.Encode(),
				"https://cdn.example/" + url.PathEscape(responseCanary) + "/stream",
				"https://cdn.example/stream?unrelated=%zz&signed=%73" + url.QueryEscape(responseCanary[1:]),
				"https://cdn.example/stream?signed=%2573" + url.QueryEscape(url.QueryEscape(responseCanary[1:])),
			} {
				fake.link = DirectLink{URL: raw, Size: 1234}
				dl, err := e.link(t.Context(), Handle{})
				if !errors.Is(err, errProviderCredentialEcho) || dl.URL != "" {
					t.Fatal("provider link carrying the configured credential crossed the playback boundary")
				}
			}
			fake.link = DirectLink{URL: "https://cdn.example/stream?signed=unrelated", Size: 1234}
			if dl, err := e.link(t.Context(), Handle{}); err != nil || dl != fake.link {
				t.Fatal("unrelated stream signature was refused or modified")
			}
			fake.link = DirectLink{}
			fake.err = fmt.Errorf("unrelated %%zz, echo %%73%s: %w", url.QueryEscape(responseCanary[1:]), ErrRateLimited)
			if _, err = e.link(t.Context(), Handle{}); !errors.Is(err, ErrRateLimited) || providerCredentialEcho(responseCanary, err.Error()) {
				t.Fatal("typed provider error lost classification or exposed its credential")
			}
		})
	}
}

func TestMalformedProviderLinksStayOutOfPayloadsAndRedirects(t *testing.T) {
	for _, raw := range []string{
		"https://cdn.example/%zz/stream?token=%73" + url.QueryEscape(responseCanary[1:]),
		"https://cdn.example/stream?unrelated=%zz",
	} {
		fake := &credentialLinkProvider{link: DirectLink{URL: raw, Size: 1234}}
		cfg := config.DebridProvider{Kind: config.DebridTorBox, APIKey: responseCanary}
		e := newEntry(cfg, 1)
		e.p = fake
		if link, err := e.link(t.Context(), Handle{}); err == nil || link.URL != "" || providerCredentialEcho(responseCanary, err.Error()) {
			t.Fatal("malformed provider link escaped the payload boundary")
		}
		calls := 0
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: http.StatusFound, Body: http.NoBody, Request: r,
				Header: http.Header{"Location": {raw}}}, nil
		})}
		engine := NewEngine(nil, EngineOptions{HTTPClient: hc, HedgeClient: hc})
		func() {
			defer engine.Close()
			ctx := context.WithValue(t.Context(), providerMediaKey{}, mediaRoute{key: config.DebridTorBox})
			ctx = context.WithValue(ctx, providerMediaCredentialKey{}, responseCanary)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://initial.example/file", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := engine.doMediaRequest(hc, req)
			if resp != nil || err != errMalformedProviderLink || calls != 1 {
				t.Fatal("malformed redirect was followed or returned a raw transport error")
			}
		}()
	}
}

func TestRealDebridEchoedAddIDNeverBecomesTorrentIdentity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/torrents" {
			_, _ = w.Write([]byte("[]")) // Initial held-item lookup before add.
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/torrents/addMagnet" {
			t.Errorf("unexpected request following unsafe add receipt: %s", r.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "%73" + url.QueryEscape(responseCanary[1:]) + "%zz"})
	}))
	defer srv.Close()
	db := store.OpenTest(t)
	cfg := config.DebridProvider{ID: "rd", Kind: config.DebridRealDebrid, Enabled: true, APIKey: responseCanary}
	svc := NewService(config.Debrid{Providers: []config.DebridProvider{cfg}}, Options{DB: db, ProviderOptions: fastOpts(srv.URL)})
	t.Cleanup(svc.Close)
	ctx := core.WithExplicitPlay(t.Context())
	rel := core.Release{ID: "echoed-add", Protocol: core.ProtocolTorrent, Name: "Movie.mkv", InfoHash: testHash}
	if raw, err := svc.Acquire(ctx, rel); !errors.Is(err, errProviderCredentialEcho) || raw != nil {
		t.Fatal("the echoed ID became a playable torrent")
	}
	e := svc.active()[0]
	p := e.p.(*realDebrid)
	if id, _ := p.list.known(p.opts.Now(), testHash); id != "" {
		t.Fatal("the echoed ID entered account inventory memory")
	}
	a := e.api.answer(ctx, answerKey{hash: testHash}, time.Now())
	if a.torrentID != "" || a.verdict != answerReconcile {
		t.Fatal("ambiguous add did not keep a credential-free reconciliation marker")
	}
	svc.Close()
	var rows, unsafe int
	if err := db.QueryRow(`SELECT COUNT(*), COUNT(NULLIF(torrent_id, '')) FROM debrid_answers WHERE info_hash=?`, testHash).
		Scan(&rows, &unsafe); err != nil || rows != 1 || unsafe != 0 {
		t.Fatalf("durable answers: %d rows with %d IDs, err=%v", rows, unsafe, err)
	}
	var claimState, id string
	if err := db.QueryRow(`SELECT state, item_id FROM debrid_claims`).Scan(&claimState, &id); err != nil || claimState != claimUnclear || id != "" {
		t.Fatalf("unsafe add did not remain unconfirmed: state=%q err=%v", claimState, err)
	}
}

func TestRememberedAnswersRefuseCredentialEchoBeforePersistence(t *testing.T) {
	db := store.OpenTest(t)
	pace := (&accountPaces{answers: &answerStore{db: db}}).forAccount(config.DebridRealDebrid, responseCanary, time.Now)
	ctx := context.WithValue(t.Context(), providerResponseCredentialKey{}, responseCanary)
	key := answerKey{hash: testHash}
	pace.writeAnswer(ctx, key, learnedAnswer{verdict: answerPending, torrentID: responseCanary}, time.Now())
	acq, err := pace.acquireLocked(ctx, AcquireRequest{InfoHash: testHash}, time.Now,
		func(context.Context, AcquireRequest) (*Acquired, error) {
			return &Acquired{TorrentID: "%73" + url.QueryEscape(responseCanary[1:])}, nil
		})
	if acq != nil || !errors.Is(err, errProviderCredentialEcho) || pace.answer(ctx, key, time.Now()).verdict != "" {
		t.Fatal("unsafe provider result entered remembered answers")
	}
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM debrid_answers`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("unsafe answer persisted: rows=%d err=%v", rows, err)
	}
}

func TestProviderMediaCredentialEchoCannotCrossRedirect(t *testing.T) {
	for _, kind := range config.DebridKinds {
		if kind == config.DebridDebrider {
			// Covered by TestDebriderRefusesCredentialInRedirectTarget and
			// the real Debrider relay path's contract test.
			continue
		}
		t.Run(kind, func(t *testing.T) {
			key := url.QueryEscape(responseCanary)
			calls := 0
			hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Host != "initial.example" || providerCredentialEcho(responseCanary, r.URL.String()) {
					t.Fatal("media request reached an unsafe destination")
				}
				return &http.Response{StatusCode: http.StatusFound, Body: http.NoBody, Request: r,
					Header: http.Header{"Location": {"https://cdn.example/file?forwarded=" + key}}}, nil
			})}
			e := NewEngine(nil, EngineOptions{HTTPClient: hc, HedgeClient: hc})
			defer e.Close()
			ctx := context.WithValue(t.Context(), providerMediaKey{}, mediaRoute{key: kind})
			ctx = context.WithValue(ctx, providerMediaCredentialKey{}, responseCanary)
			for _, raw := range []string{"https://initial.example/file?token=" + key, "https://initial.example/file"} {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
				if err != nil {
					t.Fatal("media fixture could not construct request")
				}
				resp, err := e.doMediaRequest(hc, req)
				if strings.Contains(raw, "?") {
					if !errors.Is(err, errProviderCredentialEcho) {
						t.Fatal("initial request containing credential was not refused")
					}
				} else if err != nil || resp.StatusCode != http.StatusFound {
					t.Fatal("media credential redirect did not stop on the source origin")
				} else {
					resp.Body.Close()
				}
			}
			if calls != 1 {
				t.Fatalf("media sent %d requests, want one credential-free initial request", calls)
			}
		})
	}
}

func TestCachedPlaybackRenewalRequiresExactPath(t *testing.T) {
	p := Payload{Path: "Feature/Movie.mkv", Size: 8192}
	siblings := []File{{Path: "Sample/Movie.mkv", Size: p.Size}, {Path: "Bonus/Movie.mkv", Size: p.Size}}
	match := File{Path: p.Path, Size: p.Size}
	for _, pair := range [][2]string{
		{config.DebridEasyDebrid, config.DebridPremiumize},
		{config.DebridDebrider, config.DebridPremiumize},
		{config.DebridPremiumize, config.DebridEasyDebrid},
		{config.DebridPremiumize, config.DebridDebrider},
	} {
		p.Kind = pair[0]
		choose := renewalFile(p, pair[1])
		if _, err := choose(siblings); !errors.Is(err, errFileMissing) {
			t.Errorf("%s to %s accepted a sibling path: %v", pair[0], pair[1], err)
		}
		if f, err := choose(append(siblings, match)); err != nil || f.Path != p.Path {
			t.Errorf("%s to %s missed the exact path: %+v %v", pair[0], pair[1], f, err)
		}
		if _, err := choose([]File{match, match}); !errors.Is(err, errFileMissing) {
			t.Errorf("%s to %s accepted duplicate exact paths: %v", pair[0], pair[1], err)
		}
	}
	if _, err := sameFile(p)(siblings); !errors.Is(err, errFileMissing) {
		t.Errorf("legacy renewal picked an ambiguous basename: %v", err)
	}
}

func TestProviderClaimCredentialEchoDoesNotGrantOwnership(t *testing.T) {
	db := store.OpenTest(t)
	cfg := config.DebridProvider{ID: "account", Kind: config.DebridAllDebrid, Enabled: true, APIKey: responseCanary}
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("an unsafe receipt attempted a provider request")
		return nil, errors.New("network blocked in fixture")
	})}
	svc := NewService(config.Debrid{Providers: []config.DebridProvider{cfg}}, Options{
		DB: db, ProviderOptions: ProviderOptions{HTTPClient: client},
	})
	t.Cleanup(svc.Close)
	e := svc.active()[0]
	claim := svc.claimScope(e, testHash, false, true).begin()
	claim.send(t.Context())
	claim.ack(claimAnswer{itemID: url.QueryEscape(responseCanary), itemKind: itemTorrent,
		origin: originCreated, proof: proofStrong})
	svc.Close()
	var state, id, proof, evidence string
	if err := db.QueryRow(`SELECT state, item_id, proof, evidence FROM debrid_claims WHERE claim_id=?`, claim.id).
		Scan(&state, &id, &proof, &evidence); err != nil {
		t.Fatal(err)
	}
	if state != claimUnclear || id != "" || proof == proofStrong || providerCredentialEcho(responseCanary, evidence) {
		t.Fatal("unsafe receipt persisted or granted ownership")
	}
}

func TestProviderMediaRequestContract(t *testing.T) {
	fixtures := map[string]struct{ route, authQuery string }{
		config.DebridRealDebrid: {"https://42.download.real-debrid.com/d/opaque-link/Movie.mkv", ""},
		config.DebridTorBox:     {"https://nexus-001.wnam.tb-cdn.io/123/01234567-89ab-cdef-0123-456789abcdef?token=", "token"},
		config.DebridTorrin:     {"https://cdn.torrin.app/download/opaque-link/Movie.mkv", ""},
		config.DebridAllDebrid:  {"https://n1.alldebrid.com/dl/opaque-link/Movie.mkv", ""},
		config.DebridPremiumize: {"https://cdn.premiumize.me/file/opaque-link/Movie.mkv?sig=media-signature", ""},
		config.DebridDebridLink: {"https://cdn.debrid-link.com/d/opaque-link/Movie.mkv", ""},
		config.DebridOffcloud:   {"https://files.offcloud.com/cloud/download/opaque-link/Movie.mkv", ""},
		config.DebridDebridge:   {"https://debridge.example.com/streams/opaque-link?signature=media-signature", ""},
		config.DebridEasyDebrid: {"https://cdn.easydebrid.com/download/opaque-link?signature=media-signature", ""},
		config.DebridDebrider:   {"https://debrider.app" + debriderPath + testHash + "/Movie.mkv", "api_key"},
	}
	for _, kind := range config.DebridKinds {
		t.Run(kind, func(t *testing.T) {
			f, ok := fixtures[kind]
			if !ok {
				t.Fatal("missing media contract")
			}
			const mediaByte = "a"
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				echo := providerCredentialEcho(responseCanary, r.URL.String())
				if echo != (f.authQuery != "") || f.authQuery != "" && r.URL.Query().Get(f.authQuery) != responseCanary ||
					r.Header.Get("Authorization") != "" || r.Header.Get("Referer") != "" || r.Header.Get("Range") != "bytes=0-0" {
					t.Error("incorrect provider media request")
				}
				return &http.Response{StatusCode: http.StatusPartialContent, Header: http.Header{"Content-Range": {"bytes 0-0/1"}},
					ContentLength: 1, Request: r, Body: io.NopCloser(strings.NewReader(mediaByte))}, nil
			})}
			e := NewEngine(nil, EngineOptions{HTTPClient: client, HedgeClient: client})
			defer e.Close()
			ctx := context.WithValue(t.Context(), providerMediaKey{}, mediaRoute{key: kind})
			ctx = context.WithValue(ctx, providerMediaCredentialKey{}, responseCanary)
			if kind == config.DebridTorBox {
				ctx = context.WithValue(ctx, torBoxTokenTargetKey{}, f.route)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.route, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", "bytes=0-0")
			resp, err := e.doMediaRequest(client, req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusPartialContent || string(body) != mediaByte ||
				providerCredentialEcho(responseCanary, resp.Request.URL.String()) {
				t.Fatal("media byte did not reach the relay safely")
			}
		})
	}
}
