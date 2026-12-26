package resolver

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/releasehealth"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

const (
	deadHereNZB = `<nzb><file subject="Movie.2020.1080p.WEB-DL.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">movie1@x</segment><segment bytes="500" number="2">movie2@x</segment></segments></file></nzb>`
	// A season pack: the first episode's articles are there, the second's not.
	deadHerePackNZB = `<nzb><file subject="Show.S01E01.1080p.WEB-DL.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">e1a@x</segment><segment bytes="500" number="2">e1b@x</segment></segments></file>` +
		`<file subject="Show.S01E02.1080p.WEB-DL.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">gone2a@x</segment><segment bytes="500" number="2">gone2b@x</segment></segments></file></nzb>`
)

// firstArticleHealth samples the first article of the document it is
// given: missing when its id starts with "gone", or when every article is
// gone (alive false); a sampler of a whole pack may land on any episode.
type firstArticleHealth struct {
	alive  bool
	err    error
	during func()
	checks atomic.Int32
}

func (h *firstArticleHealth) Check(_ context.Context, nzb []byte) (bool, error) {
	h.checks.Add(1)
	if h.during != nil {
		h.during()
	}
	if h.err != nil {
		return false, h.err
	}
	_, rest, _ := bytes.Cut(nzb, []byte(`number="1">`))
	if !h.alive || bytes.HasPrefix(rest, []byte("gone")) {
		return false, fmt.Errorf("stream: sampled articles missing: %w", core.ErrArticleMissing)
	}
	return true, nil
}

type deadHereRun struct {
	t      *testing.T
	db     *sql.DB
	dir    string
	lib    vault.Store
	m      *newznab.Manager
	s      *Service
	h      *firstArticleHealth
	scope  string
	locked bool
	// beforeCheck runs once the release is known (and pinned), just before
	// the check.
	beforeCheck func()
	hits        atomic.Int64
	body        string
	// hubBlocked are content keys the release-health hub calls unplayable.
	hubBlocked sync.Map
}

func newDeadHereRun(t *testing.T, path, body string) *deadHereRun {
	t.Helper()
	return newDeadHereRunNamed(t, path, body, "")
}

// newDeadHereRunNamed names the indexer (default "Indexer One").
func newDeadHereRunNamed(t *testing.T, path, body, name string) *deadHereRun {
	t.Helper()
	run := &deadHereRun{t: t, h: &firstArticleHealth{}, scope: "S1", body: body}
	run.db = store.OpenTest(t)
	if (path == "pg") != (store.DialectOf(run.db) == store.Postgres) {
		t.Skip("database not configured for this path")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		run.hits.Add(1)
		fmt.Fprint(w, run.body)
	}))
	t.Cleanup(server.Close)
	run.dir = t.TempDir()
	lib, err := vault.Open(t.Context(), vault.Options{Dir: run.dir, DB: run.db})
	if err != nil {
		t.Fatal(err)
	}
	run.lib = lib
	lib.(vault.HealthScope).SetProviderScope(run.scope)
	run.m = newznab.NewManager(run.db, []config.Indexer{{ID: "idx1", Name: cmp.Or(name, "Indexer One"), URL: server.URL, APIKey: "secret", Enabled: true}}, newznab.Options{Vault: lib})
	t.Cleanup(run.m.Close)
	// Play's content policy: a release-health hub that calls the keys in
	// hubBlocked unplayable.
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct{ Keys []string }
		_ = json.NewDecoder(r.Body).Decode(&payload)
		results := map[string]any{}
		for _, key := range payload.Keys {
			if _, blocked := run.hubBlocked.Load(key); blocked {
				results[key] = map[string]any{"status": "unplayable"}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"complete": true, "results": results})
	}))
	t.Cleanup(hub.Close)
	rhCfg := config.EffectiveReleaseHealth{ReleaseHealthDefaults: config.ReleaseHealthDefaults{Lookup: true}, HubURL: hub.URL}
	rh := releasehealth.New(func() (config.EffectiveReleaseHealth, []config.UsenetProvider) {
		return rhCfg, []config.UsenetProvider{{Host: "news.example.net", Enabled: true}}
	}, hub.Client(), nil)
	t.Cleanup(rh.Close)
	// Play's chain: pack narrowing and descriptor checks around the indexers.
	ix := debrid.NewIndexer(run.m, nil)
	ix.SetUsenetDescriptorCheck(rh.CheckBlocklist)
	run.s = New(ix, run.h, run.db, testCfg(), Options{Vault: lib, ReleaseHealth: rh,
		ProviderScope: func() (string, bool) { return run.scope, run.locked }, DeadHereKey: run.m.DeadHereKey})
	t.Cleanup(func() { _ = run.s.Close() })
	return run
}

func (run *deadHereRun) release(id string) core.Release {
	return core.Release{ID: id, IndexerID: "idx1", Indexer: "Indexer One", GUID: "g-" + id, Name: "Movie.2020.1080p.WEB-DL",
		NZBURL: "http://indexer.invalid/nzb?id=" + id}
}

// grab downloads rel as a grab does and returns the record it is stored under.
func (run *deadHereRun) grab(rel core.Release) vault.Key {
	run.t.Helper()
	ix := run.m.Clients()[0]
	rel.NZBURL = strings.Replace(rel.NZBURL, "http://indexer.invalid", ix.Config().URL, 1)
	fetches := func() (n int) {
		if err := run.db.QueryRowContext(run.t.Context(), `SELECT count(*) FROM newznab_fetches`).Scan(&n); err != nil {
			run.t.Fatal(err)
		}
		return n
	}
	before := fetches()
	if _, err := run.m.FetchNZB(run.t.Context(), rel); err != nil {
		run.t.Fatal(err)
	}
	// The grab's record is written in the background; wait for it, so the
	// ledger a check is measured against is settled.
	for deadline := time.Now().Add(10 * time.Second); fetches() == before; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			run.t.Fatalf("grab of %s not recorded", rel.ID)
		}
	}
	k, found, err := run.lib.ByAlias(run.t.Context(), "idx1", rel.ID)
	if err != nil || !found {
		run.t.Fatalf("grab of %s not stored: %v", rel.ID, err)
	}
	return k
}

func (run *deadHereRun) setDead(k vault.Key, scope string) {
	run.t.Helper()
	if _, err := run.db.ExecContext(run.t.Context(), `UPDATE vault_releases SET health=?,outcome_scope=? WHERE key=?`, vault.HealthDead, scope, k); err != nil {
		run.t.Fatal(err)
	}
}

func (run *deadHereRun) state(k vault.Key) string {
	run.t.Helper()
	var h int
	var scope string
	if err := run.db.QueryRowContext(run.t.Context(), `SELECT health,outcome_scope FROM vault_releases WHERE key=?`, k).Scan(&h, &scope); err != nil {
		run.t.Fatal(err)
	}
	return fmt.Sprintf("%d/%s", h, scope)
}

// uses is what a read of the stored copy counts in.
func (run *deadHereRun) uses(k vault.Key) string {
	run.t.Helper()
	var uses, avoided, last int64
	if err := run.db.QueryRowContext(run.t.Context(), `SELECT uses,avoided,last_used FROM vault_releases WHERE key=?`, k).Scan(&uses, &avoided, &last); err != nil {
		run.t.Fatal(err)
	}
	return fmt.Sprintf("uses=%d avoided=%d last_used=%d", uses, avoided, last)
}

// contentKey is the release-health key of a document's articles.
func contentKey(articles ...string) string {
	digest := sha1.Sum([]byte(strings.Join(articles, "\n") + "\n"))
	return "nh1:" + hex.EncodeToString(digest[:])
}

// ledger is what a download is counted in: the download record, the
// request budgets and usage.
func (run *deadHereRun) ledger() string {
	run.t.Helper()
	var out []string
	for _, table := range []string{"newznab_fetches", "newznab_budget", "newznab_usage", "newznab_request_usage", "newznab_quota_usage"} {
		var n int
		if err := run.db.QueryRowContext(run.t.Context(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			run.t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s=%d", table, n))
	}
	return strings.Join(out, " ")
}

func (run *deadHereRun) check(rel core.Release, pin bool) (HealthResult, error) {
	run.s.con.mu.Lock()
	if run.s.con.recent == nil {
		run.s.con.recent = map[string]rememberedRelease{}
	}
	run.s.con.recent[rel.ID] = rememberedRelease{rel: rel}
	if pin {
		if run.s.con.pins == nil {
			run.s.con.pins = map[core.RatingKey]Pin{}
			run.s.con.pinsByRelease = map[string][]core.RatingKey{}
		}
		run.s.con.pins[7] = Pin{TitleKey: 7, Release: rel}
		run.s.con.pinsByRelease[rel.ID] = []core.RatingKey{7}
	}
	run.s.con.mu.Unlock()
	if run.beforeCheck != nil {
		run.beforeCheck()
	}
	return run.s.CheckRelease(run.t.Context(), rel.ID, 0)
}

// The owner's console check of an indexer release that Play refuses (an
// article check proved its stored copy dead on these providers) judges what
// Play would read for that release: the record Play's lookup finds, read
// through Play's chain (pack narrowing included), from the vault only. It
// records the answer on that record; a storage problem is an error, not a
// verdict. Releases Play does not refuse are checked as before.
func TestConsoleRechecksDeadHere(t *testing.T) {
	type outcome struct {
		healthy, blocked bool
		err              string // "" none; else a substring
		state            string
		hits             int64 // indexer requests the check made
		untouched        bool  // nothing at all changes, the result is not remembered
	}
	dead := fmt.Sprintf("%d/S1", vault.HealthDead)
	ok := fmt.Sprintf("%d/", vault.HealthOK)
	for _, path := range []string{"sqlite", "pg"} {
		for _, tc := range []struct {
			name string
			body string
			prep func(run *deadHereRun, rel *core.Release, k vault.Key)
			pin  bool
			want outcome
		}{
			{name: "whole again: cleared", prep: func(run *deadHereRun, _ *core.Release, _ vault.Key) { run.h.alive = true },
				want: outcome{healthy: true, state: ok}},
			{name: "still missing: stays dead, blocked", want: outcome{blocked: true, state: dead}},
			{name: "still missing, pinned: stays dead, not blocked", pin: true, want: outcome{state: dead}},
			// A check that meets a provider change or a lockout, before or
			// during its sampling, proves nothing about the providers: it
			// records no verdict (record, its time, blocklist, reputation,
			// verified keys, failed grabs, remembered results, pins).
			{name: "providers change during the check: nothing changes", prep: func(run *deadHereRun, _ *core.Release, _ vault.Key) {
				run.h.alive = true
				run.h.during = func() { run.scope = "S2"; run.lib.(vault.HealthScope).SetProviderScope("S2") }
			}, want: outcome{state: dead, untouched: true}},
			{name: "a provider locked out before, reads whole: nothing changes", prep: func(run *deadHereRun, _ *core.Release, _ vault.Key) {
				run.h.alive = true
				run.locked = true
			}, want: outcome{state: dead, untouched: true}},
			{name: "a provider locked out before, still missing: nothing changes", prep: func(run *deadHereRun, _ *core.Release, _ vault.Key) { run.locked = true },
				want: outcome{state: dead, untouched: true}},
			{name: "locked out before, cleared during the sampling, reads whole: nothing changes", prep: func(run *deadHereRun, _ *core.Release, _ vault.Key) {
				run.h.alive = true
				run.locked = true
				run.h.during = func() { run.locked = false }
			}, want: outcome{state: dead, untouched: true}},
			{name: "locked out during the sampling, reads whole: nothing changes", prep: func(run *deadHereRun, _ *core.Release, _ vault.Key) {
				run.h.alive = true
				run.h.during = func() { run.locked = true }
			}, want: outcome{state: dead, untouched: true}},
			{name: "locked out during the sampling, still missing: nothing changes", prep: func(run *deadHereRun, _ *core.Release, _ vault.Key) {
				run.h.during = func() { run.locked = true }
			}, want: outcome{state: dead, untouched: true}},
			{name: "locked out during the sampling, pinned, reads whole: nothing changes", pin: true, prep: func(run *deadHereRun, _ *core.Release, _ vault.Key) {
				run.h.alive = true
				run.h.during = func() { run.locked = true }
			}, want: outcome{state: dead, untouched: true}},
			{name: "check times out: no verdict", prep: func(run *deadHereRun, _ *core.Release, _ vault.Key) { run.h.err = context.DeadlineExceeded },
				want: outcome{state: dead}},
			{name: "stored payload missing: an error, no verdict", prep: func(run *deadHereRun, _ *core.Release, _ vault.Key) {
				entries, err := os.ReadDir(run.dir)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range entries {
					if err := os.RemoveAll(filepath.Join(run.dir, e.Name())); err != nil {
						t.Fatal(err)
					}
				}
				run.lib.(interface{ DropCache() }).DropCache()
			}, want: outcome{err: "stored copy", state: dead}},
			{name: "content policy blocks the stored copy: an error, no verdict", prep: func(run *deadHereRun, _ *core.Release, _ vault.Key) {
				run.h.alive = true
				run.hubBlocked.Store(contentKey("movie1@x", "movie2@x"), true)
			}, want: outcome{err: "stored copy", state: dead}},
			{name: "content policy blocks the stored copy of a pinned release: an error, no verdict", pin: true, prep: func(run *deadHereRun, _ *core.Release, _ vault.Key) {
				run.h.alive = true
				run.hubBlocked.Store(contentKey("movie1@x", "movie2@x"), true)
			}, want: outcome{err: "stored copy", state: dead}},
			{name: "a library record: read from the vault and recorded on it, as before", prep: func(run *deadHereRun, rel *core.Release, k vault.Key) {
				run.h.alive = true
				rel.IndexerID, rel.GUID = vault.IndexerID, "vault:"+string(k)
			}, want: outcome{healthy: true, state: ok}},
			{name: "release without its indexer id: found as Play finds it", prep: func(run *deadHereRun, rel *core.Release, _ vault.Key) {
				run.h.alive = true
				rel.IndexerID = ""
			}, want: outcome{healthy: true, state: ok}},
			{name: "pack: the requested episode is checked, not a healthy sibling", body: deadHerePackNZB, prep: func(run *deadHereRun, rel *core.Release, _ vault.Key) {
				run.h.alive = true
				rel.Name = "Show.S01.1080p.WEB-DL"
				rel.Protocol = core.ProtocolUsenet
				rel.Info.FullSeason = true
				rel.Target = &core.ReleaseTarget{Season: 1, Episode: 2, PackID: rel.ID}
			}, want: outcome{blocked: true, state: dead}},
			{name: "another identity names a healthy copy: Play serves it, checked as before", prep: func(run *deadHereRun, rel *core.Release, k vault.Key) {
				run.h.alive = true
				run.body = strings.ReplaceAll(deadHereNZB, "movie", "other")
				other := run.grab(run.release("other"))
				// The release's other identities (its GUID, its link) now name
				// the healthy copy; only its id still names the dead one.
				if _, err := run.db.ExecContext(run.t.Context(), `UPDATE vault_aliases SET key=? WHERE key=? AND release_id<>?`, other, k, rel.ID); err != nil {
					t.Fatal(err)
				}
			}, want: outcome{healthy: true, state: dead}},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				body := cmp.Or(tc.body, deadHereNZB)
				run := newDeadHereRun(t, path, body)
				rel := run.release("dead")
				k := run.grab(rel)
				run.setDead(k, "S1")
				if _, err := run.m.FetchNZB(t.Context(), rel); !errors.Is(err, core.ErrReleaseRejected) {
					t.Fatalf("Play before the check: %v, want refused", err)
				}
				if tc.prep != nil {
					tc.prep(run, &rel, k)
				}
				hits, ledger, uses := run.hits.Load(), run.ledger(), run.uses(k)
				var book string
				run.beforeCheck = func() { book = run.bookkeeping(k, rel) }
				res, err := run.check(rel, tc.pin)
				switch {
				case tc.want.err == "" && err != nil:
					t.Fatalf("check: %v", err)
				case tc.want.err != "" && (err == nil || !strings.Contains(err.Error(), tc.want.err)):
					t.Fatalf("check: %v, want an error naming %q", err, tc.want.err)
				}
				if err == nil && (res.Healthy != tc.want.healthy || res.Blocked != tc.want.blocked) {
					t.Fatalf("result healthy=%v blocked=%v (%s), want %v and %v", res.Healthy, res.Blocked, res.Reason, tc.want.healthy, tc.want.blocked)
				}
				if got := run.state(k); got != tc.want.state {
					t.Fatalf("record after the check: %s, want %s", got, tc.want.state)
				}
				if got := run.hits.Load() - hits; got != tc.want.hits {
					t.Fatalf("%d indexer requests, want %d", got, tc.want.hits)
				}
				if got := run.ledger(); got != ledger {
					t.Fatalf("download ledger changed:\n before %s\n after  %s", ledger, got)
				}
				if got := run.uses(k); got != uses {
					t.Fatalf("the check counted as a use of the stored copy:\n before %s\n after  %s", uses, got)
				}
				if tc.want.untouched {
					if res.Reason != consoleUnscopedReason {
						t.Fatalf("result reason %q", res.Reason)
					}
					if got := run.bookkeeping(k, rel); got != book {
						t.Fatalf("bookkeeping changed:\n before %s\n after  %s", book, got)
					}
				}
			})
		}
	}
}

// bookkeeping is every verdict a check may record besides the record's
// state: the record's health time, the blocklist, the indexer's
// reputation, verified keys, failed grabs, remembered results and pins.
// (What a check learns about the release's identity, its metadata and
// content links, is not a verdict and may be kept.)
func (run *deadHereRun) bookkeeping(k vault.Key, rel core.Release) string {
	run.t.Helper()
	var at int64
	if err := run.db.QueryRowContext(run.t.Context(), `SELECT health_at FROM vault_releases WHERE key=?`, k).Scan(&at); err != nil {
		run.t.Fatal(err)
	}
	_, blocked, err := run.s.Blocklist(run.t.Context(), BlockFilter{})
	if err != nil {
		run.t.Fatal(err)
	}
	run.s.mu.Lock()
	rep, failed := run.s.reps[rel.Indexer], len(run.s.failedGrabs)
	run.s.mu.Unlock()
	run.s.con.mu.Lock()
	_, remembered := run.s.con.checks[rel.ID]
	pins := fmt.Sprint(run.s.con.pins)
	run.s.con.mu.Unlock()
	verified := run.s.recentlyVerifiedKeys(run.t.Context(), run.s.allVerificationKeys(rel))
	return fmt.Sprintf("health_at=%d blocked=%d rep=%+v verified=%v failed=%d remembered=%v pins=%s", at, blocked, rep, verified, failed, remembered, pins)
}

// Only a release Play fetches from a Newznab indexer can name a stored copy
// through an indexer's identities. A plugin's direct stream, a local file
// and a torrent carrying the very identities of a stored copy proved dead
// (even a local file whose source shares the indexer's name) never take the
// stored-copy path: the console never asks for one, and the Dead stays.
func TestConsoleDeadHereLeavesOtherSourcesAlone(t *testing.T) {
	path := map[bool]string{true: "pg", false: "sqlite"}[os.Getenv(store.TestPostgresEnv) != ""]
	dead := fmt.Sprintf("%d/S1", vault.HealthDead)
	for _, tc := range []struct {
		name    string
		indexer string // the indexer's display name
		rel     func(run *deadHereRun) core.Release
		lookup  bool // the stored-copy lookup only (this harness has no debrid service to check a torrent)
	}{
		{"a plugin's direct stream with the same identities", "", func(run *deadHereRun) core.Release {
			r := run.release("dead")
			r.Protocol = "direct"
			return r
		}, false},
		{"a plugin's stream GUID on the same indexer", "", func(run *deadHereRun) core.Release {
			r := run.release("dead")
			r.GUID = "plugin:community.example:file:1"
			return r
		}, false},
		{"a local file under a source named like the indexer", "Local files", func(run *deadHereRun) core.Release {
			r := run.release("dead")
			r.IndexerID, r.Indexer, r.GUID, r.Protocol = "", "Local files", "local-file:abc", "direct"
			return r
		}, false},
		{"a torrent with the same identities", "", func(run *deadHereRun) core.Release {
			r := run.release("dead")
			r.Protocol = core.ProtocolTorrent
			return r
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newDeadHereRunNamed(t, path, deadHereNZB, tc.indexer)
			rel := run.release("dead")
			rel.Indexer = cmp.Or(tc.indexer, rel.Indexer)
			k := run.grab(rel)
			run.setDead(k, "S1")
			run.h.alive = true // a stored-copy check would clear it
			named := 0         // stored copies the console was given
			lookup := run.s.deadHereKey
			run.s.deadHereKey = func(ctx context.Context, r core.Release) (vault.Key, error) {
				k, err := lookup(ctx, r)
				if k != "" {
					named++
				}
				return k, err
			}
			other := tc.rel(run)
			if got, err := run.m.DeadHereKey(t.Context(), other); err != nil || got != "" {
				t.Fatalf("stored-copy lookup answered %q (%v)", got, err)
			}
			if tc.lookup {
				return
			}
			_, _ = run.check(other, false) // whatever the old path answers
			if named != 0 {
				t.Fatalf("the console was given a stored copy %d time(s)", named)
			}
			if got := run.state(k); got != dead {
				t.Fatalf("record after the check: %s, want %s", got, dead)
			}
		})
	}
}
