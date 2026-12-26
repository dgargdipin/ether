package subtitles

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// Declared sidecars are listed as external tracks with the label and format
// the source gave them. A track without a format is SubRip, as before.
func TestEnrichListsAddonSidecarsWithLabelAndFormat(t *testing.T) {
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seal := func(lang, link string) string {
		ref, err := sealer.SealField("https://media.example\n"+lang+"\n"+link, core.AddonSubtitleSealContext)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	svc := New(Options{CacheDir: t.TempDir(), AddonSubtitleSealer: sealer})
	res := &core.Resolution{Release: core.Release{Name: "Lesson", AddonSubtitles: []core.AddonSubtitle{
		{Language: "en", Label: "English (CC)", Codec: "srt", Reference: seal("en", "https://media.example/a.en.srt")},
		{Language: "zh-cn", Codec: "webvtt", Forced: true, Reference: seal("zh-cn", "https://media.example/a.zh.vtt")},
		{Language: "fr", Reference: seal("fr", "https://media.example/a.fr.srt")},
	}}}
	info := &core.MediaInfo{Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "h264"}}}
	svc.Enrich(context.Background(), &core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Lesson"}, &core.User{ID: 1}, res, nil, info)
	var subs []core.StreamInfo
	for _, s := range info.Streams {
		if s.Type == "subtitle" {
			subs = append(subs, s)
		}
	}
	want := []core.StreamInfo{
		{Language: "en", Title: "English (CC)", Codec: "srt"},
		{Language: "zh-cn", Codec: "webvtt", Forced: true},
		{Language: "fr", Codec: "srt"},
	}
	if len(subs) != len(want) {
		t.Fatalf("subtitle tracks = %+v", subs)
	}
	for i, w := range want {
		got := subs[i]
		if got.Language != w.Language || got.Title != w.Title || got.Codec != w.Codec || got.Forced != w.Forced || !got.External || got.ExternalURL == "" {
			t.Fatalf("track %d = %+v, want %+v", i, got, w)
		}
	}
}

// Plugin subtitle files are fetched with the destination policy the plugin's
// authorizer returns, checked again on every redirect hop. A payload with no
// plugin keeps the add-on rule: public hosts only, unless on its own origin.
func TestAddonSubtitleFetchPolicy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hop.srt" {
			http.Redirect(w, r, "http://public-other.example/x.srt", http.StatusFound)
			return
		}
		if r.URL.Path == "/big.srt" {
			w.Write(bytes.Repeat([]byte("x"), maxSubtitleBytes+1))
			return
		}
		io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nServed "+r.Host+"\n\n")
	}))
	t.Cleanup(srv.Close)
	addrs := map[string]netip.Addr{
		"granted.example":      netip.MustParseAddr("10.0.0.5"),
		"lan.example":          netip.MustParseAddr("10.0.0.6"),
		"public.example":       netip.MustParseAddr("93.184.216.34"),
		"public-other.example": netip.MustParseAddr("93.184.216.35"),
		"rebind.example":       netip.MustParseAddr("127.0.0.1"),
	}
	guard := &safefetch.Guard{
		LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			if a, ok := addrs[host]; ok {
				return []netip.Addr{a}, nil
			}
			return nil, errors.New("no such host")
		},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := New(Options{CacheDir: t.TempDir(), AddonSubtitleSealer: sealer})
	svc.addonClient = guard.Client(&http.Client{Timeout: 5 * time.Second})
	var asked []string
	svc.SetPluginURLAuthorizer(func(ctx context.Context, pluginID string, u *url.URL) (context.Context, error) {
		asked = append(asked, u.Host)
		if pluginID != "lan.plugin" {
			return ctx, errors.New("outside the grants")
		}
		switch u.Hostname() {
		case "granted.example":
			return safefetch.WithTrustedHosts(ctx, []string{"granted.example"}), nil
		case "rebind.example", "public.example":
			// A granted public host is not trusted for private addresses.
			return ctx, nil
		}
		return ctx, errors.New("outside the grants")
	})
	open := func(payload string) (string, error) {
		t.Helper()
		ref, err := sealer.SealField(payload, core.AddonSubtitleSealContext)
		if err != nil {
			t.Fatal(err)
		}
		rc, _, err := svc.OpenFormat(addonSubtitlePrefix+base64.RawURLEncoding.EncodeToString([]byte(ref)), "srt")
		if err != nil {
			return "", err
		}
		defer rc.Close()
		body, err := io.ReadAll(rc)
		return string(body), err
	}
	// A granted private host is fetched under the grant's trusted hosts.
	if body, err := open(PluginSubtitlePayload("lan.plugin", "en", "http://granted.example/a.srt")); err != nil || !strings.Contains(body, "Served granted.example") {
		t.Fatalf("granted host: %q, %v", body, err)
	}
	// A sealed private host outside the grants is refused at fetch time.
	if body, err := open(PluginSubtitlePayload("lan.plugin", "en", "http://lan.example/b.srt")); err == nil {
		t.Fatalf("ungranted private host: %q", body)
	}
	// A granted public name that resolves to loopback is refused at dial time.
	if body, err := open(PluginSubtitlePayload("lan.plugin", "en", "http://rebind.example/r.srt")); err == nil {
		t.Fatalf("granted name resolving to loopback: %q", body)
	}
	// A granted file larger than the subtitle size cap is refused.
	if body, err := open(PluginSubtitlePayload("lan.plugin", "en", "http://public.example/big.srt")); err == nil {
		t.Fatalf("oversized file: %d bytes", len(body))
	}
	// A redirect hop outside the grants is refused, even to a public host.
	asked = nil
	if body, err := open(PluginSubtitlePayload("lan.plugin", "en", "http://granted.example/hop.srt")); err == nil {
		t.Fatalf("redirect outside the grants followed: %q", body)
	}
	if len(asked) != 2 || asked[1] != "public-other.example" {
		t.Fatalf("authorizer asked for %v, want the start and the hop", asked)
	}
	// With no plugin, a public host needs no grant; a private one is refused.
	if body, err := open("https://addon.example\nen\nhttp://public.example/c.srt"); err != nil || !strings.Contains(body, "Served public.example") {
		t.Fatalf("public add-on file: %q, %v", body, err)
	}
	if body, err := open("https://addon.example\nen\nhttp://lan.example/d.srt"); err == nil {
		t.Fatalf("private add-on file: %q", body)
	}
	// Without an authorizer, plugin files are not fetched at all.
	svc.SetPluginURLAuthorizer(nil)
	if body, err := open(PluginSubtitlePayload("lan.plugin", "en", "http://granted.example/e.srt")); err == nil {
		t.Fatalf("fetched without an authorizer: %q", body)
	}
}
