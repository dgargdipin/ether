package debrid

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// TestHTTPSourceDirectURL covers the source-layer half of direct delivery
// (server.mediaDelivery = "redirect"): which route a player may be sent to in
// Ether's place, and what it is handed. A link Ether itself would refuse to
// follow, or one the engine is about to regenerate, must not leave the
// process — a player has no way to ask for a new one.
func TestHTTPSourceDirectURL(t *testing.T) {
	// A provider-signed link: its query is part of the signature, so it
	// carries an escaped character the answer must not re-encode.
	const (
		signedURL  = "https://cdn.example/dl/9182/Movie.2024.1080p.mkv?r=2&sig=a%2Bb%3Dc"
		signedEdge = "cdn.example"
		providerID = "torbox-0" // Payload.Provider holds the config id, not the label
	)

	// DirectURL asks the engine's service whether the link is still fresh,
	// so the file needs a live Engine over a real Service (its own clock).
	h := newHarness(t, 1<<20, config.DebridTorBox)
	eng := NewEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), HedgeDelay: 0, BlockSize: testBlock, Logger: h.svc.log})
	t.Cleanup(func() { eng.Close() })

	fresh := time.Now().Add(time.Hour)

	cases := []struct {
		name string
		pl   Payload
		// closed is the file's released flag, read under f.mu like pl is.
		closed  bool
		expired bool
		want    bool
		// edge is the expected Edge host of an accepted link.
		edge string
	}{
		{
			name: "TorBox uses server delivery",
			pl:   Payload{Kind: config.DebridTorBox, Provider: providerID, URL: signedURL, Expires: fresh},
		},
		{
			name: "legacy TorBox token URL stays on the server",
			pl: Payload{Kind: config.DebridTorBox, Provider: providerID,
				URL: "https://nexus-001.wnam.tb-cdn.io/file?token=" + url.QueryEscape(responseCanary), Expires: fresh},
		},
		{
			name: "authenticated TorBox relay payload stays on the server",
			pl: Payload{Kind: config.DebridTorBox, Provider: providerID,
				URL: "https://nexus-001.wnam.tb-cdn.io/file?token=", TorBoxTokenHost: "nexus-001.wnam.tb-cdn.io", Expires: fresh},
		},
		{
			// Service.fresh treats a payload with no recorded expiry as
			// usable, and DirectURL reports that back rather than inventing one.
			name: "no recorded expiry",
			pl:   Payload{Kind: config.DebridDebridge, Provider: "debridge-0", Redirectable: true, URL: signedURL},
			want: true, edge: signedEdge,
		},
		{
			name: "expiry beyond the engine's staleness margin",
			pl:   Payload{Kind: config.DebridDebridge, Provider: "debridge-0", Redirectable: true, URL: signedURL, Expires: time.Now().Add(2 * linkMargin)},
			want: true, edge: signedEdge,
		},
		{
			// The margin is the engine's own: inside it the link is one the
			// engine is about to regenerate, and the player would keep the old one.
			name: "expiry inside the engine's staleness margin",
			pl:   Payload{Kind: config.DebridDebridge, Provider: "debridge-0", Redirectable: true, URL: signedURL, Expires: time.Now().Add(linkMargin / 2)},
		},
		{
			name: "expired signature",
			pl:   Payload{Kind: config.DebridDebridge, Provider: "debridge-0", Redirectable: true, URL: signedURL, Expires: time.Now().Add(-time.Hour)},
		},
		{
			name:    "host rejected the link before its signed expiry",
			pl:      Payload{Kind: config.DebridDebridge, Provider: "debridge-0", Redirectable: true, URL: signedURL, Expires: fresh},
			expired: true,
		},
		{
			name: "debridge link it marked redirectable",
			pl:   Payload{Kind: config.DebridDebridge, Provider: "debridge-0", URL: "https://cdn.example/Movie.mkv?sig=1", Expires: fresh, Redirectable: true},
			want: true, edge: "cdn.example",
		},
		{
			name: "debridge link it did not mark redirectable",
			pl:   Payload{Kind: config.DebridDebridge, Provider: "debridge-0", URL: "https://cdn.example/Movie.mkv?sig=1", Expires: fresh},
		},
		{
			// Ether reads a replay edge with redirects refused; a player sent
			// there reaches a host Ether itself would not follow.
			name: "link stood on a replay edge",
			pl:   Payload{Kind: config.DebridDebridge, Provider: "debridge-0", Redirectable: true, URL: signedURL, Expires: fresh, OnReplayEdge: true},
		},
		{
			name: "other debrid provider",
			pl:   Payload{Kind: config.DebridRealDebrid, Provider: providerID, URL: signedURL, Expires: fresh},
		},
		{
			// A direct HTTP stream is read through a safefetch guard with the
			// addon's own request headers.
			name: "addon HTTP stream",
			pl:   Payload{Kind: KindHTTP, Provider: providerID, URL: signedURL, Expires: fresh},
		},
		{
			name: "plain addon stream with trailing empty fragment",
			pl:   Payload{Kind: KindHTTP, PlainAddonStream: true, Link: "https://addon.example/play", URL: "https://cdn.example/movie.mkv#"},
		},
		{
			name: "plain addon stream whose redirect chain crossed an unsafe hop",
			pl:   Payload{Kind: KindHTTP, PlainAddonStream: true, Link: "https://addon.example/play", URL: "https://cdn.example/movie.mkv", DirectRedirectUnsafe: true},
		},
		{
			name: "plugin provider",
			pl:   Payload{Kind: "plugin:torbox", Provider: providerID, URL: signedURL, Expires: fresh},
		},
		{
			name: "kind unset",
			pl:   Payload{Provider: providerID, URL: signedURL, Expires: fresh},
		},
		{
			name: "provider id unset",
			pl:   Payload{Kind: config.DebridTorBox, URL: signedURL, Expires: fresh},
		},
		{
			name: "plain http link",
			pl:   Payload{Kind: config.DebridDebridge, Provider: "debridge-0", Redirectable: true, URL: "http://x-cdn.torbox.to/dl/9182/Movie.mkv", Expires: fresh},
		},
		{
			// Credentials in the target would travel to the player's request.
			name: "link carries userinfo",
			pl:   Payload{Kind: config.DebridDebridge, Provider: "debridge-0", Redirectable: true, URL: "https://user@x-cdn.torbox.to/dl/9182/Movie.mkv", Expires: fresh},
		},
		{
			name: "link does not parse",
			pl:   Payload{Kind: config.DebridDebridge, Provider: "debridge-0", Redirectable: true, URL: "https://x-cdn torbox.to/dl/9182", Expires: fresh},
		},
		{
			name: "link empty",
			pl:   Payload{Kind: config.DebridDebridge, Provider: "debridge-0", Redirectable: true, Expires: fresh},
		},
		{
			name: "link has no host",
			pl:   Payload{Kind: config.DebridDebridge, Provider: "debridge-0", Redirectable: true, URL: "https://", Expires: fresh},
		},
		{
			name:   "file already released",
			pl:     Payload{Kind: config.DebridDebridge, Provider: "debridge-0", Redirectable: true, URL: signedURL, Expires: fresh},
			closed: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &remoteFile{e: eng, pl: tc.pl, closed: tc.closed, expiredGen: -1}
			if tc.expired {
				f.markLinkExpired(0)
			}
			got, ok := (&httpSource{f: f}).DirectURL()
			if ok != tc.want {
				t.Fatalf("DirectURL() ok = %v, want %v (link %+v)", ok, tc.want, got)
			}
			if !tc.want {
				if got != (core.DirectSourceLink{}) {
					t.Errorf("refused link = %+v, want the zero value", got)
				}
				return
			}
			provider := "TorBox"
			if tc.pl.Kind == config.DebridDebridge {
				provider = "Debridge"
			}
			want := core.DirectSourceLink{URL: tc.pl.URL, Provider: provider, Edge: tc.edge, Expires: tc.pl.Expires}
			if got != want {
				t.Errorf("DirectURL() = %+v, want %+v", got, want)
			}
		})
	}
}

func TestDirectURLRefusesUnresolvedAddonAfterForcedRefresh(t *testing.T) {
	h := newHarness(t, 1<<20, config.DebridTorBox)
	eng := NewEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), HedgeDelay: 0, BlockSize: testBlock, Logger: h.svc.log})
	t.Cleanup(func() { eng.Close() })

	pl := Payload{
		Kind:             KindHTTP,
		PlainAddonStream: true,
		Link:             "https://addon.example/resolve/item",
		URL:              "https://cdn.example/movie.mkv",
	}
	f := &remoteFile{e: eng, pl: pl, expiredGen: -1}
	if _, ok := (&httpSource{f: f}).DirectURL(); !ok {
		t.Fatal("resolved plain addon stream should be eligible before refresh")
	}

	refreshed, err := h.svc.Refresh(context.Background(), pl, true)
	if err != nil {
		t.Fatalf("Refresh(force): %v", err)
	}
	if refreshed.URL != pl.Link {
		t.Fatalf("refreshed.URL = %q, want %q", refreshed.URL, pl.Link)
	}
	f.mu.Lock()
	f.pl = refreshed
	f.gen++
	f.mu.Unlock()
	if link, ok := (&httpSource{f: f}).DirectURL(); ok {
		t.Fatalf("DirectURL() returned unresolved redirector %+v after forced refresh", link)
	}
}

func TestAdoptReplacesDebridgeRedirectableFlag(t *testing.T) {
	h := newHarness(t, 1<<20, config.DebridTorBox)
	eng := NewEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), HedgeDelay: 0, BlockSize: testBlock, Logger: h.svc.log})
	t.Cleanup(func() { eng.Close() })

	now := time.Now()
	f := &remoteFile{
		e:          eng,
		expiredGen: -1,
		pl: Payload{
			Kind:         config.DebridDebridge,
			Provider:     "debridge-0",
			URL:          "https://cdn1.example/movie.mkv?sig=1",
			Expires:      now.Add(time.Hour),
			Redirectable: true,
		},
	}
	if _, ok := (&httpSource{f: f}).DirectURL(); !ok {
		t.Fatal("initial redirectable Debridge payload should be eligible")
	}
	f.adopt(Payload{
		Kind:         config.DebridDebridge,
		Provider:     "debridge-0",
		URL:          "https://cdn2.example/movie.mkv?sig=2",
		Expires:      now.Add(2 * time.Hour),
		Redirectable: false,
	})
	if link, ok := (&httpSource{f: f}).DirectURL(); ok {
		t.Fatalf("DirectURL() = %+v after adopting non-redirectable payload, want false", link)
	}
}

func TestHTTPSourceDirectPlayURL(t *testing.T) {
	const (
		host       = "nexus-001.wnam.tb-cdn.io"
		providerID = "torbox-0"
	)
	db := store.OpenTest(t)
	account := config.DebridProvider{ID: providerID, Kind: config.DebridTorBox, Enabled: true, APIKey: responseCanary}
	cfg := config.Debrid{CachedOnly: true, Providers: []config.DebridProvider{account}}
	svc := NewService(cfg, Options{DB: db, ProviderLinkKey: []byte("synthetic direct-play key")})
	t.Cleanup(svc.Close)
	eng := NewEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), HedgeDelay: 0, BlockSize: testBlock, Logger: svc.log})
	t.Cleanup(func() { eng.Close() })

	fresh := time.Now().Add(time.Hour)
	stripped := "https://" + host + "/file?z=b%2Bz&token=&order=a"
	restored := "https://" + host + "/file?z=b%2Bz&token=" + url.QueryEscape(responseCanary) + "&order=a"
	proven := Payload{
		Kind:            config.DebridTorBox,
		Provider:        providerID,
		URL:             stripped,
		TorBoxTokenHost: host,
		Expires:         fresh,
	}
	svc.attestProviderLink(newTorBox(responseCanary, ProviderOptions{}), &proven)
	if !svc.hasProviderLinkProof(proven) {
		t.Fatal("failed to attest synthetic TorBox token payload")
	}

	cases := []struct {
		name    string
		pl      Payload
		wantOK  bool
		wantURL string
		wantRed bool
	}{
		{
			name:    "TorBox non-token URL stays server-relayed on DirectURL and allowed on DirectPlayURL",
			pl:      Payload{Kind: config.DebridTorBox, Provider: providerID, URL: "https://" + host + "/plain.mkv?sig=1", Expires: fresh},
			wantOK:  true,
			wantURL: "https://" + host + "/plain.mkv?sig=1",
		},
		{
			name:    "TorBox proven token URL restores credential in memory only",
			pl:      proven,
			wantOK:  true,
			wantURL: restored,
		},
		{
			name: "TorBox token URL without proof refused",
			pl: Payload{
				Kind:            config.DebridTorBox,
				Provider:        providerID,
				URL:             stripped,
				TorBoxTokenHost: host,
				Expires:         fresh,
			},
		},
		{
			name: "TorBox token URL without recorded host refused",
			pl: Payload{
				Kind:              config.DebridTorBox,
				Provider:          providerID,
				URL:               stripped,
				ProviderLinkProof: proven.ProviderLinkProof,
				Expires:           fresh,
			},
		},
		{
			name: "TorBox replay edge refused",
			pl: func() Payload {
				p := proven
				p.OnReplayEdge = true
				return p
			}(),
		},
		{
			name: "TorBox expired URL refused",
			pl: func() Payload {
				p := proven
				p.Expires = time.Now().Add(-time.Minute)
				return p
			}(),
		},
		{
			name: "non-redirectable Debridge refused",
			pl:   Payload{Kind: config.DebridDebridge, Provider: "debridge-0", URL: "https://cdn.example/m.mkv?sig=1", Expires: fresh},
		},
		{
			name:    "redirectable Debridge delegated to DirectURL",
			pl:      Payload{Kind: config.DebridDebridge, Provider: "debridge-0", Redirectable: true, URL: "https://cdn.example/m.mkv?sig=1", Expires: fresh},
			wantOK:  true,
			wantURL: "https://cdn.example/m.mkv?sig=1",
			wantRed: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &remoteFile{e: eng, pl: tc.pl, expiredGen: -1}
			src := &httpSource{f: f}
			if _, ok := src.DirectURL(); ok != tc.wantRed {
				t.Fatalf("DirectURL() ok = %v, want %v", ok, tc.wantRed)
			}
			got, ok := src.DirectPlayURL()
			if ok != tc.wantOK {
				t.Fatalf("DirectPlayURL() ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if got.URL != tc.wantURL {
				t.Fatalf("DirectPlayURL().URL mismatch")
			}
			if f.pl.URL != tc.pl.URL {
				t.Fatal("DirectPlayURL() mutated stored payload URL")
			}
		})
	}
}
