package livetv

import (
	"context"
	"encoding/xml"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// dvrIndex is a broadcast output that has kept n four-second segments.
type dvrIndex struct {
	fakeBroadcastIndex
	segments []transcode.Segment
}

func (i dvrIndex) Latest() (transcode.Segment, bool) { return i.segments[len(i.segments)-1], true }
func (i dvrIndex) Window(from, until time.Time) []transcode.Segment {
	var out []transcode.Segment
	for _, seg := range i.segments {
		if seg.Start.Before(until) && seg.Start.Add(seg.Duration).After(from) {
			out = append(out, seg)
		}
	}
	return out
}
func (i dvrIndex) Since(seq int64, limit int) []transcode.Segment {
	var out []transcode.Segment
	for _, seg := range i.segments {
		if seg.Seq > seq && len(out) < limit {
			out = append(out, seg)
		}
	}
	return out
}

// A virtual channel with its own DVR minutes serves the rewind window its
// encoder keeps, as IPTV does: the HLS playlist lists every kept segment,
// the MPD's timeShiftBufferDepth spans them, and the session reports the
// channel's minutes. Without DVR minutes it keeps only the live suffix.
func TestVirtualChannelDVRPublishesItsRewindWindow(t *testing.T) {
	now := time.Unix(50_000, 0).UTC()
	s := testService(t, Options{Now: func() time.Time { return now }})
	c := testChannel()
	if _, err := s.SaveChannel(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	tag := s.programmePolicy(context.Background(), Programme{Item: c.Items[0]})
	const kept = 600 // 40 minutes of four-second segments
	segments := make([]transcode.Segment, kept)
	for n := range segments {
		segments[n] = transcode.Segment{Seq: int64(n), Start: now.Add(time.Duration(n-kept) * 4 * time.Second), Duration: 4 * time.Second, PolicyTags: []any{tag}}
	}
	u := core.User{ID: 1, IsOwner: true}
	open := func(t *testing.T, dvrMinutes int) *session {
		t.Helper()
		channel := c
		channel.DVRMinutes = dvrMinutes
		originDone := make(chan struct{})
		close(originDone)
		rendition := &broadcastRendition{encoder: &costEncoder{index: &dvrIndex{segments: segments}}, originDone: originDone, origin: segments[0].Start}
		b := &broadcast{segment: 4 * time.Second, renditions: map[string]*broadcastRendition{"r": rendition}}
		s.setBroadcastTimeshift(b, channel)
		ss := &session{ctx: context.Background(), user: u, ready: true, info: SessionInfo{ID: "dvr", UserID: u.ID, Channel: channel},
			broadcast: &broadcastLease{broadcast: b, rendition: "r"}}
		s.mu.Lock()
		s.sessions["dvr"] = ss
		s.mu.Unlock()
		t.Cleanup(func() {
			s.mu.Lock()
			delete(s.sessions, "dvr")
			s.mu.Unlock()
		})
		return ss
	}
	playlist := func(t *testing.T, ss *session) int {
		t.Helper()
		w := httptest.NewRecorder()
		s.serveBroadcastPlaylist(w, httptest.NewRequest("GET", "/livetv/sessions/dvr/index.m3u8", nil), ss)
		if w.Code != 200 {
			t.Fatalf("playlist status %d: %s", w.Code, w.Body.String())
		}
		return strings.Count(w.Body.String(), "#EXTINF:")
	}
	depth := func(t *testing.T, ss *session) string {
		t.Helper()
		w := httptest.NewRecorder()
		if err := s.serveBroadcastDASH(w, httptest.NewRequest("GET", "/livetv/sessions/dvr/dash.mpd", nil), ss); err != nil {
			t.Fatal(err)
		}
		var mpd struct {
			TimeShiftBufferDepth string `xml:"timeShiftBufferDepth,attr"`
		}
		if err := xml.Unmarshal(w.Body.Bytes(), &mpd); err != nil {
			t.Fatalf("MPD: %v\n%s", err, w.Body.String())
		}
		return mpd.TimeShiftBufferDepth
	}

	t.Run("dvr minutes", func(t *testing.T) {
		ss := open(t, 60)
		if n := playlist(t, ss); n != kept {
			t.Fatalf("HLS playlist lists %d segments, want all %d kept", n, kept)
		}
		if got := depth(t, ss); got != "PT2400S" {
			t.Fatalf("timeShiftBufferDepth = %s, want PT2400S (the kept 40 minutes)", got)
		}
		if got := s.LiveTimeshiftMinutes(context.Background(), "dvr"); got != 60 {
			t.Fatalf("LiveTimeshiftMinutes = %d, want 60", got)
		}
	})
	t.Run("no dvr minutes", func(t *testing.T) {
		ss := open(t, 0)
		if n := playlist(t, ss); n == 0 || n >= kept {
			t.Fatalf("HLS playlist lists %d segments, want only the live suffix", n)
		}
		if got := s.LiveTimeshiftMinutes(context.Background(), "dvr"); got != 0 {
			t.Fatalf("LiveTimeshiftMinutes = %d, want 0", got)
		}
	})
}
