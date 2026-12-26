package app

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/vault"
)

// The owner's check of a stored record while a provider is locked out
// proves nothing about the providers: it answers unknown, verifies nothing
// and leaves the record's health, scope and time as they were.
func TestVaultRecordCheckDuringALockoutChangesNothing(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	good := nntptest.Start(t, nntptest.Options{})
	locked := nntptest.Start(t, nntptest.Options{Username: "u", Password: "right"})
	bad := locked.Provider("locked", 1)
	bad.Password = "wrong"
	f := usenet.New([]config.UsenetProvider{good.Provider("good", 1), bad}, usenet.Options{MinIdle: -1})
	defer f.Close()
	nzb := []byte(`<nzb><file subject="Movie.2020.1080p.WEB-DL.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">m1@x</segment></segments></file></nzb>`)
	k, err := v.Put(ctx, vault.PutRequest{NZB: nzb, Release: core.Release{IndexerID: "idx1", ID: "r1", Name: "Movie.2020.1080p.WEB-DL"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE vault_releases SET health=?,health_at=12345,outcome_scope='S1' WHERE key=?`, vault.HealthDead, k); err != nil {
		t.Fatal(err)
	}
	// Lock the second provider out: its login is refused.
	for deadline := time.Now().Add(10 * time.Second); ; {
		_, _ = f.VerifyArticles(ctx, []string{"m1@x"}, []string{"g"})
		if _, l := f.Scope(); l {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the provider was not locked out")
		}
		time.Sleep(20 * time.Millisecond)
	}
	commands := func() int {
		n := 0
		for _, c := range good.Stats().Commands {
			n += c
		}
		return n
	}
	before := commands()
	a := &App{vault: v, db: db, fetcher: f}
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/vault/"+string(k)+"/check", nil)
	req.SetPathValue("key", string(k))
	a.checkVaultRecord(w, req)
	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 || got["health"] != "unknown" {
		t.Fatalf("answer %d %s (%v), want health unknown", w.Code, w.Body.String(), err)
	}
	var h, at int64
	var scope string
	if err := db.QueryRowContext(ctx, `SELECT health,health_at,outcome_scope FROM vault_releases WHERE key=?`, k).Scan(&h, &at, &scope); err != nil {
		t.Fatal(err)
	}
	if h != int64(vault.HealthDead) || at != 12345 || scope != "S1" {
		t.Fatalf("record after the check: health %d at %d scope %q", h, at, scope)
	}
	if n := commands() - before; n != 0 {
		t.Fatalf("%d commands sent: the check verified articles", n)
	}
}
