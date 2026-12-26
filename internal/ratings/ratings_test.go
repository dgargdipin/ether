package ratings

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSourceScalesAndHonestPlexImages(t *testing.T) {
	bs, rated, e := parseOMDb([]byte(`{"Response":"True","Rated":"TV-G","Ratings":[{"Source":"Internet Movie Database","Value":"8.2/10"},{"Source":"Rotten Tomatoes","Value":"94%"},{"Source":"Metacritic","Value":"85/100"}]}`))
	if e != nil || len(bs) != 3 || rated != "TV-G" {
		t.Fatalf("parse %v %q %v", bs, rated, e)
	}
	if bs[0].PlexValue() != 8.2 || bs[1].PlexValue() != 9.4 || bs[1].PlexImage() != "rottentomatoes://image.rating.ripe" || bs[2].PlexImage() != "" {
		t.Fatalf("bad scale/icon %v", bs)
	}
	mdb, cert, e := parseMDBList([]byte(`{"certification":"PG-13","keywords":[{"name":"certified-fresh"}],"ratings":[{"source":"letterbox","value":4.1,"votes":20},{"source":"tomatoesaudience","value":40,"votes":30},{"source":"tomatoes","value":91,"votes":40},{"source":"imdb","value":8.2,"votes":50},{"source":"metacritic","value":74,"votes":60},{"source":"tmdb","value":83,"votes":70},{"source":"trakt","value":87,"votes":80},{"source":"unknown","value":99},{"source":"tomatoes","value":999}]}`))
	if e != nil || cert != "PG-13" || len(mdb) != 7 || mdb[0].Source != "letterboxd" || mdb[0].Scale != 5 || mdb[0].PlexValue() != 8.2 || mdb[0].Votes != 20 || mdb[1].Source != "popcorn" || mdb[1].PlexImage() != "rottentomatoes://image.rating.spilled" || mdb[2].State != "certified" || mdb[5].Source != "tmdb" || mdb[6].Source != "trakt" {
		t.Fatalf("MDB scale %v %v", mdb, e)
	}
	plain, _, e := parseMDBList([]byte(`{"ratings":[{"source":"tomatoes","value":100,"votes":500}]}`))
	if e != nil || len(plain) != 1 || plain[0].State != "" {
		t.Fatalf("score alone granted certification: %v %v", plain, e)
	}
}
func TestCacheTTLKeysAndRedaction(t *testing.T) {
	ctx := context.Background()
	db, e := store.OpenMemory(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("apikey") != "secret" || r.URL.Query().Get("i") != "tt0000001" {
			t.Error("missing owner key or IMDb ID")
		}
		_, _ = w.Write([]byte(`{"Response":"True","Ratings":[{"Source":"Internet Movie Database","Value":"8/10"}]}`))
	}))
	defer srv.Close()
	now := time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)
	s := New(db, Options{OMDbBaseURL: srv.URL, Now: func() time.Time { return now }})
	cfg := Settings{Enabled: true, Provider: "omdb", APIKey: "secret", Audience: "imdb", CacheHours: 1}
	if e = s.SaveSettings(ctx, cfg); e != nil {
		t.Fatal(e)
	}
	read, e := s.Settings(ctx)
	b, _ := json.Marshal(read)
	if e != nil || strings.Contains(string(b), "secret") || read.APIKey != Redacted {
		t.Fatal("API key exposed")
	}
	if e = s.SaveSettings(ctx, read); e != nil {
		t.Fatal(e)
	}
	title := &core.Title{Key: core.MovieKey(1), IDs: core.IDs{IMDB: "tt0000001"}}
	if _, e = s.Refresh(ctx, title); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Refresh(ctx, title); e != nil {
		t.Fatal(e)
	}
	if calls != 1 {
		t.Fatal("cache did not suppress duplicate lookup")
	}
	// A home-sized page reads the local badges within a library-scale-invariant ceiling.
	titles := make([]core.Title, 1600)
	for n := range titles {
		titles[n] = core.Title{Key: core.MovieKey(int64(n + 1))}
	}
	titles[0] = *title
	measured, stats := store.WithQueryStats(ctx)
	page, e := s.CachedMany(measured, titles)
	if e != nil || len(page[title.Key]) != 1 || stats.Queries() > 10 || calls != 1 {
		t.Fatalf("page cache: badges=%v queries=%d provider=%d err=%v", page[title.Key], stats.Queries(), calls, e)
	}
	now = now.Add(2 * time.Hour)
	cached, e := s.Cached(ctx, title)
	if e != nil || cached != nil {
		t.Fatal("expired cache served as current")
	}
	if _, e = s.Refresh(ctx, title); e != nil || calls != 2 {
		t.Fatalf("cache refresh %v %d", e, calls)
	}
}
func TestMDBListRouteAndMissingValues(t *testing.T) {
	ctx := context.Background()
	db, e := store.OpenMemory(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tmdb/show/42/" {
			t.Error(r.URL.Path)
		}
		if r.URL.Query().Get("append_to_response") != "keyword" {
			t.Error("MDBList lookup did not request certification keywords")
		}
		_, _ = w.Write([]byte(`{"ratings":[{"source":"imdb","value":8.4},{"source":"letterboxd","value":null}]}`))
	}))
	defer srv.Close()
	s := New(db, Options{MDBListBaseURL: srv.URL})
	if e = s.SaveSettings(ctx, Settings{Enabled: true, Provider: "mdblist", APIKey: "x", CacheHours: 24}); e != nil {
		t.Fatal(e)
	}
	bs, e := s.Refresh(ctx, &core.Title{Key: core.ShowKey(42), Type: core.TypeShow, IDs: core.IDs{TMDB: 42}})
	if e != nil || len(bs) != 1 || bs[0].Value != 8.4 {
		t.Fatalf("bad lookup %v %v", bs, e)
	}
}

// A fresh lookup hands the provider's US certification to the catalogue,
// and Backfill looks up unrated titles nobody opened, a few per cycle,
// skipping ones the provider already answered.
func TestCertificationHandOffAndBackfill(t *testing.T) {
	ctx := context.Background()
	db, e := store.OpenMemory(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"Response":"True","Rated":"TV-PG","Ratings":[]}`))
	}))
	defer srv.Close()
	type cert struct {
		key             core.RatingKey
		label, provider string
	}
	var got []cert
	unrated := []core.Title{}
	for i := int64(1); i <= 6; i++ {
		unrated = append(unrated, core.Title{Key: core.MovieKey(i), Type: core.TypeMovie, IDs: core.IDs{TMDB: i, IMDB: "tt000000" + string(rune('0'+i))}})
	}
	s := New(db, Options{OMDbBaseURL: srv.URL,
		Certification: func(_ context.Context, key core.RatingKey, label, provider string) error {
			got = append(got, cert{key, label, provider})
			return nil
		},
		Unrated: func(_ context.Context, after core.RatingKey, limit int) ([]core.Title, error) {
			var out []core.Title
			for _, t := range unrated {
				if t.Key > after && len(out) < limit {
					out = append(out, t)
				}
			}
			return out, nil
		},
	})
	s.Backfill(ctx)
	if len(s.queue) != 0 {
		t.Fatal("backfill ran with ratings disabled")
	}
	if e = s.SaveSettings(ctx, Settings{Enabled: true, Provider: "omdb", APIKey: "k", CacheHours: 24}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Refresh(ctx, &unrated[0]); e != nil {
		t.Fatal(e)
	}
	if len(got) != 1 || got[0] != (cert{core.MovieKey(1), "TV-PG", "omdb"}) {
		t.Fatalf("certification hand-off %+v", got)
	}
	s.Backfill(ctx)
	if len(s.queue) != backfillBatch {
		t.Fatalf("queued %d, want %d", len(s.queue), backfillBatch)
	}
	first := <-s.queue
	if first.Key != core.MovieKey(2) {
		t.Fatalf("title 1 is cached and must be skipped, got %v first", first.Key)
	}
}

func TestOMDbRefusalPausesBackfillWithoutAdvancingCursor(t *testing.T) {
	for body, code := range map[string]ProviderErrorCode{
		`{"Response":"False","Error":"Request limit reached!"}`: ProviderDailyLimit,
		`{"Response":"False","Error":"Invalid API key!"}`:       ProviderKeyRejected,
	} {
		_, _, err := parseOMDb([]byte(body))
		var failure *ProviderError
		if !errors.As(err, &failure) || failure.Code != code {
			t.Fatalf("expected %s for %s, got %v", code, body, err)
		}
	}

	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	scanned := 0
	s := New(db, Options{
		Now: func() time.Time { return now },
		Unrated: func(context.Context, core.RatingKey, int) ([]core.Title, error) {
			scanned++
			return []core.Title{{Key: core.MovieKey(1), Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0000001"}}}, nil
		},
	})
	if err := s.SaveSettings(ctx, Settings{Enabled: true, Provider: "omdb", APIKey: "k", CacheHours: 24}); err != nil {
		t.Fatal(err)
	}
	s.qmu.Lock()
	pause := &ProviderError{Provider: "omdb", Code: ProviderSlowDown, RetryAt: now.Add(time.Hour)}
	s.cooldown["omdb"] = pause
	s.qmu.Unlock()
	err = s.RefreshMissing(ctx)
	if !errors.Is(err, pause) || scanned != 1 || s.backfillAfter != 0 {
		t.Fatalf("paused backfill err=%v scanned=%d cursor=%d, want provider cooldown and 1/0", err, scanned, s.backfillAfter)
	}
}
