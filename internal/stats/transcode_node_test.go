package stats

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestTranscodeNodeMigrationAndPersistence(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Migration v35 must add transcode_node_id cleanly.
	var existing string
	if err := db.QueryRowContext(ctx, `SELECT transcode_node_id FROM stats_plays LIMIT 1`).Scan(&existing); err != sql.ErrNoRows {
		t.Fatalf("expected transcode_node_id column with empty table, got err=%v", err)
	}

	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	nodeNames := map[string]string{
		"source-node": "Main Server",
		"gpu-box":     "GPU Box",
	}
	svc := New(db, Options{
		NodeID: "source-node",
		NodeName: func(nodeID string) string {
			return nodeNames[nodeID]
		},
		Now: func() time.Time { return now },
	})

	p := &core.PlaySession{
		ID:              "offload-1",
		UserID:          7,
		ClientID:        "tv-1",
		Key:             core.MovieKey(101),
		Username:        "Alex",
		TitleName:       "Arrival (2016)",
		Decision:        core.DecisionTranscode,
		TranscodeNodeID: "gpu-box",
		StartedAt:       now,
		BytesServed:     16 << 20,
		Experience:      &core.PlayExperience{Requested: true, Pictured: true, PicturedAt: now},
		Client:          core.ClientCaps{Platform: "tvOS", DeviceName: "Living Room", Protocol: core.Protocol("plex")},
	}
	if err := svc.Record(ctx, p, true, ""); err != nil {
		t.Fatal(err)
	}

	// Verify History() directly.
	hist, err := svc.History(ctx, now.Add(-time.Hour), now.Add(time.Hour), 7, 10)
	if err != nil || len(hist) != 1 {
		t.Fatalf("history = %+v, err = %v", hist, err)
	}
	if hist[0].TranscodeNodeID != "gpu-box" || hist[0].TranscodeNodeName != "GPU Box" {
		t.Fatalf("history transcode node = (%q, %q), want (gpu-box, GPU Box)", hist[0].TranscodeNodeID, hist[0].TranscodeNodeName)
	}

	// Verify GET /history HTTP endpoint.
	req := httptest.NewRequest("GET", "/history?days=7&user=7", nil)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("GET /history status = %d: %s", rec.Code, rec.Body.String())
	}
	var httpRows []Play
	if err := json.Unmarshal(rec.Body.Bytes(), &httpRows); err != nil {
		t.Fatal(err)
	}
	if len(httpRows) != 1 || httpRows[0].TranscodeNodeID != "gpu-box" || httpRows[0].TranscodeNodeName != "GPU Box" {
		t.Fatalf("HTTP /history rows = %+v", httpRows)
	}

	// Verify PlayByID and GET /plays/{id}.
	detail, err := svc.PlayByID(ctx, "offload-1")
	if err != nil || detail == nil {
		t.Fatalf("PlayByID = %+v, err = %v", detail, err)
	}
	if detail["transcodeNodeId"] != "gpu-box" || detail["transcodeNodeName"] != "GPU Box" {
		t.Fatalf("PlayByID transcode node = (%v, %v)", detail["transcodeNodeId"], detail["transcodeNodeName"])
	}

	// Verify ExperienceForViewer carries transcode node fields.
	viewerExp, err := svc.ExperienceForViewer(ctx, 7, 7)
	if err != nil || len(viewerExp.Plays) != 1 {
		t.Fatalf("ExperienceForViewer = %+v, err = %v", viewerExp, err)
	}
	if viewerExp.Plays[0].TranscodeNodeID != "gpu-box" || viewerExp.Plays[0].TranscodeNodeName != "GPU Box" {
		t.Fatalf("ExperiencePlay transcode node = (%q, %q)", viewerExp.Plays[0].TranscodeNodeID, viewerExp.Plays[0].TranscodeNodeName)
	}
}

func TestTranscodeNodeMidStreamRecoveryUpdate(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 14, 19, 0, 0, 0, time.UTC)
	nodeNames := map[string]string{
		"source-node": "Main Server",
		"gpu-box":     "GPU Box",
		"backup-gpu":  "Backup GPU",
	}
	svc := New(db, Options{
		NodeID: "source-node",
		NodeName: func(nodeID string) string {
			return nodeNames[nodeID]
		},
		Now: func() time.Time { return now },
	})

	p := &core.PlaySession{
		ID:              "recover-1",
		UserID:          7,
		ClientID:        "web-1",
		Key:             core.MovieKey(202),
		Username:        "Alex",
		TitleName:       "Dune (2021)",
		Decision:        core.DecisionTranscode,
		TranscodeNodeID: "gpu-box",
		StartedAt:       now,
		BytesServed:     12 << 20,
		Experience:      &core.PlayExperience{Requested: true, Pictured: true, PicturedAt: now},
		Client:          core.ClientCaps{Platform: "Web", DeviceName: "Chrome", Protocol: core.Protocol("vela")},
	}
	if err := svc.Record(ctx, p, false, ""); err != nil {
		t.Fatal(err)
	}

	// Mid-stream recovery moves the transcode to backup-gpu.
	now = now.Add(30 * time.Second)
	recovered := *p
	recovered.TranscodeNodeID = "backup-gpu"
	recovered.BytesServed = 24 << 20
	if err := svc.Record(ctx, &recovered, false, ""); err != nil {
		t.Fatal(err)
	}

	// Subsequent stop observation without TranscodeNodeID must preserve backup-gpu.
	now = now.Add(30 * time.Second)
	stopped := recovered
	stopped.TranscodeNodeID = ""
	stopped.BytesServed = 36 << 20
	if err := svc.Record(ctx, &stopped, true, ""); err != nil {
		t.Fatal(err)
	}

	hist, err := svc.History(ctx, now.Add(-time.Hour), now.Add(time.Hour), 7, 10)
	if err != nil || len(hist) != 1 {
		t.Fatalf("history = %+v, err = %v", hist, err)
	}
	if hist[0].TranscodeNodeID != "backup-gpu" || hist[0].TranscodeNodeName != "Backup GPU" {
		t.Fatalf("recovered transcode node = (%q, %q), want (backup-gpu, Backup GPU)", hist[0].TranscodeNodeID, hist[0].TranscodeNodeName)
	}

	detail, err := svc.PlayByID(ctx, "recover-1")
	if err != nil || detail == nil {
		t.Fatalf("PlayByID = %+v, err = %v", detail, err)
	}
	if detail["transcodeNodeId"] != "backup-gpu" || detail["transcodeNodeName"] != "Backup GPU" {
		t.Fatalf("PlayByID recovered transcode node = (%v, %v)", detail["transcodeNodeId"], detail["transcodeNodeName"])
	}
}

func TestTranscodeNodeLocalClusterAndDirectPlay(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	live := map[string]*core.PlaySession{}
	svc := New(db, Options{
		NodeID: "main-node",
		NodeName: func(nodeID string) string {
			if nodeID == "main-node" {
				return "Main Node"
			}
			return ""
		},
		Session: func(id string) (*core.PlaySession, bool) {
			ps, ok := live[id]
			return ps, ok
		},
		Now: func() time.Time { return now },
	})

	base := func(id string, key core.RatingKey, decision core.DecisionKind, audioCopy bool, tcNode string) *core.PlaySession {
		return &core.PlaySession{
			ID:                id,
			UserID:            9,
			ClientID:          "client-" + id,
			Key:               key,
			Username:          "Sam",
			TitleName:         "Movie " + id,
			Decision:          decision,
			DecisionAudioCopy: audioCopy,
			TranscodeNodeID:   tcNode,
			StartedAt:         now,
			BytesServed:       10 << 20,
			Experience:        &core.PlayExperience{Requested: true, Pictured: true, PicturedAt: now},
			Client:            core.ClientCaps{Platform: "iOS", DeviceName: "iPhone"},
		}
	}

	cases := []*core.PlaySession{
		base("local-video-tc", core.MovieKey(1), core.DecisionTranscode, true, ""),
		base("local-audio-tc", core.MovieKey(2), core.DecisionRemux, false, ""),
		base("remux-copy", core.MovieKey(3), core.DecisionRemux, true, ""),
		base("direct-play", core.MovieKey(4), core.DecisionDirectPlay, true, ""),
		base("unknown-node", core.MovieKey(5), core.DecisionTranscode, true, "node-42"),
	}
	for _, c := range cases {
		if err := svc.Record(ctx, c, true, ""); err != nil {
			t.Fatalf("record %s: %v", c.ID, err)
		}
	}

	hist, err := svc.History(ctx, now.Add(-time.Hour), now.Add(time.Hour), 9, 20)
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]Play, len(hist))
	for _, row := range hist {
		byID[row.ID] = row
	}

	want := map[string][2]string{
		"local-video-tc": {"main-node", "Main Node"},
		"local-audio-tc": {"main-node", "Main Node"},
		"remux-copy":     {"", ""},
		"direct-play":    {"", ""},
		"unknown-node":   {"node-42", "node-42"},
	}
	for id, exp := range want {
		row, ok := byID[id]
		if !ok {
			t.Fatalf("missing history row %q", id)
		}
		if row.TranscodeNodeID != exp[0] || row.TranscodeNodeName != exp[1] {
			t.Fatalf("%s: got (%q, %q), want (%q, %q)", id, row.TranscodeNodeID, row.TranscodeNodeName, exp[0], exp[1])
		}
	}

	// Verify livePlayDetail when a live session has not written a DB row yet.
	live["live-only"] = base("live-only", core.MovieKey(6), core.DecisionTranscode, true, "node-42")
	detail, err := svc.PlayByID(ctx, "live-only")
	if err != nil || detail == nil {
		t.Fatalf("live PlayByID = %+v, err = %v", detail, err)
	}
	if detail["transcodeNodeId"] != "node-42" || detail["transcodeNodeName"] != "node-42" {
		t.Fatalf("live PlayByID transcode node = (%v, %v)", detail["transcodeNodeId"], detail["transcodeNodeName"])
	}
}
