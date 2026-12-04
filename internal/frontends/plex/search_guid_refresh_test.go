package plex

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const searchRefreshGUID = "plex://movie/5d7768265af944001f1f6976"

type lateSearchGUID struct {
	verifyOnSchedule bool
	verified         bool
	waited           bool
}

func (g *lateSearchGUID) Cached(_ context.Context, key frontend.RatingKey) string {
	if g.verified && key == fightClub.Key {
		return searchRefreshGUID
	}
	return ""
}

func (g *lateSearchGUID) CachedMany(ctx context.Context, keys []frontend.RatingKey) map[frontend.RatingKey]string {
	for _, key := range keys {
		if guid := g.Cached(ctx, key); guid != "" {
			return map[frontend.RatingKey]string{key: guid}
		}
	}
	return nil
}

func (g *lateSearchGUID) ResolveBounded(context.Context, frontend.RatingKey, time.Duration) string {
	g.waited = true
	return ""
}

func (g *lateSearchGUID) Schedule(keys ...frontend.RatingKey) {
	for _, key := range keys {
		if key == fightClub.Key {
			g.verified = g.verifyOnSchedule
		}
	}
}

func (*lateSearchGUID) ExactKey(context.Context, string) (frontend.RatingKey, error) {
	return 0, frontend.ErrNotFound
}

func (*lateSearchGUID) Lookup(context.Context, string) (frontend.RatingKey, error) {
	return 0, frontend.ErrNotFound
}

func TestLibrarySearchUsesAvailableGUIDWithoutWaiting(t *testing.T) {
	for _, tc := range []struct {
		name     string
		verified bool
		want     string
	}{
		{"verified before response", true, searchRefreshGUID},
		{"still unverified", false, guidFor(&fightClub)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			source := &lateSearchGUID{verifyOnSchedule: tc.verified}
			f.srv.setPlexGUID(source)

			rec := f.get(t, "/library/search?query=Fjord+Harbor&limit=100",
				"X-Plex-Product", "Plex for Amazon FireTV", "X-Plex-Platform", "Android",
				"X-Plex-Device", "AFTKA", "X-Plex-Version", "2026.23.1")
			if rec.Code != http.StatusOK {
				t.Fatalf("search status %d: %s", rec.Code, rec.Body)
			}
			if source.waited {
				t.Fatal("search waited for remote identity verification")
			}
			body := rec.Body.String()
			if !strings.Contains(body, `ratingKey="`+fightClub.Key.String()+`"`) ||
				!strings.Contains(body, `guid="`+tc.want+`"`) || !strings.Contains(body, "<Part ") {
				t.Fatalf("expected the playable search result with GUID %q: %s", tc.want, body)
			}
		})
	}
}
