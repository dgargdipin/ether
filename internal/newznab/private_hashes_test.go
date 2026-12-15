package newznab

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	privHashShared = "1111111111111111111111111111111111111111"
	privHashOther  = "2222222222222222222222222222222222222222"
)

func torrentItem(title, guid, hash string, private bool) string {
	priv := "0"
	if private {
		priv = "1"
	}
	return fmt.Sprintf(`<item><title>%s</title><guid>%s</guid><link>magnet:?xt=urn:btih:%s</link><torznab:attr name="infohash" value="%s"/><torznab:attr name="private" value="%s"/></item>`, title, guid, hash, hash, priv)
}

// A search's private copies count for its ask, live and when the answer
// comes from the result cache, in memory or in the database.
func TestSearchKeepsPrivateHashes(t *testing.T) {
	forgetPrivate(t)
	for _, withDB := range []bool{false, true} {
		ctx := context.Background()
		var db *sql.DB
		if withDB {
			var err error
			if db, err = store.OpenMemory(ctx); err != nil {
				t.Fatal(err)
			}
			defer db.Close()
		}
		var searches atomic.Int32
		srv := httptest.NewServer(newznabSearchHandler(func(w http.ResponseWriter, r *http.Request) {
			searches.Add(1)
			fmt.Fprint(w, rssEnvelope(
				torrentItem("Film.2024.1080p.WEB-DL-PRIV", "p", privHashShared, true),
				torrentItem("Film.2024.1080p.WEB-DL-GRP", "s", privHashShared, false),
				torrentItem("Film.2024.720p.WEB-DL-GRP", "o", privHashOther, false),
			))
		}))
		defer srv.Close()
		cfg := testConfig(srv.URL)
		cfg.Protocol = "torrent"
		req := core.SearchRequest{Type: core.TypeMovie, Title: "Film", Year: 2024}
		c := New(cfg, db, Options{})
		for i, answer := range []string{"live", "cache"} {
			if withDB && i > 0 {
				waitSearchCache(t, c.cacheWriter)
				c = New(cfg, db, Options{}) // a restart reads the stored row
			}
			gctx, gather, _ := core.WithSearchGather(ctx)
			before := searches.Load()
			rs, err := c.Search(gctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if (answer == "cache") != (searches.Load() == before) {
				t.Fatalf("db %v: %s answer made %d requests", withDB, answer, searches.Load()-before)
			}
			if got := gather.PrivateHashes(); !slices.Equal(got, []string{privHashShared}) {
				t.Fatalf("db %v, %s: private hashes %v (results %v), want the private copy's", withDB, answer, got, rs)
			}
		}
	}
}

// Cached results keep the private copies a de-duplication dropped from
// them, in memory and in the database, and a row stored before they were
// kept (format 2) is a miss.
func TestCachedResultsKeepDroppedPrivateHashes(t *testing.T) {
	forgetPrivate(t)
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for name, sdb := range map[string]*sql.DB{"memory": nil, "database": db} {
		c := New(testConfig("https://x"), sdb, Options{})
		putCtx, _ := core.WithPrivateHashes(ctx)
		core.NotePrivateHashes(putCtx, []string{privHashShared})
		c.cachePut(putCtx, "k", []core.Release{{ID: "public", Protocol: core.ProtocolTorrent, InfoHash: privHashShared}})
		if sdb != nil {
			waitSearchCache(t, c.cacheWriter)
		}
		getCtx, gather, _ := core.WithSearchGather(ctx)
		if _, ok := c.cacheGet(getCtx, "k"); !ok {
			t.Fatalf("%s: cache miss", name)
		}
		if got := gather.PrivateHashes(); !slices.Equal(got, []string{privHashShared}) {
			t.Fatalf("%s: private hashes %v after a cached read", name, got)
		}
	}
	if _, err := db.Exec(`INSERT INTO newznab_cache(cache_key, indexer_id, results, expires_at) VALUES('old','idx1',?,9999999999)`,
		`{"identity":"`+searchIdentity(testConfig("https://x"))+`","format":2,"releases":[{"id":"public"}]}`); err != nil {
		t.Fatal(err)
	}
	if _, ok := New(testConfig("https://x"), db, Options{}).cacheGet(ctx, "old"); ok {
		t.Fatal("a format 2 row was accepted")
	}
}

// A search that joins another's indexer request gets the private copies
// the leader's request saw.
func TestSearchFlightFollowerSharesPrivateHashes(t *testing.T) {
	forgetPrivate(t)
	var g searchFlights
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	leaderCtx, leaderGather, _ := core.WithSearchGather(t.Context())
	go func() {
		defer close(done)
		_, _ = g.run(leaderCtx, "k", nil, func(ctx context.Context) ([]core.Release, error) {
			close(started)
			<-release
			core.NotePrivateHashes(ctx, []string{privHashShared})
			return []core.Release{{ID: "leader"}}, nil
		})
	}()
	<-started
	wc := &waitingCtx{Context: t.Context(), waiting: make(chan struct{})}
	followerCtx, followerGather, _ := core.WithSearchGather(wc)
	got := make(chan []core.Release, 1)
	go func() {
		out, _ := g.run(followerCtx, "k", nil, func(context.Context) ([]core.Release, error) {
			return []core.Release{{ID: "own"}}, nil
		})
		got <- out
	}()
	<-wc.waiting
	close(release)
	<-done
	if out := <-got; len(out) != 1 || out[0].ID != "leader" {
		t.Fatalf("follower got %v, want the shared releases", out)
	}
	for name, gather := range map[string]*core.SearchGather{"leader": leaderGather, "follower": followerGather} {
		if got := gather.PrivateHashes(); !slices.Equal(got, []string{privHashShared}) {
			t.Fatalf("%s private hashes %v", name, got)
		}
	}
}

// A streamed answer's private rows count as they arrive, also when the
// response then fails.
func TestSearchStreamFailureKeepsPrivateHashes(t *testing.T) {
	forgetPrivate(t)
	srv := httptest.NewServer(newznabSearchHandler(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(buf, "HTTP/1.1 200 OK\r\nContent-Type: application/rss+xml\r\nConnection: close\r\n\r\n")
		fmt.Fprint(buf, `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>`)
		fmt.Fprint(buf, torrentItem("Film.2024.1080p.WEB-DL-PRIV", "p", privHashShared, true))
		fmt.Fprint(buf, `<item><title>Film.2024.720p`) // cut off
		_ = buf.Flush()
	}))
	defer srv.Close()
	cfg := testConfig(srv.URL)
	cfg.Protocol = "torrent"
	c := New(cfg, nil, Options{})
	gctx, gather, _ := core.WithSearchGather(context.Background())
	var arrived []core.Release
	_, err := c.SearchWith(gctx, core.SearchRequest{Type: core.TypeMovie, Title: "Film", Year: 2024}, func(rs []core.Release) { arrived = append(arrived, rs...) })
	if err == nil {
		t.Fatal("a cut-off answer succeeded")
	}
	if got := gather.PrivateHashes(); !slices.Equal(got, []string{privHashShared}) {
		t.Fatalf("private hashes %v after a failed streamed answer (arrived %d)", got, len(arrived))
	}
}

// A category listing read from cached answers counts the private hashes
// stored with them.
func TestCachedCategoryListingKeepsPrivateHashes(t *testing.T) {
	forgetPrivate(t)
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := New(testConfig("https://x"), db, Options{})
	putCtx, _ := core.WithPrivateHashes(ctx)
	core.NotePrivateHashes(putCtx, []string{privHashShared})
	c.cachePut(putCtx, "k", []core.Release{{ID: "public", Category: 2040, Protocol: core.ProtocolTorrent, InfoHash: privHashShared}})
	waitSearchCache(t, c.cacheWriter)
	gctx, gather, _ := core.WithSearchGather(ctx)
	rs, err := c.cachedCategoryListing(gctx, []int{2000})
	if err != nil || len(rs) != 1 {
		t.Fatalf("listing %v, %v", rs, err)
	}
	if got := gather.PrivateHashes(); !slices.Equal(got, []string{privHashShared}) {
		t.Fatalf("private hashes %v after a cached category listing", got)
	}
}

// A .torrent that shows a release is private counts when it is resolved.
func TestResolveTorrentKeepsPrivateHashes(t *testing.T) {
	forgetPrivate(t)
	doc, hash := samplePrivateTorrent(1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(doc)
	}))
	defer srv.Close()
	cfg := config.Indexer{ID: "priv-tz", Name: "priv-tz", URL: srv.URL, Enabled: true, Protocol: "torrent", DailyGrabs: 10}
	m := NewManager(nil, []config.Indexer{cfg}, Options{})
	gctx, gather, _ := core.WithSearchGather(context.Background())
	got, err := m.ResolveTorrent(gctx, core.Release{ID: "r1", GUID: "g1", Name: "Private.Film.2024.1080p", Indexer: "priv-tz", NZBURL: srv.URL + "/dl/1.torrent", Protocol: core.ProtocolTorrent})
	if err != nil || !got.Private {
		t.Fatalf("resolved %+v, %v", got, err)
	}
	if hashes := gather.PrivateHashes(); !slices.Equal(hashes, []string{hash}) {
		t.Fatalf("private hashes %v after resolving a private .torrent", hashes)
	}
}

// A feed poll's private rows count.
func TestFeedPollKeepsPrivateHashes(t *testing.T) {
	forgetPrivate(t)
	const hash = "3333333333333333333333333333333333333333"
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv := httptest.NewServer(newznabSearchHandler(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, rssEnvelope(torrentItem("Film.2024.1080p.WEB-DL-PRIV", "p", hash, true)))
	}))
	defer srv.Close()
	cfg := testConfig(srv.URL)
	cfg.Protocol = "torrent"
	c := New(cfg, db, Options{})
	rs, err := c.recent(core.WithIndexerPurpose(ctx, core.IndexerPurposeFeed), 0, 10)
	if err != nil || len(rs) != 1 {
		t.Fatalf("feed %v, %v", rs, err)
	}
	if !core.PrivateHashSeen(hash) {
		t.Fatal("a feed poll's private row did not count")
	}
}

// The cached first feed page keeps the private hashes it held.
func TestFeedPageCacheKeepsPrivateHashes(t *testing.T) {
	forgetPrivate(t)
	const hash = "3333333333333333333333333333333333333333"
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv := httptest.NewServer(newznabSearchHandler(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, rssEnvelope(torrentItem("Film.2024.1080p.WEB-DL-PRIV", "p", hash, true)))
	}))
	defer srv.Close()
	cfg := testConfig(srv.URL)
	cfg.Protocol = "torrent"
	c := New(cfg, db, Options{})
	if rs, err := c.recent(core.WithIndexerPurpose(ctx, core.IndexerPurposeFeed), 0, 10); err != nil || len(rs) != 1 {
		t.Fatalf("feed %v, %v", rs, err)
	}
	var raw string
	waitSearchCache(t, c.cacheWriter)
	if err := db.QueryRow(`SELECT results FROM newznab_cache WHERE cache_key LIKE '%|feed|%'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if _, private, ok := c.decodeCachedPrivate(raw); !ok || !slices.Equal(private, []string{hash}) {
		t.Fatalf("the cached feed page keeps private hashes %v (ok %v)", private, ok)
	}
}

// Private rows of cached answers count before the category filter, also
// in rows stored without a private set.
func TestCachedCategoryListingCountsPrivateRows(t *testing.T) {
	forgetPrivate(t)
	const hashA = "5555555555555555555555555555555555555555"
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := New(testConfig("https://x"), db, Options{})
	music := func(id, hash string) core.Release {
		return core.Release{ID: id, Category: 3000, Protocol: core.ProtocolTorrent, InfoHash: hash, Private: true}
	}
	c.cachePut(ctx, "a", []core.Release{music("a", hashA)}) // no private set on ctx
	waitSearchCache(t, c.cacheWriter)
	if rs, err := c.cachedCategoryListing(ctx, []int{2000}); err != nil || len(rs) != 0 {
		t.Fatalf("listing %v, %v", rs, err)
	}
	if !core.PrivateHashSeen(hashA) {
		t.Fatal("a private row the category listing filtered did not count")
	}
}

// The same holds for the bulk reuse of cached answers.
func TestCachedReleasesCountPrivateRows(t *testing.T) {
	forgetPrivate(t)
	const hashB = "6666666666666666666666666666666666666666"
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m := NewManager(db, []config.Indexer{testConfig("https://x")}, Options{})
	c := m.Clients()[0]
	c.cachePut(ctx, "b", []core.Release{{ID: "b", Category: 3000, Protocol: core.ProtocolTorrent, InfoHash: hashB, Private: true}})
	waitSearchCache(t, c.cacheWriter)
	if _, err := m.CachedReleases(ctx); err != nil {
		t.Fatal(err)
	}
	if !core.PrivateHashSeen(hashB) {
		t.Fatal("a private row of the bulk reuse did not count")
	}
}

// A buffered answer whose private item is followed by an error document
// still counts the item.
func TestBufferedErrorKeepsPrivateHashes(t *testing.T) {
	forgetPrivate(t)
	const hash = "4444444444444444444444444444444444444444"
	body := `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>` +
		torrentItem("Film.2024.1080p.WEB-DL-PRIV", "p", hash, true) + `<error code="900" description="internal"/></channel></rss>`
	if _, err := parseFeed([]byte(body), "ix"); err == nil {
		t.Fatal("an error document parsed")
	}
	if !core.PrivateHashSeen(hash) {
		t.Fatal("the private item before the error did not count")
	}
}

// A JSON answer's private item counts as it is parsed.
func TestJSONParseCountsPrivateItems(t *testing.T) {
	forgetPrivate(t)
	const hash = "8888888888888888888888888888888888888888"
	body := `{"rss":{"channel":{"item":{"title":"Film.2024.1080p.WEB-DL-PRIV","guid":"p","link":"https://x/dl/p.torrent","attr":[` +
		`{"@attributes":{"name":"infohash","value":"` + hash + `"}},{"@attributes":{"name":"private","value":"1"}}]}}}}`
	got, err := parseFeed([]byte(body), "ix")
	if err != nil || len(got) != 1 || !got[0].Private {
		t.Fatalf("parsed %+v, %v", got, err)
	}
	if !core.PrivateHashSeen(hash) {
		t.Fatal("the JSON answer's private item did not count")
	}
}

// forgetPrivate starts a test, and leaves it, with no private copy seen.
func forgetPrivate(t *testing.T) {
	core.ForgetPrivateHashes()
	t.Cleanup(core.ForgetPrivateHashes)
}
