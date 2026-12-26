package keep

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestKeepInputs(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	for _, k := range []Keep{{TitleKey: core.MovieKey(1), Scope: ScopeShow}, {TitleKey: core.ShowKey(1)}, {TitleKey: core.SeasonKey(1, 1)}, {TitleKey: core.EpisodeKey(1, 1, 1), Scope: ScopeShow}} {
		if _, err := s.Add(ctx, k, owner); err == nil {
			t.Errorf("accepted %+v", k)
		}
	}
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(2)}, owner))
	k.Slot = ""
	if _, err := s.Update(ctx, k); err == nil {
		t.Fatal("accepted empty slot")
	}
}

func TestNormalizedAttempt(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: "abc", ReleaseID: "other"}))
	must(s.Update(ctx, k))
	for _, release := range []string{"", "this"} {
		err := s.Publish(ctx, j, Hold{Protocol: "torrent", ContentKey: " ABC ", ReleaseID: release}, Route{ProviderID: "p", AccountFP: "a", ItemID: "1", Status: RoutePresent, Origin: OriginAdded}, Binding{BoundBy: BoundByAdd})
		if !errors.Is(err, ErrStale) {
			t.Fatal(err)
		}
		j = must(s.Job(ctx, j.ID))
		want := release
		if want == "" {
			want = "abc"
		}
		if got := j.Attempts[len(j.Attempts)-1].ReleaseID; got != want {
			t.Errorf("attempt %q want %q", got, want)
		}
	}
}

// Stop a writer at the first contested row and probe what it already owns.
// The deadline only bounds a broken test. The interleaving uses lock state.
func blockedWriter(t *testing.T, db *sql.DB, block string, id int64, run func(context.Context, *sql.Tx) error) (*sql.Tx, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	blocker := must(db.BeginTx(ctx, nil))
	t.Cleanup(func() { blocker.Rollback() })
	_, err := blocker.ExecContext(ctx, block, id)
	check(t, err)
	tx := must(db.BeginTx(ctx, nil))
	var pid int
	check(t, tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	done := make(chan error, 1)
	go func() {
		defer tx.Rollback()
		if err := run(ctx, tx); err != nil {
			done <- err
			return
		}
		done <- tx.Commit()
	}()
	for {
		select {
		case err := <-done:
			t.Fatalf("writer did not take expected lock: %v", err)
		default:
		}
		var waiting bool
		check(t, blocker.QueryRowContext(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids(CAST(? AS INTEGER)))", pid).Scan(&waiting))
		if waiting {
			return blocker, done
		}
	}
}

func TestRekeyLockOrder(t *testing.T) {
	s, db, _ := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("row lock probe")
	}
	ctx := t.Context()
	h := must(s.PutHold(ctx, Hold{ContentKey: "pre:first"}))
	other := must(s.PutHold(ctx, Hold{ContentKey: "pre:second"}))
	target := must(s.PutHold(ctx, Hold{ContentKey: "nzb:target"}))
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	b := must(s.Bindings(ctx, k.ID))[0]
	b.HoldID, b.BoundBy = h.ID, BoundByMatch
	check(t, s.Bind(ctx, b))
	blocker, done := blockedWriter(t, db, "SELECT keep_id FROM keep_bindings WHERE keep_id=? FOR UPDATE", k.ID, func(ctx context.Context, tx *sql.Tx) error {
		_, err := s.WithTx(tx).RekeyUsenet(ctx, h.ID, target.ContentKey)
		return err
	})
	if _, err := blocker.ExecContext(ctx, "SELECT id FROM keep_holds WHERE id=? FOR UPDATE NOWAIT", h.ID); err != nil {
		t.Error("rekey locked hold ahead of binding", err)
	}
	check(t, blocker.Rollback())
	second := must(s.RekeyUsenet(ctx, other.ID, target.ContentKey))
	check(t, <-done)
	if second.ID != target.ID || must(s.Bindings(ctx, k.ID))[0].HoldID != target.ID {
		t.Fatal("merge lost binding")
	}
}

func TestPublishSwapOrder(t *testing.T) {
	s, db, _ := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("row lock probe")
	}
	ctx := t.Context()
	setup := func(n int64, key string) (Hold, Job) {
		k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(n)}, owner))
		h := must(s.PutHold(ctx, Hold{ContentKey: key, Protocol: "torrent"}))
		b := must(s.Bindings(ctx, k.ID))[0]
		b.HoldID, b.BoundBy = h.ID, BoundByMatch
		check(t, s.Bind(ctx, b))
		return h, must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	}
	low, one := setup(1, "a")
	high, two := setup(2, "b")
	publish := func(ctx context.Context, st *Store, j Job, h Hold) error {
		return st.Publish(ctx, j, h, Route{ProviderID: "p", AccountFP: "a", ItemID: h.ContentKey, Status: RoutePresent, Origin: OriginMatched}, Binding{BoundBy: BoundByMatch})
	}
	blocker, done := blockedWriter(t, db, "SELECT id FROM keep_holds WHERE id=? FOR UPDATE", low.ID, func(ctx context.Context, tx *sql.Tx) error { return publish(ctx, s.WithTx(tx), one, high) })
	if _, err := blocker.ExecContext(ctx, "SELECT id FROM keep_holds WHERE id=? FOR UPDATE NOWAIT", high.ID); err != nil {
		t.Error("swap locked higher hold first", err)
	}
	check(t, blocker.Rollback())
	check(t, publish(ctx, s, two, low))
	check(t, <-done)
	for _, j := range []Job{one, two} {
		b := must(s.Bindings(ctx, j.KeepID))[0]
		if b.HoldID == 0 || must(s.Hold(ctx, b.HoldID)).ContentKey == map[int64]string{one.ID: "a", two.ID: "b"}[j.ID] {
			t.Fatal("swap lost", b)
		}
	}
}
