package sessions

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func languageSlotSelector(lang string) string {
	slot := struct {
		Kind     string `json:"k"`
		Language string `json:"l,omitempty"`
	}{Kind: "language", Language: lang}
	b, _ := json.Marshal(slot)
	return core.VersionSelectorPrefix + base64.RawURLEncoding.EncodeToString(b)
}

func dualAudioMedia() core.MediaInfo {
	return core.MediaInfo{Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Default: true},
		{Index: 1, Type: "audio", Codec: "eac3", Language: "eng", Default: true},
		{Index: 2, Type: "audio", Codec: "aac", Language: "ita"},
	}}
}

func TestApplyLanguageSlotAudio(t *testing.T) {
	info := dualAudioMedia()

	intent := frontend.PlayIntent{}
	intent.Options.AudioStream = -1
	if !applyLanguageSlotAudio(&intent, info, "", languageSlotSelector("italian")) {
		t.Fatal("language slot did not set the audio track")
	}
	if intent.Options.AudioStream != 2 || !intent.AudioSet {
		t.Fatalf("intent = %+v, want Italian stream 2 set", intent)
	}

	// An explicit client audio choice stands.
	intent = frontend.PlayIntent{AudioSet: true}
	intent.Options.AudioStream = 1
	if applyLanguageSlotAudio(&intent, info, languageSlotSelector("italian")) || intent.Options.AudioStream != 1 {
		t.Fatalf("explicit choice overridden: %+v", intent)
	}

	// Auto and other slots keep today's behaviour.
	for _, selector := range []string{"", core.KindAutoVersionID, "release-id"} {
		intent = frontend.PlayIntent{}
		intent.Options.AudioStream = -1
		if applyLanguageSlotAudio(&intent, info, selector) || intent.AudioSet {
			t.Fatalf("selector %q set a track: %+v", selector, intent)
		}
	}

	// A file with no track in the slot's language is left to the
	// viewer's normal preferences.
	intent = frontend.PlayIntent{}
	intent.Options.AudioStream = -1
	if applyLanguageSlotAudio(&intent, info, languageSlotSelector("french")) || intent.AudioSet {
		t.Fatalf("missing language set a track: %+v", intent)
	}
}

// TestBrokerPlanLanguageSlotDefaultsAudio proves the shared broker
// path: planning the Italian version of a dual-audio file decides on
// the Italian track, while Auto on the same file does not (#1148).
func TestBrokerPlanLanguageSlotDefaultsAudio(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	viewer := &core.Viewer{ID: 1, Username: "viewer"}
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		return &core.Viewer{ID: id, Username: "viewer"}, nil
	}
	events := NewEventBus(nil, active)
	defer events.Close()

	slot := languageSlotSelector("italian")
	info := dualAudioMedia()
	info.Container = "mkv"
	info.Duration = time.Hour
	variants := []core.ReleaseVariant{
		{ID: core.KindAutoVersionID, Auto: true, Release: core.Release{ID: "auto-rel"}, Availability: core.VersionInstant, Info: info},
		{ID: slot, Release: core.Release{ID: "ita-rel"}, Availability: core.VersionInstant, Info: info},
	}
	basePB := &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}
	pb := &switchFakePlayback{fakePlayback: basePB}
	b, err := NewBroker(BrokerDeps{
		DB:            db,
		SurfacePolicy: testSessionPolicy,
		Events:        events,
		Playback:      pb,
		Progress:      &fakeProgress{},
		ActiveViewer:  active,
		CanPlay:       func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit:  func(*core.Viewer) int { return 0 },
		OnTimeline:    func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: k, Type: core.TypeMovie, Title: "Matrix", Language: "ja"}, nil
		},
		Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
			return variants, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)

	handles, err := NewVersionHandles(db, b, "jellyfin", testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	item := core.MovieKey(603)
	dev := core.Device{ID: "dev-jf"}
	caps := core.ClientCaps{Protocol: "jellyfin", ClientID: "jf:dev-jf", Containers: []string{"mkv", "mp4"}}
	scope := frontend.VersionScope{Viewer: viewer, Device: dev, Protocol: "jellyfin", Caps: caps}
	issued, err := handles.(frontend.VersionHandleBatch).IssueBatch(ctx, scope, item, []string{slot})
	if err != nil {
		t.Fatal(err)
	}

	pb.onPrepare = func(release string, exact bool) (*core.PlaySession, error) {
		ps := &core.PlaySession{
			ID:         "play-" + release,
			UserID:     viewer.ID,
			ClientID:   caps.ClientID,
			Key:        item,
			Resolution: &core.Resolution{Release: core.Release{ID: release}, HealthVerified: true},
			Info:       info,
		}
		if release == "ita-rel" {
			ps.Resolution.VersionSelector = slot
		}
		pb.fakePlayback.mu.Lock()
		pb.fakePlayback.sessions[ps.ID] = ps
		pb.fakePlayback.mu.Unlock()
		return ps, nil
	}
	plan, err := b.Plan(ctx, frontend.PlanRequest{
		Protocol: "jellyfin", Viewer: viewer, Device: dev, Item: item, Caps: caps, Version: issued[slot],
		Intent: frontend.PlayIntent{ExactVersion: true, Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}},
	})
	if err != nil {
		t.Fatalf("Plan(language slot): %v", err)
	}
	if plan.Decision.AudioStream != 2 {
		t.Fatalf("language slot decision audio = %d, want Italian stream 2 (decision %+v)", plan.Decision.AudioStream, plan.Decision)
	}

	pb.onPrepare = func(release string, exact bool) (*core.PlaySession, error) {
		ps := &core.PlaySession{
			ID:         "play-auto",
			UserID:     viewer.ID,
			ClientID:   caps.ClientID,
			Key:        item,
			Resolution: &core.Resolution{Release: core.Release{ID: "auto-rel"}, HealthVerified: true},
			Info:       info,
		}
		pb.fakePlayback.mu.Lock()
		pb.fakePlayback.sessions[ps.ID] = ps
		pb.fakePlayback.mu.Unlock()
		return ps, nil
	}
	autoPlan, err := b.Plan(ctx, frontend.PlanRequest{
		Protocol: "jellyfin", Viewer: viewer, Device: dev, Item: item, Caps: caps,
		Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}},
	})
	if err != nil {
		t.Fatalf("Plan(auto): %v", err)
	}
	if autoPlan.Decision.AudioStream == 2 {
		t.Fatalf("Auto decision audio = 2 (Italian); slot language leaked into Auto: %+v", autoPlan.Decision)
	}
}
