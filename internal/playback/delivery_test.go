package playback

import (
	"context"
	"encoding/base64"
	"errors"
	"net/netip"
	"net/url"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// providerURL is the signed provider link a fake delivery source hands out.
// Its shape mirrors what internal/debrid reports for a TorBox route.
const providerURL = "https://nexus-001.example/dld/token123"

// deliverySource is a fake source that also names the provider's own URL for
// the same bytes, the way a debrid http source does (core.DirectURLSource). It
// embeds the concrete *fakeSource, not core.MediaSource, so every other source
// interface the playback layer asserts on is still promoted.
type deliverySource struct {
	*fakeSource
	link        *core.DirectSourceLink
	relayReason string
}

func (s *deliverySource) DirectURL() (core.DirectSourceLink, bool) {
	if s.relayReason != "" {
		return core.DirectSourceLink{}, false
	}
	if s.link != nil {
		return *s.link, true
	}
	return core.DirectSourceLink{URL: providerURL, Provider: "TorBox", Edge: "nexus-001.example"}, true
}

func (s *deliverySource) MediaRelayReason() string { return s.relayReason }

// deliveryEngine opens every release with a deliverySource.
type deliveryEngine struct {
	*fakeEngine
	link        *core.DirectSourceLink
	relayReason string
}

func (e *deliveryEngine) Open(ctx context.Context, releaseID string, nzb []byte) (core.MediaSource, error) {
	src, err := e.fakeEngine.Open(ctx, releaseID, nzb)
	if err != nil {
		return nil, err
	}
	fs, ok := src.(*fakeSource)
	if !ok {
		return src, nil
	}
	return &deliverySource{fakeSource: fs, link: e.link, relayReason: e.relayReason}, nil
}

func deliveryTestValidator(allowedHosts ...string) func(context.Context, string) error {
	allowed := make(map[string]bool, len(allowedHosts))
	for _, host := range allowedHosts {
		allowed[host] = true
	}
	g := &safefetch.Guard{
		LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			if allowed[host] {
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			}
			return nil, safefetch.ErrBlocked
		},
	}
	return g.ValidatePublicURL
}

// deliveryHarness wires the playback fakes so that every source they open can
// be redirected to, which is the precondition the gate is asked about.
func deliveryHarness(t *testing.T, rels []*fakeRelease, ids []string, extra ...harnessOpt) *harness {
	t.Helper()
	setup := func(h *harness, opts *Options) {
		h.testEngine = &deliveryEngine{fakeEngine: h.engine}
		opts.ValidatePublicURL = deliveryTestValidator("nexus-001.example", "media.example")
		// Pin the fixture's route so neither a policy change elsewhere nor the
		// machine's HTTPS_PROXY changes a direct-delivery test.
		opts.DeliveryOutboundPolicy = deliveryTestPolicy(config.OutboundDirect)
	}
	return newHarness(t, rels, ids, append([]harnessOpt{setup}, extra...)...)
}

func deliveryTestPolicy(proxy string) func() egress.Policy {
	policy := egress.PolicyFrom(config.Outbound{Rules: []config.OutboundRule{
		{Host: "nexus-001.example", Proxy: proxy},
		{Host: "media.example", Proxy: proxy},
	}})
	return func() egress.Policy { return policy }
}

// tsRelease is a fake MPEG-TS file: the fake probe reports container "mpegts"
// for a name ending in .ts.
func tsRelease(id string, size int64, dur time.Duration) *fakeRelease {
	return &fakeRelease{ID: id, Name: id + ".ts", Size: size, Duration: dur}
}

// relayKeepsServing reports whether the relay would still answer the client's
// original byte coordinates for this session (the 206 path in serve.go).
func relayKeepsServing(sess *session) bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.directRangeCompatibleLocked()
}

// A redirected read never passes a byte through Ether, so the answer must also
// carry the two marks a relayed read makes: the direct-play decision and the
// media touch. A session on its adopted generation whose source has a live
// provider link is exactly the session that may be redirected.
func TestDirectDeliveryAnswersAdoptedGeneration(t *testing.T) {
	t.Parallel()
	h := deliveryHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second), mkv("B", 100_000, 100*time.Second)}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "c1")

	// The playback layer records no decision of its own during Prepare: the
	// frontend's SetDecision does. So the direct-play decision below can only
	// have come from DirectDelivery's own mark.
	before, ok := h.m.Session(ps.ID)
	if !ok {
		t.Fatal("prepared session missing")
	}
	if before.Decision == core.DecisionDirectPlay {
		t.Fatalf("test premise: decision was already %q before the redirect", before.Decision)
	}
	if before.RequiresRemux {
		t.Fatal("test premise: a fresh session owes the client a remux")
	}
	// The harness clock is frozen, so advancing it makes the touch observable.
	h.clock.Advance(30 * time.Second)

	link, ok := h.m.MediaRedirect(context.Background(), ps.ID, true, false, "")
	if !ok {
		t.Fatal("DirectDelivery refused a session still on its adopted generation")
	}
	if link.URL != providerURL || link.Provider != "TorBox" || link.Edge != "nexus-001.example" {
		t.Fatalf("link = %+v, want the provider URL, provider and edge", link)
	}

	snap, ok := h.m.Session(ps.ID)
	if !ok {
		t.Fatal("session vanished after the redirect")
	}
	if snap.Decision != core.DecisionDirectPlay {
		t.Fatalf("decision after redirect = %q, want %q: a redirected read is a direct play", snap.Decision, core.DecisionDirectPlay)
	}
	if !snap.LastActive.Equal(h.clock.Now()) {
		t.Fatalf("last active = %v, want the touched %v: a redirected session must not age out", snap.LastActive, h.clock.Now())
	}
	if sess := h.m.lookup(ps.ID); !relayKeepsServing(sess) {
		t.Fatal("the same session cannot even be relayed: the fixture, not the gate, is at fault")
	}
}

// B: a read that names no live session has nothing to redirect.
func TestDirectDeliveryUnknownSession(t *testing.T) {
	t.Parallel()
	h := deliveryHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "c1")

	for _, id := range []string{"", "nope", ps.ID + "-x"} {
		if link, ok := h.m.MediaRedirect(context.Background(), id, true, false, ""); ok || link.URL != "" {
			t.Fatalf("DirectDelivery(%q) = %+v, %v; want the zero link and !ok", id, link, ok)
		}
	}
}

// C: a source with no provider URL of its own — Usenet, an addon that needs
// its own request headers — has nothing to redirect to, yet relays fine.
func TestDirectDeliveryNeedsDirectURLSource(t *testing.T) {
	t.Parallel()
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second), mkv("B", 100_000, 100*time.Second)}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "c1")

	if _, isDirect := ps.Source.(core.DirectURLSource); isDirect {
		t.Fatal("test premise: the unwrapped fixture source answers DirectURL")
	}
	if link, ok := h.m.MediaRedirect(context.Background(), ps.ID, true, false, ""); ok || link.URL != "" {
		t.Fatalf("DirectDelivery = %+v, %v; want the zero link and !ok", link, ok)
	}
	if !relayKeepsServing(h.m.lookup(ps.ID)) {
		t.Fatal("the relay must still serve a source it cannot redirect")
	}
}

func TestDirectDeliveryExplainsServerRoute(t *testing.T) {
	const reason = "TorBox files always play through Ether."
	h := deliveryHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second)}, []string{"A"}, func(h *harness, opts *Options) {
		h.testEngine = &deliveryEngine{fakeEngine: h.engine, relayReason: reason}
	})
	ps := h.prepare(owner, movieKey, "c1")
	if link, ok := h.m.MediaRedirect(t.Context(), ps.ID, true, false, "bytes=0-4095"); ok || link.URL != "" {
		t.Fatal("the server-routed file unexpectedly redirected")
	}
	s := h.m.lookup(ps.ID)
	if !relayKeepsServing(s) {
		t.Fatal("the remote viewer cannot use the server route")
	}
	s.mu.Lock()
	actual := s.mediaDeliveryReason
	s.mu.Unlock()
	if actual != "Relay: "+reason {
		t.Fatalf("delivery reason = %q", actual)
	}
}

// An equal-size MPEG-TS replacement starts a new file representation.
// Both the relay and redirect must refuse the original byte coordinates.
func TestDirectDeliveryRefusedAfterTSSwap(t *testing.T) {
	t.Parallel()
	const size = 100_000
	a := tsRelease("A", size, 100*time.Second)
	b := tsRelease("B", size, 100*time.Second)
	h := deliveryHarness(t, []*fakeRelease{a, b}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "c1")
	sess := h.m.lookup(ps.ID)

	// The baseline: on the adopted .ts generation the redirect is answered, so
	// a later refusal cannot be blamed on the container or on a missing link.
	if _, ok := h.m.MediaRedirect(context.Background(), ps.ID, true, false, ""); !ok {
		t.Fatal("DirectDelivery refused the original .ts generation")
	}

	if _, err := h.m.Failover(context.Background(), ps.ID, 12*time.Second); err != nil {
		t.Fatalf("failover onto a same-size .ts release: %v", err)
	}
	swapped, ok := h.m.Session(ps.ID)
	if !ok {
		t.Fatal("session vanished after the failover")
	}
	if swapped.Resolution == nil || swapped.Resolution.Release.ID != "B" {
		t.Fatalf("release after failover = %+v, want B", swapped.Resolution)
	}
	if !swapped.RequiresRemux {
		t.Fatal("TS replacement did not require a fresh playback decision")
	}

	if relayKeepsServing(sess) {
		t.Fatal("the relay accepted stale byte coordinates after a TS swap")
	}
	// The replacement has a valid provider link.
	if src, direct := swapped.Source.(core.DirectURLSource); !direct {
		t.Fatal("test premise: the swapped-in .ts source has no provider URL")
	} else if _, ok := src.DirectURL(); !ok {
		t.Fatal("test premise: the swapped-in .ts source's provider URL is dead")
	}
	if sess := h.m.lookup(ps.ID); sess.cur == sess.virtualGen {
		t.Fatal("test premise: the session is still on its adopted generation")
	}
	if link, ok := h.m.MediaRedirect(context.Background(), ps.ID, true, false, ""); ok {
		t.Fatalf("DirectDelivery answered with %+v after a TS swap", link)
	}
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux})
	if relayKeepsServing(sess) {
		t.Fatal("the relay accepted stale byte coordinates after remux started")
	}
}

// The relay also fences the original byte coordinates after a Matroska swap.
func TestDirectDeliveryRefusedAfterMatroskaFailover(t *testing.T) {
	t.Parallel()
	const size = 100_000
	h := deliveryHarness(t, []*fakeRelease{mkv("A", size, 100*time.Second), mkv("B", size, 100*time.Second)}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "c1")

	if _, ok := h.m.MediaRedirect(context.Background(), ps.ID, true, false, ""); !ok {
		t.Fatal("DirectDelivery refused the adopted .mkv generation")
	}
	if _, err := h.m.Failover(context.Background(), ps.ID, 12*time.Second); err != nil {
		t.Fatalf("failover onto a same-size .mkv release: %v", err)
	}
	swapped, ok := h.m.Session(ps.ID)
	if !ok {
		t.Fatal("session vanished after the failover")
	}
	if swapped.Resolution == nil || swapped.Resolution.Release.ID != "B" {
		t.Fatalf("release after failover = %+v, want B", swapped.Resolution)
	}
	if link, ok := h.m.MediaRedirect(context.Background(), ps.ID, true, false, ""); ok {
		t.Fatalf("DirectDelivery answered with %+v after a Matroska failover", link)
	}
	if !swapped.RequiresRemux {
		t.Fatal("premise: a Matroska direct-play failover should owe the client a remux")
	}
	if relayKeepsServing(h.m.lookup(ps.ID)) {
		t.Fatal("premise: Matroska is not spliceable, so the relay must refuse this session too")
	}
}

func TestRedirectRetryRelaysSessionAndQuarantinesHost(t *testing.T) {
	h := deliveryHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second)}, []string{"A"})
	ctx := context.Background()
	first := h.prepare(owner, movieKey, "first")
	read := func(id string, preview bool) bool {
		_, ok := h.m.MediaRedirect(ctx, id, true, preview, "bytes=0-")
		return ok
	}
	if !read(first.ID, true) || !read(first.ID, false) {
		t.Fatal("initial range should redirect after the authorization hop")
	}
	if read(first.ID, false) {
		t.Fatal("the first retry should relay")
	}
	second := h.prepare(owner, movieKey, "second")
	if read(first.ID, false) || read(second.ID, false) {
		t.Fatal("subsequent session reads and another viewer of that host should relay")
	}
}

// No byte of a redirected play passes through Ether, so the session itself has
// to say that the player was sent to the source.
func TestSnapshotReportsSourceRedirect(t *testing.T) {
	h := deliveryHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second)}, []string{"A"})
	redirected := func(id string) bool {
		t.Helper()
		ps, ok := h.m.Session(id)
		if !ok {
			t.Fatal("session is gone")
		}
		if ps.BytesServed != 0 {
			t.Fatalf("redirected play counted %d bytes", ps.BytesServed)
		}
		return ps.SourceRedirected
	}
	redirect := func(id string, preview bool) bool {
		_, ok := h.m.MediaRedirect(context.Background(), id, true, preview, "bytes=0-")
		return ok
	}

	played := h.prepare(owner, movieKey, "played")
	if redirected(played.ID) {
		t.Fatal("a prepared session was never redirected")
	}
	if !redirect(played.ID, true) || redirected(played.ID) {
		t.Fatal("the authorization hop hands out no link")
	}
	if !redirect(played.ID, false) || !redirected(played.ID) {
		t.Fatal("the player was sent to the source")
	}
	h.m.PlaybackProgress(owner.ID, "played", movieKey, 5*time.Second, "playing")
	if !h.m.RedirectFailed(played.ID) || !redirected(played.ID) {
		t.Fatal("a later failure does not undo what was already played")
	}
}

func TestSnapshotForgetsRedirectThatNeverPlayed(t *testing.T) {
	h := deliveryHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "c1")
	if _, ok := h.m.MediaRedirect(context.Background(), ps.ID, true, false, "bytes=0-"); !ok {
		t.Fatal("initial MediaRedirect failed")
	}
	if _, ok := h.m.MediaRedirect(context.Background(), ps.ID, true, false, "bytes=0-"); ok {
		t.Fatal("the retry should relay")
	}
	if got, _ := h.m.Session(ps.ID); got == nil || got.SourceRedirected {
		t.Fatalf("an abandoned redirect is not delivery: %+v", got)
	}
}

func TestAddonDeliveryRefusesConfiguredCredentials(t *testing.T) {
	nonJSONB64 := base64.RawStdEncoding.EncodeToString([]byte("rd_key=nonjson-secret|sort=size"))
	stdB64WithSlash := base64.StdEncoding.EncodeToString([]byte(`{"tok":"slash?secret>>1"}`))
	shiftedBlob := base64.RawURLEncoding.EncodeToString([]byte(`{"key":"provider-secret"}`))
	escapedStdBlob := url.PathEscape(base64.StdEncoding.EncodeToString([]byte(`{"a":"??provider-secret"}`)))

	cfg := config.Config{
		Indexers: []config.Indexer{
			{Kind: config.IndexerKindStremio, URL: "https://addon.example/mode=video%7Ckey=manifest-secret/manifest.json"},
			{Kind: config.IndexerKindStremio, URL: "https://tenant-secret-42.addon.example/manifest.json"},
			{Kind: config.IndexerKindStremio, URL: "https://addon.example/" + nonJSONB64 + "/manifest.json"},
			{Kind: config.IndexerKindStremio, URL: "https://addon.example/" + url.PathEscape(stdB64WithSlash) + "/manifest.json"},
		},
		Debrid: config.Debrid{Providers: []config.DebridProvider{{APIKey: "provider-secret"}}},
	}
	extraURLs := []string{"https://plugin-addon.example/cfg=plugin-install-secret/manifest.json"}
	extraSecrets := []string{"plugin-sealed-secret"}

	for _, target := range []string{
		"https://media.example/manifest-secret/movie.mkv",
		"https://media.example/provider%252Dsecret/movie.mkv",
		"https://media.example/PROVIDER-SECRET/movie.mkv",
		"https://media.example/" + shiftedBlob + "/movie.mkv",
		"https://media.example/" + escapedStdBlob + "/movie.mkv",
		"https://tenant-secret-42.addon.example/movie.mkv",
		"https://media.example/tenant-secret-42/movie.mkv",
		"https://media.example/nonjson-secret/movie.mkv",
		"https://media.example/slash%3Fsecret%3E%3E1/movie.mkv",
		"https://media.example/plugin-install-secret/movie.mkv",
		"https://media.example/plugin-sealed-secret/movie.mkv",
		"https://media.example/public/movie.mkv#",
	} {
		if !sensitiveAddonURLWith(target, cfg, extraURLs, extraSecrets) {
			t.Errorf("sensitiveAddonURLWith(%q) = false, want true", target)
		}
	}
	if sensitiveAddonURLWith("https://media.example/public/movie.mkv", cfg, extraURLs, extraSecrets) {
		t.Fatal("a clean final URL should remain eligible")
	}
}

func TestMediaRedirectFailClosedOnAddonSecretsError(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second)}, []string{"A"}, func(h *harness, opts *Options) {
		h.testEngine = &deliveryEngine{
			fakeEngine: h.engine,
			link:       &core.DirectSourceLink{URL: "https://media.example/public/movie.mkv", Provider: "Stremio", Edge: "media.example", Addon: true},
		}
		opts.ValidatePublicURL = deliveryTestValidator("media.example")
		opts.DeliveryOutboundPolicy = deliveryTestPolicy(config.OutboundDirect)
	})
	h.m.deps.AddonSecrets = func(context.Context) ([]string, []string, error) {
		return nil, nil, errors.New("db unavailable")
	}
	ps := h.prepare(owner, movieKey, "c1")
	if link, ok := h.m.MediaRedirect(context.Background(), ps.ID, true, false, ""); ok || link.URL != "" {
		t.Fatalf("MediaRedirect = %+v, %v; want relay on AddonSecrets error", link, ok)
	}
}

func TestMediaRedirectBlocksPrivateProviderDestination(t *testing.T) {
	for _, target := range []string{
		"https://127.0.0.1/dld/token123",
		"https://169.254.169.254/latest/meta-data/",
	} {
		h := newHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second)}, []string{"A"}, func(h *harness, opts *Options) {
			h.testEngine = &deliveryEngine{
				fakeEngine: h.engine,
				link:       &core.DirectSourceLink{URL: target, Provider: "TorBox", Edge: "127.0.0.1"},
			}
			opts.ValidatePublicURL = deliveryTestValidator("nexus-001.example")
			opts.DeliveryOutboundPolicy = deliveryTestPolicy(config.OutboundDirect)
		})
		ps := h.prepare(owner, movieKey, "c1")
		if link, ok := h.m.MediaRedirect(context.Background(), ps.ID, true, false, ""); ok || link.URL != "" {
			t.Fatalf("MediaRedirect(%q) = %+v, %v; want private destination refused", target, link, ok)
		}
	}
}

func TestMediaRedirectEnforcesLimitsAndProxyInRedirectMode(t *testing.T) {
	t.Run("bandwidth limit relays in redirect mode", func(t *testing.T) {
		h := deliveryHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second)}, []string{"A"})
		cfg := h.m.config()
		cfg.Server.MediaDelivery = config.DeliveryRedirect
		cfg.Transcode.RemoteMaxBitrateKbps = 8000
		h.m.SetConfig(cfg)
		ps := h.prepare(owner, movieKey, "c1")
		if _, ok := h.m.MediaRedirect(context.Background(), ps.ID, true, false, ""); ok {
			t.Fatal("MediaRedirect bypassed RemoteMaxBitrateKbps in redirect mode")
		}
	})

	t.Run("outbound proxy relays in redirect mode", func(t *testing.T) {
		h := deliveryHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second)}, []string{"A"}, func(_ *harness, opts *Options) {
			opts.DeliveryOutboundPolicy = deliveryTestPolicy("http://proxy.internal:8080")
		})
		cfg := h.m.config()
		cfg.Server.MediaDelivery = config.DeliveryRedirect
		h.m.SetConfig(cfg)
		ps := h.prepare(owner, movieKey, "c1")
		if _, ok := h.m.MediaRedirect(context.Background(), ps.ID, true, false, ""); ok {
			t.Fatal("MediaRedirect bypassed outbound proxy in redirect mode")
		}
	})
}

func TestRedirectFailedDoesNotEmitDirectPlayOnTranscode(t *testing.T) {
	h := deliveryHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "c1")
	if _, ok := h.m.MediaRedirect(context.Background(), ps.ID, true, false, "bytes=0-"); !ok {
		t.Fatal("initial MediaRedirect failed")
	}
	sess := h.m.lookup(ps.ID)
	sess.mu.Lock()
	sess.decision = core.DecisionTranscode
	sess.mediaDeliveryReason = "transcoding"
	sess.mu.Unlock()

	if !h.m.RedirectFailed(ps.ID) {
		t.Fatal("RedirectFailed returned false")
	}
	sess.mu.Lock()
	reason := sess.mediaDeliveryReason
	sess.mu.Unlock()
	if reason != "transcoding" {
		t.Fatalf("mediaDeliveryReason = %q, want %q (must not emit DecisionDirectPlay on transcode)", reason, "transcoding")
	}
}

func TestMediaRedirectRequiresPlainHTTPSDestination(t *testing.T) {
	for _, target := range []string{
		"http://nexus-001.example/dld/token123",
		"https://user:secret@nexus-001.example/dld/token123",
		"https:///missing-host/file.mkv",
	} {
		h := newHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second)}, []string{"A"}, func(h *harness, opts *Options) {
			h.testEngine = &deliveryEngine{
				fakeEngine: h.engine,
				link:       &core.DirectSourceLink{URL: target, Provider: "TorBox", Edge: "nexus-001.example"},
			}
			opts.ValidatePublicURL = deliveryTestValidator("nexus-001.example")
			opts.DeliveryOutboundPolicy = deliveryTestPolicy(config.OutboundDirect)
		})
		ps := h.prepare(owner, movieKey, "c1")
		if link, ok := h.m.MediaRedirect(context.Background(), ps.ID, true, false, ""); ok || link.URL != "" {
			t.Fatalf("MediaRedirect(%q) = %+v, %v; want relay", target, link, ok)
		}
	}
}

func TestPendingRedirectEndsWithDeliveryPath(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"different range", "quarantined host", "failover", "lost original", "conversion"} {
		t.Run(scenario, func(t *testing.T) {
			h := deliveryHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second), mkv("B", 100_000, 100*time.Second)}, []string{"A", "B"}, withPlaybackDB)
			if scenario == "lost original" {
				for i := range h.resolver.candidates {
					h.resolver.candidates[i].Protocol = core.ProtocolTorrent
				}
				h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) {
					return []byte("nzb-" + r.ID), nil
				}
			}
			ps := h.prepare(owner, movieKey, "c1")
			if _, ok := h.m.MediaRedirect(t.Context(), ps.ID, true, false, "bytes=0-"); !ok {
				t.Fatal("initial request did not redirect")
			}
			if pending, _ := h.m.Session(ps.ID); pending == nil || !pending.SourceRedirectPending || pending.MediaDelivered() {
				t.Fatalf("pending redirect counted as delivery: %+v", pending)
			}
			switch scenario {
			case "different range":
				if _, ok := h.m.MediaRedirect(t.Context(), ps.ID, true, false, "bytes=4096-"); ok {
					t.Fatal("retry with a different range did not fall back to relay")
				}
			case "quarantined host":
				now := h.clock.Now()
				h.m.updateRedirectHost("nexus-001.example", redirectHost{failedUntil: now.Add(time.Minute)}, now)
				if _, ok := h.m.MediaRedirect(t.Context(), ps.ID, true, false, "bytes=4096-"); ok {
					t.Fatal("request redirected to a quarantined host")
				}
			case "failover":
				if _, err := h.m.Failover(t.Context(), ps.ID, 12*time.Second); err != nil {
					t.Fatal(err)
				}
			case "lost original":
				h.m.BindSource(ps.ID, core.SourceBindingAuto)
				h.m.lookup(ps.ID).current().noteReadFailure(core.ErrOriginalLost)
				if _, _, err := h.m.ReplaceLostOriginal(t.Context(), ps.ID, core.SourceRevision(ps), 12*time.Second, false, func(*core.PlaySession) float64 {
					return 1
				}); err != nil {
					t.Fatal(err)
				}
			case "conversion":
				h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionTranscode})
			}
			if live, _ := h.m.Session(ps.ID); live == nil || live.SourceRedirected || !live.SourceRedirectAbandoned || live.MediaDelivered() {
				t.Fatalf("abandoned redirect counted as delivery: %+v", live)
			}
			if h.m.ConfirmMediaRedirect(ps.ID, 15*time.Second, "playing") {
				t.Fatal("late timeline confirmed an abandoned redirect")
			}
		})
	}
}

func TestConfirmedRedirectSurvivesEdgeFailure(t *testing.T) {
	t.Parallel()
	link := core.DirectSourceLink{URL: providerURL, Provider: "TorBox", Edge: "nexus-001.example"}
	h := deliveryHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second)}, []string{"A"}, func(h *harness, _ *Options) {
		h.testEngine.(*deliveryEngine).link = &link
	})
	ps := h.prepare(owner, movieKey, "c1")
	if _, ok := h.m.MediaRedirect(t.Context(), ps.ID, true, false, "bytes=0-"); !ok {
		t.Fatal("initial request did not redirect")
	}
	if !h.m.ConfirmMediaRedirect(ps.ID, 5*time.Second, "playing") {
		t.Fatal("advancing report did not confirm delivery")
	}
	// A refreshed URL can name a different edge without starting a new play.
	link.URL, link.Edge = "https://media.example/file", ""
	if next, ok := h.m.MediaRedirect(t.Context(), ps.ID, true, false, "bytes=4096-"); !ok || next.URL != link.URL {
		t.Fatalf("next range did not redirect to the new edge: %+v", next)
	}
	if !h.m.RedirectFailed(ps.ID) {
		t.Fatal("failure on the new edge did not trigger relay")
	}
	if live, _ := h.m.Session(ps.ID); live == nil || !live.MediaDelivered() || live.BytesServed != 0 {
		t.Fatalf("edge failure lost confirmed delivery: %+v", live)
	}
}
