package newznab

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

var testRelID = releaseID("idx1", "guid-1", "")

const recordedNZB = `<nzb><file subject="Show.S01E02.1080p.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">r1@x</segment><segment bytes="500" number="2">r2@x</segment></segments></file></nzb>`

// recordIndexer answers NZB downloads with body for every path in serve and
// 404 elsewhere, counting the requests that reach it.
type recordIndexer struct {
	server   *httptest.Server
	requests atomic.Int64
	gate     chan struct{} // when set, each download waits for it
}

func newRecordIndexer(t *testing.T, status int, body string, serve ...string) *recordIndexer {
	ix := &recordIndexer{}
	ix.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("t") == "caps" {
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/></searching></caps>`)
			return
		}
		ix.requests.Add(1)
		if ix.gate != nil {
			<-ix.gate
		}
		for _, p := range serve {
			if strings.TrimRight(r.URL.Path, "/") == p {
				w.WriteHeader(status)
				fmt.Fprint(w, body)
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(ix.server.Close)
	return ix
}

func openRecordClient(t *testing.T, cfg config.Indexer, db *sql.DB, opts Options) (*Client, vault.Store) {
	t.Helper()
	lib, err := vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	opts.Vault = lib
	c := New(cfg, db, opts)
	t.Cleanup(c.cacheWriter.close)
	return c, lib
}

func fetchRows(t *testing.T, c *Client) []FetchRecord {
	t.Helper()
	waitPayloadWrites(t, c.cacheWriter)
	waitRejectedKeeps(t, c)
	waitFetchWrites(t, &c.cacheWriter.fetches)
	m := &Manager{db: c.db, opts: Options{cacheWriter: c.cacheWriter}}
	page, err := m.Fetches(t.Context(), FetchQuery{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	return page.Fetches
}

func waitFetchWrites(t *testing.T, l *fetchLog) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		l.mu.Lock()
		idle := l.idle == nil && len(l.queue) == 0
		l.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("fetch record writer did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestFetchRecordRecordsEveryIndexerDownload(t *testing.T) {
	episode := &core.Title{Key: core.EpisodeKey(1399, 1, 2), Type: core.TypeEpisode, ShowKey: core.ShowKey(1399)}
	cases := []struct {
		name     string
		status   int
		body     string
		serve    []string
		guidOnly bool
		ctx      func(context.Context) context.Context
		want     FetchRecord // fields compared: Requests, Outcome, Status, TitleKey, ShowKey, Purpose
		keyPfx   string
	}{
		{name: "downloaded", status: 200, body: recordedNZB, serve: []string{"/nzb"},
			ctx:  func(ctx context.Context) context.Context { return core.WithFetchTitle(ctx, episode) },
			want: FetchRecord{Requests: 1, Outcome: FetchDownloaded, TitleKey: episode.Key, ShowKey: episode.ShowKey}, keyPfx: "nzb:"},
		{name: "path fallback", status: 200, body: recordedNZB, serve: []string{"/api/newznab"}, guidOnly: true,
			want: FetchRecord{Requests: 2, Outcome: FetchDownloaded}, keyPfx: "nzb:"},
		{name: "error page", status: 200, body: `<html><body>Invalid API key</body></html>`, serve: []string{"/nzb"},
			want: FetchRecord{Requests: 1, Outcome: FetchNotNZB}},
		{name: "server error", status: 500, body: "boom", serve: []string{"/nzb"},
			want: FetchRecord{Requests: 1, Outcome: FetchHTTPError, Status: 500}},
		{name: "rate limited", status: 429, body: "slow down", serve: []string{"/nzb"},
			want: FetchRecord{Requests: 1, Outcome: FetchRateLimited, Status: 429}},
		{name: "bad key", status: 200, body: `<error code="100" description="Incorrect user credentials"/>`, serve: []string{"/nzb"},
			want: FetchRecord{Requests: 1, Outcome: FetchAuthRefused, Status: 200}},
		{name: "error document", status: 200, body: `<error code="300" description="No such item"/>`, serve: []string{"/nzb"},
			want: FetchRecord{Requests: 1, Outcome: FetchIndexerErr, Status: 200}},
		{name: "sparse", status: 200, body: unplayableSparseNZB, serve: []string{"/nzb"},
			want: FetchRecord{Requests: 1, Outcome: "rejected_" + vault.RejectSparse}, keyPfx: vault.RejectedKeyPrefix},
		{name: "executable", status: 200, body: unplayableExecutableNZB, serve: []string{"/nzb"},
			want: FetchRecord{Requests: 1, Outcome: "rejected_" + vault.RejectExecutable}, keyPfx: vault.RejectedKeyPrefix},
		{name: "queued playback", status: 200, body: recordedNZB, serve: []string{"/nzb"},
			ctx: func(ctx context.Context) context.Context {
				return core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
			},
			want: FetchRecord{Requests: 1, Outcome: FetchDownloaded, Purpose: "playback"}, keyPfx: "nzb:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ix := newRecordIndexer(t, tc.status, tc.body, tc.serve...)
			db := store.OpenTest(t)
			if strings.HasPrefix(tc.name, "queued") {
				var err error
				if db, err = store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "ether.db")); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { db.Close() })
			}
			c, _ := openRecordClient(t, testConfig(ix.server.URL), db, Options{})
			rel := core.Release{ID: testRelID, GUID: "guid-1", Name: "Show.S01E02.1080p", Size: 1000, NZBURL: ix.server.URL + "/nzb?id=1"}
			if tc.guidOnly {
				rel.NZBURL = ""
			}
			ctx := t.Context()
			if tc.ctx != nil {
				ctx = tc.ctx(ctx)
			}
			_, _ = c.FetchNZB(ctx, rel)
			// A second fetch is a vault hit, a store-failure pause or a refused
			// executable: only a request that reaches the indexer is recorded.
			before := ix.requests.Load()
			_, _ = c.FetchNZB(ctx, rel)
			rows := fetchRows(t, c)
			wantRows := 1 + int(ix.requests.Load()-before)/max(tc.want.Requests, 1)
			if len(rows) != wantRows {
				t.Fatalf("rows=%d want %d (indexer requests %d): %+v", len(rows), wantRows, ix.requests.Load(), rows)
			}
			got := rows[len(rows)-1]
			if got.Requests != tc.want.Requests || got.Outcome != tc.want.Outcome || got.Status != tc.want.Status ||
				got.TitleKey != tc.want.TitleKey || got.ShowKey != tc.want.ShowKey || (tc.want.Purpose != "" && got.Purpose != tc.want.Purpose) {
				t.Fatalf("record %+v, want %+v", got, tc.want)
			}
			if got.IndexerID != "idx1" || got.ReleaseID != testRelID || got.Name != rel.Name || got.Size != 1000 || got.ID == "" || got.At.IsZero() {
				t.Fatalf("identity %+v", got)
			}
			if (rel.NZBURL != "") != strings.HasPrefix(got.LinkAlias, "link:") {
				t.Fatalf("link alias %q", got.LinkAlias)
			}
			if !strings.HasPrefix(got.VaultKey, tc.keyPfx) || (tc.keyPfx == "") != (got.VaultKey == "") {
				t.Fatalf("vault key %q, want prefix %q", got.VaultKey, tc.keyPfx)
			}
		})
	}
}

// Joined callers and refusals spend no download and leave no record.
func TestFetchRecordSkipsWaitersAndRefusals(t *testing.T) {
	ix := newRecordIndexer(t, 200, recordedNZB, "/nzb")
	ix.gate = make(chan struct{})
	cfg := testConfig(ix.server.URL)
	cfg.DailyGrabs = 1
	c, _ := openRecordClient(t, cfg, store.OpenTest(t), Options{})
	rel := core.Release{ID: testRelID, GUID: "guid-1", Name: "Show.S01E02.1080p", NZBURL: ix.server.URL + "/nzb?id=1"}
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if _, err := c.FetchNZB(t.Context(), rel); err != nil {
				t.Error(err)
			}
		})
	}
	for ix.requests.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	close(ix.gate)
	wg.Wait()
	// The grab allowance is spent: another release is refused before sending.
	other := core.Release{ID: "rel-2", GUID: "guid-2", Name: "Other", NZBURL: ix.server.URL + "/nzb?id=2"}
	if _, err := c.FetchNZB(t.Context(), other); err == nil {
		t.Fatal("over-budget fetch succeeded")
	}
	if rows := fetchRows(t, c); ix.requests.Load() != 1 || len(rows) != 1 || rows[0].ReleaseID != testRelID {
		t.Fatalf("requests=%d rows=%+v", ix.requests.Load(), rows)
	}
}

type recordBackend struct{ fetches int }

func (b *recordBackend) Search(context.Context, core.SearchRequest, func(context.Context, string) error) ([]core.Release, error) {
	return nil, nil
}

func (b *recordBackend) FetchNZB(ctx context.Context, _ core.Release, reserve func(context.Context, string) error) ([]byte, error) {
	if err := reserve(ctx, "grab"); err != nil {
		return nil, err
	}
	b.fetches++
	return []byte(recordedNZB), nil
}

func (b *recordBackend) ResolveTorrent(_ context.Context, r core.Release, _ func(context.Context, string) error) (core.Release, error) {
	return r, nil
}

func TestFetchRecordRecordsBackendGrabs(t *testing.T) {
	b := &recordBackend{}
	cfg := config.Indexer{ID: "site", Name: "Site", URL: "https://site.invalid", Kind: config.IndexerKindCardigann, Definition: "fake", Enabled: true}
	c, _ := openRecordClient(t, cfg, store.OpenTest(t), Options{Backend: func(config.Indexer) (Backend, error) { return b, nil }})
	rel := core.Release{ID: "site-1", GUID: "g1", Name: "Film.2020.1080p", NZBURL: "https://site.invalid/nzb/1"}
	if _, err := c.FetchNZB(t.Context(), rel); err != nil {
		t.Fatal(err)
	}
	rows := fetchRows(t, c)
	if b.fetches != 1 || len(rows) != 1 || rows[0].Requests != 1 || rows[0].Outcome != FetchDownloaded || !strings.HasPrefix(rows[0].VaultKey, "nzb:") {
		t.Fatalf("fetches=%d rows=%+v", b.fetches, rows)
	}
}

// Play has its bytes while the record cannot be written, and a full queue
// drops records instead of waiting; every record taken is written later.
func TestFetchRecordNeverDelaysTheFetch(t *testing.T) {
	ix := newRecordIndexer(t, 200, recordedNZB, "/nzb")
	db, err := store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c, _ := openRecordClient(t, testConfig(ix.server.URL), db, Options{})
	hold, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hold.ExecContext(t.Context(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	rel := core.Release{ID: testRelID, GUID: "guid-1", Name: "Show.S01E02.1080p", NZBURL: ix.server.URL + "/nzb?id=1"}
	// The fetch answers while the database is still locked: one that
	// waited on the record would not return before the lock is released.
	body, err := c.FetchNZB(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), rel)
	if err != nil || string(body) != recordedNZB {
		t.Fatalf("fetch with the record blocked: %q %v", body, err)
	}
	for i := range fetchLogQueueLimit + 50 {
		c.cacheWriter.fetches.add(db, fetchLogItem{rec: &fetchRecord{id: fmt.Sprint("x", i), requests: 1, outcome: FetchDownloaded}})
	}
	dropped := c.cacheWriter.fetches.dropped.Load()
	if dropped == 0 {
		t.Fatal("a full queue dropped nothing")
	}
	if _, err := hold.ExecContext(t.Context(), `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	hold.Close()
	rows := fetchRows(t, c)
	if int64(len(rows)) != 1+fetchLogQueueLimit+50-dropped {
		t.Fatalf("rows=%d dropped=%d", len(rows), dropped)
	}
}

// Credentials in links, GUIDs and indexer answers never reach the record or
// its API.
func TestFetchRecordStoresNoSecrets(t *testing.T) {
	const secret = "S3CRETKEY"
	for _, answer := range []struct {
		status int
		body   string
	}{
		{200, `<?xml version="1.0"?><error code="100" description="Incorrect user credentials ` + secret + `"/>`},
		{200, `<?xml version="1.0"?><error code="300" description="No such item ` + secret + `"/>`},
		{401, `{"error":"bad apikey ` + secret + `"}`},
		{502, `upstream ` + secret},
		{200, recordedNZB},
	} {
		ix := newRecordIndexer(t, answer.status, answer.body, "/nzb/"+secret, "/nzb")
		cfg := testConfig(ix.server.URL)
		cfg.APIKey = secret
		c, _ := openRecordClient(t, cfg, store.OpenTest(t), Options{})
		for _, rel := range []core.Release{
			{ID: "a", GUID: ix.server.URL + "/details/1?apikey=" + secret, Name: "Show.S01E02", NZBURL: ix.server.URL + "/nzb?apikey=" + secret + "&r=" + secret},
			{ID: "b", GUID: "guid-b", Name: "Show.S01E03", NZBURL: ix.server.URL + "/nzb/" + secret + "?passkey=" + secret},
			{ID: ix.server.URL + "/nzb?apikey=" + secret, GUID: "guid-c", Name: "Show.S01E04", NZBURL: ix.server.URL + "/nzb?apikey=" + secret + "&c=1"},
		} {
			_, _ = c.FetchNZB(t.Context(), rel)
		}
		rows := fetchRows(t, c)
		if len(rows) != 3 {
			t.Fatalf("answer %d: rows %+v", answer.status, rows)
		}
		raw, _ := json.Marshal(rows)
		var dump strings.Builder
		r, err := c.db.QueryContext(t.Context(), `SELECT id,indexer_id,release_id,link_alias,name,purpose,outcome,vault_key FROM newznab_fetches`)
		if err != nil {
			t.Fatal(err)
		}
		for r.Next() {
			var cols [8]string
			if err := r.Scan(&cols[0], &cols[1], &cols[2], &cols[3], &cols[4], &cols[5], &cols[6], &cols[7]); err != nil {
				t.Fatal(err)
			}
			dump.WriteString(strings.Join(cols[:], "|"))
		}
		r.Close()
		if strings.Contains(string(raw), secret) || strings.Contains(dump.String(), secret) || strings.Contains(dump.String(), "://") {
			t.Fatalf("answer %d leaked into the record:\n%s\n%s", answer.status, raw, dump.String())
		}
	}
}

func TestFetchRecordPruneAndPages(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	for i, age := range []time.Duration{400 * 24 * time.Hour, 30 * time.Hour, 3 * time.Hour, 2 * time.Hour, time.Hour} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO newznab_fetches(id,fetched_at,duration_ms,indexer_id,release_id,link_alias,name,size,title_key,show_key,purpose,requests,outcome,status,vault_key)
			VALUES(?,?,0,?,?,'','n',0,?,0,'p',1,'downloaded',0,'')`, fmt.Sprint("id", i), now.Add(-age).UnixMilli(), "ix"+fmt.Sprint(i%2), fmt.Sprint("r", i), int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	saved := fetchRetainedRows
	fetchRetainedRows = 3
	t.Cleanup(func() { fetchRetainedRows = saved })
	if n, err := pruneFetches(t.Context(), db, now); err != nil || n != 2 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	m := &Manager{db: db}
	var seen []string
	cursor := ""
	for {
		page, err := m.Fetches(t.Context(), FetchQuery{Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range page.Fetches {
			seen = append(seen, f.ID)
		}
		if cursor = page.Next; cursor == "" {
			break
		}
	}
	if strings.Join(seen, ",") != "id4,id3,id2" {
		t.Fatalf("pages %v", seen)
	}
	if page, err := m.Fetches(t.Context(), FetchQuery{IndexerID: "ix0", Title: 4}); err != nil || len(page.Fetches) != 1 || page.Fetches[0].ID != "id4" {
		t.Fatalf("filtered %+v %v", page, err)
	}
	if _, err := m.Fetches(t.Context(), FetchQuery{Cursor: "nope"}); err != ErrFetchCursor {
		t.Fatalf("bad cursor: %v", err)
	}
}

func TestRecordedReleaseIDHashesForeignIDs(t *testing.T) {
	own := releaseID("idx1", "guid-1", "")
	for _, tc := range []struct{ in, want string }{
		{own, own},
		{"", ""},
		{"https://site.invalid/nzb?apikey=K", "h:" + releaseID("idx1", "https://site.invalid/nzb?apikey=K", "")},
		{strings.ToUpper(own), "h:" + releaseID("idx1", strings.ToUpper(own), "")},
	} {
		if got := recordedReleaseID("idx1", core.Release{ID: tc.in, GUID: "guid-1"}); got != tc.want {
			t.Fatalf("recordedReleaseID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func insertFetchRows(t *testing.T, db *sql.DB, at ...time.Time) {
	t.Helper()
	for i, ts := range at {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO newznab_fetches(id,fetched_at,duration_ms,indexer_id,release_id,link_alias,name,size,title_key,show_key,purpose,requests,outcome,status,vault_key)
			VALUES(?,?,0,'ix','r','','n',0,0,0,'p',1,'downloaded',0,'')`, fmt.Sprintf("id%02d", i), ts.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
}

func fetchIDs(t *testing.T, db *sql.DB) string {
	t.Helper()
	page, err := (&Manager{db: db}).Fetches(t.Context(), FetchQuery{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, f := range page.Fetches {
		ids = append(ids, f.ID)
	}
	return strings.Join(ids, ",")
}

// Pruning by age and by count are separate rules; the count keeps exactly
// the newest rows even when many share one millisecond.
func TestFetchRecordPruneRules(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	old, young := now.Add(-fetchRetention-time.Hour), now.Add(-time.Hour)
	for _, tc := range []struct {
		name   string
		at     []time.Time
		limit  int
		pruned int64
		left   string
	}{
		{"age only", []time.Time{old, old, young, young}, 100, 2, "id03,id02"},
		{"count only, one millisecond", []time.Time{young, young, young, young, young, young}, 3, 3, "id05,id04,id03"},
		{"count only, spread", []time.Time{young.Add(-3 * time.Minute), young.Add(-2 * time.Minute), young.Add(-time.Minute), young}, 2, 2, "id03,id02"},
		{"both", []time.Time{old, young, young, young}, 2, 2, "id03,id02"},
		{"under both", []time.Time{young, young}, 5, 0, "id01,id00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			insertFetchRows(t, db, tc.at...)
			saved := fetchRetainedRows
			fetchRetainedRows = tc.limit
			t.Cleanup(func() { fetchRetainedRows = saved })
			if n, err := pruneFetches(t.Context(), db, now); err != nil || n != tc.pruned {
				t.Fatalf("pruned %d, %v; want %d", n, err, tc.pruned)
			}
			if got := fetchIDs(t, db); got != tc.left {
				t.Fatalf("left %s, want %s", got, tc.left)
			}
		})
	}
}

// Names that look like links or carry credential parameters are withheld,
// and every release id the client cannot prove it made is stored hashed.
func TestFetchRecordWithholdsCredentialsInNamesAndIDs(t *testing.T) {
	c, _ := openRecordClient(t, testConfig("https://idx.invalid"), store.OpenTest(t), Options{})
	own := releaseID("idx1", "guid-1", "")
	foreignHex := strings.Repeat("ab", 20)
	for _, tc := range []struct {
		name, id, guid   string
		wantName, wantID string
	}{
		{"Show.S01E02.1080p.WEB-DL-GRP", own, "guid-1", "Show.S01E02.1080p.WEB-DL-GRP", own},
		{"https://idx.invalid/getnzb/1.nzb?apikey=K", own, "guid-1", "", own},
		{"idx.invalid/api?t=get&id=1&r=K", "", "", "", ""},
		{"Show.S01E02 passkey=K", foreignHex, "guid-1", "", "h:" + releaseID("idx1", foreignHex, "")},
		{"Show.S01E02.1080p", foreignHex, "", "Show.S01E02.1080p", "h:" + releaseID("idx1", foreignHex, "")},
		{"Show.S01E02.1080p", "https://idx.invalid/nzb?apikey=K", "g", "Show.S01E02.1080p", "h:" + releaseID("idx1", "https://idx.invalid/nzb?apikey=K", "")},
		{"Show.S01E02.1080p", releaseID("idx1", "other-guid", ""), "guid-1", "Show.S01E02.1080p", "h:" + releaseID("idx1", releaseID("idx1", "other-guid", ""), "")},
	} {
		rec := c.startFetchRecord(t.Context(), core.Release{ID: tc.id, GUID: tc.guid, Name: tc.name})
		if rec.name != tc.wantName || rec.releaseID != tc.wantID {
			t.Errorf("%q/%q: stored name %q id %q, want %q %q", tc.name, tc.id, rec.name, rec.releaseID, tc.wantName, tc.wantID)
		}
		before := c.cacheWriter.fetches.withheld.Load()
		c.finishFetchRecord(rec, nil) // no request sent: nothing recorded or counted
		if got := c.cacheWriter.fetches.withheld.Load(); got != before {
			t.Fatalf("%q: withheld counted for a download never sent", tc.name)
		}
		rec = c.startFetchRecord(t.Context(), core.Release{ID: tc.id, GUID: tc.guid, Name: tc.name})
		rec.sent()
		c.finishFetchRecord(rec, nil)
	}
	if got := c.cacheWriter.fetches.withheld.Load(); got != 3 {
		t.Fatalf("withheld names counted %d, want 3", got)
	}
}
