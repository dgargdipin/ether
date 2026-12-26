package sessions

import (
	"bytes"
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPickedLanguageTrack(t *testing.T) {
	commentary := true
	info := core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "video", Index: 0},
		{Type: "audio", Index: 1, Language: "eng"},
		{Type: "audio", Index: 2, Language: "fre", Commentary: &commentary},
		{Type: "audio", Index: 4, Language: "fre"},
		{Type: "audio", Index: 5, Language: "fr-CA"},
		{Type: "audio", Index: 6, Language: "ita", External: true},
	}}
	estimated := info
	estimated.Estimated = true
	for name, tc := range map[string]struct {
		intent frontend.PlayIntent
		info   core.MediaInfo
		want   int
	}{
		"main track":     {frontend.PlayIntent{AudioLanguage: "fr"}, info, 4},
		"region":         {frontend.PlayIntent{AudioLanguage: "fr-CA"}, info, 5},
		"missing":        {frontend.PlayIntent{AudioLanguage: "de"}, info, -1},
		"external only":  {frontend.PlayIntent{AudioLanguage: "it"}, info, -1},
		"no pick":        {frontend.PlayIntent{}, info, -1},
		"explicit track": {frontend.PlayIntent{AudioLanguage: "fr", AudioSet: true}, info, -1},
		"ordinal":        {frontend.PlayIntent{AudioLanguage: "fr", AudioOrdinal: intPtr(0)}, info, -1},
		"estimate":       {frontend.PlayIntent{AudioLanguage: "fr"}, estimated, -1},
	} {
		if got := pickedLanguageTrack(tc.intent, tc.info); got != tc.want {
			t.Errorf("%s: track %d, want %d", name, got, tc.want)
		}
	}
}

// Planning on a probed file follows the picked language over the viewer's
// rules, tells those rules so subtitles match, and leaves them alone when the
// file lacks that language or their own track already fits it.
func TestPlanPlaysPickedLanguage(t *testing.T) {
	ctx := context.Background()
	media := core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
		{Type: "video", Index: 0, Codec: "h264"},
		{Type: "audio", Index: 1, Codec: "aac", Language: "eng"},
		{Type: "audio", Index: 2, Codec: "aac", Language: "fre"},
		{Type: "audio", Index: 3, Codec: "aac", Language: "fre"},
	}}
	pb := &sourceTrackPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 10}, source: &revisionSource{Reader: bytes.NewReader(nil), id: "release", name: "video.mkv", size: 100}, info: media}
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	bus := NewEventBus(nil, active)
	defer bus.Close()
	ruleTrack := 1
	b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Events: bus, Playback: pb, Transcoder: burnInTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key}, nil
	}, SelectScopedTracks: func(_ context.Context, _ *core.Viewer, _ core.Device, _ *core.Title, _ core.MediaInfo, opts core.DecideOptions, audioSet, _ bool) (core.DecideOptions, error) {
		if !audioSet {
			opts.AudioStream = ruleTrack
		}
		return opts, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)
	for n, tc := range []struct {
		language   string
		rule, want int
	}{
		{"fr", 1, 2}, // the pick beats the viewer's English rule
		{"fr", 3, 3}, // the rules' own French track stands
		{"de", 1, 1}, // no German track: normal preferences
		{"", 1, 1},
	} {
		ruleTrack = tc.rule
		plan, err := b.Plan(ctx, frontend.PlanRequest{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv" + strconv.Itoa(n)}, Protocol: "silo", Item: core.MovieKey(1), Intent: frontend.PlayIntent{AudioLanguage: tc.language, Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}}})
		if err != nil {
			t.Fatalf("%q: %v", tc.language, err)
		}
		if plan.Decision.AudioStream != tc.want {
			t.Errorf("%q with rule %d: audio stream %d, want %d", tc.language, tc.rule, plan.Decision.AudioStream, tc.want)
		}
	}
}

// An offer keeps the audio list it was shown with after the version is
// probed, in both wire formats; the probed version is offered under a new ID.
func TestSourceOfferKeepsEstimatedAudioAcrossProbe(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Now().UTC()
	b := &Broker{deps: BrokerDeps{SurfacePolicy: testSessionPolicy, VersionIDKey: testVersionKey, DB: db, Now: func() time.Time { return now }, ActiveViewer: func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key}, nil
	}, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
		return []core.ReleaseVariant{{ID: "one"}}, nil
	}}}
	scope := frontend.VersionScope{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"}, Protocol: "silo"}
	item := core.MovieKey(1)
	api, err := NewSourceOffers(db, b, "silo")
	if err != nil {
		t.Fatal(err)
	}
	service := api.(*sourceOffers)
	estimate := core.MediaInfo{Estimated: true, Streams: []core.StreamInfo{{Type: "audio", Language: "fr"}, {Type: "audio", Language: "en"}}}
	probed := core.MediaInfo{Streams: []core.StreamInfo{{Type: "audio", Language: "eng"}, {Type: "audio", Language: "fre"}}}
	for name, ctx := range map[string]context.Context{
		"token":   context.Background(),
		"numeric": frontend.WithLegacySourceOffers(context.Background()),
	} {
		for _, listed := range []string{"", "copy"} {
			issue := func(media core.MediaInfo) frontend.SourceOffer {
				t.Helper()
				_, offers, err := service.IssueListedSourceOffers(ctx, scope, item, []frontend.Version{{ID: "one", ReleaseID: listed, Media: media}})
				if err != nil || len(offers) != 1 {
					t.Fatalf("%s: %+v %v", name, offers, err)
				}
				return offers[0]
			}
			before, after := issue(estimate), issue(probed)
			if before.ID == after.ID || after.Target.EstimatedAudio != "" {
				t.Fatalf("%s: probe kept the offer: %+v %+v", name, before, after)
			}
			got, err := service.Resolve(ctx, scope, before.ID)
			if err != nil || got.Target != before.Target || got.Target.EstimatedAudio != "fr,en" || got.Target.ListedRelease != listed {
				t.Fatalf("%s: estimated offer after the probe: %+v %v", name, got, err)
			}
		}
	}
	handles := service.broker.versionHandles("silo")
	handle := encodeVersionHandle(handles.key, "silo", versionClaims{item: item, release: "one", week: versionWeek(now)})
	for _, languages := range []string{"fre", "fr,", "fr|copy", "fr~en"} {
		if _, err := service.Issue(context.Background(), scope, frontend.SourceOfferTarget{Item: item, VersionHandle: handle, EstimatedAudio: languages}); err == nil {
			t.Errorf("accepted languages %q", languages)
		}
	}
}
