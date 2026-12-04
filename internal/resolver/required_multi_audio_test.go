package resolver

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestLogPlayDecisionMarksUnverifiedAudio(t *testing.T) {
	var logs bytes.Buffer
	svc := Service{log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	svc.logPlayDecision(context.Background(), &Trace{Winner: "multi", Candidates: []CandidateTrace{
		{ReleaseID: "multi", HealthChecked: true, Healthy: true, AudioUnverified: true, Route: "add-on order #1 from private-indexer-canary"},
	}})
	if strings.Contains(logs.String(), "private-indexer-canary") {
		t.Fatalf("decision log exposed a source in routing detail: %s", &logs)
	}
	if !strings.Contains(logs.String(), "State:audio_unverified") {
		t.Fatalf("decision log did not mark the selected release as audio-unverified: %s", &logs)
	}
}

func TestResolveRequiredGermanMultiAudio(t *testing.T) {
	for _, media := range []struct {
		name, marker string
		title        core.Title
	}{
		{"movie", "", core.Title{Key: core.MovieKey(1082), Type: core.TypeMovie, Title: "Cinema Fixture", Year: 2024, Language: "en"}},
		{"episode", ".S01E01", core.Title{Key: core.EpisodeKey(1082, 1, 1), ShowKey: core.ShowKey(1082), Type: core.TypeEpisode, Title: "First Episode", ShowTitle: "Cinema Fixture", Year: 2024, Season: 1, Episode: 1, Language: "en"}},
	} {
		t.Run(media.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, tags string
				probed     []string
				exclude    []string
				want       string
				unverified bool
			}{
				{name: "named English and French", tags: "MULTI.ENGLISH.FRENCH"},
				{name: "English only", tags: "ENGLISH"},
				{name: "German subtitles only", tags: "ENGLISH.GERMAN.SUBS"},
				{name: "named German", tags: "MULTI.ENGLISH.GERMAN", want: "multi"},
				{name: "bare MULTI needs verification", tags: "MULTI", want: "multi", unverified: true},
				{name: "probe confirms German", tags: "MULTI.ENGLISH.FRENCH", probed: []string{"eng", "deu"}, want: "multi"},
				{name: "probe contradicts German tag", tags: "MULTI.ENGLISH.GERMAN", probed: []string{"eng", "fra"}},
				{name: "probe disproves bare MULTI", tags: "MULTI", probed: []string{"eng", "fra"}},
				{name: "failover skips named English and French", tags: "MULTI.ENGLISH.FRENCH", exclude: []string{"failed"}, want: "german"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					cfg := testCfg()
					for i := range cfg.Quality.Profiles {
						profile := &cfg.Quality.Profiles[i]
						profile.Language = "de"
						profile.AudioLanguageMode = core.AudioLanguageModeRequired
						profile.PreferredLanguages = []string{"de"}
					}
					prefix := "Cinema.Fixture.2024" + media.marker
					pool := []core.Release{rel("multi", prefix+".2160p."+tc.tags+".WEB-DL.H265-UnknownGrp", 4000)}
					if len(tc.exclude) > 0 {
						pool = append(pool, rel("failed", prefix+".2160p.GERMAN.WEB-DL.H265-FirstGrp", 3900),
							rel("german", prefix+".1080p.GERMAN.WEB-DL.H264-NextGrp", 2400))
					}
					svc := New(&fakeIndexer{releases: pool}, fakeHealth{}, nil, cfg, Options{})
					defer svc.Close()
					if len(tc.probed) > 0 {
						var info core.MediaInfo
						for _, lang := range tc.probed {
							info.Streams = append(info.Streams, core.StreamInfo{Type: "audio", Language: lang})
						}
						svc.SetProbedMedia(func(core.Release) (core.MediaInfo, bool) { return info, true })
					}
					got, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: &media.title, Client: appleTV4K(), Exclude: tc.exclude})
					if tc.want == "" {
						var required *core.RequiredAudioLanguageError
						if !errors.As(err, &required) || required.Language != "German" {
							t.Fatalf("Resolve = (%+v, %v), want required German audio error", got, err)
						}
						return
					}
					if err != nil || got.Release.ID != tc.want {
						t.Fatalf("Resolve = (%+v, %v), want %q", got, err, tc.want)
					}
					if tc.want == "german" && len(got.Alternates) != 0 {
						t.Fatalf("failover alternates = %+v, want no incompatible releases", got.Alternates)
					}
					trace := findTraceCandidate(t, svc.Traces()[0], tc.want)
					if trace.Rejected || trace.AudioUnverified != tc.unverified ||
						strings.Contains(trace.CompatibilityReason, "audio language unverified:") != tc.unverified {
						t.Fatalf("selected candidate trace = %+v, want unverified = %t", trace, tc.unverified)
					}
				})
			}
		})
	}
}
