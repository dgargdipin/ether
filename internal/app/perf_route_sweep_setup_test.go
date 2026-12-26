package app

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestRouteSweepPostgresPreparesLargeScaleFirst(t *testing.T) {
	largePrepared := make(chan struct{})
	runRouteSweepScales(t, true, func(t *testing.T, name string, startReplay func()) {
		if name == "large" {
			if startReplay == nil {
				t.Fatal("large replay must have a separate setup phase")
			}
			close(largePrepared)
			startReplay()
			return
		}
		select {
		case <-largePrepared:
		default:
			t.Fatal("small scale started before the large replicas were ready")
		}
	})
}

func TestRouteSweepPostgresPreparedReplicaIsPristine(t *testing.T) {
	dsn := os.Getenv(store.TestPostgresEnv)
	if dsn == "" {
		t.Skip("requires PostgreSQL")
	}
	t.Setenv(PerfGatePGEnv, dsn)
	ctx := t.Context()
	admin, err := store.OpenPostgresMonitor(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	template := fmt.Sprintf("ether_gate_route_setup_%d", time.Now().UnixNano())
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+sweepQuoteIdentifier(template)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := dropRouteSweepDatabase(cleanup, admin, template); err != nil {
			t.Error(err)
		}
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path, u.RawPath = "/"+template, ""
	exec := func(dsn, stmt string) {
		t.Helper()
		db, err := store.OpenPostgresMonitor(dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	exec(u.String(), "CREATE TABLE public.sweep_setup (id INT PRIMARY KEY)")
	exec(u.String(), "INSERT INTO public.sweep_setup VALUES (1)")
	makeReplica, err := routeSweepSnapshot(t, ctx, "", u.String())
	if err != nil {
		t.Fatal(err)
	}
	replica := func(id int) routeSweepReplica {
		t.Helper()
		r, err := makeReplica("", id)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first, second, plan := replica(0), replica(1), replica(2)
	for _, worker := range []routeSweepReplica{first, second} {
		if err := worker.prepare(); err != nil {
			t.Fatal(err)
		}
	}
	restore := func(r routeSweepReplica, keep bool, want routeSweepRestore) {
		t.Helper()
		if got, err := r.restore(keep); err != nil || got != want {
			t.Fatalf("restoring replica with keep=%t: got %v (%v), want %v", keep, got, err, want)
		}
	}
	restore(plan, false, routeSweepRecreated)
	check := func(r routeSweepReplica, wantRows int) int64 {
		t.Helper()
		db, err := store.OpenPostgresMonitor(r.url)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var oid int64
		var rows int
		if err := db.QueryRowContext(ctx, `SELECT
			(SELECT oid::bigint FROM pg_database WHERE datname = current_database()),
			count(*) FROM public.sweep_setup`).Scan(&oid, &rows); err != nil {
			t.Fatal(err)
		}
		if rows != wantRows {
			t.Fatalf("replica contains %d rows, want %d", rows, wantRows)
		}
		return oid
	}
	preparedOID := check(first, 1)
	restore(first, false, routeSweepRecreated)
	if oid := check(first, 1); oid != preparedOID {
		t.Fatal("the first cold start recopied its prepared worker database")
	}
	exec(first.url, "INSERT INTO public.sweep_setup VALUES (2)")
	restore(first, true, routeSweepReused)
	check(first, 2)
	restore(second, false, routeSweepRecreated)
	check(second, 1)
	check(plan, 1)
	restore(first, false, routeSweepRecreated)
	check(first, 1)
}
