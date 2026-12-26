package sessions

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestVersionHandlesBindParentViewerDeviceAndSurface(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		if id == 3 {
			return nil, core.ErrUnauthorized
		}
		return &core.Viewer{ID: id}, nil
	}
	events := NewEventBus(nil, active)
	defer events.Close()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	offered := true
	local := core.LocalKey(1)
	// These release IDs have the same eight-hex handle prefix for this item
	// and test key. Admission must reject the prefix when both are offered.
	localOffers := []core.ReleaseVariant{{ID: "collision-2173"}}
	playback := &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 2}
	b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Now: func() time.Time { return now }, Events: events, Playback: playback, Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: k}, nil
	}, Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
		if !offered {
			return nil, nil
		}
		return []core.ReleaseVariant{{ID: "release-secret"}}, nil
	}, IsKindKey: func(k core.RatingKey) bool { return k.IsLocalFileKey() }, KindVersions: func(_ context.Context, _ *core.Viewer, item core.RatingKey) ([]core.ReleaseVariant, error) {
		if item != local {
			return nil, core.ErrNotFound
		}
		return localOffers, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)
	jelly, err := NewVersionHandles(db, b, "jellyfin", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	emby, err := NewVersionHandles(db, b, "emby", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	scope := frontend.VersionScope{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "device"}, Protocol: "jellyfin"}
	item := core.MovieKey(1)
	// Concurrent issuance must return one stable handle without opening a source.
	var wg sync.WaitGroup
	tokens := make(chan string, 4)
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			token, err := jelly.Issue(ctx, scope, item, "release-secret")
			tokens <- token
			errs <- err
		}()
	}
	wg.Wait()
	close(tokens)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var handle string
	for token := range tokens {
		if handle == "" {
			handle = token
		}
		if token != handle || strings.Contains(token, "release-secret") {
			t.Fatalf("unstable/leaking handle %q", token)
		}
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(handle) {
		t.Fatalf("version handle is not a canonical UUIDv4: %q", handle)
	}
	otherNode, err := NewBroker(b.deps)
	if err != nil {
		t.Fatal(err)
	}
	defer otherNode.Close(ctx)
	remote, err := NewVersionHandles(nil, otherNode, "jellyfin", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	if target, err := remote.Resolve(ctx, scope, handle); err != nil || target.Item != item || target.Release != "release-secret" {
		t.Fatalf("cross-node version lookup: %+v %v", target, err)
	}
	vela, err := NewVersionHandles(nil, b, "vela", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	remoteVela, err := NewVersionHandles(nil, otherNode, "vela", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	velaScope := scope
	velaScope.Protocol = "vela"
	longSelector := strings.Repeat("r", 512)
	issued, err := vela.(frontend.ProjectedVersionHandles).IssueProjectedVersions(ctx, velaScope, item, []string{longSelector})
	if err != nil {
		t.Fatal(err)
	}
	velaHandle := issued[longSelector]
	if len(velaHandle) != frontend.MaxVersionHandleLength {
		t.Fatalf("long selector produced %d bytes", len(velaHandle))
	}
	remoteLookup := remoteVela.(frontend.StoredVersionLookup)
	if target, err := remoteLookup.LookupStoredVersion(ctx, velaScope, velaHandle); err != nil || target.Item != item || target.Release != longSelector {
		t.Fatalf("cross-node full selector: %+v %v", target, err)
	}
	replacement := "A"
	if velaHandle[len(versionTokenPrefix)] == 'A' {
		replacement = "B"
	}
	tampered := velaHandle[:len(versionTokenPrefix)] + replacement + velaHandle[len(versionTokenPrefix)+1:]
	if _, err := remoteLookup.LookupStoredVersion(ctx, velaScope, tampered); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("tampered token resolved: %v", err)
	}

	if playback.prepares != 0 {
		t.Fatal("handle issuance resolved a release")
	}
	target, err := jelly.Resolve(ctx, scope, handle)
	if err != nil || target.Item != item {
		t.Fatalf("resolve: %+v %v", target, err)
	}
	target, err = jelly.Resolve(ctx, scope, strings.ToUpper(strings.ReplaceAll(handle, "-", "")))
	if err != nil || target.Item != item {
		t.Fatalf("resolve undashed UUID: %+v %v", target, err)
	}
	second, err := jelly.Issue(ctx, scope, core.MovieKey(2), "release-secret")
	if err != nil || second == handle {
		t.Fatalf("same release aliased another parent: %q %v", second, err)
	}
	// One id per (surface, title, release): the same for every viewer and
	// device offered it, distinct per surface, and nothing for a viewer
	// who may not see the title.
	for _, same := range []frontend.VersionScope{{Viewer: &core.Viewer{ID: 2}, Device: scope.Device, Protocol: "jellyfin"}, {Viewer: scope.Viewer, Device: core.Device{ID: "other"}, Protocol: "jellyfin"}} {
		if got, err := jelly.Issue(ctx, same, item, "release-secret"); err != nil || got != handle {
			t.Fatalf("id differs for %+v: %q %v", same, got, err)
		}
		if target, err := jelly.Resolve(ctx, same, handle); err != nil || target.Item != item {
			t.Fatalf("resolve for %+v: %+v %v", same, target, err)
		}
	}
	for _, bad := range []frontend.VersionScope{{Viewer: &core.Viewer{ID: 3}, Device: scope.Device, Protocol: "jellyfin"}, {Viewer: scope.Viewer, Device: scope.Device, Protocol: "emby"}} {
		h := jelly
		if bad.Protocol == "emby" {
			h = emby
		}
		if _, err := h.Resolve(ctx, bad, handle); err == nil {
			t.Fatalf("cross-scope resolved: %+v", bad)
		}
	}
	// Ids issued before 0.3.6 were random per viewer and device; a client's
	// cached one answers not found once, and the next listing hands out the
	// derived id.
	legacy, err := randomUUID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jelly.Resolve(ctx, scope, legacy); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("pre-0.3.6 random id resolved: %v", err)
	}
	if other, _ := NewVersionHandles(db, b, "jellyfin", []byte("another-server-secret-0123456789")); other != nil {
		if got, err := other.Issue(ctx, scope, item, "release-secret"); err != nil || got == handle {
			t.Fatalf("id not keyed by the server secret: %q %v", got, err)
		}
	}
	offered = false
	if _, err = jelly.Resolve(ctx, scope, handle); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("withdrawn version resolved: %v", err)
	}
	slot := core.VersionSelectorPrefix + "eyJrIjoicmVzb2x1dGlvbiIsImgiOjcyMH0"
	listed := jelly.(frontend.ListedVersionHandles)
	projected := listed.ListedHandle(scope, item, slot)
	jelly.(frontend.VersionOfferRecorder).RememberVersionOffer(scope, projected, core.ReleaseVariant{ID: slot, Release: core.Release{ID: slot}})
	if _, err := listed.ResolveListed(ctx, scope, core.MovieKey(2), projected); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("projected handle crossed titles: %v", err)
	}
	if got, err := listed.ResolveListed(ctx, scope, item, projected); err != nil || got.Release != slot {
		t.Fatalf("projected slot did not resolve after leaving offers: %+v %v", got, err)
	}
	infuse := scope
	infuse.Device.Client = "Infuse-Direct"
	resolver := jelly.(frontend.ListedVersionPrefixResolver)
	full := listed.ListedHandle(infuse, local, localOffers[0].ID)
	prefix := full[:8]
	if got, target, err := resolver.ResolveListedPrefix(ctx, infuse, local, prefix); err != nil || got != full || target.Item != local || target.Release != localOffers[0].ID {
		t.Fatalf("unique prefix: got %q, target %+v, error %v", got, target, err)
	}
	if _, _, err := resolver.ResolveListedPrefix(ctx, infuse, core.LocalKey(2), prefix); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("prefix crossed items: %v", err)
	}
	localOffers = append(localOffers, core.ReleaseVariant{ID: "collision-72290"})
	if _, _, err := resolver.ResolveListedPrefix(ctx, infuse, local, prefix); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("ambiguous prefix resolved: %v", err)
	}
}

type exactVersionPlayback struct {
	*fakePlayback
	calls int
	wrong bool
}

func (p *exactVersionPlayback) PrepareSurface(ctx context.Context, v *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	if exact {
		return p.PrepareExactVariant(ctx, v, key, caps, release)
	}
	return p.fakePlayback.PrepareSurface(ctx, v, key, caps, release, false)
}

func (p *exactVersionPlayback) PrepareExactVariant(ctx context.Context, v *core.User, key core.RatingKey, caps core.ClientCaps, release string) (*core.PlaySession, error) {
	p.calls++
	ps, err := p.fakePlayback.Prepare(ctx, v, key, caps)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	selected := release
	if p.wrong {
		selected = "other-release"
	}
	ps.Resolution = &core.Resolution{Release: core.Release{ID: selected}}
	return ps, nil
}

func TestExactVersionHandlePlanOpenAndSessionBinding(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	bus := NewEventBus(nil, active)
	defer bus.Close()
	playback := &exactVersionPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}}
	variantCalls := 0
	broker, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, DB: db, Events: bus, Playback: playback, Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: k}, nil
	}, Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
		variantCalls++
		return []core.ReleaseVariant{{ID: "release-secret"}}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	service, err := NewVersionHandles(db, broker, "jellyfin", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	viewer, device := &core.Viewer{ID: 1}, core.Device{ID: "tv"}
	scope := frontend.VersionScope{Viewer: viewer, Device: device, Protocol: "jellyfin"}
	item := core.MovieKey(7)
	handle, err := service.Issue(ctx, scope, item, "release-secret")
	if err != nil {
		t.Fatal(err)
	}
	req := frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: "jellyfin", Item: item, Version: handle, Intent: frontend.PlayIntent{ExactVersion: true, Estimate: true, Options: core.DecideOptions{DirectPlay: true}}}
	before := variantCalls
	estimate, err := broker.Plan(ctx, req)
	if err != nil || !estimate.Estimated || playback.calls != 0 || variantCalls != before {
		t.Fatalf("estimate resolved candidate: %+v %v", estimate, err)
	}
	req.Intent.Estimate = false
	plan, err := broker.Plan(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	session, err := broker.Open(ctx, frontend.OpenRequest{Protocol: "jellyfin", PlanID: plan.ID, Viewer: viewer, Device: device})
	if err != nil {
		t.Fatal(err)
	}
	if err = service.MatchSession(ctx, scope, handle, session.ID); err != nil {
		t.Fatalf("valid match: %v", err)
	}
	if err = service.MatchSession(ctx, scope, strings.ToUpper(strings.ReplaceAll(handle, "-", "")), session.ID); err != nil {
		t.Fatalf("undashed UUID match: %v", err)
	}
	other := scope
	other.Device.ID = "foreign"
	if err = service.MatchSession(ctx, other, handle, session.ID); err == nil {
		t.Fatal("foreign device matched")
	}
	other = scope
	other.Viewer = &core.Viewer{ID: 2}
	if err = service.MatchSession(ctx, other, handle, session.ID); err == nil {
		t.Fatal("foreign viewer matched")
	}
	if err = service.MatchSession(ctx, scope, handle, "missing"); err == nil {
		t.Fatal("missing session matched")
	}
	playback.mu.Lock()
	for _, ps := range playback.sessions {
		ps.Resolution = &core.Resolution{Release: core.Release{ID: "different"}}
	}
	playback.mu.Unlock()
	if err = service.MatchSession(ctx, scope, handle, session.ID); err == nil {
		t.Fatal("changed source matched")
	}
	req.Device = core.Device{ID: "another"}
	otherScope := scope
	otherScope.Device = req.Device
	otherHandle, err := service.Issue(ctx, otherScope, item, "release-secret")
	if err != nil || otherHandle != handle {
		t.Fatalf("version id differs per device: %q %q %v", otherHandle, handle, err)
	}
	req.Version = otherHandle
	playback.wrong = true
	beforeSessions := len(playback.Sessions())
	if _, err = broker.Plan(ctx, req); !errors.Is(err, core.ErrVersionUnavailable) {
		t.Fatalf("incorrect source accepted: %v", err)
	}
	if len(playback.Sessions()) != beforeSessions {
		t.Fatal("incorrect source was left open")
	}
}

func TestResolvedReleasePlanDoesNotListOffers(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	bus := NewEventBus(nil, active)
	defer bus.Close()
	playback := &exactVersionPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}}
	variantCalls := 0
	broker, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, DB: db, Events: bus, Playback: playback, Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: k}, nil
	}, Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
		variantCalls++
		return []core.ReleaseVariant{{ID: "release-secret"}}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	service, err := NewVersionHandles(db, broker, "emby", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	viewer, device := &core.Viewer{ID: 1}, core.Device{ID: "tv"}
	scope := frontend.VersionScope{Viewer: viewer, Device: device, Protocol: "emby"}
	item := core.MovieKey(7)
	handle, err := service.Issue(ctx, scope, item, "release-secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.Resolve(ctx, scope, handle); err != nil {
		t.Fatal(err)
	}
	before := variantCalls
	req := frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: "emby", Item: item, Version: handle, ResolvedRelease: "release-secret", Intent: frontend.PlayIntent{ExactVersion: true, Options: core.DecideOptions{DirectPlay: true, DirectStream: true}}}
	if _, err = broker.Plan(ctx, req); err != nil {
		t.Fatal(err)
	}
	if variantCalls != before {
		t.Fatalf("resolved release listed offers again: %d to %d", before, variantCalls)
	}
	req.ResolvedRelease = "other-release"
	if _, err = broker.Plan(ctx, req); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("mismatched release planned: %v", err)
	}
	if variantCalls != before {
		t.Fatal("mismatched release listed offers")
	}
}

type sourceChangedPlayback struct {
	*fakePlayback
	exactCalls    int
	fallbackCalls int
	onExactFail   func()
	exactRelease  string
	sameTierCopy  string
}

func (p *sourceChangedPlayback) PrepareSurface(ctx context.Context, v *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	selector := ""
	if exact {
		p.exactCalls++
		if core.PlaybackVersionOfferDetails(ctx, release).SameTier && p.sameTierCopy != "" {
			selector, release = release, p.sameTierCopy
		} else if release != p.exactRelease {
			if p.onExactFail != nil {
				p.onExactFail()
			}
			return nil, core.ErrSourceChanged
		}
	} else {
		p.fallbackCalls++
		release = "fallback-release"
	}
	ps, err := p.fakePlayback.Prepare(ctx, v, key, caps)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ps.Resolution = &core.Resolution{Release: core.Release{ID: release}, VersionSelector: selector}
	ps.Info.Duration = 2*time.Hour + 16*time.Minute + 20*time.Second
	ps.Info.Estimated = false
	return ps, nil
}

func TestExplicitReplayRefusesWhenReleaseRevisionChanges(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	bus := NewEventBus(nil, active)
	defer bus.Close()
	staleFailed := false
	playback := &sourceChangedPlayback{
		fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4},
		onExactFail:  func() { staleFailed = true },
	}
	const slot = core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUiLCJvIjoxfQ"

	broker, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy,
		DB:           db,
		Events:       bus,
		Playback:     playback,
		Transcoder:   fakeBrokerTranscoder{},
		Progress:     &fakeProgress{},
		ActiveViewer: active,
		CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: k}, nil
		},
		ProjectVersionSlots: func(context.Context, core.ResolveRequest, int, bool) ([]core.ReleaseVariant, error) {
			return []core.ReleaseVariant{{ID: slot, Release: core.Release{ID: "cached-av1"}}}, nil
		},
		Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
			if staleFailed {
				return []core.ReleaseVariant{
					{ID: "fallback-release", Auto: true},
				}, nil
			}
			return []core.ReleaseVariant{
				{ID: "stale-release", Auto: true},
				{ID: "fallback-release", Auto: false},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	service, err := NewVersionHandles(db, broker, "jellyfin", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	viewer, device := &core.Viewer{ID: 1}, core.Device{ID: "appletv"}
	scope := frontend.VersionScope{Viewer: viewer, Device: device, Protocol: "jellyfin"}
	item := core.EpisodeKey(280945, 1, 1)
	handle, err := service.Issue(ctx, scope, item, "stale-release")
	if err != nil {
		t.Fatal(err)
	}
	req := frontend.PlanRequest{
		Viewer:          viewer,
		Device:          device,
		Protocol:        "jellyfin",
		Item:            item,
		Version:         handle,
		ResolvedRelease: "stale-release",
		Intent:          frontend.PlayIntent{ExactVersion: true, Options: core.DecideOptions{DirectPlay: true}},
	}
	if _, err := broker.Plan(ctx, req); !errors.Is(err, core.ErrVersionUnavailable) {
		t.Fatalf("replay = %v, want version unavailable", err)
	}
	if playback.exactCalls != 1 || playback.fallbackCalls != 0 {
		t.Fatalf("explicit replay opened a replacement: exact=%d fallback=%d", playback.exactCalls, playback.fallbackCalls)
	}
	if _, err := service.Resolve(ctx, scope, handle); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("withdrawn handle resolved after failed open: %v", err)
	}
	req.Intent.AllowVersionFallback = true
	if _, err := broker.Plan(ctx, req); !errors.Is(err, core.ErrVersionUnavailable) || playback.fallbackCalls != 0 {
		t.Fatalf("listed pick changed sources: fallback=%d, err=%v", playback.fallbackCalls, err)
	}

	service.(frontend.VersionOfferRecorder).RememberVersionOffer(scope, handle, core.ReleaseVariant{
		ID: "stale-release", Release: core.Release{ID: "stale-release", Info: core.ReleaseInfo{Height: 1080}},
	})
	playback.sameTierCopy = "equivalent-release"
	recovered, err := broker.Plan(ctx, req)
	if err != nil || recovered.ReleaseID != "equivalent-release" || recovered.VersionHandle != handle ||
		recovered.AutoSelectionReason != "" || playback.fallbackCalls != 0 {
		t.Fatalf("listed pick did not retain its version on same-tier recovery: plan=%+v err=%v", recovered, err)
	}

	// A persisted slot handle survives the node-local menu cache. Recover its
	// cached pick before preparing Auto, which would reopen fallback-release.
	scope.Device = core.Device{ID: "new-device"}
	req.Device = scope.Device
	projected := service.(frontend.ProjectedVersionHandles)
	issued, err := projected.IssueProjectedVersions(ctx, scope, item, []string{slot})
	if err != nil {
		t.Fatal(err)
	}
	playback.exactRelease = "cached-av1"
	fallbackCalls := playback.fallbackCalls
	req.Version, req.ResolvedRelease = issued[slot], ""
	plan, err := broker.Plan(ctx, req)
	if err != nil || plan.ReleaseID != "cached-av1" || plan.AutoSelectionReason != "" || playback.fallbackCalls != fallbackCalls {
		t.Fatalf("cached selection opened another release: plan=%+v err=%v", plan, err)
	}

}

var testVersionKey = []byte("test-version-id-key-0123456789ab")

func TestExactVersionOpenErrorPreservesReleaseIdentity(t *testing.T) {
	err := core.ErrReleaseIdentity
	got := exactVersionOpenError(err)
	if !errors.Is(got, core.ErrReleaseIdentity) || errors.Is(got, core.ErrVersionUnavailable) {
		t.Fatalf("exactVersionOpenError(%v) = %v, want ErrReleaseIdentity without ErrVersionUnavailable", err, got)
	}
}
