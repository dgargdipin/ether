package stats

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPlexDecisionTimelineLogsUseDeliveryAccounting(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := New(db, Options{})
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	sink := NewSessionLogSink()
	svc.AttachLogSink(sink)
	var out bytes.Buffer
	logger := slog.New(sink.Wrap(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})))

	var logs core.PlexDecisionLogs
	decision, decisionStats := store.WithQueryStats(core.WithPlexDecision(ctx, false))
	decision = core.WithPlexDecisionLogs(decision, &logs)
	logger.DebugContext(decision, "candidate checked", "session", "encoder")
	logger.WarnContext(decision, "candidate skipped", "session", "encoder")
	head := core.WithPlexDecision(ctx, true)
	logger.WarnContext(head, "HEAD probe warning", "session", "encoder")
	if !strings.Contains(out.String(), "candidate skipped") || !strings.Contains(out.String(), "HEAD probe warning") {
		t.Fatal("negotiation diagnostics did not reach the server log")
	}

	countRows := func() (total, bound int) {
		t.Helper()
		if err := svc.FlushTimeline(ctx); err != nil {
			t.Fatal(err)
		}
		err := db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(CASE WHEN play_id = 'source' THEN 1 END)
			FROM stats_play_timeline`).Scan(&total, &bound)
		if err != nil {
			t.Fatal(err)
		}
		return total, bound
	}
	if rows, _ := countRows(); rows != 0 {
		t.Fatalf("negotiation wrote %d timeline rows", rows)
	}

	delivery, deliveryStats := store.WithQueryStats(ctx)
	logs.Publish(delivery, "source")
	logs.Publish(delivery, "source")
	if rows, bound := countRows(); rows != 2 || bound != 2 {
		t.Fatalf("delivery stored %d rows, %d for the bound source, want 2 and 2", rows, bound)
	}
	if decisionStats.Writes() != 0 || deliveryStats.Writes() != 2 {
		t.Fatalf("decision wrote %d and delivery wrote %d, want 0 and 2", decisionStats.Writes(), deliveryStats.Writes())
	}
}

func TestPlaybackFailurePublisherOwnsTimelineRekey(t *testing.T) {
	for _, protocol := range []core.Protocol{"emby", "jellyfin"} {
		t.Run(string(protocol), func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			now := time.Date(2026, 12, 20, 20, 0, 0, 0, time.UTC)
			svc := New(db, Options{Now: func() time.Time { return now }})
			t.Cleanup(func() { _ = svc.Close(context.Background()) })
			sink := NewSessionLogSink()
			svc.AttachLogSink(sink)

			started := now.Add(-time.Second)
			caps := core.ClientCaps{Protocol: protocol, ClientID: "player"}
			play := &core.PlaySession{
				ID: "failed-source", UserID: 7, Key: core.MovieKey(42), ClientID: caps.ClientID, Client: caps,
				StartedAt: started,
				Experience: &core.PlayExperience{
					Requested: true, RequestedAt: started, StartTime: -1, StartFailure: core.ErrNotAvailable.Error(),
				},
			}
			if err := svc.Record(ctx, play, true, core.ErrNotAvailable.Error()); err != nil {
				t.Fatal(err)
			}

			bus := events.NewBus(events.BusOptions{Now: func() time.Time { return now }})
			defer bus.Close()
			sub := bus.Subscribe(events.SubscriptionOptions{Patterns: []string{events.EventPlaybackSessionFailed}})
			origin := "http " + string(protocol)
			requestCtx, cancelRequest := context.WithCancel(perftrace.WithOrigin(ctx, origin))
			defer cancelRequest()
			requestCtx, requestStats := store.WithQueryStats(requestCtx)
			bus.PublishPlaybackAttemptFailure(requestCtx, "plan", &core.User{ID: play.UserID}, play.Key, nil, caps,
				core.ErrNotAvailable, core.ErrNotAvailable.Error(), started)
			cancelRequest()
			var ev events.Envelope
			select {
			case ev = <-sub.C():
			default:
				t.Fatal("playback attempt failure was not delivered")
			}
			if got := perftrace.Origin(ev.CarryPlaybackQueryStats(ctx)); got != origin {
				t.Fatalf("published origin = %q, want %q", got, origin)
			}

			// The refusal has a queued entry of its own when Activity learns
			// that the failure belongs to the already recorded session.
			alias := refusalRowPrefix + cmp.Or(ev.Meta.PlaybackAttemptID, ev.ID)
			logCtx, logStats := store.WithQueryStats(ctx)
			logger := slog.New(sink.Wrap(slog.NewTextHandler(io.Discard, nil)))
			logger.InfoContext(logCtx, "Source failed", "session", alias)

			observerCtx, observerStats := store.WithQueryStats(ctx)
			svc.ObservePlaybackFailure(observerCtx, ev)
			if err := svc.FlushTimeline(ctx); err != nil {
				t.Fatal(err)
			}

			count := func(stats *store.QueryStats, prefix string) int64 {
				var n int64
				for _, stmt := range stats.Statements() {
					if strings.HasPrefix(stmt.SQL, prefix) && strings.Contains(stmt.SQL, "stats_play_timeline") {
						n += stmt.Count
					}
				}
				return n
			}
			if reads, inserts := count(requestStats, "SELECT at_ms"), count(requestStats, "INSERT"); reads != 1 || inserts != 1 {
				t.Errorf("publisher rekey reads = %d, inserts = %d, want 1 each", reads, inserts)
			}
			if inserts := count(logStats, "INSERT"); inserts != 1 {
				t.Errorf("original log inserts = %d, want 1", inserts)
			}
			if reads := count(observerStats, "SELECT at_ms"); reads != 0 {
				t.Errorf("observer rekey reads = %d, want 0", reads)
			}
			var playID string
			if err := db.QueryRowContext(ctx, `SELECT play_id FROM stats_play_timeline WHERE message=?`, "Source failed").Scan(&playID); err != nil || playID != play.ID {
				t.Fatalf("rekeyed timeline play = %q, err = %v, want %q", playID, err, play.ID)
			}
		})
	}
}

func TestTimelineKeepsCallerAccountingThroughCoalescing(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 11, 18, 1, 0, 0, 0, time.UTC)
	svc := New(db, Options{Now: func() time.Time { return now }})
	defer svc.Close(ctx)

	sink := NewSessionLogSink()
	svc.AttachLogSink(sink)
	logger := slog.New(sink.Wrap(slog.NewTextHandler(io.Discard, nil)))
	first := core.PlaySession{ID: "first", UserID: 9, ClientID: "shield", Key: 3003, StartedAt: now.Add(-2 * time.Second), BytesServed: 2 << 20}
	if err := svc.Record(ctx, &first, true, ""); err != nil {
		t.Fatal(err)
	}
	second := first
	second.ID, second.StartedAt = "second", now

	eventCtx, cancelEvent := context.WithCancel(ctx)
	eventCtx, eventStats := store.WithQueryStats(eventCtx)
	cancelEvent()
	svc.ObserveTimeline(playback.TimelineEvent{
		Context: eventCtx, SessionID: second.ID, Kind: "quality", Message: "Switched quality",
	})
	debugCtx, cancelDebug := context.WithCancel(ctx)
	debugCtx, debugStats := store.WithQueryStats(debugCtx)
	logger.With("session", second.ID).DebugContext(debugCtx, "Opened replacement source")
	cancelDebug()

	// A failing destination promotes the replacement's buffered debug record
	// during aliasing. Its insert still belongs to the original logger.
	warnCtx, warnStats := store.WithQueryStats(ctx)
	logger.WarnContext(warnCtx, "Source stalled", "session", first.ID)
	aliasCtx, cancelAlias := context.WithCancel(ctx)
	aliasCtx, aliasStats := store.WithQueryStats(aliasCtx)
	err = svc.Record(aliasCtx, &second, true, "")
	cancelAlias()
	if err != nil {
		t.Fatal(err)
	}

	flushCtx, flushStats := store.WithQueryStats(ctx)
	if err := svc.FlushTimeline(flushCtx); err != nil {
		t.Fatal(err)
	}
	count := func(stats *store.QueryStats, prefix string) int64 {
		var n int64
		for _, stmt := range stats.Statements() {
			if strings.HasPrefix(stmt.SQL, prefix) && strings.Contains(stmt.SQL, "stats_play_timeline") {
				n += stmt.Count
			}
		}
		return n
	}
	for _, caller := range []struct {
		name  string
		stats *store.QueryStats
	}{
		{"event", eventStats}, {"buffered debug", debugStats}, {"warning", warnStats}, {"alias", aliasStats},
	} {
		if n := count(caller.stats, "INSERT INTO"); n != 1 {
			t.Errorf("%s: timeline inserts = %d, want 1", caller.name, n)
		}
	}
	if n := count(eventStats, "SELECT CAST(COALESCE(MAX(seq)"); n != 1 {
		t.Errorf("event: timeline sequence reads = %d, want 1", n)
	}
	if reads, deletes := count(aliasStats, "SELECT at_ms"), count(aliasStats, "DELETE FROM"); reads != 1 || deletes != 1 {
		t.Errorf("alias: timeline rekey reads = %d, deletes = %d, want 1 each", reads, deletes)
	}
	if n := flushStats.Queries(); n != 0 {
		t.Errorf("flush: queries = %d, want 0", n)
	}
	var canonical, orphaned int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM stats_play_timeline WHERE play_id=?`, first.ID).Scan(&canonical); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM stats_play_timeline WHERE play_id=?`, second.ID).Scan(&orphaned); err != nil {
		t.Fatal(err)
	}
	if canonical != 3 || orphaned != 0 {
		t.Fatalf("timeline rows after coalescing = %d canonical, %d orphaned, want 3 and 0", canonical, orphaned)
	}
}

func TestTimelineAliasBeforeFirstWrite(t *testing.T) {
	for _, scenario := range []string{"pending source", "destination sequence conflict", "committed source", "destination rejects write"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			if store.DialectOf(db) != store.SQLite {
				t.Skip("direct persistence at alias time uses SQLite transaction isolation")
			}
			svc := &Service{db: db}
			seedTimelineRekeyRows(t, db, "into", 1, 2, 1000)
			destination := readTimelineRekeyRows(t, db, "into")
			if scenario == "committed source" {
				seedTimelineRekeyRows(t, db, "from", 1, 1, 2000)
			}
			source := readTimelineRekeyRows(t, db, "from")
			if scenario == "destination rejects write" {
				if _, err := db.ExecContext(ctx, `CREATE TRIGGER reject_timeline_destination BEFORE INSERT ON stats_play_timeline
					WHEN NEW.play_id='into' AND NEW.message='entry 3' BEGIN SELECT RAISE(ABORT, 'rejected'); END`); err != nil {
					t.Fatal(err)
				}
			}

			request, cancel := context.WithCancel(perftrace.WithOrigin(ctx, "http plex"))
			request, requestStats := store.WithQueryStats(request)
			alias := timelineCmd{aliasFrom: "from", aliasInto: "into", aliasAttribution: captureTimelineAttribution(request)}
			var batch []TimelineWrite
			for i := int64(1); i <= 5; i++ {
				entry := TimelineEntry{
					Seq: int64(len(source) + 1), AtMS: 3000 - i,
					Type: "event", Kind: "decision", Level: "info", Message: fmt.Sprintf("entry %d", i), Detail: "details",
				}
				source = append(source, entry)
				batch = append(batch, TimelineWrite{
					PlayID: "from", At: time.UnixMilli(entry.AtMS), Type: entry.Type, Kind: entry.Kind,
					Level: entry.Level, Message: entry.Message, Detail: entry.Detail, attribution: captureTimelineAttribution(request),
				})
			}
			cancel()
			flushCtx, flushStats := store.WithQueryStats(ctx)
			seqByPlay := map[string]int64{"into": 2}
			wantWrites := int64(5)
			if scenario == "destination sequence conflict" {
				seqByPlay["into"] = 1 // A peer already wrote sequence 2.
				wantWrites++
			}
			moved, err := svc.flushTimelineBatch(flushCtx, batch, seqByPlay, func(id string) string { return id }, alias)
			if err != nil {
				t.Fatal(err)
			}
			if moved != (scenario == "pending source" || scenario == "destination sequence conflict") {
				t.Fatalf("moved directly = %t in %s", moved, scenario)
			}
			if flushStats.Queries() != 0 || flushStats.WriteTransactions() != 0 {
				t.Errorf("timeline SQL was charged to the flush caller")
			}
			if moved {
				if requestStats.Writes() != wantWrites || requestStats.WriteTransactions() != 1 {
					t.Fatalf("request writes = %d in %d transactions, want %d in 1", requestStats.Writes(), requestStats.WriteTransactions(), wantWrites)
				}
			} else {
				if got := readTimelineRekeyRows(t, db, "from"); !slices.Equal(got, source) {
					t.Fatalf("source before rekey = %+v, want %+v", got, source)
				}
				err := svc.rekeyTimelineRows(timelineStatementContext(ctx, alias.aliasAttribution), "from", "into", seqByPlay)
				if scenario == "destination rejects write" {
					if err == nil {
						t.Fatal("rekey should fail while destination rejects a row")
					}
					if got := readTimelineRekeyRows(t, db, "from"); !slices.Equal(got, source) {
						t.Fatalf("source after rejected rekey = %+v, want %+v", got, source)
					}
					if got := readTimelineRekeyRows(t, db, "into"); !slices.Equal(got, destination) {
						t.Fatalf("destination after rejected rekey = %+v, want %+v", got, destination)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			for i := range source {
				source[i].Seq = int64(len(destination) + i + 1)
			}
			if want, got := append(destination, source...), readTimelineRekeyRows(t, db, "into"); !slices.Equal(got, want) {
				t.Fatalf("destination = %+v, want %+v", got, want)
			}
			if got := readTimelineRekeyRows(t, db, "from"); len(got) != 0 {
				t.Fatalf("source still has %d rows", len(got))
			}
		})
	}
}

func TestTimelineRekeyBatchesWithAliasAttribution(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := New(db, Options{})
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	seedTimelineRekeyRows(t, db, "from", 2, 10, 2000)
	seedTimelineRekeyRows(t, db, "into", 1, 2, 1000)
	svc.ObserveTimeline(playback.TimelineEvent{Context: ctx, SessionID: "into", Message: "Destination ready"})
	if err := svc.FlushTimeline(ctx); err != nil {
		t.Fatal(err)
	}
	want := readTimelineRekeyRows(t, db, "into")
	moved := readTimelineRekeyRows(t, db, "from")
	if len(moved) != 9 || len(want) != 3 {
		t.Fatalf("seeded rows = %d source, %d destination, want 9 and 3", len(moved), len(want))
	}
	for i := range moved {
		moved[i].Seq = int64(4 + i)
	}
	want = append(want, moved...)

	var work lifecycle.Activity
	aliasCtx, cancel := context.WithCancel(perftrace.WithBackgroundWork(perftrace.WithOrigin(ctx, "http plex"), &work))
	aliasCtx, aliasStats := store.WithQueryStats(aliasCtx)
	aliasStats.TrackOpenStatements()
	cancel()
	svc.aliasTimelineSession(aliasCtx, "from", "into")
	if idle := work.Idle(); idle != nil {
		select {
		case <-idle:
		case <-time.After(5 * time.Second):
			t.Fatal("timeline rekey did not settle")
		}
	}
	for _, stmt := range aliasStats.Statements() {
		if stmt.Open != 0 {
			t.Fatalf("settled rekey has an open statement: %s", stmt.SQL)
		}
	}
	if aliasStats.Writes() != 2 {
		t.Fatalf("settled rekey writes = %d, want 2", aliasStats.Writes())
	}
	flushCtx, flushStats := store.WithQueryStats(ctx)
	if err := svc.FlushTimeline(flushCtx); err != nil {
		t.Fatal(err)
	}
	var inserts int64
	for _, stmt := range aliasStats.Statements() {
		if strings.HasPrefix(stmt.SQL, "INSERT INTO stats_play_timeline") {
			inserts += stmt.Count
		}
		if strings.HasPrefix(stmt.SQL, "SELECT CAST(COALESCE(MAX(seq)") {
			t.Errorf("warm destination read its sequence from the database: %s", stmt.SQL)
		}
	}
	if inserts != 1 || aliasStats.Writes() != 2 || aliasStats.WriteTransactions() != 1 || flushStats.Queries() != 0 {
		t.Fatalf("alias inserts=%d writes=%d transactions=%d flush queries=%d, want 1, 2, 1, 0",
			inserts, aliasStats.Writes(), aliasStats.WriteTransactions(), flushStats.Queries())
	}
	if got := readTimelineRekeyRows(t, db, "into"); !slices.Equal(got, want) {
		t.Fatalf("destination rows = %+v, want %+v", got, want)
	}
	if got := readTimelineRekeyRows(t, db, "from"); len(got) != 0 {
		t.Fatalf("source still has %d rows", len(got))
	}
}

func TestTimelineSettlementReleasesDroppedAndRejectedCommands(t *testing.T) {
	var aliasWork, writeWork, rejectedWork lifecycle.Activity
	svc := &Service{
		opts:       Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
		timelineCh: make(chan timelineCmd, 1),
	}
	svc.aliasTimelineSession(perftrace.WithBackgroundWork(t.Context(), &aliasWork), "from", "into")
	if aliasWork.Idle() == nil {
		t.Fatal("queued alias did not register with its request")
	}
	writeCtx := perftrace.WithBackgroundWork(t.Context(), &writeWork)
	svc.enqueueTimelineWrite(TimelineWrite{PlayID: "into", Message: "Source ready", At: time.Now(), attribution: captureTimelineAttribution(writeCtx)})
	if aliasWork.Idle() != nil || writeWork.Idle() == nil {
		t.Fatal("queue replacement did not transfer pending work to the surviving request")
	}
	svc.timelineClosed = true
	svc.aliasTimelineSession(perftrace.WithBackgroundWork(t.Context(), &rejectedWork), "old", "new")
	if rejectedWork.Idle() != nil {
		t.Fatal("rejected alias left its request waiting")
	}
	(<-svc.timelineCh).settle()
	if writeWork.Idle() != nil {
		t.Fatal("completed timeline write left its request waiting")
	}
}

func TestTimelineRekeyReplaysSequenceConflictsInOrder(t *testing.T) {
	db := store.OpenTest(t)
	svc := &Service{db: db}
	seedTimelineRekeyRows(t, db, "from", 1, 3, 2000)
	for _, seq := range []int64{1, 3, 5} {
		seedTimelineRekeyRows(t, db, "into", seq, seq, 1000)
	}
	destination := readTimelineRekeyRows(t, db, "into")
	moved := readTimelineRekeyRows(t, db, "from")
	// A cached head of 1 allows the first insert at 2. The collision at 3
	// makes the next insert advance past 5, even though 4 was free.
	seqByPlay := map[string]int64{"from": 3, "into": 1}
	if err := svc.rekeyTimelineRows(t.Context(), "from", "into", seqByPlay); err != nil {
		t.Fatal(err)
	}
	moved[0].Seq, moved[1].Seq, moved[2].Seq = 2, 6, 7
	want := []TimelineEntry{destination[0], moved[0], destination[1], destination[2], moved[1], moved[2]}
	if got := readTimelineRekeyRows(t, db, "into"); !slices.Equal(got, want) {
		t.Fatalf("destination rows = %+v, want %+v", got, want)
	}
	if _, cached := seqByPlay["from"]; cached || seqByPlay["into"] != 7 {
		t.Fatalf("sequence cache after rekey = %v", seqByPlay)
	}
	if got := readTimelineRekeyRows(t, db, "from"); len(got) != 0 {
		t.Fatalf("source still has %d rows", len(got))
	}
}

func TestTimelineRekeyRollsBackChunksAndKeepsRetentionOnRetry(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	svc := &Service{db: db}
	const movedCount = timelineBatchMax + 1
	seedTimelineRekeyRows(t, db, "from", 1, movedCount, 2000)
	seedTimelineRekeyRows(t, db, "into", 1, TimelineCap, 1000)
	moved := readTimelineRekeyRows(t, db, "from")
	destination := readTimelineRekeyRows(t, db, "into")

	// A test-only constraint rejects the last moved row in the second chunk.
	seedTimelineRekeyRows(t, db, "blocker", TimelineCap+movedCount, TimelineCap+movedCount, 2000+TimelineCap)
	if _, err := db.ExecContext(ctx, `CREATE UNIQUE INDEX timeline_rekey_test_reject ON stats_play_timeline(seq,at_ms)`); err != nil {
		t.Fatal(err)
	}
	seqByPlay := map[string]int64{"from": movedCount, "into": TimelineCap}
	if err := svc.rekeyTimelineRows(ctx, "from", "into", seqByPlay); err == nil {
		t.Fatal("rekey succeeded despite the second chunk's constraint failure")
	}
	if got := readTimelineRekeyRows(t, db, "from"); !slices.Equal(got, moved) {
		t.Fatalf("source changed after rollback, got %d rows, want %d unchanged", len(got), len(moved))
	}
	if got := readTimelineRekeyRows(t, db, "into"); !slices.Equal(got, destination) {
		t.Fatalf("destination changed after rollback, got %d rows, want %d unchanged", len(got), len(destination))
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM stats_play_timeline WHERE play_id='blocker'`); err != nil {
		t.Fatal(err)
	}
	if err := svc.rekeyTimelineRows(ctx, "from", "into", seqByPlay); err != nil {
		t.Fatal(err)
	}
	for i := range moved {
		moved[i].Seq += TimelineCap
	}
	want := append(slices.Clone(destination[:timelineKeepHead]), destination[timelineKeepHead+movedCount:]...)
	want = append(want, moved...)
	if got := readTimelineRekeyRows(t, db, "into"); !slices.Equal(got, want) {
		t.Fatalf("retention after retry differs, got %d rows, want %d with the original head and newest tail", len(got), len(want))
	}
	if got := readTimelineRekeyRows(t, db, "from"); len(got) != 0 {
		t.Fatalf("source still has %d rows", len(got))
	}
	if got := seqByPlay["into"]; got != TimelineCap+movedCount {
		t.Fatalf("destination sequence after retry = %d, want %d", got, TimelineCap+movedCount)
	}
}

func seedTimelineRekeyRows(t *testing.T, db *sql.DB, play string, first, last, baseMS int64) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `
		WITH RECURSIVE entries(seq) AS (
			SELECT CAST(? AS BIGINT)
			UNION ALL SELECT seq+1 FROM entries WHERE seq<?
		)
		INSERT INTO stats_play_timeline(play_id,seq,at_ms,entry_type,kind,level,message,detail)
		SELECT CAST(? AS TEXT),seq,CAST(? AS BIGINT)-seq,'log','decision','warn','entry ' || CAST(seq AS TEXT),'details' FROM entries`,
		first, last, play, baseMS,
	)
	if err != nil {
		t.Fatal(err)
	}
}

func readTimelineRekeyRows(t *testing.T, db *sql.DB, play string) []TimelineEntry {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `
		SELECT seq,at_ms,entry_type,kind,level,message,detail FROM stats_play_timeline WHERE play_id=? ORDER BY seq`, play)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var entries []TimelineEntry
	for rows.Next() {
		var row TimelineEntry
		if err := rows.Scan(&row.Seq, &row.AtMS, &row.Type, &row.Kind, &row.Level, &row.Message, &row.Detail); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestPlayTimelineCaptureCapRetentionAndEmptyState(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 11, 18, 1, 0, 0, 0, time.UTC)
	svc := New(db, Options{Now: func() time.Time { return now }})
	defer svc.Close(ctx)

	sink := NewSessionLogSink()
	sink.SetResolver(func(id string) string {
		if id == "enc-public-1" {
			return "sess-fail-1"
		}
		return id
	})
	svc.AttachLogSink(sink)

	var out bytes.Buffer
	level := new(slog.LevelVar)
	level.Set(slog.LevelDebug)
	base := slog.NewTextHandler(&out, &slog.HandlerOptions{Level: level})
	logger := slog.New(logredact.Handler(sink.Wrap(base)))

	// 1. Healthy session: Info+ captured, Debug suppressed, unrelated logs ignored.
	healthy := &core.PlaySession{
		ID:          "sess-ok",
		UserID:      7,
		ClientID:    "apple-tv",
		Key:         1001,
		Username:    "Sam",
		TitleName:   "Arrival (2016)",
		Client:      core.ClientCaps{ClientID: "apple-tv", DeviceName: "Living Room TV", Platform: "tvOS"},
		Decision:    core.DecisionDirectPlay,
		StartedAt:   now,
		BytesServed: 8 << 20,
	}
	if err := svc.Record(ctx, healthy, false, ""); err != nil {
		t.Fatal(err)
	}
	svc.ObserveTimeline(playback.TimelineEvent{
		SessionID: "sess-ok",
		At:        now,
		Kind:      "started",
		Level:     "info",
		Message:   "Playback requested",
		Detail:    "Living Room TV · tvOS",
	})
	logger.Debug("routine chunk read", "session", "sess-ok", "offset", 0)
	logger.Info("playback delivery decision", "session", "sess-ok", "decision", "directplay")
	logger.Info("unrelated background task", "job", "cleanup")
	now = now.Add(5 * time.Second)
	if err := svc.Record(ctx, healthy, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.FlushTimeline(ctx); err != nil {
		t.Fatal(err)
	}

	tl, err := svc.PlayTimeline(ctx, "sess-ok")
	if err != nil {
		t.Fatal(err)
	}
	if tl.Failed || tl.Error != "" || len(tl.Entries) != 2 {
		t.Fatalf("healthy timeline = %+v, want 2 entries (event + info log, no debug)", tl)
	}
	if tl.Entries[0].Type != "event" || tl.Entries[1].Type != "log" || !strings.Contains(tl.Entries[1].Detail, "decision=directplay") {
		t.Fatalf("unexpected healthy entries: %+v", tl.Entries)
	}

	// 2. Failing session with encoder ID mapping, secret redaction, and buffered Debug promotion.
	now = now.Add(10 * time.Minute)
	failStart := now
	svc.ObserveTimeline(playback.TimelineEvent{
		SessionID: "sess-fail-1",
		At:        failStart,
		Kind:      "started",
		Level:     "info",
		Message:   "Playback requested",
	})
	sessLog := logger.With("session", "sess-fail-1")
	now = now.Add(200 * time.Millisecond)
	sessLog.Debug("probing candidate header", "release", "rel-a", "apikey", "topsecret-key")
	now = now.Add(400 * time.Millisecond)
	// Encoder log attributed to public encoder ID resolves to sess-fail-1 and triggers failing Debug capture.
	logger.Warn("source read failed", "session", "enc-public-1", "url", "https://news.example/get?X-Plex-Token=secret-plex-tok")
	now = now.Add(300 * time.Millisecond)
	sessLog.Debug("retrying backup provider", "provider", "spare")
	failedPlay := &core.PlaySession{
		ID:          "sess-fail-1",
		UserID:      7,
		ClientID:    "apple-tv",
		Key:         2002,
		Username:    "Sam",
		TitleName:   "Blade Runner 2049 (2017)",
		Client:      core.ClientCaps{ClientID: "apple-tv", DeviceName: "Living Room TV", Platform: "tvOS"},
		StartedAt:   failStart,
		BytesServed: 0,
		Experience: &core.PlayExperience{
			Requested:    true,
			RequestedAt:  failStart,
			StartTime:    -1,
			StartFailure: "every release failed (2 tried): open Blade.Runner.2049: missing article",
		},
	}
	if err := svc.Record(ctx, failedPlay, true, "every release failed (2 tried): open Blade.Runner.2049: missing article (apikey=rawsecret)"); err != nil {
		t.Fatal(err)
	}
	if err := svc.FlushTimeline(ctx); err != nil {
		t.Fatal(err)
	}

	// Zero-byte failed plays must resolve via PlayByID AND HTTP /plays/{id}/timeline.
	detail, err := svc.PlayByID(ctx, "sess-fail-1")
	if err != nil {
		t.Fatalf("PlayByID zero-byte failed play: %v", err)
	}
	gotFailed, _ := detail["failed"].(bool)
	gotErr, _ := detail["error"].(string)
	if !gotFailed || strings.Contains(gotErr, "rawsecret") || !strings.Contains(gotErr, "every release failed (2 tried)") {
		t.Fatalf("PlayByID detail = %+v", detail)
	}

	mux := svc.ActivityHandler()
	req := httptest.NewRequest(http.MethodGet, "/plays/sess-fail-1/timeline", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /plays/sess-fail-1/timeline = %d %s", rec.Code, rec.Body.String())
	}
	var failTL PlayTimeline
	if err := json.Unmarshal(rec.Body.Bytes(), &failTL); err != nil {
		t.Fatal(err)
	}
	if !failTL.Failed || !strings.Contains(failTL.Error, "every release failed (2 tried)") || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("failed timeline payload leaked secret or missed error: %s", rec.Body.String())
	}
	var sawBufferedDebug, sawAfterDebug, sawWarn bool
	for _, e := range failTL.Entries {
		if e.Level == "debug" && strings.Contains(e.Message, "probing candidate header") {
			sawBufferedDebug = true
		}
		if e.Level == "debug" && strings.Contains(e.Message, "retrying backup provider") {
			sawAfterDebug = true
		}
		if e.Level == "warn" && strings.Contains(e.Message, "source read failed") {
			sawWarn = true
		}
	}
	if !sawBufferedDebug || !sawWarn || !sawAfterDebug {
		t.Fatalf("expected buffered debug, warn, and post-failure debug entries; got %+v", failTL.Entries)
	}

	// 3. Coalesced viewing sessions re-key timeline rows onto the canonical stats_plays row.
	now = now.Add(10 * time.Minute)
	part1 := &core.PlaySession{ID: "coalesce-1", UserID: 9, ClientID: "shield", Key: 3003, Username: "Alex", TitleName: "Heat (1995)", StartedAt: now, BytesServed: 2 << 20}
	svc.ObserveTimeline(playback.TimelineEvent{SessionID: "coalesce-1", At: now, Kind: "started", Level: "info", Message: "Initial open"})
	if err := svc.Record(ctx, part1, true, ""); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	part2 := &core.PlaySession{ID: "coalesce-2", UserID: 9, ClientID: "shield", Key: 3003, Username: "Alex", TitleName: "Heat (1995)", StartedAt: now, BytesServed: 4 << 20}
	svc.ObserveTimeline(playback.TimelineEvent{SessionID: "coalesce-2", At: now, Kind: "quality", Level: "info", Message: "Reopened after quality change"})
	if err := svc.Record(ctx, part2, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.FlushTimeline(ctx); err != nil {
		t.Fatal(err)
	}
	coalescedTL, err := svc.PlayTimeline(ctx, "coalesce-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(coalescedTL.Entries) != 2 || coalescedTL.Entries[1].Message != "Reopened after quality change" {
		t.Fatalf("coalesced timeline = %+v", coalescedTL.Entries)
	}

	// 4. Cap at TimelineCap (300): keep opening 60 + newest 240.
	now = now.Add(10 * time.Minute)
	cappedPlay := &core.PlaySession{ID: "sess-cap", UserID: 7, ClientID: "web", Key: 4004, Username: "Sam", TitleName: "Dune (2021)", StartedAt: now, BytesServed: 8 << 20}
	if err := svc.Record(ctx, cappedPlay, true, ""); err != nil {
		t.Fatal(err)
	}
	for i := range 360 {
		svc.ObserveTimeline(playback.TimelineEvent{
			SessionID: "sess-cap",
			At:        now.Add(time.Duration(i) * 100 * time.Millisecond),
			Kind:      "candidate",
			Level:     "info",
			Message:   fmt.Sprintf("step-%03d", i),
		})
	}
	if err := svc.FlushTimeline(ctx); err != nil {
		t.Fatal(err)
	}
	capTL, err := svc.PlayTimeline(ctx, "sess-cap")
	if err != nil {
		t.Fatal(err)
	}
	if !capTL.Capped || len(capTL.Entries) != TimelineCap {
		t.Fatalf("capped timeline len=%d capped=%v, want %d and true", len(capTL.Entries), capTL.Capped, TimelineCap)
	}
	if capTL.Entries[0].Message != "step-000" || capTL.Entries[timelineKeepHead-1].Message != fmt.Sprintf("step-%03d", timelineKeepHead-1) {
		t.Fatalf("head not preserved: first=%q 60th=%q", capTL.Entries[0].Message, capTL.Entries[timelineKeepHead-1].Message)
	}
	if capTL.Entries[len(capTL.Entries)-1].Message != "step-359" {
		t.Fatalf("tail not preserved: last=%q", capTL.Entries[len(capTL.Entries)-1].Message)
	}

	// 5. Pre-existing play without timeline rows returns empty entries (200 OK), unknown play returns 404.
	if _, err := db.ExecContext(ctx, `INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended,bytes,duration_ms,failovers,error,node_id,measured,played) VALUES('legacy-play',7,5005,'Sam','Alien (1979)','tvOS','Apple TV','directplay',1700000000,1700001000,1700001000,10485760,1000000,0,'','solo',0,1)`); err != nil {
		t.Fatal(err)
	}
	legacyRec := httptest.NewRecorder()
	mux.ServeHTTP(legacyRec, httptest.NewRequest(http.MethodGet, "/plays/legacy-play/timeline", nil))
	if legacyRec.Code != http.StatusOK {
		t.Fatalf("legacy play timeline status = %d", legacyRec.Code)
	}
	var legacyTL PlayTimeline
	if err := json.Unmarshal(legacyRec.Body.Bytes(), &legacyTL); err != nil {
		t.Fatal(err)
	}
	if len(legacyTL.Entries) != 0 || legacyTL.Failed {
		t.Fatalf("legacy play timeline = %+v, want empty entries", legacyTL)
	}
	missingRec := httptest.NewRecorder()
	mux.ServeHTTP(missingRec, httptest.NewRequest(http.MethodGet, "/plays/does-not-exist/timeline", nil))
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("missing play timeline status = %d, want 404", missingRec.Code)
	}

	// 6. Retention: Prune keeps timelines whose stats_plays row exists (even months later) and drops old orphans.
	svc.ObserveTimeline(playback.TimelineEvent{SessionID: "orphan-session", At: now, Kind: "started", Level: "info", Message: "Unclaimed prepare"})
	if err := svc.FlushTimeline(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(180 * 24 * time.Hour)
	if _, err := svc.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	afterPrune, err := svc.PlayTimeline(ctx, "sess-cap")
	if err != nil || len(afterPrune.Entries) != TimelineCap {
		t.Fatalf("Prune dropped retained play timeline: len=%d err=%v", len(afterPrune.Entries), err)
	}
	var orphanCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM stats_play_timeline WHERE play_id='orphan-session'`).Scan(&orphanCount); err != nil {
		t.Fatal(err)
	}
	if orphanCount != 0 {
		t.Fatalf("orphan timeline rows remaining after Prune = %d, want 0", orphanCount)
	}
}

func TestPlayTimelineHandlesConcurrentPeerSeqAdvance(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	svc := New(db, Options{Now: func() time.Time { return now }, Logger: logger})
	defer svc.Close(ctx)

	play := &core.PlaySession{
		ID:          "sess-cluster-1",
		UserID:      7,
		ClientID:    "web",
		Key:         1001,
		Username:    "Sam",
		TitleName:   "Dune (2021)",
		Client:      core.ClientCaps{ClientID: "web", DeviceName: "Browser", Platform: "Web"},
		Decision:    core.DecisionTranscode,
		StartedAt:   now,
		BytesServed: 8 << 20,
	}
	if err := svc.Record(ctx, play, false, ""); err != nil {
		t.Fatal(err)
	}
	svc.ObserveTimeline(playback.TimelineEvent{
		SessionID: play.ID,
		At:        now,
		Kind:      "started",
		Level:     "info",
		Message:   "Playback requested",
	})
	if err := svc.FlushTimeline(ctx); err != nil {
		t.Fatal(err)
	}

	// Simulate a peer cluster node inserting rows for the same play_id in the
	// shared database while this node holds a cached seqByPlay[play.ID] == 1.
	for _, seq := range []int64{2, 3} {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO stats_play_timeline(play_id,seq,at_ms,entry_type,kind,level,message,detail) VALUES(?,?,?,?,?,?,?,?)`,
			play.ID, seq, now.Add(time.Duration(seq)*time.Second).UnixMilli(), "log", "", "info", fmt.Sprintf("peer-entry-%d", seq), "",
		); err != nil {
			t.Fatal(err)
		}
	}

	svc.ObserveTimeline(playback.TimelineEvent{
		SessionID: play.ID,
		At:        now.Add(4 * time.Second),
		Kind:      "fallback",
		Level:     "info",
		Message:   "Switched to local transcode",
	})
	svc.ObserveTimeline(playback.TimelineEvent{
		SessionID: play.ID,
		At:        now.Add(5 * time.Second),
		Kind:      "playing",
		Level:     "info",
		Message:   "Local playback active",
	})
	if err := svc.FlushTimeline(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "playback timeline batch unfinished") {
		t.Fatalf("unexpected timeline batch warning after peer seq advance: %s", logs.String())
	}

	tl, err := svc.PlayTimeline(ctx, play.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tl == nil || len(tl.Entries) != 5 {
		t.Fatalf("timeline entries = %+v, want 5 entries", tl)
	}
	if tl.Entries[3].Seq != 4 || tl.Entries[3].Message != "Switched to local transcode" || tl.Entries[4].Seq != 5 || tl.Entries[4].Message != "Local playback active" {
		t.Fatalf("local entries after peer advance = %+v", tl.Entries[3:])
	}
}
