package notify

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPlaybackFailureDetailsAndRepeatWindow(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	s := New(db, Options{Now: func() time.Time { return now }})
	if err := s.Save(ctx, Channel{ID: "hook", Kind: "webhook", Enabled: true, Secrets: map[string]string{"endpoint": "https://fixture.example/hook"}, Events: []string{"playback.error"}}); err != nil {
		t.Fatal(err)
	}
	e, ok := MapEnvelopeToLegacyEvent(events.Envelope{
		Type:    events.EventPlaybackSessionFailed,
		Payload: json.RawMessage(`{"titleKey":"episode:101","titleName":"The Return","showTitle":"Home","mediaType":"episode","season":0,"episode":2,"viewer":{"id":12,"username":"s01","displayName":"Sam"},"client":{"name":"Apple TV","product":"Vela"},"reasonCode":"unreleased","reason":"not released until 12 Dec 2026","releaseDate":"2026-12-12"}`),
	})
	if !ok || e.Message != "Sam couldn't play Home S00E02 · The Return on Apple TV (Vela): not released until 12 Dec 2026" || len(e.Fields) != 4 {
		t.Fatalf("mapped notification: %+v", e)
	}
	checkQueued := func(want int) {
		t.Helper()
		var got int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM notify_queue").Scan(&got); err != nil || got != want {
			t.Fatalf("queued %d, want %d, error %v", got, want, err)
		}
	}
	for range 2 {
		if err := s.Emit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	checkQueued(1)
	var raw string
	if err := db.QueryRowContext(ctx, "SELECT event FROM notify_queue").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"viewer":"Sam"`, `"device":"Apple TV"`, `"season":0`, `"episode":2`, `"reasonCode":"unreleased"`, `"releaseDate":"2026-12-12"`} {
		if !strings.Contains(raw, field) {
			t.Errorf("missing %s in %s", field, raw)
		}
	}
	now = now.Add(playbackRepeatWindow)
	if err := s.Emit(ctx, e); err != nil {
		t.Fatal(err)
	}
	checkQueued(2)
}
