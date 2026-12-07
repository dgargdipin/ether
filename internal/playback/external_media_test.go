package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestWithCachedVariantInfoUsesExternalFactsOnlyForUnprobedVersions(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	h := newHarness(t, nil, nil)
	external := core.MediaInfo{
		Container: "mkv", Duration: 24 * time.Minute, Size: 800 << 20, Estimated: true,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "hevc", Height: 1080},
			{Index: 1, Type: "audio", Codec: "aac", Language: "ita"},
		},
	}
	var asked []string
	deps := Deps{
		Resolver:   h.resolver,
		Engine:     h.engine,
		Transcoder: h.tr,
		Catalog:    h.catalog,
		SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile {
			return config.DefaultQuality().Profiles[1]
		},
		DB: store.OpenTest(t),
		DebridFileMeta: func(rel core.Release) (string, int64, bool) {
			if rel.ID == "unprobed" {
				return "Show/Show S01E01.mkv", 900 << 20, true
			}
			return "", 0, false
		},
		ExternalMediaInfo: func(title *core.Title, rel core.Release, filePath string) (core.MediaInfo, bool) {
			asked = append(asked, rel.ID+"|"+filePath)
			return core.CloneMediaInfo(external), true
		},
	}
	m, err := New(deps, config.Defaults(dir), Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	probed := core.Release{ID: "probed", Protocol: core.ProtocolTorrent, InfoHash: "0123456789abcdef0123456789abcdef01234567"}
	own := core.MediaInfo{Container: "mkv", Size: 1000, Duration: time.Hour,
		Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "av1", Height: 2160}}}
	m.RecordReleaseProbe(ctx, probed, nil, own)

	unprobed := core.Release{ID: "unprobed", Protocol: core.ProtocolTorrent, InfoHash: "89abcdef0123456789abcdef0123456789abcdef"}
	title := &core.Title{Key: core.RatingKey(7), Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}}
	got := m.WithCachedVariantInfo(ctx, nil, title, []core.ReleaseVariant{
		{ID: "probed", Release: probed, Info: core.MediaInfo{Estimated: true}},
		{ID: "unprobed", Release: unprobed, Info: core.MediaInfo{Estimated: true}},
		{ID: core.VersionSelectorPrefix + "slot", Info: core.MediaInfo{Estimated: true}},
	})

	if got[0].Info.Estimated || got[0].Info.Streams[0].Codec != "av1" {
		t.Fatalf("Ether's own probe was replaced: %+v", got[0].Info)
	}
	if !got[1].Info.Estimated || len(got[1].Info.Streams) != 2 || got[1].Info.Streams[1].Language != "ita" {
		t.Fatalf("unprobed version did not get the external facts: %+v", got[1].Info)
	}
	if got[1].Info.FileSize != 900<<20 {
		t.Fatalf("debrid file size lost: %d", got[1].Info.FileSize)
	}
	if len(got[2].Info.Streams) != 0 {
		t.Fatalf("a placeholder slot got external facts: %+v", got[2].Info)
	}
	if len(asked) != 1 || asked[0] != "unprobed|Show/Show S01E01.mkv" {
		t.Fatalf("external lookups %v, want only the unprobed version with its file", asked)
	}
	if _, ok := m.CachedReleaseProbe(unprobed); ok {
		t.Fatal("external facts reached Ether's probe cache")
	}
}
