package plex

import (
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
)

type attemptTestPolicy struct {
	forwardedPolicy
	denyPlay bool
}

func (attemptTestPolicy) AllowDownloads(*core.User) bool              { return false }
func (p *attemptTestPolicy) CanPlay(*core.User, bool, time.Time) bool { return !p.denyPlay }

func TestPlaybackRefusalsSkipHeadProbes(t *testing.T) {
	f, mgr := issue94Fixture(t, false, "open")
	policy := &attemptTestPolicy{}
	f.srv.setTestPolicy(policy)
	var attempts []playback.Event
	defer mgr.Subscribe(func(ev playback.Event) {
		if ev.Kind == "attempt" {
			attempts = append(attempts, ev)
		}
	})()

	const path = "/library/parts/1000000000000550/1759276800/file.mkv?download=1"
	if rec := f.request(t, http.MethodHead, path, nil); rec.Code != http.StatusForbidden || len(attempts) != 0 {
		t.Fatalf("HEAD returned %d with %d recorded attempts", rec.Code, len(attempts))
	}
	f.get(t, "/library/metadata/"+fightClub.Key.String(), "X-Plex-Product", "Plezy", "X-Plex-Platform", "Tizen", "X-Plex-Device-Name", "Living room")
	clientless := map[string]string{"X-Plex-Client-Identifier": "", "User-Agent": "Plezy Tizen"}
	if rec := f.request(t, http.MethodGet, path, clientless); rec.Code != http.StatusForbidden || len(attempts) != 1 {
		t.Fatalf("GET returned %d with %d recorded attempts", rec.Code, len(attempts))
	}
	got := attempts[0]
	wantError := http.StatusText(http.StatusForbidden) + ": " + core.ErrUnauthorized.Error()
	if got.Session == nil || got.Session.Experience == nil || got.Session.Key != fightClub.Key || got.Session.UserID != ownerUser.ID ||
		got.Error != wantError || got.Session.Experience.AttemptMS == nil ||
		got.Session.ClientID == "" || got.Session.Client.Platform != "Tizen" || got.Session.Client.DeviceName != "Living room" {
		t.Fatalf("unexpected refusal event: %+v", got)
	}
	if outcome := got.Session.AttemptOutcome; outcome.State != core.AttemptRejected || outcome.Code != "access_denied" {
		t.Fatalf("unexpected refusal outcome: %+v", outcome)
	}
	policy.denyPlay = true
	for _, route := range []string{"decision", "start", "start.mkv", "start.mpd", "start.m3u8"} {
		target := "/video/:/transcode/universal/" + route + "?path=/library/metadata/" + fightClub.Key.String()
		before := len(attempts)
		head := f.request(t, http.MethodHead, target+"&session=head-"+route, nil)
		if len(attempts) != before {
			t.Fatalf("HEAD %s returned %d and recorded an attempt", route, head.Code)
		}
		get := f.get(t, target+"&session=get-"+route)
		if len(attempts) != before+1 {
			t.Fatalf("GET %s returned %d with %d new attempts", route, get.Code, len(attempts)-before)
		}
	}

}
