package stats

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPlaySourceKind(t *testing.T) {
	for name, tc := range map[string]struct {
		p    *core.PlaySession
		want *string
	}{
		"nil":                   {nil, nil},
		"no release":            {&core.PlaySession{Origin: "Local file"}, nil},
		"usenet nzb":            {&core.PlaySession{Resolution: &core.Resolution{Release: core.Release{NZBURL: "https://indexer.example/get/1"}}}, new(core.PlaybackSourceUsenet)},
		"usenet guid":           {&core.PlaySession{Resolution: &core.Resolution{Release: core.Release{GUID: "nzb:inst:abc"}}}, new(core.PlaybackSourceUsenet)},
		"torznab":               {&core.PlaySession{Resolution: &core.Resolution{Release: core.Release{Protocol: core.ProtocolTorrent}}}, new(core.PlaybackSourceTorrent)},
		"stremio btih":          {&core.PlaySession{Resolution: &core.Resolution{Release: core.Release{Protocol: core.ProtocolHTTP, GUID: "btih:0123456789abcdef0123456789abcdef01234567"}}}, new(core.PlaybackSourceTorrent)},
		"add-on http":           {&core.PlaySession{Resolution: &core.Resolution{Release: core.Release{Protocol: core.ProtocolHTTP}}}, new("")},
		"direct origin label":   {&core.PlaySession{Resolution: &core.Resolution{Release: core.Release{Protocol: "direct", Indexer: "Usenet"}}}, new("")},
		"no transport":          {&core.PlaySession{Resolution: &core.Resolution{Release: core.Release{Name: "Show.S01E01"}}}, new("")},
		"unknown snapshot kind": {&core.PlaySession{PlaybackSource: &core.PlaybackSourceDisplay{SourceKind: new("debrid")}}, nil},
		"resolution wins": {&core.PlaySession{
			PlaybackSource: &core.PlaybackSourceDisplay{SourceKind: new(core.PlaybackSourceTorrent)},
			Resolution:     &core.Resolution{Release: core.Release{Protocol: core.ProtocolHTTP}},
		}, new("")},
	} {
		t.Run(name, func(t *testing.T) {
			got := playSourceKind(tc.p)
			if (got == nil) != (tc.want == nil) {
				t.Fatalf("source kind observed = %t, want %t", got != nil, tc.want != nil)
			}
			if got != nil && *got != *tc.want {
				t.Errorf("source kind = %q, want %q", *got, *tc.want)
			}
		})
	}
}

func TestHistorySourceKindFromPlaybackEventsAndLegacyRows(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(store.WithMigrationCeiling(ctx, map[string]int{"stats": 45}))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	start := now.Add(-time.Minute)
	_, err = db.ExecContext(ctx, `INSERT INTO stats_plays
		(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended,bytes,origin)
		VALUES ('legacy',7,900,'Sam','Legacy title','web','Browser','directplay',?,?,?,1024,'Usenet')`,
		start.Unix(), now.Unix(), now.Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	svc := New(db, Options{Now: func() time.Time { return now }})

	// These observations arrive without a sampler tick or a Resolution.
	for i, tc := range []struct {
		id, event, kind string
	}{
		{"nzb", "start", core.PlaybackSourceUsenet},
		{"tor", "stop", core.PlaybackSourceTorrent},
		{"failed", "error", core.PlaybackSourceUsenet},
		{"live", "stop", ""},
	} {
		p := &core.PlaySession{
			ID: tc.id, UserID: 7, Username: "Sam", Key: core.RatingKey(901 + i),
			TitleName: tc.id, StartedAt: start, Decision: core.DecisionDirectPlay, BytesServed: 10 << 20,
			PlaybackSource: &core.PlaybackSourceDisplay{SourceKind: new(tc.kind)},
		}
		if tc.id == "live" {
			p.Key = 0
			p.LiveChannel = &core.LiveChannel{ID: "news", Name: "News"}
			p.PlaybackSource.SourceKind = new(core.PlaybackSourceTorrent)
		}
		event := playback.Event{Kind: tc.event, At: now, Session: p}
		if tc.event == "error" {
			event.Error = "Connection lost"
		}
		svc.ObservePlayback(event)
	}
	rows, err := svc.History(ctx, now.Add(-time.Hour), now.Add(time.Hour), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"nzb": core.PlaybackSourceUsenet, "tor": core.PlaybackSourceTorrent,
		"failed": core.PlaybackSourceUsenet, "live": "", "legacy": "",
	}
	if len(rows) != len(want) {
		t.Fatalf("history returned %d rows, want %d: %+v", len(rows), len(want), rows)
	}
	for _, row := range rows {
		kind, ok := want[row.ID]
		if !ok || row.SourceKind != kind {
			t.Errorf("%s: source kind %q, want %q (known row %v)", row.ID, row.SourceKind, kind, ok)
		}
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		if _, present := fields["sourceKind"]; present != (kind != "") {
			t.Errorf("%s: sourceKind field presence = %t, want %t", row.ID, present, kind != "")
		}
	}
}

func TestHistorySourceKindFollowsPlaybackFailover(t *testing.T) {
	for _, tc := range []struct {
		name    string
		initial string
		next    *core.Release
		want    string
	}{
		{"usenet to torrent", core.PlaybackSourceUsenet, new(core.Release{Protocol: core.ProtocolTorrent}), core.PlaybackSourceTorrent},
		{"usenet to local", core.PlaybackSourceUsenet, new(core.Release{Protocol: "local"}), ""},
		{"torrent to http", core.PlaybackSourceTorrent, new(core.Release{Protocol: core.ProtocolHTTP}), ""},
		{"missing source", core.PlaybackSourceTorrent, nil, core.PlaybackSourceTorrent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			start := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
			now := start.Add(time.Second)
			opts := Options{Now: func() time.Time { return now }}
			const id = "source-failover"
			play := core.PlaySession{
				ID: id, UserID: 7, Username: "Sam", Key: 901, TitleName: "Harbor Lights",
				StartedAt: start, Decision: core.DecisionDirectPlay, BytesServed: 10 << 20,
			}

			seed := New(db, opts)
			initial := play
			initial.PlaybackSource = &core.PlaybackSourceDisplay{SourceKind: new(tc.initial)}
			seed.ObservePlayback(playback.Event{Kind: "start", At: now, Session: &initial})
			if err := seed.Close(ctx); err != nil {
				t.Fatal(err)
			}
			assertStored := func(want string) {
				t.Helper()
				var got string
				err := db.QueryRowContext(ctx, `SELECT source_kind FROM stats_plays WHERE id=?`, id).Scan(&got)
				if err != nil || got != want {
					t.Fatalf("stored source kind = %q, err = %v, want %q", got, err, want)
				}
			}
			assertStored(tc.initial)

			// Keep the stored row but start with no in-memory source observation.
			// A legacy snapshot must inherit from the stored row in this case.
			opts.AsyncObservations = true
			svc := New(db, opts)
			t.Cleanup(func() {
				closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := svc.Close(closeCtx); err != nil {
					t.Error(err)
				}
			})
			func() {
				// Hold this play's write so History has to merge the pending
				// observation against the older database row on either backend.
				svc.vmu.Lock()
				turn := svc.enqueuePlayWrite(id)
				svc.vmu.Unlock()
				defer svc.finishPlayWrite(id, turn)

				failover := play
				failover.PlaybackSource = &core.PlaybackSourceDisplay{ReleaseID: "legacy-release"}
				if tc.next != nil {
					failover.Resolution = &core.Resolution{Release: *tc.next}
					failover.PlaybackSource = frontend.PlayingSourceDisplay(&failover)
					failover.Resolution = nil
				}
				now = now.Add(time.Second)
				svc.ObservePlayback(playback.Event{Kind: "failover", At: now, Session: &failover})
				now = now.Add(time.Second)
				svc.ObservePlayback(playback.Event{Kind: "stop", At: now, Session: &play})
				assertStored(tc.initial)

				rows, err := svc.History(ctx, start.Add(-time.Minute), now.Add(time.Minute), 0, 10)
				if err != nil || len(rows) != 1 || rows[0].Ended != now.Unix() || rows[0].SourceKind != tc.want {
					t.Fatalf("pending History = %+v, err = %v, want a stopped play with source kind %q", rows, err, tc.want)
				}
			}()
			if err := svc.playObservations.Close(ctx); err != nil {
				t.Fatal(err)
			}
			assertStored(tc.want)
		})
	}
}

func TestHistoryReportsUsenetOrTorrentSource(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	svc := New(db, Options{Now: func() time.Time { return now }})
	play := func(id string, key core.RatingKey, start time.Time, release core.Release, origin string) {
		t.Helper()
		p := core.PlaySession{
			ID: id, UserID: 7, Username: "Sam", Key: key, TitleName: "Harbor Lights",
			StartedAt: start, Decision: core.DecisionDirectPlay, BytesServed: 10 << 20, Origin: origin,
			Resolution: &core.Resolution{Release: release},
			Info:       core.MediaInfo{Duration: 60 * time.Minute},
			Experience: &core.PlayExperience{Requested: true, RequestedAt: start, Pictured: true, PicturedAt: start.Add(time.Second), StartTime: time.Second},
		}
		if err := svc.Record(ctx, &p, true, ""); err != nil {
			t.Fatal(err)
		}
	}
	play("nzb", 901, now.Add(-3*time.Hour), core.Release{ID: "r1", Name: "Harbor.Lights.1080p", NZBURL: "https://indexer.example/get/1"}, "Usenet")
	// TorBox serves the torrent, so origin names the service, not the protocol.
	play("tor", 902, now.Add(-2*time.Hour), core.Release{ID: "r2", Name: "Harbor.Lights.2160p", Protocol: core.ProtocolTorrent, InfoHash: "0123456789abcdef0123456789abcdef01234567"}, "TorBox")
	play("local", 903, now.Add(-time.Hour), core.Release{ID: "r3", Name: "Harbor.Lights.mkv"}, "Local file")

	rows, err := svc.History(ctx, now.Add(-24*time.Hour), now, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range rows {
		got[r.ID] = r.SourceKind
	}
	want := map[string]string{"nzb": core.PlaybackSourceUsenet, "tor": core.PlaybackSourceTorrent, "local": ""}
	for id, kind := range want {
		if k, ok := got[id]; !ok || k != kind {
			t.Errorf("%s: source kind %q (present %v), want %q; rows %v", id, k, ok, kind, got)
		}
	}

	// A later record without a release keeps the stored kind.
	p := core.PlaySession{ID: "tor", UserID: 7, Username: "Sam", Key: 902, TitleName: "Harbor Lights", StartedAt: now.Add(-2 * time.Hour), Decision: core.DecisionDirectPlay}
	if err := svc.Record(ctx, &p, true, ""); err != nil {
		t.Fatal(err)
	}
	var kind string
	if err := db.QueryRow(`SELECT source_kind FROM stats_plays WHERE id='tor'`).Scan(&kind); err != nil || kind != core.PlaybackSourceTorrent {
		t.Fatalf("source kind after a record without a release: %q %v", kind, err)
	}
}
