package stats

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestExperienceWindowMetricsAndCause(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	svc := New(db, Options{Now: func() time.Time { return now }})
	if _, err := db.Exec(`INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended,watched_ms) VALUES('old',7,1,'Sam','Old','iOS','Phone','directplay',?,?,?,600000)`, now.Add(-48*time.Hour).Unix(), now.Add(-47*time.Hour).Unix(), now.Add(-47*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	uhd := core.MediaInfo{BitrateKbps: 40000, Streams: []core.StreamInfo{{Type: "video", Height: 2160, ColorTransfer: "smpte2084"}}}
	hd := core.MediaInfo{BitrateKbps: 12000, Streams: []core.StreamInfo{{Type: "video", Height: 1080}}}
	plays := []struct {
		p       core.PlaySession
		watched int64
	}{
		{core.PlaySession{ID: "s1", UserID: 7, Username: "Sam", Decision: core.DecisionDirectPlay, Info: uhd, Client: core.ClientCaps{Remote: true, DeviceName: "Phone"},
			BytesServed: 18e9, Experience: &core.PlayExperience{Requested: true, Pictured: true, StartTime: 8 * time.Second, BufferEvents: 2, Buffering: 30 * time.Second}}, 3600000},
		{core.PlaySession{ID: "s2", UserID: 7, Username: "Sam", Decision: core.DecisionDirectPlay, Info: uhd, Client: core.ClientCaps{Remote: true, DeviceName: "Phone"}, Failovers: 1, DownFailovers: 1,
			BytesServed: 18e9, Experience: &core.PlayExperience{Requested: true, Pictured: true, StartTime: 12 * time.Second, BufferEvents: 1}}, 3600000},
		{core.PlaySession{ID: "s3", UserID: 7, Username: "Sam", Info: uhd, Client: core.ClientCaps{Remote: true, DeviceName: "Phone"},
			BytesServed: 2 << 20, Experience: &core.PlayExperience{Requested: true, StartTime: -1}}, 0},
		{core.PlaySession{ID: "a1", UserID: 8, Username: "Ana", Decision: core.DecisionTranscode, Info: hd, Client: core.ClientCaps{DeviceName: "Living Room"},
			DecisionReason: "transcode; audio codec dts not supported; video -> h264 1080p 8000 kbps", Encoder: &core.EncoderStatus{Decision: core.Decision{BitrateKbps: 8000}},
			BytesServed: 18e8, Experience: &core.PlayExperience{Requested: true, Pictured: true, StartTime: 2 * time.Second}}, 1800000},
		{core.PlaySession{ID: "a2", UserID: 8, Username: "Ana", Decision: core.DecisionTranscode, Info: hd, Client: core.ClientCaps{DeviceName: "Living Room"},
			DecisionReason: "transcode; audio codec dts not supported; video -> h264 1080p 8000 kbps", Encoder: &core.EncoderStatus{Decision: core.Decision{BitrateKbps: 8000}},
			BytesServed: 18e8, Experience: &core.PlayExperience{Requested: true, Pictured: true, StartTime: 1 * time.Second}}, 1800000},
		// A source prepared for a detail page that no client read: no row.
		{core.PlaySession{ID: "prep", UserID: 8, Username: "Ana", Info: hd}, 0},
	}
	for i, x := range plays {
		x.p.StartedAt = now.Add(-time.Duration(len(plays)-i) * time.Hour)
		x.p.TitleName, x.p.Key = x.p.ID, core.RatingKey(100+i)
		if e := x.p.Experience; e != nil {
			e.RequestedAt = x.p.StartedAt
			if e.Pictured {
				e.PicturedAt = x.p.StartedAt.Add(e.StartTime)
			}
		}
		if err := svc.Record(ctx, &x.p, true, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE stats_plays SET watched_ms=? WHERE id=?`, x.watched, x.p.ID); err != nil {
			t.Fatal(err)
		}
	}
	// Two sessions of one viewing (a reopen after a seek) are one row: the
	// start runs from the first request to the first picture, buffering
	// and down-switches add up. History calls it a failed start because
	// the picture appeared, but the viewing never advanced.
	t0 := now.Add(-30 * time.Minute)
	first := core.PlaySession{ID: "v1", UserID: 9, Username: "Lee", Key: 500, ClientID: "tv", StartedAt: t0, BytesServed: 2 << 20, DownFailovers: 1,
		Experience: &core.PlayExperience{Requested: true, RequestedAt: t0, StartFailure: "stalled", BufferEvents: 0}}
	if err := svc.Record(ctx, &first, true, ""); err != nil {
		t.Fatal(err)
	}
	second := core.PlaySession{ID: "v2", UserID: 9, Username: "Lee", Key: 500, ClientID: "tv", StartedAt: t0.Add(time.Minute), BytesServed: 3 << 20, DownFailovers: 1,
		Experience: &core.PlayExperience{Requested: true, RequestedAt: t0.Add(time.Minute), Pictured: true, PicturedAt: t0.Add(time.Minute + 4*time.Second), BufferEvents: 2, Buffering: 9 * time.Second}}
	for _, ended := range []bool{false, true} {
		second.Experience.BufferEvents++
		if err := svc.Record(ctx, &second, ended, ""); err != nil {
			t.Fatal(err)
		}
	}
	if v, err := svc.PlayByID(ctx, "v1"); err != nil || v == nil || v["startMs"] != 64000.0 || v["bufferEvents"] != 4.0 || v["bufferMs"] != 9000.0 || v["failed"] != true || v["bytes"] != float64(5<<20) {
		t.Fatalf("one viewing, two sessions: %v %v", v, err)
	}
	if v, _ := svc.PlayByID(ctx, "v2"); v != nil {
		t.Fatal("second session wrote its own row")
	}
	if _, err := db.Exec(`DELETE FROM stats_plays WHERE id='v1'`); err != nil {
		t.Fatal(err)
	}

	o, err := svc.Experience(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if o.MeasuredSince != now.Unix() || o.Household.Plays != 6 || o.Household.MeasuredPlays != 5 || o.Household.FailedStarts != 1 || o.Household.Decisions.Transcode != 2 || o.Household.Decisions.DirectPlay != 3 {
		t.Fatalf("household %+v", o.Household)
	}
	if len(o.Viewers) != 2 || o.Viewers[0].UserID != 7 {
		t.Fatalf("worst viewer first: %+v", o.Viewers)
	}
	sam := o.Viewers[0].Metrics
	if *sam.StartMedianMS != 8000 || *sam.StartP90MS != 12000 || *sam.BufferEventsPerHour != 1.5 || sam.BufferMS != 30000 || *sam.UHDPct != 100 || *sam.HDRPct != 100 || sam.DownSwitches != 1 {
		t.Fatalf("sam %+v", sam)
	}
	ana := o.Viewers[1].Metrics
	if top := ana.TopTranscodeReason; top == nil || top.Kind != "audio_codec" || top.Detail != "dts" || top.Count != 2 || *ana.DeliveredKbps != 8000 || *ana.SourceKbps != 12000 || ana.TopDevice == nil || ana.TopDevice.Name != "Living Room" || ana.TopDevice.Plays != 2 || ana.WatchedMS != 3600000 {
		t.Fatalf("ana %+v", ana)
	}

	v, err := svc.ExperienceForViewer(ctx, 7, 7)
	if err != nil {
		t.Fatal(err)
	}
	if v.Cause.Kind != "away_bitrate" || len(v.Trend) != 7 || len(v.Plays) != 4 || v.Plays[3].ID != "old" || v.Plays[3].Measured || v.Plays[3].StartMS != nil || !v.Plays[0].Failed {
		t.Fatalf("sam detail %+v", v)
	}
	if a, _ := svc.ExperienceForViewer(ctx, 8, 7); a.Cause.Kind != "transcode_device" || a.Cause.Device != "Living Room" || a.Cause.ReasonDetail != "dts" {
		t.Fatalf("ana cause %+v", a.Cause)
	}

	for path, want := range map[string]string{"/?days=30": "household", "/viewers/7?days=30": "cause"} {
		w := httptest.NewRecorder()
		svc.ExperienceHandler().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		var body map[string]any
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || body[want] == nil {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/plays/s1", nil))
	var play map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &play) != nil || play["startMs"] != 8000.0 || play["origin"] == nil || play["bytes"] == nil {
		t.Fatalf("play detail: %d %s", w.Code, w.Body)
	}
}

func TestPlayByIDResolvesLiveAndCoalescedSessions(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	live := map[string]*core.PlaySession{}
	svc := New(db, Options{
		Now:     func() time.Time { return now },
		Session: func(id string) (*core.PlaySession, bool) { p, ok := writerCopy(live[id]); return p, ok },
	})
	t0 := now.Add(-5 * time.Minute)
	part1 := core.PlaySession{
		ID: "part-1", UserID: 7, Username: "Sam", Key: 900, TitleName: "Harbor Lights", ClientID: "appletv",
		StartedAt: t0, Decision: core.DecisionDirectPlay, BytesServed: 10 << 20, Origin: "Usenet",
		Info:       core.MediaInfo{BitrateKbps: 18000, Duration: 60 * time.Minute},
		Experience: &core.PlayExperience{Requested: true, RequestedAt: t0, Pictured: true, PicturedAt: t0.Add(2 * time.Second), StartTime: 2 * time.Second, BufferEvents: 1, Buffering: 3 * time.Second},
	}
	if err := svc.Record(ctx, &part1, true, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE stats_plays SET watched_ms=180000 WHERE id='part-1'`); err != nil {
		t.Fatal(err)
	}
	// A reopened session after a track change gets a new ID while continuing part-1's row.
	part2 := core.PlaySession{
		ID: "part-2", UserID: 7, Username: "Sam", Key: 900, TitleName: "Harbor Lights", ClientID: "appletv",
		StartedAt: t0.Add(3 * time.Minute), Decision: core.DecisionTranscode,
		DecisionReason: "transcode; audio codec dts not supported; video -> h264 1080p",
		BytesServed:    6 << 20, Origin: "Real-Debrid",
		Client:     core.ClientCaps{DeviceName: "Living Room", Platform: "tvOS", ClientIP: "192.168.1.50"},
		Resolution: &core.Resolution{Release: core.Release{Name: "Harbor.Lights.2025.1080p.WEB-DL"}},
		Info:       core.MediaInfo{BitrateKbps: 18000, Duration: 60 * time.Minute},
		Experience: &core.PlayExperience{Requested: true, RequestedAt: t0.Add(3 * time.Minute), Pictured: true, PicturedAt: t0.Add(3*time.Minute + time.Second), StartTime: time.Second, BufferEvents: 2, Buffering: 4 * time.Second},
	}
	live["part-2"] = &part2
	if err := svc.Record(ctx, &part2, false, ""); err != nil {
		t.Fatal(err)
	}
	// Additional bytes and a buffer stall occur before the next 30s sample.
	part2.BytesServed = 12 << 20
	part2.Experience.BufferEvents = 3

	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/plays/part-2", nil))
	var got map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
		t.Fatalf("coalesced live session: %d %s", w.Code, w.Body)
	}
	if got["id"] != "part-2" || got["watchedMs"] != 180000.0 || got["bytes"] != float64(22<<20) || got["bufferEvents"] != 4.0 || got["reasonKind"] != "audio_codec" || got["reasonDetail"] != "dts" || got["release"] != "Harbor.Lights.2025.1080p.WEB-DL" || got["ip"] != "192.168.1.50" || got["networkReason"] != "Home network (source 192.168.1.50)" {
		t.Fatalf("unexpected coalesced detail: %v", got)
	}

	// A brand-new live session that has not yet written a stats_plays row still loads.
	fresh := core.PlaySession{
		ID: "fresh-1", UserID: 12, Username: "Alex", Key: 901, TitleName: "Live News", ClientID: "phone",
		StartedAt: now.Add(-5 * time.Second), Decision: core.DecisionRemux, DecisionReason: "Live channel playout",
		Client: core.ClientCaps{DeviceName: "iPhone", Remote: true, ClientIP: "203.0.113.9"}, Origin: "IPTV",
		Experience: &core.PlayExperience{Requested: true, Pictured: true, StartTime: 1500 * time.Millisecond},
	}
	live["fresh-1"] = &fresh
	w2 := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w2, httptest.NewRequest("GET", "/plays/fresh-1", nil))
	var gotFresh map[string]any
	if w2.Code != 200 || json.Unmarshal(w2.Body.Bytes(), &gotFresh) != nil {
		t.Fatalf("fresh live session: %d %s", w2.Code, w2.Body)
	}
	if gotFresh["id"] != "fresh-1" || gotFresh["username"] != "Alex" || gotFresh["startMs"] != 1500.0 || gotFresh["bufferEvents"] != 0.0 || gotFresh["remote"] != true || gotFresh["ip"] != "203.0.113.9" || gotFresh["networkReason"] != "Remote network (source 203.0.113.9)" {
		t.Fatalf("unexpected fresh detail: %v", gotFresh)
	}
}

func writerCopy(p *core.PlaySession) (*core.PlaySession, bool) {
	if p == nil {
		return nil, false
	}
	cp := *p
	return &cp, true
}

func TestClassifyTranscodeReason(t *testing.T) {
	for reason, want := range map[string][2]string{
		core.StartupRecoveryReason: {"startup_recovery", ""},
		core.StartupRecoveryReason + ". transcode; direct play not allowed by client": {"startup_recovery", ""},
		"transcode; audio codec truehd not supported; video -> h264 1080p":            {"audio_codec", "truehd"},
		"remux to HLS (mpegts); container avi not supported; video h264 copied":       {"container", "avi"},
		"transcode; 2160p exceeds 1080p limit; video -> h264 1080p 8000 kbps":         {"resolution", "1080"},
		"transcode; bitrate 40000 kbps exceeds 8000 kbps limit; video -> h264":        {"bitrate", ""},
		"transcode; pgs subtitles must be burned in; video -> h264 1080p 8000 kbps":   {"subtitles", "pgs"},
		"transcode; client lacks HDR (HDR10 source); video -> h264":                   {"hdr", ""},
		"transcode; video -> h264 1080p 8000 kbps":                                    {"other", ""},
	} {
		if k, d := classifyReason(reason); k != want[0] || d != want[1] {
			t.Errorf("%q: %s %s", reason, k, d)
		}
	}
}

func TestExperienceKeepsDeliveryAndIndexerSeparate(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	svc := New(db, Options{})
	p := &core.PlaySession{ID: "source", Origin: "AllDebrid", SourceIndexer: "Example Indexer", BytesServed: 2 << 20}
	if err := svc.Record(ctx, p, true, ""); err != nil {
		t.Fatal(err)
	}
	got, err := svc.PlayByID(ctx, p.ID)
	if err != nil || got["origin"] != "AllDebrid" || got["sourceIndexer"] != "Example Indexer" {
		t.Fatalf("play = %v, %v", got, err)
	}
}
