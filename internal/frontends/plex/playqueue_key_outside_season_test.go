package plex

import (
	"net/url"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Plezy seeds a continuous show queue at the show's first episode and names
// the pressed episode in key=. When the pressed episode is in a later season
// the queue is rebuilt from it instead of answering 404; the season-bounded
// expansion itself is unchanged.
func TestPlayQueueKeyOutsideSeedSeason(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	season2 := bbS1
	season2.Key, season2.Season = core.SeasonKey(breakingBad.Key.TMDB(), 2), 2
	f.catalog.titles[season2.Key] = season2
	f.catalog.children[breakingBad.Key] = append(f.catalog.children[breakingBad.Key], season2.Key)
	var s2 []core.RatingKey
	for n := 1; n <= 3; n++ {
		ep := bbE1
		ep.Key, ep.Season, ep.Episode = core.EpisodeKey(breakingBad.Key.TMDB(), 2, n), 2, n
		f.catalog.titles[ep.Key] = ep
		s2 = append(s2, ep.Key)
	}
	f.catalog.children[season2.Key] = s2
	unknown := core.EpisodeKey(breakingBad.Key.TMDB(), 2, 99)
	future := f.catalog.titles[s2[2]]
	future.Key, future.Episode, future.Released = core.EpisodeKey(breakingBad.Key.TMDB(), 2, 4), 4, fixedNow.Add(24*time.Hour)
	f.catalog.titles[future.Key] = future
	f.catalog.children[season2.Key] = append(f.catalog.children[season2.Key], future.Key)
	otherShow := breakingBad
	otherShow.Key = core.ShowKey(1001)
	f.catalog.titles[otherShow.Key] = otherShow
	other := bbE1
	other.Key, other.ShowKey = core.EpisodeKey(1001, 1, 1), otherShow.Key
	f.catalog.titles[other.Key] = other

	seed := "server://" + f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library/library/metadata/" + bbE1.Key.String()
	for _, tc := range []struct {
		name       string
		key        string
		code       int
		selected   core.RatingKey
		total      float64
		wantOffset float64
	}{
		{"later season", "/library/metadata/" + s2[1].String(), 200, s2[1], 2, 0},
		{"last of later season", "/library/metadata/" + s2[2].String(), 200, s2[2], 1, 0},
		{"key in list", "/library/metadata/" + bbE2.Key.String(), 200, bbE2.Key, 2, 1},
		{"key absent", "", 200, bbE1.Key, 2, 0},
		{"future key", "/library/metadata/" + future.Key.String(), 404, 0, 0, 0},
		{"other show", "/library/metadata/" + other.Key.String(), 404, 0, 0, 0},
		{"unknown key", "/library/metadata/" + unknown.String(), 404, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := "/playQueues?type=video&shuffle=0&repeat=0&continuous=1&uri=" + url.QueryEscape(seed)
			if tc.key != "" {
				path += "&key=" + url.QueryEscape(tc.key)
			}
			rec := f.request(t, "POST", path, map[string]string{"Accept": "application/json"})
			if rec.Code != tc.code {
				t.Fatalf("code %d, want %d: %s", rec.Code, tc.code, rec.Body.String())
			}
			if tc.code != 200 {
				return
			}
			mc := decodeJSON(t, rec)
			if got := mc["playQueueSelectedMetadataItemID"]; got != tc.selected.String() {
				t.Fatalf("selected %v, want %s", got, tc.selected)
			}
			if got := mc["playQueueTotalCount"]; got != tc.total {
				t.Fatalf("total %v, want %v", got, tc.total)
			}
			if got := mc["playQueueSelectedItemOffset"]; got != tc.wantOffset {
				t.Fatalf("offset %v, want %v", got, tc.wantOffset)
			}
		})
	}
}
