package vault

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// rejectedPayloadLen is the stored size of one sparseNZBNumbered payload
// (single-digit numbers all encode to the same length).
func rejectedPayloadLen(t *testing.T) int64 {
	t.Helper()
	lib, db := openRejectedTest(t)
	k, _ := putKeepingRejected(t.Context(), lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: "probe"}, NZB: []byte(sparseNZBNumbered(0))})
	var n int64
	if err := db.QueryRowContext(t.Context(), `SELECT len FROM vault_releases WHERE key=?`, k).Scan(&n); err != nil || n == 0 {
		t.Fatalf("probe payload: %d %v", n, err)
	}
	return n
}

func setRejectedLimits(t *testing.T, defaultBytes int64, rows int) {
	t.Helper()
	savedBytes, savedRows := rejectedDefaultBytes, rejectedRowLimit
	rejectedDefaultBytes, rejectedRowLimit = defaultBytes, rows
	t.Cleanup(func() { rejectedDefaultBytes, rejectedRowLimit = savedBytes, savedRows })
}

type rejectedView struct {
	payloads, rows int
	bytes          int64
	orphans        int
}

func viewRejected(ctx context.Context, t *testing.T, db *sql.DB) rejectedView {
	t.Helper()
	var v rejectedView
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM vault_releases WHERE dead=3),
		(SELECT count(*) FROM vault_releases WHERE dead IN (3,4)),
		(SELECT COALESCE(sum(len),0) FROM vault_releases WHERE dead=3),
		(SELECT count(*) FROM vault_aliases a WHERE NOT EXISTS (SELECT 1 FROM vault_releases r WHERE r.key=a.key))`).Scan(&v.payloads, &v.rows, &v.bytes, &v.orphans); err != nil {
		t.Fatal(err)
	}
	return v
}

// Rejected storage is bounded on every server: payload bytes by a tenth of
// the vault cap, or by a fixed allowance when no cap is set (a cap too small
// for any payload keeps none), and rows in both rejected states together by
// a count. The oldest go first; the newest record's row is never removed;
// no alias outlives its row; playable records are not touched.
func TestRejectedRetentionBoundsBytesAndRows(t *testing.T) {
	one := rejectedPayloadLen(t)
	room := func(n int64) int64 { return one*n + one/2 }
	for _, tc := range []struct {
		name         string
		capBytes     int64 // vault cap; 0 = none
		defaultBytes int64 // allowance without a cap
		rows         int
		wantPayloads int
		wantRows     int
	}{
		{"no vault cap uses the default allowance", 0, room(3), 1000, 3, 10},
		{"configured cap keeps a tenth", room(3) * rejectedCapShare, 1 << 40, 1000, 3, 10},
		{"cap under ten bytes keeps no payload", 5, 1 << 40, 1000, 0, 10},
		{"tenth of the cap below one payload", (one - 1) * rejectedCapShare, 1 << 40, 1000, 0, 10},
		{"rows bounded with room for every payload", 0, 1 << 40, 4, 4, 4},
		{"rows bounded over payloads and tombstones", 0, room(3), 5, 3, 5},
		{"rows bounded with a configured cap", room(2) * rejectedCapShare, 1 << 40, 6, 2, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			setRejectedLimits(t, tc.defaultBytes, tc.rows)
			lib, db := openRejectedTest(t)
			good, err := lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "good"}, NZB: []byte(goodNZB)})
			if err != nil {
				t.Fatal(err)
			}
			if tc.capBytes > 0 {
				lib.SetCapBytes(tc.capBytes)
			}
			const rejects = 10
			keys := make([]Key, rejects)
			for i := range keys {
				keys[i], _ = putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: fmt.Sprint("r", i)}, NZB: []byte(sparseNZBNumbered(i))})
				if keys[i] == "" {
					t.Fatalf("reject %d not kept", i)
				}
			}
			got := viewRejected(ctx, t, db)
			if got.payloads != tc.wantPayloads || got.rows != tc.wantRows || got.orphans != 0 {
				t.Fatalf("payloads %d rows %d orphan aliases %d, want %d %d 0", got.payloads, got.rows, got.orphans, tc.wantPayloads, tc.wantRows)
			}
			if limit := lib.rejectedBudget(); got.bytes > limit {
				t.Fatalf("%d rejected bytes kept, allowance %d", got.bytes, limit)
			}
			for i, k := range keys {
				newest := rejects - i // 1 for the newest
				o, found, err := lib.OutcomeByAlias(ctx, "ix", fmt.Sprint("r", i))
				if err != nil || found != (newest <= tc.wantRows) || (found && o.Key != k) {
					t.Fatalf("r%d: %+v found=%v err=%v", i, o, found, err)
				}
				if _, err := lib.RejectedRecord(ctx, k); (err == nil) != (newest <= tc.wantPayloads) {
					t.Fatalf("r%d payload: %v", i, err)
				}
			}
			if _, err := lib.Get(ctx, good); err != nil {
				t.Fatalf("playable record touched by rejected retention: %v", err)
			}
		})
	}
}

// A rejected document offered again enforces the same bounds (an owner may
// have lowered the cap since), and a dropped payload stored again counts as
// new: the next eviction takes an older one.
func TestRejectedReofferEnforcesAndRestores(t *testing.T) {
	one := rejectedPayloadLen(t)
	put := func(ctx context.Context, lib *library, i int) Key {
		k, _ := putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: fmt.Sprint("r", i)}, NZB: []byte(sparseNZBNumbered(i))})
		return k
	}
	t.Run("duplicate after a lower cap", func(t *testing.T) {
		ctx := t.Context()
		setRejectedLimits(t, 1<<40, 1000)
		lib, db := openRejectedTest(t)
		for i := range 5 {
			put(ctx, lib, i)
		}
		lib.SetCapBytes((one*2 + one/2) * rejectedCapShare)
		put(ctx, lib, 4) // already stored: nothing new to write
		if got := viewRejected(ctx, t, db); got.payloads != 2 || got.rows != 5 || got.orphans != 0 {
			t.Fatalf("after the repeat: %+v, want 2 payloads of 5 rows", got)
		}
	})
	t.Run("duplicate under a cap below its own size", func(t *testing.T) {
		ctx := t.Context()
		setRejectedLimits(t, 1<<40, 1000)
		lib, db := openRejectedTest(t)
		k := put(ctx, lib, 0)
		lib.SetCapBytes(5) // a tenth of it holds no payload
		if again := put(ctx, lib, 0); again != k {
			t.Fatalf("repeat answered %q, want %q", again, k)
		}
		if got := viewRejected(ctx, t, db); got.payloads != 0 || got.rows != 1 || got.bytes != 0 || got.orphans != 0 {
			t.Fatalf("after the repeat: %+v, want its row kept without its payload", got)
		}
		if o, found, err := lib.OutcomeByAlias(ctx, "ix", "r0"); err != nil || !found || o.State != OutcomeRejectedEvicted {
			t.Fatalf("repeated record %+v %v %v", o, found, err)
		}
	})
	t.Run("record from before names were omitted", func(t *testing.T) {
		ctx := t.Context()
		setRejectedLimits(t, 1<<40, 1000)
		lib, db := openRejectedTest(t)
		k := put(ctx, lib, 0)
		if _, err := db.ExecContext(ctx, `UPDATE vault_releases SET name='Old.Name.2020',name_sort='old name 2020',title_key='old name',year=2020,info='{"title":"Old Name"}',dead=4 WHERE key=?`, k); err != nil {
			t.Fatal(err)
		}
		put(ctx, lib, 0) // stored again
		var name, sortName, titleKey, info string
		var year int
		if err := db.QueryRowContext(ctx, `SELECT name,name_sort,title_key,year,info FROM vault_releases WHERE key=?`, k).Scan(&name, &sortName, &titleKey, &year, &info); err != nil {
			t.Fatal(err)
		}
		if name != "" || sortName != "" || titleKey != "" || year != 0 || info != "{}" {
			t.Fatalf("stored again with %q %q %q %d %q, want no name or metadata", name, sortName, titleKey, year, info)
		}
	})
	t.Run("restored payload is the newest", func(t *testing.T) {
		ctx := t.Context()
		setRejectedLimits(t, 1<<40, 1000)
		lib, _ := openRejectedTest(t)
		lib.SetCapBytes((one*2 + one/2) * rejectedCapShare)
		keys := []Key{put(ctx, lib, 0), put(ctx, lib, 1), put(ctx, lib, 2)} // r0 dropped
		if _, err := lib.RejectedRecord(ctx, keys[0]); err == nil {
			t.Fatal("r0 payload kept past the allowance")
		}
		put(ctx, lib, 0) // r0 stored again, r1 dropped
		put(ctx, lib, 3) // r2 is now the oldest payload
		for i, want := range []bool{true, false, false} {
			if _, err := lib.RejectedRecord(ctx, keys[i]); (err == nil) != want {
				t.Fatalf("r%d payload kept=%v (%v), want %v", i, err == nil, err, want)
			}
		}
	})
}

// Compact enforces the same rejected bounds, so a lowered cap or row bound
// applies without waiting for the next rejected download. Playable and held
// records stay.
func TestCompactEnforcesRejectedRetention(t *testing.T) {
	one := rejectedPayloadLen(t)
	for _, tc := range []struct {
		name         string
		capAfter     int64
		rowsAfter    int
		wantPayloads int
		wantRows     int
	}{
		{"uncapped vault gets a cap", (one*2 + one/2) * rejectedCapShare, 1000, 2, 6},
		{"cap under ten bytes", 5, 1000, 0, 6},
		{"too many rows, bytes within the allowance", 0, 3, 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			setRejectedLimits(t, 1<<40, 1000)
			lib, db := openRejectedTest(t)
			good, err := lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "good"}, NZB: []byte(goodNZB)})
			if err != nil {
				t.Fatal(err)
			}
			held, err := lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "held"}, NZB: []byte(otherGoodNZB)})
			if err != nil {
				t.Fatal(err)
			}
			defer lib.Hold(string(held))()
			keys := make([]Key, 6)
			for i := range keys {
				keys[i], _ = putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: fmt.Sprint("r", i)}, NZB: []byte(sparseNZBNumbered(i))})
			}
			if tc.capAfter > 0 {
				lib.SetCapBytes(tc.capAfter)
			}
			rejectedRowLimit = tc.rowsAfter
			if err := lib.Compact(ctx); err != nil {
				t.Fatal(err)
			}
			if got := viewRejected(ctx, t, db); got.payloads != tc.wantPayloads || got.rows != tc.wantRows || got.orphans != 0 || got.bytes > lib.rejectedBudget() {
				t.Fatalf("after Compact: %+v, want %d payloads of %d rows", got, tc.wantPayloads, tc.wantRows)
			}
			for i, k := range keys {
				if _, err := lib.RejectedRecord(ctx, k); (err == nil) != (len(keys)-i <= tc.wantPayloads) {
					t.Fatalf("r%d payload after Compact: %v", i, err)
				}
			}
			if tc.capAfter == 0 || tc.capAfter > 1<<10 {
				if _, err := lib.Get(ctx, good); err != nil {
					t.Fatalf("playable record: %v", err)
				}
			}
			if _, err := lib.Get(ctx, held); err != nil {
				t.Fatalf("held record: %v", err)
			}
		})
	}
}

// Rejected retention reads only rejected rows: on a library of mostly
// playable records none of its statements scans the release table.
func TestRejectedRetentionPlans(t *testing.T) {
	ctx := t.Context()
	lib, db := openRejectedTest(t)
	pg := store.DialectOf(db) == store.Postgres
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3000 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO vault_releases(key,name,name_sort,kind,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info,tvdb,imdb,dead)
			VALUES(?,?,?,'usenet','',0,0,0,0,1,1,'p',0,100,0,'',?,?,?,0,'','{}',0,'',?)`, fmt.Sprint("nzb:live", i), fmt.Sprint("Live.", i), fmt.Sprint("live.", i), "ix", i, i, map[bool]int{true: 2, false: 0}[i%10 == 0]); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO vault_aliases(indexer_id,release_id,key) VALUES('ix',?,?)`, fmt.Sprint("live", i), fmt.Sprint("nzb:live", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		_, _ = putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: fmt.Sprint("r", i)}, NZB: []byte(sparseNZBNumbered(i))})
	}
	if _, err := db.ExecContext(ctx, "ANALYZE"); err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if pg {
		// Eligibility, not the planner's cost choice on a small table.
		if _, err := conn.ExecContext(ctx, "SET enable_seqscan=off"); err != nil {
			t.Fatal(err)
		}
		defer conn.ExecContext(context.Background(), "RESET enable_seqscan")
	}
	for name, q := range map[string]struct {
		sql  string
		args []any
	}{
		"payload bytes":   {rejectedBytesSQL, nil},
		"evict oldest":    {rejectedEvictSQL, []any{int64(1)}},
		"row count":       {rejectedRowsSQL, nil},
		"oldest rows":     {rejectedOldestSQL, []any{"", 2}},
		"delete aliases":  {`DELETE FROM vault_aliases WHERE key IN (` + rejectedOldestSQL + `)`, []any{"", 2}},
		"delete releases": {`DELETE FROM vault_releases WHERE key IN (` + rejectedOldestSQL + `)`, []any{"", 2}},
	} {
		explain := "EXPLAIN QUERY PLAN "
		if pg {
			explain = "EXPLAIN "
		}
		rows, err := conn.QueryContext(ctx, explain+q.sql, q.args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var plan []string
		for rows.Next() {
			cols, _ := rows.Columns()
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, fmt.Sprint(vals[len(vals)-1]))
		}
		rows.Close()
		text := strings.Join(plan, "\n")
		whole := false
		for _, line := range plan {
			for _, table := range []string{"vault_releases", "vault_aliases"} {
				if pg && strings.Contains(line, "Seq Scan on "+table) ||
					!pg && strings.Contains(line, "SCAN "+table) && !strings.Contains(line, "vault_rejected_order") {
					whole = true
				}
			}
		}
		t.Logf("%s:\n%s", name, text)
		if whole || !strings.Contains(text, "vault_rejected_order") {
			t.Errorf("%s reads a whole table:\n%s", name, text)
		}
	}
}

// Rejected writes are background work: they queue behind the database's
// background admission like other background writers, a foreground write
// still goes through meanwhile, and a cancelled keep stores nothing.
func TestRejectedWritesRespectBackgroundAdmission(t *testing.T) {
	ctx := t.Context()
	if os.Getenv(store.TestPostgresEnv) != "" {
		// PostgreSQL admits background writers at once: the keep is not held.
		lib, db := openRejectedTest(t)
		release, err := store.BackgroundWrite(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if _, err := putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: "r1"}, NZB: []byte(sparseNZB)}); !errors.As(err, new(*RejectedError)) {
			t.Fatalf("PostgreSQL keep: %v", err)
		}
		return
	}
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	libStore, err := Open(ctx, Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	lib := libStore.(*library)
	var held []func()
	for range 2 { // every background slot taken
		release, err := store.BackgroundWrite(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, release)
	}
	keepCtx, cancel := context.WithCancel(ctx)
	keepCtx, stats := store.WithQueryStats(keepCtx)
	done := make(chan error, 1)
	go func() {
		_, err := putKeepingRejected(keepCtx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: "r1"}, NZB: []byte(sparseNZB)})
		done <- err
	}()
	for stats.WaitTimes().BackgroundAdmission == 0 {
		select {
		case err := <-done:
			t.Fatalf("rejected write finished without background admission: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	// A foreground write is not held by the queued keep.
	if _, err := lib.Put(ctx, PutRequest{Release: core.Release{IndexerID: "ix", ID: "g1"}, NZB: []byte(goodNZB)}); err != nil {
		t.Fatalf("foreground put while a keep waits: %v", err)
	}
	cancel()
	if err := <-done; err == nil || errors.As(err, new(*RejectedError)) {
		t.Fatalf("cancelled keep: %v", err)
	}
	var rows int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM vault_releases WHERE dead IN (3,4)`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("cancelled keep stored %d rows (%v)", rows, err)
	}
	for _, release := range held {
		release()
	}
	if _, err := putKeepingRejected(ctx, lib, PutRequest{Release: core.Release{IndexerID: "ix", ID: "r1"}, NZB: []byte(sparseNZB)}); !errors.As(err, new(*RejectedError)) {
		t.Fatalf("keep after the slots freed: %v", err)
	}
}
