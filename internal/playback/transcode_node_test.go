package playback

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestManagerSetTranscodeNodeSnapshotsAndEmitsUpdate(t *testing.T) {
	now := time.Date(2026, 12, 14, 18, 30, 0, 0, time.UTC)
	s := &session{
		id:          "play-1",
		startedAt:   now,
		lastActive:  now,
		openedAt:    now,
		lastMediaAt: now,
		viewerState: "playing",
		decision:    core.DecisionTranscode,
	}
	s.mediaBytes.Store(8 << 20)

	m := &Manager{
		now:      func() time.Time { return now },
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		sessions: map[string]*session{"play-1": s},
	}

	var events []Event
	unsub := m.Subscribe(func(ev Event) {
		events = append(events, ev)
	})
	defer unsub()

	m.SetTranscodeNode("play-1", "gpu-box")
	// Setting the same value again must not emit a redundant event.
	m.SetTranscodeNode("play-1", "gpu-box")

	snap, ok := m.Session("play-1")
	if !ok || snap == nil {
		t.Fatal("Session(play-1) not found")
	}
	if snap.TranscodeNodeID != "gpu-box" {
		t.Fatalf("Session().TranscodeNodeID = %q, want gpu-box", snap.TranscodeNodeID)
	}

	all := m.Sessions()
	if len(all) != 1 || all[0].TranscodeNodeID != "gpu-box" {
		t.Fatalf("Sessions() = %+v, want TranscodeNodeID=gpu-box", all)
	}

	if len(events) != 1 || events[0].Kind != "update" || events[0].Session == nil || events[0].Session.TranscodeNodeID != "gpu-box" {
		t.Fatalf("events after initial set = %+v", events)
	}

	// Mid-stream recovery moves the transcode to another node.
	m.SetTranscodeNode("play-1", "backup-gpu")
	snap, _ = m.Session("play-1")
	if snap.TranscodeNodeID != "backup-gpu" {
		t.Fatalf("Session().TranscodeNodeID after recovery = %q, want backup-gpu", snap.TranscodeNodeID)
	}
	if len(events) != 2 || events[1].Kind != "update" || events[1].Session.TranscodeNodeID != "backup-gpu" {
		t.Fatalf("events after recovery = %+v", events)
	}

	// Unknown session or nil manager must be a safe no-op.
	m.SetTranscodeNode("missing", "gpu-box")
	(*Manager)(nil).SetTranscodeNode("play-1", "gpu-box")
}
