package plex

import (
	"context"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
)

// unavailableTitlePlayback fails source preparation for one title only, as a
// title without a playable release does, and plays everything else.
type unavailableTitlePlayback struct {
	*playback.Manager
	key core.RatingKey
}

func (p unavailableTitlePlayback) PrepareWithin(ctx context.Context, wait time.Duration, user *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	if key == p.key {
		return nil, core.ErrNotAvailable
	}
	return p.Manager.PrepareWithin(ctx, wait, user, key, caps, release, exact)
}

// Plex for Roku keeps one X-Plex-Session-Identifier for the whole app run and
// sends no timeline after a failed decision. The failure's queued reason
// belongs to that attempt: the next title's first playing timeline must not
// receive it as a termination and close the new encoder (RKFIX4, lab rc.17:
// a failed music decision ended La Bola Negra one second into playback).
func TestFailedDecisionReasonDoesNotEndNextPlayback(t *testing.T) {
	f, m := issue94Fixture(t, true, "open")
	f.srv.setPlayback(unavailableTitlePlayback{Manager: m, key: alien.Key})
	tr := f.srv.transcoder().(*issue94Transcoder)
	h := []string{"X-Plex-Client-Identifier", "roku", "X-Plex-Product", "Plex for Roku", "X-Plex-Platform", "Roku",
		"X-Plex-Session-Identifier", "roku-app-run", "Accept", "application/json"}
	query := func(key core.RatingKey, session string) string {
		q, _ := url.ParseQuery(issue94Query(session, 8000))
		q.Del("X-Plex-Session-Identifier")
		q.Set("path", fmt.Sprintf("/library/metadata/%d", key))
		return q.Encode()
	}

	failed := f.get(t, "/video/:/transcode/universal/decision?"+query(alien.Key, "trans-failed"), h...)
	if text := decodeJSON(t, failed)["generalDecisionText"]; failed.Code != 200 || text != msgNotAvailable {
		t.Fatalf("failed decision: %d %v", failed.Code, text)
	}

	for _, path := range []string{"decision?", "start.m3u8?"} {
		if r := f.get(t, "/video/:/transcode/universal/"+path+query(fightClub.Key, "trans-next"), h...); r.Code != 200 {
			t.Fatalf("%s %d %s", path, r.Code, r.Body.String())
		}
	}
	timeline := decodeJSON(t, f.get(t, fmt.Sprintf("/:/timeline?ratingKey=%d&key=%%2Flibrary%%2Fmetadata%%2F%d&state=playing&time=0&duration=8340000", fightClub.Key, fightClub.Key), h...))
	if text, ok := timeline["terminationText"]; ok {
		t.Fatalf("playing timeline delivered the earlier failure: %v", text)
	}
	if _, alive := tr.Session("trans-next"); !alive {
		t.Fatal("playing timeline closed the new encoder")
	}
}
