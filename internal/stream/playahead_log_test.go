package stream

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type playEvent struct {
	Msg, Reason                      string
	Source, OldReader, Reader        uint64
	Offset, Position, LeadBytes      int64
	From, ConsumedBytes, MinBytes    int64
	ShareBytes, RoomBytes, HeldBytes int64
}

func playEvents(t *testing.T, buf *bytes.Buffer) []playEvent {
	t.Helper()
	var events []playEvent
	for _, line := range strings.Split(buf.String(), "\n") {
		if !strings.Contains(line, "playback read-ahead") {
			continue
		}
		if strings.Contains(line, "release") || strings.Contains(line, ".mkv") || !strings.Contains(line, `"level":"DEBUG"`) {
			t.Fatalf("unexpected log fields: %s", line)
		}
		var event playEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if event.Source == 0 {
			t.Fatalf("missing source number: %s", line)
		}
		events = append(events, event)
	}
	buf.Reset()
	return events
}

func TestPlayAheadDebugFill(t *testing.T) {
	for _, mode := range []string{"batch", "rolling"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var buf bytes.Buffer
				f := newFakeFetcher()
				cache := &roomCache{}
				e := playEngine(t, f, cache)
				e.log = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
				s := goalSource(t, f, e, "private.mkv")
				synctest.Wait()
				c := goalCursor(t, s)
				c.consumed = 0
				fill := s.playAheadBatch
				if mode == "rolling" {
					fill = s.playAheadRun
				}
				run := func(position int64) []playEvent {
					t.Helper()
					s.playLead.Store(&readAheadLead{position, 4 << 20})
					if _, err := fill(); err != nil {
						t.Fatal(err)
					}
					return playEvents(t, &buf)
				}
				// A lead within ordinary depth isolates reader and start events.
				events := run(c.next)
				if len(events) != 2 || events[0].Msg != "playback read-ahead reader changed" || events[0].OldReader != 0 ||
					events[0].Reader == 0 || events[0].Offset != c.next ||
					events[1].Msg != "playback read-ahead fill started" || events[1].Reader != events[0].Reader ||
					events[1].Position != c.next || events[1].LeadBytes != 4<<20 || events[1].From <= c.next {
					t.Fatalf("open: %+v", events)
				}
				first := events[0]
				side := &cursor{next: 14 << 20, used: c.used.Add(time.Second), consumed: 1024}
				s.cursors = append(s.cursors, side)
				c.playNext = 0
				if got := run(c.next); len(got) != 0 {
					t.Fatalf("duplicate report or side read: %+v", got)
				}
				if got := run(c.next - 1); len(got) != 0 {
					t.Fatalf("covered plan logged a start: %+v", got)
				}
				c.playNext = 0
				if got := run(c.next - 1); len(got) != 1 || got[0].Position != c.next-1 || got[0].Reader != first.Reader {
					t.Fatalf("next report: %+v", got)
				}
				got := run(side.next)
				if len(got) != 2 || got[0].Source != first.Source || got[0].OldReader != first.Reader ||
					got[0].Reader == first.Reader || got[0].Offset != side.next ||
					got[1].Position != side.next || got[1].ConsumedBytes != side.consumed || got[1].MinBytes <= got[1].ConsumedBytes {
					t.Fatalf("seek: %+v", got)
				}
			})
		})
	}
}

func TestPlayAheadDebugShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		var level slog.LevelVar
		cache := &roomCache{}
		e := playEngine(t, newFakeFetcher(), cache)
		e.log = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: &level}))
		s, reader := coveredSource(e)
		peer, c := coveredSource(e)
		peerLead := peer.playLead.Swap(nil)
		full := c.playNext
		cache.room.Store(16 << 20)
		s.playTarget()
		if buf.Len() != 0 {
			t.Fatal("logged at info level")
		}
		level.Set(slog.LevelDebug)
		lead := s.playLead.Swap(nil)
		s.playTarget()
		if got := playEvents(t, &buf); len(got) != 1 || got[0].Msg != "playback read-ahead reader changed" {
			t.Fatalf("ordinary reader: %+v", got)
		}
		s.playLead.Store(lead)
		for _, tc := range []struct {
			room, covered int64
			reason        string
		}{
			{16 << 20, full, "available"},
			{8 << 20, full, "available"},
			{8 << 20, 0, "peer_depth"},
			{8 << 20, full, "available"},
			{0, full, "no_room"},
		} {
			cache.room.Store(tc.room)
			c.playNext = tc.covered
			for range 3 {
				s.playTarget()
			}
			got := playEvents(t, &buf)
			if len(got) != 1 || got[0].Msg != "playback read-ahead extension changed" || got[0].Reason != tc.reason || got[0].ShareBytes != tc.room {
				t.Fatalf("%+v: %+v", tc, got)
			}
		}
		// The share is a total, distinct from remaining room and coverage.
		peer.playLead.Store(peerLead)
		reader.playNext += 4 << 20
		cache.room.Store(12 << 20)
		s.playTarget()
		if got := playEvents(t, &buf); len(got) != 1 || got[0].ShareBytes != 8<<20 || got[0].RoomBytes != 12<<20 || got[0].HeldBytes != 4<<20 {
			t.Fatalf("split: %+v", got)
		}
		cache.room.Store(0)
		reader.playNext = reader.next
		s.playPlan()
		if got := playEvents(t, &buf); len(got) != 2 || got[0].Reason != "no_room" || got[1].Msg != "playback read-ahead short of the lead" {
			t.Fatalf("shortfall: %+v", got)
		}
		s.playLead.Store(nil)
		s.playTarget()
		s.playTarget()
		if got := playEvents(t, &buf); len(got) != 1 || got[0].Reason != "inactive" {
			t.Fatalf("withdrawal: %+v", got)
		}
	})
}
