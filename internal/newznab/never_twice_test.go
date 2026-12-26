package newznab

import (
	"context"
	"database/sql"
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
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

const playableNZB = `<nzb><file subject="Movie.2020.1080p.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">p1@x</segment><segment bytes="500" number="2">p2@x</segment></segments></file></nzb>`

// fetchStep is one answer seen by a caller: the error class, whether bytes
// came back, the indexer downloads so far, and the database statements the
// call ran on its own context.
type fetchStep struct {
	err     string
	body    bool
	grabs   int64
	queries int64
}

// neverTwiceRun drives one sequence of operations against two indexers that
// serve the same document, sharing one vault and database.
type neverTwiceRun struct {
	t       *testing.T
	db      *sql.DB
	lib     vault.Store
	clients map[string]*Client
	now     time.Time
	grabs   atomic.Int64
	server  *httptest.Server
	body    atomic.Pointer[string] // what the indexers serve
	dir     string                 // the vault directory
}

func newNeverTwiceRun(t *testing.T, body, path string) *neverTwiceRun {
	t.Helper()
	run := &neverTwiceRun{t: t, now: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC), clients: map[string]*Client{}}
	run.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		run.grabs.Add(1)
		fmt.Fprint(w, *run.body.Load())
	}))
	run.body.Store(&body)
	t.Cleanup(run.server.Close)
	if path == "pg" {
		run.db = store.OpenTest(t)
		if store.DialectOf(run.db) != store.Postgres {
			t.Skip("PostgreSQL not configured")
		}
	} else {
		db, err := store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "ether.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		run.db = db
	}
	run.dir = t.TempDir()
	run.open()
	return run
}

// open opens the vault and the two indexer clients, as a start does.
func (run *neverTwiceRun) open() {
	t := run.t
	lib, err := vault.Open(t.Context(), vault.Options{Dir: run.dir, DB: run.db})
	if err != nil {
		t.Fatal(err)
	}
	run.lib = lib
	lib.(vault.HealthScope).SetProviderScope("S1")
	for _, id := range []string{"idx1", "idx2"} {
		cfg := config.Indexer{ID: id, Name: id, URL: run.server.URL, APIKey: "secret", Enabled: true}
		c := New(cfg, run.db, Options{Vault: patientVault{lib}, Now: func() time.Time { return run.now }})
		t.Cleanup(c.cacheWriter.close)
		run.clients[id] = c
	}
}

// manager is the indexers' manager, as the resolver's Unblock reaches it.
func (run *neverTwiceRun) manager() *Manager {
	return &Manager{clients: []*Client{run.clients["idx1"], run.clients["idx2"]}, opts: Options{Vault: patientVault{run.lib}}}
}

// patientVault lets every store finish however slow the machine is. The
// queued payload writer gives each attempt one second and drops a write
// that overruns it; on a loaded machine that would change what the table
// counts, so the statement counts would depend on load.
type patientVault struct{ vault.Store }

func (v patientVault) Put(ctx context.Context, req vault.PutRequest) (vault.Key, error) {
	return v.Store.Put(context.WithoutCancel(ctx), req)
}

func (v patientVault) ByAliases(ctx context.Context, aliases []vault.Alias) (vault.Known, bool, error) {
	return v.Store.(vault.AliasOutcomes).ByAliases(ctx, aliases)
}

func (v patientVault) RejectedRecord(ctx context.Context, key vault.Key) (*vault.Record, error) {
	return v.Store.(vault.AliasOutcomes).RejectedRecord(ctx, key)
}

func (v patientVault) AddAliases(ctx context.Context, key vault.Key, aliases []vault.Alias) error {
	return v.Store.(vault.AliasOutcomes).AddAliases(ctx, key, aliases)
}

func (v patientVault) ForgetRejected(ctx context.Context, releaseID string) ([]vault.ForgottenRecord, error) {
	return v.Store.(vault.RejectedForget).ForgetRejected(ctx, releaseID)
}

func (v patientVault) ByNZBName(ctx context.Context, name string, size int64) (vault.Key, bool, error) {
	return v.Store.(vault.NZBIdentityLookup).ByNZBName(ctx, name, size)
}

func (run *neverTwiceRun) release(indexer, guid, link string) core.Release {
	return core.Release{ID: releaseID(indexer, guid, ""), IndexerID: indexer, GUID: guid, Name: "Movie.2020.1080p.WEB-DL", Size: 1000,
		NZBURL: run.server.URL + "/nzb?id=" + link}
}

// do runs one operation and returns what a fetch saw (zero for the others).
//
//	play:<idx>:<guid>:<link>  a Play fetch        bg:<idx>:<guid>:<link>  a warm-up fetch
//	evict:<idx>:<guid>        the size cap drops the stored record
//	purge:<idx>:<guid>        the owner removes the stored record
//	drop:<idx>:<guid>         the rejected cap drops the kept document
//	dead:<scope>:<idx>:<guid> health Dead seen on scope (the current one is S1;
//	                          "p.S1" mid-play on S1)
//	later                     six minutes pass
//	serve:<good|good2|executable|sparse>  the indexers serve that document from now on
//	unblock:<idx>:<guid>      the owner unblocks that release
//	restart                   the server starts again on the same database and vault
func (run *neverTwiceRun) do(op string) fetchStep {
	t := run.t
	parts := strings.Split(op, ":")
	switch parts[0] {
	case "unblock":
		if _, err := run.manager().ForgetRejected(t.Context(), releaseID(parts[1], parts[2], "")); err != nil {
			t.Fatal(err)
		}
		return fetchStep{}
	case "restart":
		for _, c := range run.clients {
			waitUsageWrites(t, c)
		}
		run.open()
		return fetchStep{}
	case "serve":
		body := map[string]string{"good": playableNZB, "good2": strings.ReplaceAll(playableNZB, "@x<", "@y<"), "executable": unplayableExecutableNZB, "sparse": unplayableSparseNZB}[parts[1]]
		run.body.Store(&body)
		return fetchStep{}
	case "later":
		run.now = run.now.Add(6 * time.Minute)
		return fetchStep{}
	case "drop":
		_, found, err := run.lib.(vault.OutcomeReader).OutcomeByAlias(t.Context(), parts[1], releaseID(parts[1], parts[2], ""))
		if err != nil || !found {
			t.Fatalf("%s: no rejected record (%v)", op, err)
		}
		if _, err := run.db.ExecContext(t.Context(), `UPDATE vault_releases SET dead=4 WHERE dead=3`); err != nil {
			t.Fatal(err)
		}
		return fetchStep{}
	case "dead":
		key, found, err := run.lib.ByAlias(t.Context(), parts[2], releaseID(parts[2], parts[3], ""))
		if err != nil || !found {
			t.Fatalf("%s: no stored record (%v)", op, err)
		}
		scope := strings.ReplaceAll(parts[1], "p.", vault.PlaybackScopePrefix)
		if _, err := run.db.ExecContext(t.Context(), `UPDATE vault_releases SET health=?,outcome_scope=? WHERE key=?`, vault.HealthDead, scope, key); err != nil {
			t.Fatal(err)
		}
		return fetchStep{}
	case "evict", "purge":
		dead := map[string]int{"evict": 2, "purge": 1}[parts[0]]
		key, found, err := run.lib.ByAlias(t.Context(), parts[1], releaseID(parts[1], parts[2], ""))
		if err != nil || !found {
			t.Fatalf("%s: no stored record (%v)", op, err)
		}
		if _, err := run.db.ExecContext(t.Context(), `UPDATE vault_releases SET dead=? WHERE key=?`, dead, key); err != nil {
			t.Fatal(err)
		}
		return fetchStep{}
	}
	c := run.clients[parts[1]]
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	if parts[0] == "bg" {
		ctx = core.WithIndexerPurpose(core.WithSpeculativeGrabs(core.WithUnattendedSearch(t.Context())), core.IndexerPurposeWarmup)
	}
	ctx, stats := store.WithQueryStats(ctx)
	b, err := c.FetchNZB(ctx, run.release(parts[1], parts[2], parts[3]))
	waitPayloadWrites(t, c.cacheWriter)
	waitRejectedKeeps(t, c)
	waitUsageWrites(t, c)
	waitFetchWrites(t, &c.cacheWriter.fetches)
	return fetchStep{err: fetchErrName(err), body: len(b) > 0, grabs: run.grabs.Load(), queries: stats.Queries()}
}

// waitUsageWrites waits until the client's background usage work is done.
func waitUsageWrites(t *testing.T, c *Client) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.identityMu.Lock()
		idle := c.identityDone == nil && len(c.usageJobs) == 0
		c.identityMu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("usage writes still running")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type neverTwiceCase struct {
	name     string
	body     string
	ops      []string
	sqlite   []fetchStep // one per op that fetches; Play writes through the queue
	postgres []fetchStep // Play stores synchronously (cross-node grab lock)
}

func runNeverTwice(t *testing.T, cases []neverTwiceCase) {
	for _, path := range []string{"sqlite", "pg"} {
		for _, tc := range cases {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				run := newNeverTwiceRun(t, tc.body, path)
				var got []fetchStep
				for _, op := range tc.ops {
					if s := run.do(op); s != (fetchStep{}) {
						got = append(got, s)
					}
				}
				want := tc.sqlite
				if path == "pg" {
					want = tc.postgres
				}
				if fmt.Sprint(got) != fmt.Sprint(want) {
					t.Fatalf("steps\n got %v\nwant %v", got, want)
				}
			})
		}
	}
}

// Play's fetch answers, indexer downloads and database statements. A release
// the vault knows is answered from what it knows: a rejected one gives the
// answer its download gave without downloading it again, a removed one stays
// refused, and Play can download an evicted good one again. A warm-up can
// only use a kept document or an existing rejection. Rows whose answers
// differ from the code before this change say so.
func TestPlayFetchCounts(t *testing.T) {
	ok := func(grabs, queries int64) fetchStep { return fetchStep{"", true, grabs, queries} }
	fail := func(err string, grabs, queries int64) fetchStep { return fetchStep{err, false, grabs, queries} }
	runNeverTwice(t, []neverTwiceCase{
		{"good twice", playableNZB, []string{"play:idx1:g1:a", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), ok(1, 2)}, []fetchStep{ok(1, 21), ok(1, 2)}},
		// Changed: the same link under another GUID is the same release
		// (before: sqlite ok(1, 9), ok(2, 9), ok(2, 2); pg ok(1, 23), ok(2, 22), ok(2, 2)).
		{"good, other guid then other link", playableNZB, []string{"play:idx1:g1:a", "play:idx1:g2:a", "play:idx1:g1:b"},
			[]fetchStep{ok(1, 8), ok(1, 2), ok(1, 2)}, []fetchStep{ok(1, 21), ok(1, 2), ok(1, 2)}},
		// New: a hit through the link names the release under its new GUID
		// too, so the third fetch (new GUID, new link) is known.
		{"good, other guid then both new", playableNZB, []string{"play:idx1:g1:a", "play:idx1:g2:a", "play:idx1:g2:b"},
			[]fetchStep{ok(1, 8), ok(1, 2), ok(1, 2)}, []fetchStep{ok(1, 21), ok(1, 2), ok(1, 2)}},
		// New: a rejection found through a shared link refuses that request
		// but is never extended to the request's other identities.
		{"executable, other guid on its link, then both new", unplayableExecutableNZB, []string{"play:idx1:g1:a", "play:idx1:g2:a", "play:idx1:g2:b"},
			[]fetchStep{ok(1, 8), fail("not media", 1, 1), ok(2, 8)}, []fetchStep{fail("not media", 1, 13), fail("not media", 1, 1), fail("not media", 2, 13)}},
		// New: when a request names both an evicted good record and a
		// rejected one, the good one wins and is downloaded again.
		{"good evicted, its guid on a rejected link", playableNZB, []string{"play:idx1:g1:a", "evict:idx1:g1", "serve:executable", "play:idx1:g2:b", "serve:good", "play:idx1:g1:b"},
			[]fetchStep{ok(1, 8), ok(2, 8), ok(3, 8)}, []fetchStep{ok(1, 21), fail("not media", 2, 13), ok(3, 21)}},
		// New: a Dead an article check proved on the current providers is
		// refused without a download, and its link does not name it under
		// the new GUID: the last fetch downloads (before: served, ok(1, 2)).
		{"dead on these providers", playableNZB, []string{"play:idx1:g1:a", "dead:S1:idx1:g1", "play:idx1:g1:a", "play:idx1:g2:a", "play:idx1:g2:b"},
			[]fetchStep{ok(1, 8), fail("rejected", 1, 1), fail("rejected", 1, 1), ok(2, 8)}, []fetchStep{ok(1, 21), fail("rejected", 1, 1), fail("rejected", 1, 1), ok(2, 20)}},
		// As before: a Dead seen mid-play, without a scope, or on other
		// providers is served from the stored copy.
		{"dead mid-play", playableNZB, []string{"play:idx1:g1:a", "dead:p.S1:idx1:g1", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), ok(1, 2)}, []fetchStep{ok(1, 21), ok(1, 2)}},
		{"dead without a scope", playableNZB, []string{"play:idx1:g1:a", "dead::idx1:g1", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), ok(1, 2)}, []fetchStep{ok(1, 21), ok(1, 2)}},
		{"dead on other providers", playableNZB, []string{"play:idx1:g1:a", "dead:S0:idx1:g1", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), ok(1, 2)}, []fetchStep{ok(1, 21), ok(1, 2)}},
		// A good record another identity names wins over a proved Dead.
		{"dead here, good under its other link", playableNZB, []string{"play:idx1:g1:a", "dead:S1:idx1:g1", "serve:good2", "play:idx1:g2:b", "play:idx1:g1:b"},
			[]fetchStep{ok(1, 8), ok(2, 8), ok(2, 2)}, []fetchStep{ok(1, 21), ok(2, 21), ok(2, 2)}},
		{"good on two indexers", playableNZB, []string{"play:idx1:g1:a", "play:idx2:g1:a"},
			[]fetchStep{ok(1, 8), ok(2, 8)}, []fetchStep{ok(1, 21), ok(2, 20)}},
		{"good evicted", playableNZB, []string{"play:idx1:g1:a", "evict:idx1:g1", "play:idx1:g1:a", "bg:idx1:g1:a"},
			[]fetchStep{ok(1, 8), ok(2, 8), ok(2, 3)}, []fetchStep{ok(1, 21), ok(2, 21), ok(2, 3)}},
		{"good evicted, warm-up first", playableNZB, []string{"play:idx1:g1:a", "evict:idx1:g1", "bg:idx1:g1:a", "play:idx1:g1:a", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), fail(core.ErrForegroundOnly.Error(), 1, 1), ok(2, 8), ok(2, 2)},
			[]fetchStep{ok(1, 21), fail(core.ErrForegroundOnly.Error(), 1, 1), ok(2, 21), ok(2, 2)}},
		{"good purged", playableNZB, []string{"play:idx1:g1:a", "purge:idx1:g1", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), fail("vault: not found", 1, 1)}, []fetchStep{ok(1, 21), fail("vault: not found", 1, 1)}},
		// Changed: one download, then the kept document (before: sqlite one
		// download per fetch, ok(1..5); pg every other Play "payload missing").
		{"sparse", unplayableSparseNZB, []string{"play:idx1:g1:a", "play:idx1:g1:a", "later", "play:idx1:g1:a", "bg:idx1:g1:a", "play:idx2:g1:a"},
			[]fetchStep{ok(1, 8), ok(1, 2), ok(1, 2), ok(1, 2), ok(2, 8)},
			[]fetchStep{ok(1, 13), ok(1, 2), ok(1, 2), ok(1, 2), ok(2, 13)}},
		// Changed: one download, then the same refusal (before: sqlite
		// handed the next Plays the bytes and downloaded each time, ok(1..3)
		// then not media at 4; pg refused but downloaded each time).
		{"executable", unplayableExecutableNZB, []string{"play:idx1:g1:a", "play:idx1:g1:a", "later", "play:idx1:g1:a", "bg:idx1:g1:a"},
			[]fetchStep{ok(1, 8), fail("not media", 1, 1), fail("not media", 1, 1), fail("not media", 1, 1)},
			[]fetchStep{fail("not media", 1, 13), fail("not media", 1, 1), fail("not media", 1, 1), fail("not media", 1, 1)}},
		// The one intended change of answer: today the queued path hands a
		// Play the bytes of an NZB already refused as executable (before:
		// sqlite ok(1, 9), ok(2, 9)); now it gets the same refusal as
		// everywhere else.
		{"executable, Play again on the queued path", unplayableExecutableNZB, []string{"play:idx1:g1:a", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), fail("not media", 1, 1)},
			[]fetchStep{fail("not media", 1, 13), fail("not media", 1, 1)}},
		// New: the rejected cap dropped the kept document; never downloaded again.
		{"sparse, kept document dropped", unplayableSparseNZB, []string{"play:idx1:g1:a", "drop:idx1:g1", "play:idx1:g1:a", "bg:idx1:g1:a"},
			[]fetchStep{ok(1, 8), fail("payload missing", 1, 1), fail("payload missing", 1, 1)},
			[]fetchStep{ok(1, 13), fail("payload missing", 1, 1), fail("payload missing", 1, 1)}},
		// A dropped document stored again through another indexer serves
		// the first indexer again.
		{"sparse, dropped then kept again elsewhere", unplayableSparseNZB, []string{"play:idx1:g1:a", "drop:idx1:g1", "play:idx1:g1:a", "play:idx2:g1:a", "play:idx1:g1:a"},
			[]fetchStep{ok(1, 8), fail("payload missing", 1, 1), ok(2, 8), ok(2, 2)},
			[]fetchStep{ok(1, 13), fail("payload missing", 1, 1), ok(2, 13), ok(2, 2)}},
		{"executable, kept document dropped", unplayableExecutableNZB, []string{"play:idx1:g1:a", "drop:idx1:g1", "play:idx1:g1:a", "bg:idx1:g1:a"},
			[]fetchStep{ok(1, 8), fail("not media", 1, 1), fail("not media", 1, 1)},
			[]fetchStep{fail("not media", 1, 13), fail("not media", 1, 1), fail("not media", 1, 1)}},
	})
}

// A release downloaded again because the size cap evicted it is marked in
// the download record, with the purpose of the work that downloaded it.
func TestFetchRecordMarksDownloadsAfterEviction(t *testing.T) {
	run := newNeverTwiceRun(t, playableNZB, "sqlite")
	for _, op := range []string{"play:idx1:g1:a", "evict:idx1:g1", "later"} {
		run.do(op)
	}
	client := run.clients["idx1"]
	grabsBeforeWarmup := run.grabs.Load()
	if got := run.do("bg:idx1:g1:a"); got.err != core.ErrForegroundOnly.Error() || got.body || got.grabs != grabsBeforeWarmup {
		t.Fatalf("warm-up = %+v, want ErrForegroundOnly, no body, and no additional requests", got)
	}
	if rows := fetchRows(t, client); len(rows) != 1 || rows[0].Purpose != core.IndexerPurposePlayback || rows[0].AfterEviction {
		t.Fatalf("rows after warm-up = %+v, want only the original Play download", rows)
	}

	if got := run.do("play:idx1:g1:a"); got.err != "" || !got.body || got.grabs != grabsBeforeWarmup+1 {
		t.Fatalf("first Play after eviction = %+v, want a body from one new request", got)
	}
	if got := run.do("play:idx1:g1:a"); got.err != "" || !got.body || got.grabs != grabsBeforeWarmup+1 {
		t.Fatalf("second Play after eviction = %+v, want a body with no new requests", got)
	}
	rows := fetchRows(t, client)
	if len(rows) != 2 || !rows[0].AfterEviction || rows[0].Purpose != core.IndexerPurposePlayback || rows[1].AfterEviction {
		t.Fatalf("rows = %+v, want two Play downloads with only the newest marked after eviction", rows)
	}
}

// Two nodes on one database: a release one node downloaded is never
// downloaded again by the other, whether the vault directory is shared or
// not, and two Plays at once download it exactly once.
func TestPlayFetchCountsAcrossNodes(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		shared     bool
		second     fetchStep // node b's answer after node a's download
	}{
		{"good, shared", playableNZB, true, fetchStep{"", true, 1, 0}},
		{"good, separate", playableNZB, false, fetchStep{"payload missing", false, 1, 0}},
		{"sparse, shared", unplayableSparseNZB, true, fetchStep{"", true, 1, 0}},
		{"sparse, separate", unplayableSparseNZB, false, fetchStep{"payload missing", false, 1, 0}},
		{"executable, shared", unplayableExecutableNZB, true, fetchStep{"not media", false, 1, 0}},
		{"executable, separate", unplayableExecutableNZB, false, fetchStep{"not media", false, 1, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var grabs atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				grabs.Add(1)
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(server.Close)
			db := store.OpenTest(t)
			if store.DialectOf(db) != store.Postgres {
				t.Skip("PostgreSQL not configured")
			}
			dirA := t.TempDir()
			dirB := dirA
			if !tc.shared {
				dirB = t.TempDir()
			}
			node := func(id, dir string) *Client {
				lib, err := vault.Open(t.Context(), vault.Options{Dir: dir, DB: db, NodeID: id, Shared: tc.shared})
				if err != nil {
					t.Fatal(err)
				}
				c := New(config.Indexer{ID: "idx1", Name: "idx1", URL: server.URL, APIKey: "secret", Enabled: true}, db, Options{Vault: lib})
				t.Cleanup(c.cacheWriter.close)
				return c
			}
			a, b := node("a", dirA), node("b", dirB)
			r := core.Release{ID: releaseID("idx1", "g1", ""), IndexerID: "idx1", GUID: "g1", Name: "Movie.2020.1080p.WEB-DL", Size: 1000, NZBURL: server.URL + "/nzb?id=1"}
			play := func(c *Client) fetchStep {
				body, err := c.FetchNZB(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), r)
				waitPayloadWrites(t, c.cacheWriter)
				waitRejectedKeeps(t, c)
				return fetchStep{err: fetchErrName(err), body: len(body) > 0, grabs: grabs.Load()}
			}
			if got := play(a); got.grabs != 1 {
				t.Fatalf("node a: %+v, want one download", got)
			}
			if got := play(b); got != tc.second {
				t.Fatalf("node b: %+v, want %+v", got, tc.second)
			}
			if got := play(a); got.grabs != 1 {
				t.Fatalf("node a again: %+v, want no new download", got)
			}
		})
	}
	t.Run("good, two Plays at once", func(t *testing.T) {
		var grabs atomic.Int64
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			grabs.Add(1)
			<-release
			fmt.Fprint(w, playableNZB)
		}))
		t.Cleanup(server.Close)
		db := store.OpenTest(t)
		if store.DialectOf(db) != store.Postgres {
			t.Skip("PostgreSQL not configured")
		}
		dir := t.TempDir()
		var clients []*Client
		for _, id := range []string{"a", "b"} {
			lib, err := vault.Open(t.Context(), vault.Options{Dir: dir, DB: db, NodeID: id, Shared: true})
			if err != nil {
				t.Fatal(err)
			}
			c := New(config.Indexer{ID: "idx1", Name: "idx1", URL: server.URL, APIKey: "secret", Enabled: true}, db, Options{Vault: lib})
			t.Cleanup(c.cacheWriter.close)
			clients = append(clients, c)
		}
		r := core.Release{ID: releaseID("idx1", "g1", ""), IndexerID: "idx1", GUID: "g1", Name: "Movie.2020.1080p.WEB-DL", Size: 1000, NZBURL: server.URL + "/nzb?id=1"}
		errs := make(chan error, 2)
		for _, c := range clients {
			go func() {
				body, err := c.FetchNZB(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), r)
				if err == nil && len(body) == 0 {
					err = fmt.Errorf("no bytes")
				}
				errs <- err
			}()
		}
		var releaseOnce sync.Once
		open := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(open) // a failed wait must not leave the download hanging
		// Release the download only once one node is downloading while
		// holding the cross-node grab lock and the other is waiting for it.
		// The waiter retries the lock every 100 ms (store.SessionLock), so it
		// never shows in pg_locks; it does hold one of nzbSessionSlots while
		// it waits, so two taken slots mean both nodes are at the lock.
		lock := uint64(store.LockHash("nzb-grab:idx1:" + nzbFlightKey(r)))
		bothAtLock := func() bool {
			if nzbSessionSlots.TryAcquire(3) {
				nzbSessionSlots.Release(3)
				return false
			}
			return true
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			var held int
			if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND granted
				AND classid::bigint=? AND objid::bigint=? AND objsubid=1`, int64(lock>>32), int64(lock&0xffffffff)).Scan(&held); err != nil {
				t.Fatal(err)
			}
			waiting := bothAtLock()
			if grabs.Load() == 1 && held == 1 && waiting {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("downloads %d, grab lock holders %d, other node waiting %t", grabs.Load(), held, waiting)
			}
			time.Sleep(5 * time.Millisecond)
		}
		open()
		for range clients {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		if n := grabs.Load(); n != 1 {
			t.Fatalf("two nodes downloaded %d times, want exactly once", n)
		}
	})
}

// A known sparse release is answered with the kept NZB re-serialised from the
// vault: not the downloaded bytes, but the same meta, files, dates, groups,
// posters, segment numbers, sizes and message ids once parsed.
func TestKnownSparseReleaseKeepsItsContent(t *testing.T) {
	for _, path := range []string{"sqlite", "pg"} {
		t.Run(path, func(t *testing.T) {
			run := newNeverTwiceRun(t, unplayableSparseNZB, path)
			c := run.clients["idx1"]
			fetch := func() []byte {
				b, err := c.FetchNZB(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), run.release("idx1", "g1", "a"))
				if err != nil {
					t.Fatal(err)
				}
				waitPayloadWrites(t, c.cacheWriter)
				waitRejectedKeeps(t, c)
				waitUsageWrites(t, c)
				return b
			}
			first, again := fetch(), fetch()
			if run.grabs.Load() != 1 {
				t.Fatalf("downloads %d, want 1", run.grabs.Load())
			}
			content := func(b []byte) string {
				doc, err := nzb.ParseKeepingSparse(b)
				if err != nil {
					t.Fatal(err)
				}
				var out strings.Builder
				fmt.Fprintf(&out, "%v\n", doc.Meta)
				for _, f := range doc.Files {
					fmt.Fprintf(&out, "%s|%s|%s|%s|%v\n", f.Name, f.Subject, f.Poster, f.Date, f.Groups)
					for _, s := range f.Segments {
						fmt.Fprintf(&out, "  %d %d %s %v\n", s.Number, s.Bytes, s.MessageID, s.Alternates)
					}
				}
				return out.String()
			}
			if a, b := content(first), content(again); a != b {
				t.Fatalf("kept content differs:\n%s\nvs\n%s", a, b)
			}
		})
	}
}

// The alias write that names a release under its new GUID is best effort and
// off Play's path: a fetch before it lands may download once more, never
// twice.
func TestNewIdentityBeforeItsAliasLands(t *testing.T) {
	run := newNeverTwiceRun(t, playableNZB, "sqlite")
	c := run.clients["idx1"]
	for _, rel := range []core.Release{run.release("idx1", "g1", "a"), run.release("idx1", "g2", "a"), run.release("idx1", "g2", "b")} {
		if _, err := c.FetchNZB(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), rel); err != nil {
			t.Fatal(err)
		}
		waitPayloadWrites(t, c.cacheWriter) // the stored NZB, but not the alias write
	}
	if n := run.grabs.Load(); n < 1 || n > 2 {
		t.Fatalf("downloads %d, want one, or two when the alias write had not landed", n)
	}
}

// aliasSpy records which lookups keptNZB makes.
type aliasSpy struct {
	patientVault
	outcomes atomic.Int32 // ByAliases calls: the never-twice path
	plugin   atomic.Int32 // ByAlias calls on a plugin document identity
}

func (s *aliasSpy) ByAliases(ctx context.Context, aliases []vault.Alias) (vault.Known, bool, error) {
	s.outcomes.Add(1)
	return s.patientVault.ByAliases(ctx, aliases)
}

func (s *aliasSpy) ByAlias(ctx context.Context, indexer, id string) (vault.Key, bool, error) {
	if indexer == vault.PluginNZBAliasIndexer || strings.HasPrefix(id, "plugin-nzb:") {
		s.plugin.Add(1)
	}
	return s.patientVault.ByAlias(ctx, indexer, id)
}

// A plugin document is read from its own namespace and never reaches the
// never-twice lookup; an indexer release, even one whose guid looks like a
// plugin document's, never takes the plugin document path.
func TestPluginDocumentsAndIndexerReleasesKeepTheirOwnPaths(t *testing.T) {
	run := newNeverTwiceRun(t, playableNZB, "sqlite")
	spy := &aliasSpy{patientVault: patientVault{run.lib}}
	client := func(cfg config.Indexer) *Client {
		c := New(cfg, run.db, Options{Vault: spy, Now: func() time.Time { return run.now }})
		t.Cleanup(c.cacheWriter.close)
		return c
	}
	addon := client(config.Indexer{ID: "addon", Name: "addon", Kind: config.IndexerKindAddon, Enabled: true})
	doc := core.Release{IndexerID: "addon", GUID: pluginSearchNZBStoredPrefix + "doc1", Name: "Movie.2020.1080p.WEB-DL", Size: 1000}
	doc.ID = releaseID("addon", doc.GUID, "")
	if _, err := run.lib.Put(t.Context(), vault.PutRequest{Release: doc, Source: "addon", NZB: []byte(playableNZB), PluginNZBID: doc.GUID}); err != nil {
		t.Fatal(err)
	}
	body, err := addon.keptNZB(t.Context(), doc)
	if err != nil || len(body) == 0 {
		t.Fatalf("plugin document: %d bytes, %v", len(body), err)
	}
	if n := spy.outcomes.Load(); n != 0 {
		t.Fatalf("plugin document reached the never-twice lookup %d times", n)
	}

	for _, guid := range []string{"g1", pluginSearchNZBStoredPrefix + "lookalike"} {
		spy.outcomes.Store(0)
		spy.plugin.Store(0)
		r := run.release("idx1", guid, "a")
		if _, err := run.lib.Put(t.Context(), vault.PutRequest{Release: r, Source: "idx1", NZB: []byte(playableNZB), Aliases: []string{r.ID}}); err != nil {
			t.Fatal(err)
		}
		body, err := client(config.Indexer{ID: "idx1", Name: "idx1", URL: run.server.URL, APIKey: "secret", Enabled: true}).keptNZB(t.Context(), r)
		if err != nil || len(body) == 0 {
			t.Fatalf("indexer release %s: %d bytes, %v", guid, len(body), err)
		}
		if spy.outcomes.Load() == 0 || spy.plugin.Load() != 0 {
			t.Fatalf("indexer release %s: never-twice lookups %d, plugin document lookups %d", guid, spy.outcomes.Load(), spy.plugin.Load())
		}
	}
}

// learnSpy answers every lookup with one live record named by the first
// alias asked, and counts the alias writes queued for it.
type learnSpy struct {
	vault.AliasOutcomes
	state  vault.OutcomeState
	reason string
	added  atomic.Int32
}

func (s *learnSpy) ByAliases(_ context.Context, aliases []vault.Alias) (vault.Known, bool, error) {
	return vault.Known{Key: "nzb:k", State: s.state, Reason: s.reason, Matched: aliases[:1]}, true, nil
}

func (s *learnSpy) AddAliases(context.Context, vault.Key, []vault.Alias) error {
	s.added.Add(1)
	return nil
}

// A release's other identities are learned only after its stored copy was
// actually read: not when the read failed or was cancelled, and never for a
// rejection.
func TestIdentitiesAreLearnedOnlyFromASuccessfulRead(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name    string
		state   vault.OutcomeState
		reason  string
		readErr error
		learned bool
	}{
		{"read", vault.OutcomeLive, "", nil, true},
		{"payload missing", vault.OutcomeLive, "", vault.ErrPayloadMissing, false},
		{"cancelled", vault.OutcomeLive, "", cancelled.Err(), false},
		{"executable refusal", vault.OutcomeRejected, vault.RejectExecutable, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := New(testConfig("https://idx.invalid"), store.OpenTest(t), Options{})
			t.Cleanup(c.cacheWriter.close)
			spy := &learnSpy{state: tc.state, reason: tc.reason}
			r := core.Release{IndexerID: "idx1", GUID: "g1", NZBURL: "https://idx.invalid/nzb?id=g1", Name: "Movie.2020.1080p"}
			r.ID = releaseID("idx1", r.GUID, "")
			_, _ = c.keptByAliases(t.Context(), spy, r, nzbReleaseIDs(r), func(vault.Key) ([]byte, error) {
				if tc.readErr != nil {
					return nil, tc.readErr
				}
				return []byte(playableNZB), nil
			})
			c.closeUsage(t.Context()) // runs what was queued
			if got := spy.added.Load() > 0; got != tc.learned {
				t.Fatalf("aliases learned %v, want %v", got, tc.learned)
			}
		})
	}
}
