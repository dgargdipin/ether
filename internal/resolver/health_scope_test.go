package resolver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

const (
	scopedNZB         = `<nzb><file subject="Movie.2020.1080p.WEB-DL.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">h1@x</segment><segment bytes="500" number="2">h2@x</segment></segments></file></nzb>`
	scopedPasswordNZB = `<nzb><head><meta type="password">secret</meta></head><file subject="Movie.2020.1080p.WEB-DL.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">h1@x</segment><segment bytes="500" number="2">h2@x</segment></segments></file></nzb>`
)

// scopeVerifier answers article checks as told and counts them.
type scopeVerifier struct {
	alive  bool
	err    error
	during func() // runs while the check is out
	calls  int
}

func (v *scopeVerifier) VerifyArticles(context.Context, []string, []string) (bool, error) {
	v.calls++
	if v.during != nil {
		v.during()
	}
	return v.alive, v.err
}

// Check answers like the stream health checker: missing sampled articles
// are an error wrapping core.ErrArticleMissing, not a plain false.
func (v *scopeVerifier) Check(context.Context, []byte) (bool, error) {
	v.calls++
	if v.during != nil {
		v.during()
	}
	if v.alive {
		return true, nil
	}
	return false, fmt.Errorf("stream: 1 of 3 sampled articles of movie.mkv missing: %w", core.ErrArticleMissing)
}

// consoleCheck runs the owner's console check of the stored release.
func (run *scopeRun) consoleCheck() string {
	run.t.Helper()
	rel := core.Release{ID: "vault-console", IndexerID: vault.IndexerID, GUID: "vault:" + string(run.key), Name: "Movie.2020.1080p.WEB-DL", Protocol: core.ProtocolUsenet}
	run.s.con.mu.Lock()
	if run.s.con.recent == nil {
		run.s.con.recent = map[string]rememberedRelease{}
	}
	run.s.con.recent[rel.ID] = rememberedRelease{rel: rel}
	run.s.con.mu.Unlock()
	res, err := run.s.CheckRelease(run.t.Context(), rel.ID, 0)
	if err != nil {
		run.t.Fatal(err)
	}
	return fmt.Sprintf("healthy=%v/%d", res.Healthy, run.v.calls)
}

type scopeRun struct {
	t      *testing.T
	db     *sql.DB
	lib    vault.Store
	s      *Service
	v      *scopeVerifier
	scope  string
	locked bool
	key    vault.Key
}

func newScopeRun(t *testing.T, path string) *scopeRun {
	t.Helper()
	run := &scopeRun{t: t, v: &scopeVerifier{}, scope: "S1"}
	run.db = store.OpenTest(t)
	if (path == "pg") != (store.DialectOf(run.db) == store.Postgres) {
		t.Skip("database not configured for this path")
	}
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lib, err := vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: run.db, Sealer: sealer})
	if err != nil {
		t.Fatal(err)
	}
	run.lib = lib
	lib.(vault.HealthScope).SetProviderScope(run.scope)
	run.s = New(&fakeIndexer{}, run.v, nil, testCfg(), Options{Vault: lib, Verifier: run.v,
		ProviderScope: func() (string, bool) { return run.scope, run.locked }})
	t.Cleanup(func() { _ = run.s.Close() })
	run.key, err = lib.Put(t.Context(), vault.PutRequest{NZB: []byte(scopedNZB), Release: core.Release{IndexerID: "idx1", ID: "idx1-rel", Name: "Movie.2020.1080p.WEB-DL"}})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func (run *scopeRun) setScope(scope string) {
	run.scope = scope
	run.lib.(vault.HealthScope).SetProviderScope(scope)
}

// put stores the release's NZB as req describes (an ordinary indexer store
// when req is empty).
func (run *scopeRun) put(indexer string, req vault.PutRequest) vault.Key {
	run.t.Helper()
	if req.NZB == nil && req.Torrent == nil {
		req.NZB = []byte(scopedNZB)
	}
	if req.Release.ID == "" {
		req.Release = core.Release{IndexerID: indexer, ID: indexer + "-rel", Name: "Movie.2020.1080p.WEB-DL"}
	}
	k, err := run.lib.Put(run.t.Context(), req)
	if err != nil {
		run.t.Fatal(err)
	}
	if req.Torrent == nil && k != run.key {
		run.t.Fatalf("stored under %s, not %s", k, run.key)
	}
	return k
}

func (run *scopeRun) state(k vault.Key) string {
	run.t.Helper()
	var h int
	var scope string
	if err := run.db.QueryRowContext(run.t.Context(), `SELECT health,outcome_scope FROM vault_releases WHERE key=?`, k).Scan(&h, &scope); err != nil {
		run.t.Fatal(err)
	}
	return fmt.Sprintf("%d/%s", h, scope)
}

// verify is Play's check of the stored copy: its answer and how many article
// checks it made in total so far.
func (run *scopeRun) verify() string {
	err := run.s.verifyVault(run.t.Context(), run.key)
	switch {
	case err == nil:
		return fmt.Sprintf("ok/%d", run.v.calls)
	case errors.Is(err, core.ErrReleaseRejected):
		return fmt.Sprintf("rejected/%d", run.v.calls)
	}
	return fmt.Sprintf("error/%d", run.v.calls)
}

func (run *scopeRun) expect(step, got, want string) {
	run.t.Helper()
	if got != want {
		run.t.Fatalf("%s: got %s, want %s", step, got, want)
	}
}

var (
	deadOn = func(scope string) string { return fmt.Sprintf("%d/%s", vault.HealthDead, scope) }
	okNow  = fmt.Sprintf("%d/", vault.HealthOK)
	unset  = fmt.Sprintf("%d/", vault.HealthUnknown)
)

// Bad health is tied to the provider set it was seen on: the sequences the
// plan names, on both databases.
func TestDeadHealthFollowsTheProviderSet(t *testing.T) {
	for _, path := range []string{"sqlite", "pg"} {
		t.Run(path+"/dead on S, another indexer, late playback writes: stays dead", func(t *testing.T) {
			run := newScopeRun(t, path)
			run.expect("check", run.verify(), "rejected/1")
			run.expect("after check", run.state(run.key), deadOn("S1"))
			run.put("idx2", vault.PutRequest{})
			run.expect("after another indexer", run.state(run.key), deadOn("S1"))
			for _, h := range []vault.Health{vault.HealthOK, vault.HealthIncomplete, vault.HealthFailed} {
				if err := run.lib.MarkHealth(t.Context(), run.key, h); err != nil {
					t.Fatal(err)
				}
				run.expect(fmt.Sprintf("after late %d", h), run.state(run.key), deadOn("S1"))
			}
			run.expect("next Play", run.verify(), "rejected/1")
		})
		t.Run(path+"/dead on S1, providers now S2, ordinary put: cleared, checked on next Play", func(t *testing.T) {
			run := newScopeRun(t, path)
			run.expect("check", run.verify(), "rejected/1")
			run.setScope("S2")
			run.put("idx2", vault.PutRequest{})
			run.expect("after put", run.state(run.key), unset)
			run.v.alive = true
			run.expect("next Play", run.verify(), "ok/2")
			run.expect("after Play", run.state(run.key), okNow)
		})
		t.Run(path+"/check from S1 lands after providers changed to S2: discarded", func(t *testing.T) {
			run := newScopeRun(t, path)
			run.v.during = func() { run.setScope("S2") }
			run.expect("check", run.verify(), "rejected/1")
			run.expect("after check", run.state(run.key), unset)
		})
		t.Run(path+"/check while a provider is locked out: refused, nothing recorded", func(t *testing.T) {
			run := newScopeRun(t, path)
			run.locked = true
			run.expect("check", run.verify(), "rejected/1")
			run.expect("after check", run.state(run.key), unset)
		})
		t.Run(path+"/dead on S, a later check finds it whole: cleared", func(t *testing.T) {
			run := newScopeRun(t, path)
			run.expect("check", run.verify(), "rejected/1")
			if err := vault.MarkChecked(t.Context(), run.lib, run.key, vault.HealthOK, run.scope); err != nil {
				t.Fatal(err)
			}
			run.expect("after check", run.state(run.key), okNow)
			if err := vault.MarkChecked(t.Context(), run.lib, "missing", vault.HealthOK, run.scope); !errors.Is(err, vault.ErrNotFound) {
				t.Fatalf("a check of a missing record: %v", err)
			}
		})
		t.Run(path+"/missing article mid-play, same providers: a put and late playback writes keep it, a healthy read clears it", func(t *testing.T) {
			run := newScopeRun(t, path)
			if err := vault.MarkPlaybackMissing(t.Context(), run.lib, run.key, run.scope, run.locked); err != nil {
				t.Fatal(err)
			}
			run.expect("after missing", run.state(run.key), deadOn("p:S1"))
			run.put("idx2", vault.PutRequest{})
			run.expect("after another indexer", run.state(run.key), deadOn("p:S1"))
			run.v.alive = true
			run.expect("next Play", run.verify(), "rejected/0") // the sample would pass
			if err := run.lib.MarkHealth(t.Context(), run.key, vault.HealthOK); err != nil {
				t.Fatal(err)
			}
			run.expect("after a late playback write", run.state(run.key), deadOn("p:S1"))
			if err := vault.MarkHealthyRead(t.Context(), run.lib, run.key); err != nil {
				t.Fatal(err)
			}
			run.expect("after a healthy live read", run.state(run.key), okNow)
		})
		t.Run(path+"/missing article mid-play, then a provider change and a put: cleared", func(t *testing.T) {
			run := newScopeRun(t, path)
			if err := vault.MarkPlaybackMissing(t.Context(), run.lib, run.key, run.scope, run.locked); err != nil {
				t.Fatal(err)
			}
			run.setScope("S2")
			run.put("idx2", vault.PutRequest{})
			run.expect("after a provider change and a put", run.state(run.key), unset)
		})
		t.Run(path+"/dead on S, evicted at the cap, ordinary put: still dead on S", func(t *testing.T) {
			run := newScopeRun(t, path)
			run.expect("check", run.verify(), "rejected/1")
			capper := run.lib.(vault.Capper)
			capper.SetCapBytes(1)
			other := strings.ReplaceAll(scopedNZB, "@x<", "@y<")
			if _, err := run.lib.Put(t.Context(), vault.PutRequest{NZB: []byte(other), Release: core.Release{IndexerID: "idx1", ID: "other", Name: "Other.2021.1080p.WEB-DL"}}); err != nil {
				t.Fatal(err)
			}
			var dead int
			if err := run.db.QueryRowContext(t.Context(), `SELECT dead FROM vault_releases WHERE key=?`, run.key).Scan(&dead); err != nil || dead != 2 {
				t.Fatalf("not evicted: dead=%d (%v)", dead, err)
			}
			capper.SetCapBytes(0)
			run.put("idx1", vault.PutRequest{})
			run.expect("after put", run.state(run.key), deadOn("S1"))
		})
		t.Run(path+"/console check finds sampled articles missing on S: dead on S, a put keeps it", func(t *testing.T) {
			run := newScopeRun(t, path)
			run.expect("check", run.consoleCheck(), "healthy=false/1")
			run.expect("after check", run.state(run.key), deadOn("S1"))
			run.put("idx2", vault.PutRequest{})
			run.expect("after another indexer", run.state(run.key), deadOn("S1"))
		})
		t.Run(path+"/console check while the providers change: dropped", func(t *testing.T) {
			run := newScopeRun(t, path)
			run.v.during = func() { run.setScope("S2") }
			run.expect("check", run.consoleCheck(), "healthy=false/1")
			run.expect("after check", run.state(run.key), unset)
		})
		t.Run(path+"/missing article mid-play during a lockout: dead without a scope, a put clears it", func(t *testing.T) {
			run := newScopeRun(t, path)
			if err := vault.MarkPlaybackMissing(t.Context(), run.lib, run.key, run.scope, true); err != nil {
				t.Fatal(err)
			}
			run.expect("after missing", run.state(run.key), deadOn(""))
			run.put("idx2", vault.PutRequest{})
			run.expect("after put", run.state(run.key), unset)
		})
		t.Run(path+"/missing article mid-play after a check proved it dead: stays proved", func(t *testing.T) {
			run := newScopeRun(t, path)
			run.expect("check", run.verify(), "rejected/1")
			if err := vault.MarkPlaybackMissing(t.Context(), run.lib, run.key, run.scope, false); err != nil {
				t.Fatal(err)
			}
			run.expect("after missing", run.state(run.key), deadOn("S1"))
		})
		for _, clear := range []struct {
			name string
			req  vault.PutRequest
			prep string
		}{
			{"an owner upload", vault.PutRequest{OwnerMatch: true, Release: core.Release{Name: "Movie.2020.1080p.WEB-DL"}}, ""},
			{"an import", vault.PutRequest{Source: "import:sabnzbd", Release: core.Release{Name: "Movie.2020.1080p.WEB-DL"}}, ""},
			{"a legacy store", vault.PutRequest{Source: "legacy:nzb", Release: core.Release{IndexerID: vault.LegacyAliasIndexer, ID: "legacy-id"}}, ""},
			{"a password merge", vault.PutRequest{NZB: []byte(scopedPasswordNZB)}, ""},
			{"a restored tombstone", vault.PutRequest{}, `UPDATE vault_releases SET dead=1 WHERE key=?`},
		} {
			t.Run(path+"/dead on S, then "+clear.name+": cleared as before", func(t *testing.T) {
				run := newScopeRun(t, path)
				run.expect("check", run.verify(), "rejected/1")
				if clear.prep != "" {
					if _, err := run.db.ExecContext(t.Context(), clear.prep, run.key); err != nil {
						t.Fatal(err)
					}
				}
				run.put("idx2", clear.req)
				run.expect("after "+clear.name, run.state(run.key), unset)
			})
		}
		t.Run(path+"/dead torrent, put again: cleared as before", func(t *testing.T) {
			run := newScopeRun(t, path)
			rel := core.Release{IndexerID: "idx1", ID: "t1", Name: "Movie.2020.1080p.WEB-DL", InfoHash: "0123456789abcdef0123456789abcdef01234567", Protocol: core.ProtocolTorrent}
			k := run.put("idx1", vault.TorrentRecord(rel, nil, nil))
			if err := vault.MarkChecked(t.Context(), run.lib, k, vault.HealthDead, run.scope); err != nil {
				t.Fatal(err)
			}
			run.put("idx1", vault.TorrentRecord(rel, nil, nil))
			run.expect("after put", run.state(k), unset)
		})
	}
}

// Playback bookkeeping queued before a missing article lands later than it:
// a late OK, a failover's Incomplete and a Failed leave the mid-play Dead in
// place, whichever way the release names its stored copy; only a genuine
// healthy read clears it.
func TestQueuedPlaybackHealthKeepsMidPlayDead(t *testing.T) {
	for _, path := range []string{"sqlite", "pg"} {
		for _, outcome := range []struct {
			name string
			err  error
		}{
			{"late OK", nil},
			{"missing article", core.ErrArticleMissing},
			{"EOF", io.EOF},
			{"unexpected EOF", io.ErrUnexpectedEOF},
			{"failed", errors.New("stream: provider refused")},
		} {
			for _, target := range []string{"stored key", "alias", "pack"} {
				t.Run(path+"/"+outcome.name+"/"+target, func(t *testing.T) {
					run := newScopeRun(t, path)
					rel := core.Release{IndexerID: "idx1", ID: "idx1-rel", Name: "Movie.2020.1080p.WEB-DL", Protocol: core.ProtocolUsenet}
					switch target {
					case "stored key":
						rel = core.Release{ID: "vault-play", IndexerID: vault.IndexerID, GUID: "vault:" + string(run.key), Name: rel.Name, Protocol: core.ProtocolUsenet}
					case "pack":
						rel.ID, rel.Target = "idx1-episode", &core.ReleaseTarget{PackID: "idx1-rel"}
					}
					gate := make(chan struct{})
					run.s.queueBookkeeping(bookkeepingJob{write: func(context.Context) error { <-gate; return nil }})
					run.s.RecordVaultPlaybackHealth(t.Context(), nil, rel, nil, outcome.err)
					if err := vault.MarkPlaybackMissing(t.Context(), run.lib, run.key, run.scope, false); err != nil {
						t.Fatal(err)
					}
					close(gate)
					if err := run.s.flushBookkeeping(t.Context()); err != nil {
						t.Fatal(err)
					}
					run.expect("after the queued playback write", run.state(run.key), deadOn("p:S1"))
					if err := vault.MarkHealthyRead(t.Context(), run.lib, run.key); err != nil {
						t.Fatal(err)
					}
					run.expect("after a healthy read", run.state(run.key), okNow)
				})
			}
		}
	}
}
