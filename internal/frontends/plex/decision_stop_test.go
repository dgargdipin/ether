package plex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type delayedDecisionSource struct {
	*fakePlayback
	waiting chan struct{}
	ready   chan struct{}
}

func (p *delayedDecisionSource) PrepareWithin(ctx context.Context, _ time.Duration, u *core.User, key core.RatingKey, caps core.ClientCaps, _ string, _ bool) (*core.PlaySession, error) {
	select {
	case p.waiting <- struct{}{}:
	default:
	}
	select {
	case <-p.ready:
		return p.Prepare(ctx, u, key, caps)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestHLSPeerStopDuringDecisionPreparation(t *testing.T) {
	a, b, _ := twoServers(t)
	a.trans.decision = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, Container: "mkv"}
	source := &delayedDecisionSource{fakePlayback: a.playback, waiting: make(chan struct{}, 1), ready: make(chan struct{})}
	a.srv.d.Playback = source

	const (
		client     = "delayed-decision-device"
		player     = "delayed-decision-player"
		generation = "delayed-decision-encoder"
		root       = "/video/:/transcode/universal/"
	)
	query := "?path=/library/metadata/" + fightClub.Key.String() + "&hasMDE=1&directPlay=0&directStream=1&protocol=hls&session=" + generation
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	request := func(f *fixture, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		r.RemoteAddr = "192.168.1.50:51000"
		r.Header.Set("X-Plex-Token", ownerToken)
		r.Header.Set("X-Plex-Client-Identifier", client)
		r.Header.Set("X-Plex-Session-Identifier", player)
		w := httptest.NewRecorder()
		f.srv.ServeHTTP(w, r)
		return w
	}

	decision := make(chan *httptest.ResponseRecorder, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		decision <- request(a, root+"decision"+query)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-source.waiting:
	case r := <-decision:
		t.Fatalf("decision finished before source preparation: %d %s", r.Code, r.Body.String())
	case <-ctx.Done():
		t.Fatal("decision did not reach source preparation")
	}

	owner := decisionOwner(&Request{User: &ownerUser, ClientID: client, SessionID: player})
	owner.Generation = generation
	if !b.srv.decisionArms.Armed(owner, fightClub.Key) {
		t.Fatal("peer could not see the decision while its source was preparing")
	}
	if stop := request(b, "/:/timeline?ratingKey="+fightClub.Key.String()+"&state=stopped&session="+generation); stop.Code != http.StatusOK {
		t.Fatalf("peer stop: %d %s", stop.Code, stop.Body.String())
	}
	if !a.srv.decisionArms.Stopped(ctx, owner, fightClub.Key) {
		t.Fatal("peer stop did not reach the shared arm")
	}
	close(source.ready)
	select {
	case r := <-decision:
		if r.Code != http.StatusOK {
			t.Fatalf("delayed decision: %d %s", r.Code, r.Body.String())
		}
	case <-ctx.Done():
		t.Fatal("decision did not finish after source preparation was released")
	}
	entry, ok := a.srv.transcodes.get(generation)
	if !ok || entry.started || entry.playID == "" {
		t.Fatal("delayed decision did not publish an unused source binding")
	}
	if ps, ok := source.Session(entry.playID); !ok || ps.Liveness == core.SessionLivenessStopped {
		t.Fatal("delayed decision's source is no longer live")
	}

	start := request(a, root+"start.m3u8"+query)
	if start.Code != http.StatusOK || !strings.Contains(start.Body.String(), "#EXT-X-ENDLIST") {
		t.Fatalf("stale start: %d %s", start.Code, start.Body.String())
	}
	if _, ok := a.srv.plexHLSSession(generation); ok {
		t.Fatal("stale start opened an encoder")
	}
	if !b.srv.decisionArms.Stopped(ctx, owner, fightClub.Key) {
		t.Fatal("stale start cleared the shared stop")
	}

	// A new decision may intentionally reuse the same encoder identifier.
	if fresh := request(a, root+"decision"+query); fresh.Code != http.StatusOK {
		t.Fatalf("same-generation decision: %d %s", fresh.Code, fresh.Body.String())
	}
	if !b.srv.decisionArms.Armed(owner, fightClub.Key) {
		t.Fatal("peer missed the same-generation decision after stop")
	}
	start = request(a, root+"start.m3u8"+query)
	if start.Code != http.StatusOK || !strings.Contains(start.Body.String(), "#EXTM3U") || strings.Contains(start.Body.String(), "#EXT-X-ENDLIST") {
		t.Fatalf("same-generation restart: %d %s", start.Code, start.Body.String())
	}
	if _, ok := a.srv.plexHLSSession(generation); !ok {
		t.Fatal("same-generation restart did not open an encoder")
	}
}
