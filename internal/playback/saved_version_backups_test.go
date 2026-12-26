package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Backups behind a saved version take over only from a file that fails. A
// saved version that plays stays, even when a backup suits the viewer better.
func TestBackupsNeverReplaceAWorkingSavedVersion(t *testing.T) {
	for _, protocol := range []core.Protocol{"plex", "vela", "jellyfin"} {
		for _, tc := range []struct {
			name, saved, want string
			broken            bool
		}{
			{name: "no saved version", want: "dub"},
			{name: "saved version works", saved: "original", want: "original"},
			{name: "saved version is dead", saved: "original", broken: true, want: "dub"},
		} {
			t.Run(string(protocol)+"/"+tc.name, func(t *testing.T) {
				original := &fakeRelease{ID: "original", Name: "The.Signal.1999.JAPANESE.1080p.WEB-DL.H.264-GRP.mkv", Size: 8 << 20, Duration: time.Minute, Height: 1080, AudioLanguages: []string{"ja"}}
				dub := &fakeRelease{ID: "dub", Name: "The.Signal.1999.1080p.WEB-DL.H.264-GRP.mkv", Size: 8 << 20, Duration: time.Minute, Height: 1080, AudioLanguages: []string{"eng"}}
				h := newHarness(t, []*fakeRelease{original, dub}, []string{"original", "dub"}, func(h *harness, _ *Options) {
					h.nativeProbe = func(_ context.Context, src core.MediaSource) (*core.MediaInfo, error) {
						lang := "eng"
						if src.ReleaseID() == "original" {
							if tc.broken {
								return nil, core.ErrArticleMissing
							}
							lang = "ja"
						}
						return &core.MediaInfo{Container: "mkv", Duration: time.Minute, Size: src.Size(), Streams: []core.StreamInfo{
							{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
							{Index: 1, Type: "audio", Codec: "aac", Channels: 2, Language: lang, Default: true},
						}}, nil
					}
				})
				h.m.deps.Resolver = &rememberedPreferenceResolver{preferenceResolver: &preferenceResolver{Resolver: h.resolver}, release: tc.saved}
				h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) { return []byte("nzb-" + r.ID), nil }
				viewer := *owner
				viewer.AudioLanguages = []string{"en"}
				caps := defaultCaps("c1")
				caps.Protocol = protocol
				ps, err := h.m.Prepare(t.Context(), &viewer, movieKey, caps)
				if err != nil || ps.Resolution.Release.ID != tc.want {
					got := "nothing"
					if ps != nil {
						got = ps.Resolution.Release.ID
					}
					t.Fatalf("playing %s (err %v), want %s", got, err, tc.want)
				}
			})
		}
	}
}
