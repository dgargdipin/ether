package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/vault"
	"github.com/braedonsaunders/ether/internal/yenc"
)

// A missing article seen mid-play marks the record Dead on the configured
// providers, prefixed as unproven; an ordinary store keeps it until the
// providers change.
func TestMissingArticleMidPlayIsTiedToTheProviders(t *testing.T) {
	ctx := t.Context()
	v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: store.OpenTest(t)})
	if err != nil {
		t.Fatal(err)
	}
	providers := []config.UsenetProvider{{ID: "a", Host: "127.0.0.1", Port: 1, Enabled: true, Connections: 1}}
	a := &App{vault: v, fetcher: usenet.New(providers, usenet.Options{})}
	defer a.fetcher.Close()
	a.syncProviderScope()
	nzb := []byte(`<nzb><file subject="Movie.2020.1080p.WEB-DL.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">m1@x</segment></segments></file></nzb>`)
	put := func(indexer string) vault.Key {
		k, err := v.Put(ctx, vault.PutRequest{NZB: nzb, Release: core.Release{IndexerID: indexer, ID: indexer + "-rel", Name: "Movie.2020.1080p.WEB-DL"}})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	k := put("idx1")
	a.streamScopes.note(k, a.fetcher) // the stream opens
	a.vaultStreamOptions(config.Config{}).OnMissing(vaultStreamPrefix + string(k))
	scope, _ := a.fetcher.Scope()
	if o, err := v.(vault.OutcomeReader).Outcome(ctx, k); err != nil || o.Health != vault.HealthDead || o.Scope != vault.PlaybackScopePrefix+scope {
		t.Fatalf("after a missing article: %+v (%v)", o, err)
	}
	put("idx2")
	if o, _ := v.(vault.OutcomeReader).Outcome(ctx, k); o.Health != vault.HealthDead {
		t.Fatalf("another indexer's store cleared it: %+v", o)
	}
	providers[0].Host = "127.0.0.2"
	a.fetcher.Update(providers)
	a.syncProviderScope()
	put("idx3")
	if o, _ := v.(vault.OutcomeReader).Outcome(ctx, k); o.Health != vault.HealthUnknown || o.Scope != "" {
		t.Fatalf("a store after a provider change kept it: %+v", o)
	}
}

// A miss reported after the providers changed since the stream opened may
// have come from the old providers: it is stored without a scope, so an
// ordinary store clears it.
func TestMissingArticleAfterAProviderChangeHasNoScope(t *testing.T) {
	ctx := t.Context()
	v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: store.OpenTest(t)})
	if err != nil {
		t.Fatal(err)
	}
	providers := []config.UsenetProvider{{ID: "a", Host: "127.0.0.1", Port: 1, Enabled: true, Connections: 1}}
	a := &App{vault: v, fetcher: usenet.New(providers, usenet.Options{})}
	defer a.fetcher.Close()
	a.syncProviderScope()
	nzb := []byte(`<nzb><file subject="Movie.2020.1080p.WEB-DL.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">m1@x</segment></segments></file></nzb>`)
	k, err := v.Put(ctx, vault.PutRequest{NZB: nzb, Release: core.Release{IndexerID: "idx1", ID: "r1", Name: "Movie.2020.1080p.WEB-DL"}})
	if err != nil {
		t.Fatal(err)
	}
	a.streamScopes.note(k, a.fetcher) // opened on the first providers
	providers[0].Host = "127.0.0.2"
	a.fetcher.Update(providers)
	a.syncProviderScope()
	a.vaultStreamOptions(config.Config{}).OnMissing(vaultStreamPrefix + string(k))
	if o, err := v.(vault.OutcomeReader).Outcome(ctx, k); err != nil || o.Health != vault.HealthDead || o.Scope != "" {
		t.Fatalf("after a miss from before the change: %+v (%v)", o, err)
	}
}

// The owner's verify in the vault page ties a missing-article result to
// the providers it ran on.
func TestOwnerVerifyScopesItsVerdict(t *testing.T) {
	ctx := t.Context()
	v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: store.OpenTest(t)})
	if err != nil {
		t.Fatal(err)
	}
	srv := nntptest.Start(t, nntptest.Options{}) // holds no articles
	a := &App{vault: v, fetcher: usenet.New([]config.UsenetProvider{srv.Provider("p", 2)}, usenet.Options{})}
	defer a.fetcher.Close()
	a.syncProviderScope()
	nzb := []byte(`<nzb><file subject="Movie.2020.1080p.WEB-DL.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">m1@x</segment><segment bytes="500" number="2">m2@x</segment></segments></file></nzb>`)
	put := func(indexer string) vault.Key {
		k, err := v.Put(ctx, vault.PutRequest{NZB: nzb, Release: core.Release{IndexerID: indexer, ID: indexer + "-rel", Name: "Movie.2020.1080p.WEB-DL"}})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	k := put("idx1")
	mux := http.NewServeMux()
	a.registerVaultAdmin(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/vault/"+string(k)+"/check", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "dead") {
		t.Fatalf("verify: %d %s", rec.Code, rec.Body.String())
	}
	scope, _ := a.fetcher.Scope()
	put("idx2")
	if o, err := v.(vault.OutcomeReader).Outcome(ctx, k); err != nil || o.Health != vault.HealthDead || o.Scope != scope {
		t.Fatalf("after verify and another indexer's store: %+v (%v), scope %q", o, err, scope)
	}
}

// At startup, a node that builds sources checks a Dead seen on other
// providers again from its stored bytes, and clears it when they have it;
// a Live TV node runs no recheck and opens no Usenet connection for one.
func TestStartupRechecksDeadSeenOnOtherProviders(t *testing.T) {
	for _, tc := range []struct {
		name  string
		roles config.NodeRoles
		runs  bool
	}{
		{"full server", nil, true},
		{"source node", config.NodeRoles{config.RoleSource}, true},
		{"server and source", config.NodeRoles{config.RoleServer, config.RoleSource}, true},
		{"server node", config.NodeRoles{config.RoleServer}, false},
		{"live TV node", config.NodeRoles{config.RoleLiveTV}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
			if err != nil {
				t.Fatal(err)
			}
			srv := nntptest.Start(t, nntptest.Options{})
			if _, err := srv.AddYenc("r1@x", []byte("movie bytes"), yenc.EncodeOptions{Name: "movie.mkv"}); err != nil {
				t.Fatal(err)
			}
			nzb := []byte(`<nzb><file subject="Movie.2020.1080p.WEB-DL.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">r1@x</segment></segments></file></nzb>`)
			k, err := v.Put(ctx, vault.PutRequest{NZB: nzb, Release: core.Release{IndexerID: "idx1", ID: "r1", Name: "Movie.2020.1080p.WEB-DL"}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE vault_releases SET health=?,outcome_scope='elsewhere' WHERE key=?`, vault.HealthDead, k); err != nil {
				t.Fatal(err)
			}
			a := &App{vault: v, db: db, fetcher: usenet.New([]config.UsenetProvider{srv.Provider("p", 2)}, usenet.Options{MinIdle: -1})}
			defer a.fetcher.Close()
			a.syncProviderScope()
			a.startRechecker(ctx, tc.roles)
			defer func() {
				for i := len(a.closers) - 1; i >= 0; i-- {
					a.closers[i]()
				}
			}()
			if !tc.runs {
				if a.rechecker != nil || len(a.closers) != 0 {
					t.Fatal("a recheck was set up")
				}
				if st := srv.Stats(); st.Accepted != 0 {
					t.Fatalf("%d Usenet connections opened", st.Accepted)
				}
				if o, _ := v.(vault.OutcomeReader).Outcome(ctx, k); o.Health != vault.HealthDead {
					t.Fatalf("rechecked: %+v", o)
				}
				return
			}
			if len(a.closers) != 1 {
				t.Fatalf("%d closers registered, want one", len(a.closers))
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				o, err := v.(vault.OutcomeReader).Outcome(ctx, k)
				if err != nil {
					t.Fatal(err)
				}
				if o.Health == vault.HealthOK && o.Scope == "" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("not rechecked: %+v", o)
				}
				time.Sleep(20 * time.Millisecond)
			}
			// Settings reloads change nothing about the walk's setup.
			for range 3 {
				a.syncProviderScope()
			}
			if len(a.closers) != 1 {
				t.Fatalf("%d closers after reloads, want one", len(a.closers))
			}
		})
	}
}

// The Usenet fetcher's state callback wakes a recheck walk parked by a
// provider lockout: here the provider refuses the login, the walk parks,
// and fixing only the credentials (same providers, same scope, so no
// provider-change wake) resumes it. The callback also runs while the
// fetcher is built, before any walk exists.
func TestRecheckResumesWhenTheCredentialsAreFixed(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	srv := nntptest.Start(t, nntptest.Options{Username: "u", Password: "p"})
	if _, err := srv.AddYenc("r1@x", []byte("movie bytes"), yenc.EncodeOptions{Name: "movie.mkv"}); err != nil {
		t.Fatal(err)
	}
	nzb := []byte(`<nzb><file subject="Movie.2020.1080p.WEB-DL.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">r1@x</segment></segments></file></nzb>`)
	k, err := v.Put(ctx, vault.PutRequest{NZB: nzb, Release: core.Release{IndexerID: "idx1", ID: "r1", Name: "Movie.2020.1080p.WEB-DL"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE vault_releases SET health=?,outcome_scope='elsewhere' WHERE key=?`, vault.HealthDead, k); err != nil {
		t.Fatal(err)
	}
	a := &App{vault: v, db: db}
	bad := srv.Provider("p", 2)
	bad.Password = "wrong"
	a.fetcher = usenet.New([]config.UsenetProvider{bad}, usenet.Options{MinIdle: -1, OnStateChange: a.usenetStateChanged})
	defer a.fetcher.Close()
	_, _ = a.fetcher.VerifyArticles(ctx, []string{"r1@x"}, []string{"g"}) // the login is refused
	scope, locked := a.fetcher.Scope()
	if !locked {
		t.Fatal("the provider is not locked out")
	}
	a.syncProviderScope()
	a.startRechecker(ctx, nil)
	defer func() {
		for i := len(a.closers) - 1; i >= 0; i-- {
			a.closers[i]()
		}
	}()
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: timed out", what)
			}
		}
	}
	waitFor("the walk parks", a.rechecker.Parked)
	if o, _ := v.(vault.OutcomeReader).Outcome(ctx, k); o.Health != vault.HealthDead {
		t.Fatalf("checked while locked out: %+v", o)
	}
	cfg := config.Usenet{Providers: []config.UsenetProvider{srv.Provider("p", 2)}, MinIdle: -1}
	a.fetcher.UpdateConfig(cfg)
	a.syncProviderScope()
	if again, _ := a.fetcher.Scope(); again != scope {
		t.Fatalf("scope changed with the credentials: %q, was %q", again, scope)
	}
	waitFor("the record is rechecked", func() bool {
		o, err := v.(vault.OutcomeReader).Outcome(ctx, k)
		return err == nil && o.Health == vault.HealthOK
	})
}

// A stream's healthy read clears a Dead it saw mid-play, but not one an
// article check proved on the same providers.
func TestHealthyReadClearsOnlyAMidPlayDead(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	providers := []config.UsenetProvider{{ID: "a", Host: "127.0.0.1", Port: 1, Enabled: true, Connections: 1}}
	a := &App{vault: v, fetcher: usenet.New(providers, usenet.Options{})}
	defer a.fetcher.Close()
	a.syncProviderScope()
	nzb := []byte(`<nzb><file subject="Movie.2020.1080p.WEB-DL.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">h1@x</segment></segments></file></nzb>`)
	k, err := v.Put(ctx, vault.PutRequest{NZB: nzb, Release: core.Release{IndexerID: "idx1", ID: "r1", Name: "Movie.2020.1080p.WEB-DL"}})
	if err != nil {
		t.Fatal(err)
	}
	opts := a.vaultStreamOptions(config.Config{})
	a.streamScopes.note(k, a.fetcher)
	opts.OnMissing(vaultStreamPrefix + string(k))
	opts.OnHealthy(vaultStreamPrefix + string(k))
	if o, err := v.(vault.OutcomeReader).Outcome(ctx, k); err != nil || o.Health != vault.HealthOK {
		t.Fatalf("a healthy read after a mid-play miss: %+v (%v)", o, err)
	}
	scope, _ := a.fetcher.Scope()
	if err := vault.MarkChecked(ctx, v, k, vault.HealthDead, scope); err != nil {
		t.Fatal(err)
	}
	opts.OnHealthy(vaultStreamPrefix + string(k))
	if o, err := v.(vault.OutcomeReader).Outcome(ctx, k); err != nil || o.Health != vault.HealthDead || o.Scope != scope {
		t.Fatalf("a healthy read after a proved Dead: %+v (%v)", o, err)
	}
}
