package plexmeta

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const movieGUID = "plex://movie/5d7768265af944001f1f6976"

func testService(t *testing.T, h http.Handler, enabled bool) *Service {
	t.Helper()
	db := store.OpenTest(t)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	s := New(db, Options{
		HTTP:    srv.Client(),
		BaseURL: srv.URL,
		Token:   func() string { return "fixture" },
		ClientIdentifier: func() string {
			return "install-id"
		},
		GUID: func(context.Context, core.RatingKey) string { return movieGUID },
		Enabled: func() bool {
			return enabled
		},
		Background: true,
		Now:        func() time.Time { return time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC) },
	})
	t.Cleanup(s.Close)
	return s
}

func TestCachedNeverCallsProvider(t *testing.T) {
	var calls atomic.Int32
	s := testService(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
		time.Sleep(time.Second)
	}), true)
	if _, ok := s.Cached(context.Background(), core.MovieKey(550)); ok {
		t.Fatal("empty cache hit")
	}
	if calls.Load() != 0 {
		t.Fatal("Cached talked to Plex")
	}
}

func TestBackgroundFetchAndApply(t *testing.T) {
	s := testService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Client-Identifier") != "install-id" {
			t.Fatalf("client id %q", r.Header.Get("X-Plex-Client-Identifier"))
		}
		if r.URL.Path != "/library/metadata/5d7768265af944001f1f6976" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"MediaContainer":{"Metadata":[{
			"guid":"` + movieGUID + `","type":"movie",
			"slug":"fight-club","summary":"Plex summary","tagline":"Plex tagline","year":1999,
			"originallyAvailableAt":"1999-10-15","contentRating":"R",
			"studio":"Plex Studio","thumb":"https://metadata-static.plex.tv/p.jpg",
			"art":"/library/metadata/x/art","audienceRating":9.1,"rating":8.8,
			"Genre":[{"tag":"Drama"}],
			"Role":[{"tag":"Theo Varga","role":"Alex","thumb":"https://image.plex.tv/a.jpg"}]
		}]}}`))
	}), true)
	s.Schedule(core.MovieKey(550))
	s.Wait()
	got, ok := s.Cached(context.Background(), core.MovieKey(550))
	if !ok || got.Slug != "fight-club" || got.Summary != "Plex summary" || got.Studio != "Plex Studio" || got.ThumbURL == "" {
		t.Fatalf("cached %+v ok=%v", got, ok)
	}
	title := core.Title{Title: "TMDB", Summary: "TMDB summary", ContentRating: "PG-13", Released: time.Date(1998, 1, 1, 0, 0, 0, 0, time.UTC), Year: 1998}
	released := title.Released
	ApplyDisplay(&title, got.Overlay)
	if title.Summary != "Plex summary" || title.ContentRating != "R" || title.Year != 1999 || !title.Released.Equal(released) {
		t.Fatalf("apply %+v", title)
	}
}

// The metadata provider sends capitalised arrays next to the scalar fields
// (Guid next to guid, Rating next to rating, Studio and Summary likewise).
// encoding/json matches keys case-insensitively, so an array must not land
// in the scalar field and fail the whole decode.
func TestProviderArraysBesideScalarsDecode(t *testing.T) {
	s := testService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"MediaContainer":{"size":1,"Metadata":[{
			"guid":"` + movieGUID + `","type":"movie","rating":7.2,
			"studio":"Plex Studio","summary":"Plex summary","slug":"fight-club",
			"contentRating":"R","year":1999,
			"Genre":[{"tag":"Drama"}],
			"Guid":[{"id":"imdb://tt0137523"},{"id":"tmdb://550"}],
			"Rating":[{"image":"imdb://image.rating","type":"audience","value":8.8}],
			"Studio":[{"tag":"Plex Studio"},{"tag":"Another Studio"}],
			"Summary":[{"size":100,"tag":"Short summary.","type":"default"}]
		}]}}`))
	}), true)
	s.Schedule(core.MovieKey(550))
	s.Wait()
	got, ok := s.Cached(context.Background(), core.MovieKey(550))
	if !ok || got.Summary != "Plex summary" || got.Studio != "Plex Studio" || got.Rating != 7.2 || got.Slug != "fight-club" || len(got.Ratings) != 1 || got.Ratings[0] != (Rating{Image: "imdb://image.rating", Type: "audience", Value: 8.8}) {
		t.Fatalf("cached %+v ok=%v", got, ok)
	}
}

func TestToggleOffDoesNotFetch(t *testing.T) {
	var calls atomic.Int32
	s := testService(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}), false)
	s.Schedule(core.MovieKey(550))
	s.Wait()
	if calls.Load() != 0 {
		t.Fatal("disabled service fetched")
	}
}

func TestStaleWhileRevalidate(t *testing.T) {
	s := testService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"MediaContainer":{"Metadata":[{"guid":"` + movieGUID + `","type":"movie","summary":"fresh"}]}}`))
	}), true)
	old := Overlay{Summary: "stale"}
	if err := s.store(context.Background(), core.MovieKey(550), movieGUID, old, s.o.Now().Add(-31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, ok := s.Cached(context.Background(), core.MovieKey(550))
	if !ok || got.Summary != "stale" || !got.Stale(s.o.Now()) {
		t.Fatalf("stale serve %+v ok=%v", got, ok)
	}
	s.Schedule(core.MovieKey(550))
	s.Wait()
	got, ok = s.Cached(context.Background(), core.MovieKey(550))
	if !ok || got.Summary != "fresh" {
		t.Fatalf("refresh %+v ok=%v", got, ok)
	}
}

func TestBreakerOn429(t *testing.T) {
	var calls atomic.Int32
	s := testService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}), true)
	s.Schedule(core.MovieKey(550))
	s.Wait()
	if !s.brk.Open() {
		t.Fatal("breaker stayed closed")
	}
	s.Schedule(core.MovieKey(550))
	s.Wait()
	if calls.Load() != 1 {
		t.Fatalf("breaker did not skip refetch: %d", calls.Load())
	}
}

func TestBreakerSuccessKeepsRetryAfter(t *testing.T) {
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	b := breaker{cooldown: time.Minute, threshold: 5, now: func() time.Time { return now }}
	b.Failure(0, true)
	if !b.Open() {
		t.Fatal("headerless 429 did not open breaker")
	}
	b.Failure(2*time.Minute, true)
	b.Failure(0, true)
	if !b.Open() {
		t.Fatal("expected open after 429")
	}
	b.Success()
	if !b.Open() {
		t.Fatal("success cleared Retry-After")
	}
	now = now.Add(time.Minute)
	if !b.Open() {
		t.Fatal("shorter 429 reduced cooldown")
	}
	now = now.Add(time.Minute)
	if b.Open() {
		t.Fatal("still open after Retry-After")
	}
}

func TestPeopleThumbsMustBeAllowlisted(t *testing.T) {
	got := peopleFrom("https://metadata.provider.plex.tv", []providerPerson{
		{Tag: "Ada", Thumb: "/library/people/1/thumb"},
		{Tag: "Bea", Thumb: "https://image.plex.tv/a.jpg"},
		{Tag: "Cal", Thumb: "https://evil.example/x.jpg"},
	})
	if len(got) != 3 {
		t.Fatalf("%+v", got)
	}
	if got[0].Thumb != "https://metadata.provider.plex.tv/library/people/1/thumb" {
		t.Fatalf("relative %q", got[0].Thumb)
	}
	if got[1].Thumb != "https://image.plex.tv/a.jpg" {
		t.Fatalf("abs %q", got[1].Thumb)
	}
	if got[2].Thumb != "" {
		t.Fatalf("kept off-allowlist %q", got[2].Thumb)
	}
}

func TestImageHostAllowlist(t *testing.T) {
	for _, host := range []string{"metadata-static.plex.tv", "image.plex.tv", "images.plex.tv", "metadata.provider.plex.tv"} {
		if !ImageHost(host) {
			t.Fatalf("rejected %s", host)
		}
	}
	for _, host := range []string{"evil.plex.tv", "cdn.image.plex.tv", "example.com", "metadata.provider.plex.tv.evil.com"} {
		if ImageHost(host) {
			t.Fatalf("allowed %s", host)
		}
	}
}

func TestApplyDisplayKeepsTMDBPeopleAndGenres(t *testing.T) {
	title := core.Title{
		Genres: []string{"Drama"},
		Cast:   []core.Person{{TMDB: 42, Name: "Theo Varga", Role: "Old", ThumbPath: "/tmdb.jpg"}},
	}
	ApplyDisplay(&title, Overlay{
		Genres: []string{"PlexGenre"},
		Cast: []Person{
			{Name: "Theo Varga", Role: "Alex", Thumb: "https://image.plex.tv/a.jpg"},
			{Name: "Only Plex", Role: "Extra"},
		},
	})
	if len(title.Genres) != 1 || title.Genres[0] != "Drama" {
		t.Fatalf("genres %+v", title.Genres)
	}
	if len(title.Cast) != 1 || title.Cast[0].TMDB != 42 || title.Cast[0].Role != "Alex" || title.Cast[0].ThumbPath != "https://image.plex.tv/a.jpg" {
		t.Fatalf("cast %+v", title.Cast)
	}
}

func TestSaferRating(t *testing.T) {
	for _, rating := range []string{"XXX", "unrecognized", "NC-17"} {
		for _, got := range []string{SaferRating("PG", rating), SaferRating(rating, "PG")} {
			if got != rating || !contentrating.EnforceExceeds(got, "PG") {
				t.Fatalf("SaferRating downgraded %q to %q", rating, got)
			}
		}
	}
	if got := SaferRating("PG", "R"); got != "R" {
		t.Fatal(got)
	}
	if got := SaferRating("R", "PG"); got != "R" {
		t.Fatal(got)
	}
	if got := SaferRating("PG", ""); got != "PG" {
		t.Fatal(got)
	}
	if contentrating.Exceeds(SaferRating("PG", "R"), "PG") == false {
		t.Fatal("safer R should exceed PG")
	}
}

func TestApplyDisplayDoesNotChangeReleased(t *testing.T) {
	released := time.Date(1999, 10, 15, 0, 0, 0, 0, time.UTC)
	title := core.Title{Released: released, AddedAt: released, Summary: "TMDB"}
	ApplyDisplay(&title, Overlay{Summary: "Plex", AvailableAt: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), Year: 2000})
	if !title.Released.Equal(released) || !title.AddedAt.Equal(released) {
		t.Fatalf("dates changed: %+v", title)
	}
	if title.DateAdded(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) != released {
		t.Fatal("date-added followed Plex")
	}
}
