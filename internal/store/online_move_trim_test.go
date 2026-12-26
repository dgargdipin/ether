package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestOnlineMoveTrimWithParkedBackgroundTransactions(t *testing.T) {
	for _, tt := range []struct {
		name      string
		backlog   bool
		wal       bool
		cancelWAL bool
	}{
		{name: "WAL", wal: true},
		{name: "backlog", backlog: true},
		{name: "backlog and WAL", backlog: true, wal: true},
		{name: "cancel WAL wait under backlog hold", backlog: true, wal: true, cancelWAL: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src, gate, path := openHoldDB(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			other, err := Open(ctx, filepath.Dir(path))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { other.Close() })
			if gateOfDB(ctx, other) != gate {
				t.Fatal("the two handles do not share a writer gate")
			}
			insert := `INSERT INTO ` + moveJournal + `(tbl,k) VALUES('hold_rows',?)`
			res, err := src.ExecContext(ctx, insert, "replayed")
			if err != nil {
				t.Fatal(err)
			}
			applied, err := res.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := src.ExecContext(ctx, insert, "unreplayed"); err != nil {
				t.Fatal(err)
			}
			m := &OnlineMove{src: src, applied: applied, o: OnlineMoveOptions{BacklogCap: 1}, log: quietLog()}
			defer m.ReleaseBackgroundWriters()
			var endRead func()
			if tt.wal {
				endRead = sync.OnceFunc(pinSnapshot(t, src))
				defer endRead()
				holdBehind(t, src, gate)
			}
			var workers sync.WaitGroup
			defer func() {
				cancel()
				workers.Wait()
			}()
			if tt.backlog {
				m.watchBacklog(ctx, 2, false, 1, "test backlog")
			}
			assertJournal := func(want string) {
				t.Helper()
				var got string
				if err := src.QueryRowContext(ctx, `SELECT COALESCE(group_concat(k, ','), '') FROM (SELECT k FROM `+moveJournal+` ORDER BY seq)`).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Fatalf("journal = %q, want %q", got, want)
				}
			}
			waitFor := func(what string, ready func() bool) {
				t.Helper()
				for !ready() {
					if err := ctx.Err(); err != nil {
						t.Fatalf("waiting for %s: %v", what, err)
					}
					runtime.Gosched()
				}
			}
			assertParked := func(holds, permits int) {
				t.Helper()
				gate.mu.Lock()
				refs, admitted, queued := gate.bgHolds, len(gate.bg), gate.background.Len()
				gate.mu.Unlock()
				if refs != holds || admitted != permits || queued != 0 {
					t.Fatalf("background holds, permits, queued = %d, %d, %d, want %d, %d, 0", refs, admitted, queued, holds, permits)
				}
			}
			startTrim := func() (<-chan error, context.CancelFunc) {
				trimCtx, stop := context.WithCancel(ctx)
				trimmed := make(chan error, 1)
				workers.Go(func() { trimmed <- m.trim(trimCtx) })
				return trimmed, stop
			}
			waitForWAL := func() {
				t.Helper()
				waitFor("trim to wait for the WAL", func() bool {
					held, waiting, _ := holdState(gate)
					return held && waiting == 1
				})
			}
			var trimmed <-chan error
			var stopTrim context.CancelFunc
			if tt.wal {
				trimmed, stopTrim = startTrim()
				defer stopTrim()
				waitForWAL()
			}

			// Ordinary batch writers take both real permits and then wait
			// at BeginTx. Neither can enter the background writer queue.
			const ordinary = 2
			written := make(chan error, ordinary)
			before := gate.bgWaits.Load()
			for range ordinary {
				workers.Go(func() {
					written <- RunBackgroundTx(ctx, other, func(tx *sql.Tx) error {
						_, err := tx.ExecContext(ctx, insert, "background")
						return err
					})
				})
			}
			waitFor("both ordinary writers to reach the hold", func() bool { return gate.bgWaits.Load() == before+ordinary })
			wantHolds := 1
			if tt.backlog && tt.wal {
				wantHolds = 2
			}
			assertParked(wantHolds, ordinary)
			if _, err := other.ExecContext(ctx, insert, "foreground"); err != nil {
				t.Fatalf("foreground write during the hold: %v", err)
			}
			assertJournal("replayed,unreplayed,foreground")

			if tt.cancelWAL {
				stopTrim()
				if err := <-trimmed; !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled trim = %v", err)
				}
				assertParked(1, ordinary)
				assertJournal("replayed,unreplayed,foreground")
				trimmed, stopTrim = startTrim()
				defer stopTrim()
				waitForWAL()
				assertParked(2, ordinary)
			}
			if tt.wal {
				endRead()
			} else {
				trimmed, stopTrim = startTrim()
				defer stopTrim()
			}
			if err := <-trimmed; err != nil {
				t.Fatalf("trim with both ordinary permits occupied: %v", err)
			}
			if tt.backlog {
				assertParked(1, ordinary)
				assertJournal("unreplayed,foreground")
				m.ReleaseBackgroundWriters()
			}
			for range ordinary {
				if err := <-written; err != nil {
					t.Fatalf("ordinary write after the final release: %v", err)
				}
			}
			assertParked(0, 0)
			assertJournal("unreplayed,foreground,background,background")
		})
	}
}
