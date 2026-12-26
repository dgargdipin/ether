package plex

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// A Plex app left on its pause screen keeps reporting "paused". Once the
// paused-stream limit passes, its next timeline must end the player.
func TestPausedTimelineEndsPlayerAfterPauseLimit(t *testing.T) {
	var clock atomic.Int64
	clock.Store(time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).Unix())
	f := newFixture(func(d *testServerDeps) {
		d.Deps.Host.Now = func() time.Time { return time.Unix(clock.Load(), 0) }
	})
	defer f.srv.Close()
	cfg := f.srv.cfg()
	cfg.Server.PausedStreamMinutes = 20
	f.srv.mutateHost(func(h *frontend.Host) {
		h.HostConfig = func() frontend.HostConfig { return cfg }
	})

	timeline := func(state string) string {
		t.Helper()
		rec := f.request(t, http.MethodGet, "/:/timeline?ratingKey=1000000000000550&state="+state+"&time=5000&duration=100000",
			map[string]string{"X-Plex-Session-Identifier": "px", "X-Plex-Token": friendToken})
		if rec.Code != http.StatusOK {
			t.Fatalf("timeline %s: %d", state, rec.Code)
		}
		return rec.Body.String()
	}
	listed := func() bool {
		for _, e := range f.srv.sessions.list() {
			if e.client.SessionID == "px" {
				return true
			}
		}
		return false
	}

	timeline("playing")
	timeline("paused")
	clock.Add(19 * 60)
	if body := timeline("paused"); strings.Contains(body, "terminationCode") {
		t.Fatalf("ended before the limit: %s", body)
	}
	// Resuming starts the count again.
	timeline("playing")
	timeline("paused")
	clock.Add(19 * 60)
	if body := timeline("paused"); strings.Contains(body, "terminationCode") {
		t.Fatalf("pause clock not reset by playing: %s", body)
	}
	if !listed() {
		t.Fatal("paused stream not listed before the limit")
	}
	clock.Add(2 * 60)
	body := timeline("paused")
	if !strings.Contains(body, `terminationCode="2006"`) || !strings.Contains(body, "paused for more than 20 minutes") {
		t.Fatalf("no termination after the limit: %s", body)
	}
	if listed() {
		t.Fatal("stream still listed after the pause limit")
	}
	// The stop is delivered once; a player that starts again is not blocked.
	if body := timeline("playing"); strings.Contains(body, "terminationCode") {
		t.Fatalf("termination repeated on a new start: %s", body)
	}
}

func TestPausedTimelineLimitEdgeCases(t *testing.T) {
	newClockFixture := func(minutes int) (*fixture, *atomic.Int64) {
		var clock atomic.Int64
		clock.Store(time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).Unix())
		f := newFixture(func(d *testServerDeps) {
			d.Deps.Host.Now = func() time.Time { return time.Unix(clock.Load(), 0) }
		})
		cfg := f.srv.cfg()
		cfg.Server.PausedStreamMinutes = minutes
		f.srv.mutateHost(func(h *frontend.Host) {
			h.HostConfig = func() frontend.HostConfig { return cfg }
		})
		return f, &clock
	}

	t.Run("default zero uses 30 minute retention", func(t *testing.T) {
		f, clock := newClockFixture(0)
		defer f.srv.Close()
		hdr := map[string]string{"X-Plex-Session-Identifier": "px-def", "X-Plex-Token": friendToken}
		req := func(state string) string {
			t.Helper()
			rec := f.request(t, http.MethodGet, "/:/timeline?ratingKey="+fightClub.Key.String()+"&state="+state+"&time=5000&duration=8340000", hdr)
			if rec.Code != http.StatusOK {
				t.Fatalf("timeline %s: %d", state, rec.Code)
			}
			return rec.Body.String()
		}
		req("paused")
		clock.Add(29 * 60)
		if body := req("paused"); strings.Contains(body, "terminationCode") {
			t.Fatalf("ended before default 30m limit: %s", body)
		}
		clock.Add(2 * 60)
		if body := req("paused"); !strings.Contains(body, `terminationCode="2006"`) || !strings.Contains(body, "paused for more than 30 minutes") {
			t.Fatalf("expected default 30m termination: %s", body)
		}
	})

	t.Run("switching items resets pause clock", func(t *testing.T) {
		f, clock := newClockFixture(20)
		defer f.srv.Close()
		hdr := map[string]string{"X-Plex-Session-Identifier": "px-item", "X-Plex-Token": friendToken}
		send := func(key frontend.RatingKey) string {
			t.Helper()
			rec := f.request(t, http.MethodGet, "/:/timeline?ratingKey="+key.String()+"&state=paused&time=5000&duration=7000000", hdr)
			if rec.Code != http.StatusOK {
				t.Fatalf("timeline %s: %d", key, rec.Code)
			}
			return rec.Body.String()
		}
		send(fightClub.Key)
		clock.Add(19 * 60)
		if body := send(alien.Key); strings.Contains(body, "terminationCode") {
			t.Fatalf("item change did not reset pause clock: %s", body)
		}
		clock.Add(5 * 60)
		if body := send(alien.Key); strings.Contains(body, "terminationCode") {
			t.Fatalf("new item terminated before its own limit: %s", body)
		}
	})

	t.Run("localized termination text and multiple clients independent", func(t *testing.T) {
		f, clock := newClockFixture(20)
		defer f.srv.Close()
		tvHdr := map[string]string{
			"X-Plex-Client-Identifier":  "tv-1",
			"X-Plex-Session-Identifier": "sess-tv",
			"X-Plex-Token":              friendToken,
			"X-Plex-Language":           "fr",
		}
		webHdr := map[string]string{
			"X-Plex-Client-Identifier":  "web-1",
			"X-Plex-Session-Identifier": "sess-web",
			"X-Plex-Token":              friendToken,
		}
		tl := func(hdr map[string]string, state string) string {
			t.Helper()
			rec := f.request(t, http.MethodGet, "/:/timeline?ratingKey="+fightClub.Key.String()+"&state="+state+"&time=5000&duration=8340000", hdr)
			if rec.Code != http.StatusOK {
				t.Fatalf("timeline %s: %d", state, rec.Code)
			}
			return rec.Body.String()
		}
		tl(tvHdr, "paused")
		clock.Add(10 * 60)
		tl(webHdr, "paused")
		clock.Add(11 * 60)
		tvBody := tl(tvHdr, "paused")
		wantFR := frontend.PlaybackPausedLimitMessage(20*time.Minute, "fr")
		if !strings.Contains(tvBody, `terminationCode="2006"`) || !strings.Contains(tvBody, wantFR) {
			t.Fatalf("expected French termination %q, got: %s", wantFR, tvBody)
		}
		if webBody := tl(webHdr, "paused"); strings.Contains(webBody, "terminationCode") {
			t.Fatalf("other client terminated early: %s", webBody)
		}
	})

	t.Run("owner kill is preserved without double termination", func(t *testing.T) {
		f, clock := newClockFixture(20)
		defer f.srv.Close()
		hdr := map[string]string{
			"X-Plex-Client-Identifier":  "client-owner-kill",
			"X-Plex-Session-Identifier": "sess-owner-kill",
			"X-Plex-Token":              friendToken,
		}
		tl := func(state string) string {
			t.Helper()
			rec := f.request(t, http.MethodGet, "/:/timeline?ratingKey="+fightClub.Key.String()+"&state="+state+"&time=5000&duration=8340000", hdr)
			if rec.Code != http.StatusOK {
				t.Fatalf("timeline %s: %d", state, rec.Code)
			}
			return rec.Body.String()
		}
		tl("paused")
		clock.Add(21 * 60)
		tid := trackID(friendUser.ID, "client-owner-kill", "sess-owner-kill")
		f.srv.setOwnerTermination(tid, "Bedtime")
		body := tl("paused")
		if !strings.Contains(body, `terminationCode="2006"`) || !strings.Contains(body, `terminationText="Bedtime"`) {
			t.Fatalf("expected owner kill text, got: %s", body)
		}
		if again := tl("paused"); strings.Contains(again, "terminationCode") {
			t.Fatalf("double termination delivered: %s", again)
		}
	})

	t.Run("clearAttemptTermination resets stale pause mark on new start", func(t *testing.T) {
		f, clock := newClockFixture(20)
		defer f.srv.Close()
		hdr := map[string]string{
			"X-Plex-Client-Identifier":  "roku-1",
			"X-Plex-Session-Identifier": "roku-fixed",
			"X-Plex-Token":              friendToken,
		}
		tl := func() string {
			t.Helper()
			rec := f.request(t, http.MethodGet, "/:/timeline?ratingKey="+fightClub.Key.String()+"&state=paused&time=5000&duration=8340000", hdr)
			if rec.Code != http.StatusOK {
				t.Fatalf("timeline: %d", rec.Code)
			}
			return rec.Body.String()
		}
		tl()
		clock.Add(19 * 60)
		f.srv.clearAttemptTermination(trackID(friendUser.ID, "roku-1", "roku-fixed"))
		clock.Add(2 * 60)
		if body := tl(); strings.Contains(body, "terminationCode") {
			t.Fatalf("new start inherited stale pause mark: %s", body)
		}
	})

	t.Run("aligns with live playback session PausedAt", func(t *testing.T) {
		f, clock := newClockFixture(20)
		defer f.srv.Close()
		now := time.Unix(clock.Load(), 0)
		f.playback.sessions["ps-live"] = &core.PlaySession{
			ID:          "ps-live",
			UserID:      friendUser.ID,
			ClientID:    "web-live",
			Key:         fightClub.Key,
			Info:        sampleInfo,
			StartedAt:   now.Add(-25 * time.Minute),
			ViewerState: "paused",
			PausedAt:    now.Add(-21 * time.Minute),
		}
		rec := f.request(t, http.MethodGet, "/:/timeline?ratingKey="+fightClub.Key.String()+"&state=paused&time=5000&duration=8340000",
			map[string]string{"X-Plex-Client-Identifier": "web-live", "X-Plex-Session-Identifier": "sess-live", "X-Plex-Token": friendToken})
		if rec.Code != http.StatusOK {
			t.Fatalf("timeline: %d", rec.Code)
		}
		if body := rec.Body.String(); !strings.Contains(body, `terminationCode="2006"`) || !strings.Contains(body, "paused for more than 20 minutes") {
			t.Fatalf("did not align with live session PausedAt: %s", body)
		}
	})

	t.Run("pause state is expired and bounded", func(t *testing.T) {
		f, clock := newClockFixture(20)
		defer f.srv.Close()
		now := time.Unix(clock.Load(), 0)
		f.srv.termMu.Lock()
		for i := range maxPauseMarks + 10 {
			f.srv.recordPauseMarkLocked(fmt.Sprintf("p-%d", i), fightClub.Key, now, now.Add(time.Duration(i)*time.Millisecond))
		}
		count := len(f.srv.pauses)
		f.srv.termMu.Unlock()
		if count > maxPauseMarks {
			t.Fatalf("pause marks exceeded cap: %d > %d", count, maxPauseMarks)
		}
		f.srv.expireTerminations(now.Add(terminationTTL+time.Minute), terminationTTL)
		f.srv.termMu.Lock()
		remaining := len(f.srv.pauses)
		f.srv.termMu.Unlock()
		if remaining != 0 {
			t.Fatalf("expireTerminations left %d stale pause marks", remaining)
		}
	})
}
