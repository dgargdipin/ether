package plex

import (
	"bytes"
	"context"
	"encoding/json"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/discovery"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/ratings"
)

type rowPosterImages struct {
	owner, catalogue []byte
}

func (s rowPosterImages) Get(context.Context, string, int) ([]byte, string, error) {
	return s.catalogue, "image/png", nil
}

func (s rowPosterImages) GetPosterForStudio(_ context.Context, title *core.Title, _, _ string, _ int, _ func(context.Context) string) (artwork.PosterImage, error) {
	if title.Key == fightClub.Key {
		return artwork.PosterImage{Data: s.owner, ContentType: "image/png", Source: "owner"}, nil
	}
	return artwork.PosterImage{Data: s.catalogue, ContentType: "image/png", Source: "tmdb"}, nil
}

func TestHomePosterRatingsRefreshWithoutOpeningTitle(t *testing.T) {
	f := newFixture(func(d *testServerDeps) {
		d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
			return experience.HomeRevision{Viewer: "same"}, nil
		}}
	})
	defer f.srv.Close()
	f.srv.testAuth().users["kid"] = core.User{ID: 30, Username: "kid", MaxContentRating: "PG"}

	ctx := t.Context()
	db := discoveryDB(t)
	started, release := make(chan string, 1), make(chan struct{})
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			started <- r.URL.Query().Get("i")
		}
		select {
		case <-release:
			_, _ = io.WriteString(w, `{"Response":"True","Ratings":[{"Source":"Rotten Tomatoes","Value":"92%"}]}`)
		case <-r.Context().Done():
		}
	}))
	defer provider.Close()
	rs := ratings.New(db, ratings.Options{OMDbBaseURL: provider.URL})
	if err := rs.SaveSettings(ctx, ratings.Settings{Enabled: true, Provider: "omdb", APIKey: "synthetic", CacheHours: 24}); err != nil {
		t.Fatal(err)
	}

	src := rowPosterImages{
		owner:     roundOnePNG(t, color.NRGBA{R: 220, A: 255}),
		catalogue: roundOnePNG(t, color.NRGBA{B: 220, A: 255}),
	}
	ov := overlays.New(db, overlays.Options{Images: src, Ratings: rs,
		OwnerArtworkVersion: func(_ context.Context, title *core.Title, kind string) string {
			if title.Key == fightClub.Key && kind == "poster" {
				return "owner-poster"
			}
			return ""
		},
		SkipTitleLayers: func(context.Context, *core.Title, string) bool { return true },
	})
	defer ov.Close()
	if err := ov.SaveSettings(ctx, overlays.Settings{Enabled: true, Ratings: true, RatingSources: []string{"tomatoes"}}); err != nil {
		t.Fatal(err)
	}
	f.srv.setDiscovery((&discovery.Features{Ratings: rs, Overlays: ov}).Frontend())

	home := func(token string) map[string]string {
		t.Helper()
		rec := f.request(t, http.MethodGet, "/hubs/promoted?count=12", map[string]string{
			"Accept": "application/json", "X-Plex-Token": token, "X-Plex-Product": "Plex for Apple TV", "X-Plex-Platform": "tvOS",
		})
		var body struct {
			MediaContainer struct {
				Hub []struct {
					HubIdentifier string
					Metadata      []struct {
						RatingKey string
						Thumb     string
					}
				}
			}
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != 200 || err != nil {
			t.Fatalf("Home status %d, decode %v: %s", rec.Code, err, rec.Body)
		}
		for _, hub := range body.MediaContainer.Hub {
			if hub.HubIdentifier == "trending.week.movie" {
				out := make(map[string]string, len(hub.Metadata))
				for _, card := range hub.Metadata {
					out[card.RatingKey] = card.Thumb
				}
				return out
			}
		}
		return nil
	}
	readPoster := func(path, etag string) *httptest.ResponseRecorder {
		t.Helper()
		rec := f.request(t, http.MethodGet, path, map[string]string{"If-None-Match": etag})
		if rec.Code != http.StatusOK || rec.Header().Get("ETag") == "" {
			t.Fatalf("poster %q status %d, ETag %q", path, rec.Code, rec.Header().Get("ETag"))
		}
		return rec
	}
	key, unrelated := fightClub.Key.String(), alien.Key.String()
	if cards := home("kid"); cards[key] != "" {
		t.Fatalf("restricted Home exposed title %s", key)
	}
	first := home(ownerToken)
	if !pmsThumbPathRe.MatchString(first[key]) || !pmsThumbPathRe.MatchString(first[unrelated]) {
		t.Fatalf("missing row poster paths: %#v", first)
	}

	workerCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		rs.RunQueue(workerCtx)
	}()
	defer func() { cancel(); <-done }()
	select {
	case imdb := <-started:
		if imdb != fightClub.IDs.IMDB {
			t.Fatalf("unexpected ratings lookup for %q", imdb)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("rendering Home did not queue the displayed title")
	}
	before := readPoster(first[key], "")
	otherBefore := readPoster(first[unrelated], "")
	checkRoundOneBase(t, before.Body.Bytes(), true, "unrated owner poster")
	if next := home(ownerToken); next[key] != first[key] {
		t.Fatalf("Home changed while ratings lookup was still waiting: %#v", next)
	}
	close(release)
	deadline := time.After(5 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		badges, err := rs.Cached(ctx, &fightClub)
		if err != nil {
			t.Fatal(err)
		}
		if len(badges) == 1 && badges[0].Source == "tomatoes" && badges[0].Value == 92 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("queued provider result did not reach the cache: %+v", badges)
		case <-tick.C:
		}
	}

	// Exercise the existing refresh of a cached Home screen without waiting
	// for its wall-clock age threshold.
	cache := f.srv.homeCache()
	cache.mu.Lock()
	for _, entry := range cache.entries {
		entry.builtAt = time.Now().Add(-homeRefreshAfter)
	}
	cache.mu.Unlock()
	if stale := home(ownerToken); stale[key] != first[key] {
		t.Fatalf("Home did not serve the cached screen during refresh: %#v", stale)
	}
	select {
	case <-cache.activity.Idle():
	case <-time.After(5 * time.Second):
		t.Fatal("Home did not finish its background refresh")
	}
	next := home(ownerToken)
	if !pmsThumbPathRe.MatchString(next[key]) || next[key] == first[key] || next[unrelated] != first[unrelated] {
		t.Fatalf("unexpected artwork revisions: before=%#v after=%#v", first, next)
	}
	after := readPoster(next[key], before.Header().Get("ETag"))
	otherAfter := readPoster(next[unrelated], "")
	checkRoundOneBase(t, after.Body.Bytes(), true, "rated owner poster")
	if bytes.Equal(before.Body.Bytes(), after.Body.Bytes()) || before.Header().Get("ETag") == after.Header().Get("ETag") {
		t.Fatal("ratings did not change rendered bytes and ETag")
	}
	if !bytes.Equal(otherBefore.Body.Bytes(), otherAfter.Body.Bytes()) || otherBefore.Header().Get("ETag") != otherAfter.Header().Get("ETag") {
		t.Fatal("unaffected artwork changed")
	}
	if denied := f.request(t, http.MethodGet, next[key], map[string]string{"X-Plex-Token": "kid"}); denied.Code != http.StatusNotFound {
		t.Fatalf("restricted viewer could read the new artwork: %d", denied.Code)
	}
	if calls.Load() != 1 {
		t.Fatalf("provider calls: %d, want 1", calls.Load())
	}
	t.Logf("owner poster %s (%d bytes) -> %s (%d bytes); neighboring poster unchanged", first[key], before.Body.Len(), next[key], after.Body.Len())
}

type recordingPosterRatings struct {
	frontend.DiscoveryOverlays
	queued []core.RatingKey
}

func (*recordingPosterRatings) NeedsPosterRating(context.Context, *core.Title) bool { return true }

func (q *recordingPosterRatings) QueuePosterRating(title core.Title) bool {
	q.queued = append(q.queued, title.Key)
	return true
}

func TestHomePosterRatingsSkipSupersededRefresh(t *testing.T) {
	f := newFixture(func(d *testServerDeps) {
		d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
			return experience.HomeRevision{Viewer: "same"}, nil
		}}
	})
	defer f.srv.Close()
	if rec := f.get(t, "/hubs/promoted?count=12"); rec.Code != http.StatusOK {
		t.Fatalf("seed Home: %d %s", rec.Code, rec.Body.String())
	}
	queue := &recordingPosterRatings{}
	d := (&discovery.Features{Ratings: ratings.New(nil, ratings.Options{})}).Frontend()
	d.Overlays = queue
	f.srv.setDiscovery(d)

	cache := f.srv.homeCache()
	var key string
	supersede := true
	var replacement homeEntry
	cache.mu.Lock()
	if len(cache.entries) != 1 {
		cache.mu.Unlock()
		t.Fatal("expected one retained Home screen")
	}
	for k, entry := range cache.entries {
		key = k
		entry.build = func(ctx context.Context, _ *http.Request) homeBuild {
			notePosterRating(ctx, &fightClub, fightClub.Key.String())
			notePosterRating(ctx, &alien, alien.Key.String())
			if supersede {
				// A newer foreground screen with the same stamp inherits
				// the old flight. Generation still prevents the old publish.
				cache.mu.Lock()
				replacement = *cache.entries[key]
				cache.generation++
				replacement.generation = cache.generation
				replacement.flight = nil
				cache.mu.Unlock()
				f.srv.storeHome(ctx, &replacement)
			}
			return homeBuild{mc: &model.MediaContainer{Hub: []model.Hub{{
				HubIdentifier: "trending.week.movie",
				Metadata:      []model.Metadata{{RatingKey: fightClub.Key.String(), Thumb: "/poster"}},
			}}}}
		}
	}
	cache.mu.Unlock()

	f.srv.refreshHome(key)
	cache.mu.Lock()
	retained := cache.entries[key]
	cache.mu.Unlock()
	if retained != &replacement || len(queue.queued) != 0 {
		t.Fatalf("superseded refresh replaced retained screen = %t, ratings queued = %v", retained != &replacement, queue.queued)
	}
	supersede = false
	f.srv.refreshHome(key)
	if len(queue.queued) != 1 || queue.queued[0] != fightClub.Key {
		t.Fatalf("published refresh queued %v, want the visible poster %s", queue.queued, fightClub.Key)
	}
}
