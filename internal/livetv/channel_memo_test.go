package livetv

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestVelaRowChannelHydration(t *testing.T) {
	s := testService(t, Options{})
	write := func(c Channel) {
		t.Helper()
		data, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.o.DB.ExecContext(t.Context(), `INSERT INTO livetv_channels(id,data) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, c.ID, string(data)); err != nil {
			t.Fatal(err)
		}
	}
	public := Channel{ID: "public", Name: "Public", Kind: "iptv", Enabled: true, StreamURL: "https://fixture.invalid/public"}
	private := Channel{ID: "private", Name: "Private", Kind: "iptv", Enabled: true, Private: true}
	hidden := Channel{ID: "hidden", Name: "Hidden in Vela", Kind: "iptv", Enabled: true, HiddenApps: []string{"vela"}}
	write(public)
	write(private)
	write(hidden)
	s.LineupWritten(t.Context())

	ctx := WithChannelMemo(core.WithLiveApp(t.Context(), "vela"))
	own := ownerUser()
	now := s.o.Now()
	onNow := func(ctx context.Context, u *core.User, ids []string, wantIDs []string, queries, rows int64) []Channel {
		t.Helper()
		ctx, stats := store.WithQueryStats(ctx)
		got, _, err := s.OnNowForIDs(ctx, u, now, now.Add(time.Second), ids)
		if err != nil {
			t.Fatal(err)
		}
		gotIDs := make([]string, 0, len(got))
		for _, channel := range got {
			gotIDs = append(gotIDs, channel.ID)
			if channel.StreamURL != "" {
				t.Fatalf("channel %q returned a stream URL", channel.ID)
			}
		}
		if !slices.Equal(gotIDs, wantIDs) {
			t.Fatalf("channel IDs = %v, want %v", gotIDs, wantIDs)
		}
		assertChannelHydrationWork(t, stats, queries, rows)
		return got
	}
	ids := []string{private.ID, public.ID, "missing", public.ID}
	onNow(ctx, own, ids, []string{private.ID, public.ID, public.ID}, 1, 2)
	onNow(ctx, own, ids, []string{private.ID, public.ID, public.ID}, 0, 0)

	artworkCtx, stats := store.WithQueryStats(ctx)
	artwork, err := s.PermittedChannels(artworkCtx, own, ids)
	if err != nil || len(artwork) != 2 || artwork[public.ID].Name != public.Name || artwork[public.ID].StreamURL != "" {
		t.Fatalf("artwork channels = %+v, error = %v", artwork, err)
	}
	assertChannelHydrationWork(t, stats, 0, 0)

	// A partially overlapping shelf reads only its unseen key, even when that
	// key is later rejected by publication policy.
	onNow(ctx, own, []string{public.ID, hidden.ID}, []string{public.ID}, 1, 1)
	onNow(core.WithLiveApp(ctx, "plex"), own, []string{hidden.ID}, []string{hidden.ID}, 1, 1)
	viewer := &core.User{ID: 2}
	onNow(ctx, viewer, ids, []string{public.ID, public.ID}, 1, 2)
	if err := savePolicy(t.Context(), s.o.DB, Policy{UserID: viewer.ID, Restricted: true, Channels: []string{private.ID}}); err != nil {
		t.Fatal(err)
	}
	onNow(ctx, viewer, ids, []string{private.ID}, 0, 0)
	onNow(ctx, own, ids, []string{private.ID, public.ID, public.ID}, 1, 2)

	// A write through the database must invalidate positive and negative
	// records in the same request. A separate request must read independently.
	public.Name = "Edited"
	write(public)
	write(Channel{ID: "missing", Name: "Added", Kind: "iptv", Enabled: true})
	if _, err := s.o.DB.ExecContext(t.Context(), `DELETE FROM livetv_channels WHERE id=?`, private.ID); err != nil {
		t.Fatal(err)
	}
	want := []string{public.ID, "missing", public.ID}
	if got := onNow(ctx, own, ids, want, 1, 2); got[0].Name != public.Name || got[1].Name != "Added" {
		t.Fatalf("channel data after lineup change = %q, %q", got[0].Name, got[1].Name)
	}
	onNow(WithChannelMemo(core.WithLiveApp(t.Context(), "vela")), own, ids, want, 1, 2)
}

func assertChannelHydrationWork(t *testing.T, stats *store.QueryStats, wantCalls, wantRows int64) {
	t.Helper()
	var calls, rows int64
	for _, statement := range stats.Statements() {
		if strings.Contains(statement.SQL, "livetv_channels") {
			calls += statement.Count
			rows += statement.Rows
		}
	}
	if calls != wantCalls || rows != wantRows {
		t.Fatalf("channel hydration = %d reads and %d rows, want %d reads and %d rows", calls, rows, wantCalls, wantRows)
	}
}

func TestSQLiteChannelHydrationUsesPrimaryKey(t *testing.T) {
	s := testService(t, Options{})
	if store.DialectOf(s.o.DB) != store.SQLite {
		t.Skip("SQLite query plan")
	}
	ctx := t.Context()
	if _, err := s.o.DB.ExecContext(ctx, `WITH RECURSIVE lineup(n) AS (
		VALUES (0) UNION ALL SELECT n+1 FROM lineup WHERE n<299
	) INSERT INTO livetv_channels(id,data)
	SELECT printf('channel-%03d',n), json_object('id',printf('channel-%03d',n)) FROM lineup`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.o.DB.ExecContext(ctx, `ANALYZE livetv_channels`); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, 300)
	args := make([]any, 0, 300)
	for i := range 300 {
		id := fmt.Sprintf("channel-%03d", i)
		ids = append(ids, id)
		args = append(args, id)
	}
	measured, stats := store.WithQueryStats(core.WithLiveApp(ctx, "vela"))
	got, err := s.readChannelsByIDs(measured, ids, make(map[string]Channel, len(ids)))
	if err != nil || len(got) != len(ids) || got[ids[0]].ID != ids[0] || got[ids[len(ids)-1]].ID != ids[len(ids)-1] {
		t.Fatalf("channel hydration returned %d of %d requested rows, error = %v", len(got), len(ids), err)
	}
	statements := stats.Statements()
	if len(statements) != 1 {
		t.Fatalf("expected one channel hydration statement, got %d", len(statements))
	}
	plan, err := s.o.DB.QueryContext(ctx, "EXPLAIN QUERY PLAN "+statements[0].SQL, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	var details []string
	var keySearch bool
	for plan.Next() {
		var id, parent, unused int
		var detail string
		if err := plan.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
		keySearch = keySearch || strings.Contains(detail, "SEARCH") && strings.Contains(detail, "sqlite_autoindex_livetv_channels_1 (id=?)")
	}
	if err := plan.Err(); err != nil {
		t.Fatal(err)
	}
	if !keySearch {
		t.Fatalf("channel hydration did not seek by primary key: %v", details)
	}
}
