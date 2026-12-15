package plex

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Plex's HTML TV apps (Samsung, LG, VIDAA...) build their playback
// settings, MediaVersion included, from each Media's facts and streams.
// A version published without them is left out of MediaVersion, and Play
// then fails with "Unable to find setting item: MediaVersion" before any
// decision request. Those apps keep the estimate for a version that still
// needs a download; other Plex apps keep the factless shape from v0.3.35.
func TestTVAppsKeepFactsOnVersionsThatNeedDownload(t *testing.T) {
	for _, tc := range []struct {
		product, platform string
		wantFacts         bool
	}{
		{"Plex for Samsung", "Tizen", true},
		{"Plex for LG", "webOS", true},
		{"Plex for VIDAA", "VIDAA", true},
		{"Plex for Hisense", "", true},
		{"Plex for Smart TVs", "", true},
		{"Plex Web", "webOS", false},
		{"Plex for Android (TV)", "Android", false},
	} {
		t.Run(tc.product, func(t *testing.T) {
			f, _, resolver := configuredVariantFixture(t)
			plan := testVariantLists()[fightClub.Key][:2]
			plan[1].Availability = core.VersionFetch
			f.srv.setVariants(&configuredFakeVariants{fakeVariantResolver: resolver, plan: plan})
			path := "/library/metadata/" + fightClub.Key.String()
			media := configuredResponseMedia(t, f.get(t, path,
				"X-Plex-Product", tc.product, "X-Plex-Platform", tc.platform, "Accept", "application/json"), fightClub.Key)
			if len(media) != 2 || !media[0].Selected {
				t.Fatalf("want Auto selected plus one version: %+v", media)
			}
			fetch := media[1]
			video := false
			for _, s := range fetch.Part[0].Stream {
				video = video || int64(s.StreamType) == 1
			}
			if got := fetch.Height > 0 && video; got != tc.wantFacts {
				t.Fatalf("version needing a download: height=%d video stream=%t, want facts=%t", fetch.Height, video, tc.wantFacts)
			}
		})
	}
}

func TestTVAppsKeepColdVersionRowsAcrossDetailAndQueue(t *testing.T) {
	f, _, resolver := configuredVariantFixture(t)
	plan := testVariantLists()[fightClub.Key][:3]
	plan[0].Info = core.MediaInfo{Estimated: true}
	plan[1].Release = core.Release{ID: plan[1].ID}
	plan[1].Info = core.MediaInfo{Estimated: true}
	plan[2].Release = core.Release{ID: "local:version", Name: "My movie.mp4"}
	plan[2].Info = core.MediaInfo{Estimated: true, Container: "mp4"}
	plan[2].Availability = core.VersionInstant
	f.srv.setVariants(&configuredFakeVariants{fakeVariantResolver: resolver, plan: plan})

	path := "/library/metadata/" + fightClub.Key.String()
	var ids []int64
	for _, stage := range []struct{ method, path string }{
		{http.MethodGet, path},
		{http.MethodPost, "/playQueues?type=video&uri=" + url.QueryEscape(path)},
	} {
		req := httptest.NewRequest(stage.method, stage.path, nil)
		req.Header.Set("X-Plex-Token", ownerToken)
		req.Header.Set("X-Plex-Client-Identifier", "tv-version-facts")
		req.Header.Set("X-Plex-Product", "Plex for Samsung")
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, req)
		media := configuredResponseMedia(t, rec, fightClub.Key)
		if len(media) != 3 || !bool(media[0].Selected) || len(media[2].Part) != 1 || !strings.HasSuffix(media[2].Part[0].Key, ".mp4") {
			t.Fatalf("%s: expected the same three versions and Auto selected: %+v", stage.method, media)
		}
		for i, m := range media {
			if m.Height == 0 || len(m.Part) != 1 || len(m.Part[0].Stream) == 0 || m.Part[0].Stream[0].StreamType != 1 {
				t.Fatalf("%s: row %d missing video facts: %+v", stage.method, i, m)
			}
			if stage.method == http.MethodGet {
				ids = append(ids, int64(m.ID))
			} else if int64(m.ID) != ids[i] {
				t.Fatalf("queue changed version %d from %d to %d", i, ids[i], m.ID)
			}
		}
	}
}
