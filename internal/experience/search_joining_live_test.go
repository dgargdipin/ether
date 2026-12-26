package experience

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// Jellyfin, Emby and Plex never re-ask a pending search. The fast local pass
// answers first; only an empty answer with a plugin live search still
// running waits for it and reads the search once more.
func TestSearchJoinsALiveLookupOnlyWhenEmpty(t *testing.T) {
	hit := frontend.SearchPage{Page: core.Page{Items: []core.Title{{Key: core.MovieKey(1), Title: "Hit"}}}}
	run := func(firstHasItems, live bool, calls *int) func(context.Context) (frontend.SearchPage, bool, error) {
		return func(ctx context.Context) (frontend.SearchPage, bool, error) {
			*calls++
			if *calls > 1 {
				return hit, true, nil
			}
			if p := core.SearchPendingFrom(ctx); p != nil {
				if live {
					done := make(chan struct{})
					go func() { time.Sleep(30 * time.Millisecond); close(done) }()
					p.MarkLive(done, time.Now(), nil)
				} else {
					p.Mark() // an AI search or a catalogue lookup
				}
			}
			if firstHasItems {
				return hit, true, nil
			}
			return frontend.SearchPage{}, false, nil
		}
	}
	for _, tc := range []struct {
		name                string
		protocol            string
		firstHasItems, live bool
		wantCalls, wantLen  int
	}{
		{"empty with a live lookup", "jellyfin", false, true, 2, 1},
		{"plex too", "plex", false, true, 2, 1},
		{"local results answer at once", "emby", true, true, 1, 1},
		{"nothing live to join", "jellyfin", false, false, 1, 0},
		{"Vela re-asks itself", "vela", false, true, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{d: ServiceDeps{Protocol: core.Protocol(tc.protocol)}}
			calls := 0
			page, _, err := s.searchJoiningLive(t.Context(), run(tc.firstHasItems, tc.live, &calls))
			if err != nil {
				t.Fatal(err)
			}
			if calls != tc.wantCalls || len(page.Page.Items) != tc.wantLen {
				t.Fatalf("calls=%d items=%d, want %d and %d", calls, len(page.Page.Items), tc.wantCalls, tc.wantLen)
			}
		})
	}
}

func TestSearchSupersededDuringLiveWaitDoesNotRetry(t *testing.T) {
	const viewerID = 98765
	const client = "live-wait-regression"
	s := &Service{searchTurns: &core.SearchTurnTable{}, d: ServiceDeps{Protocol: "jellyfin"}}
	ctx, leave := s.searchTurns.EnterSearch(t.Context(), viewerID, client, "older query")
	defer leave()
	firstPass := make(chan struct{})
	finished := make(chan struct{})
	close(finished)
	never := make(chan struct{})
	newTurn := make(chan context.Context, 1)
	go func() {
		select {
		case <-firstPass:
		case <-t.Context().Done():
			return
		}
		time.Sleep(20 * time.Millisecond)
		newer, leaveNewer := s.searchTurns.EnterSearch(t.Context(), viewerID, client, "newer query")
		t.Cleanup(leaveNewer)
		newTurn <- newer
	}()
	calls := 0
	_, _, err := s.searchJoiningLive(ctx, func(ctx context.Context) (frontend.SearchPage, bool, error) {
		calls++
		if calls == 1 {
			p := core.SearchPendingFrom(ctx)
			p.MarkLive(finished, time.Now(), core.SearchSuperseded(ctx))
			p.MarkLive(never, time.Now(), core.SearchSuperseded(ctx))
			close(firstPass)
		}
		return frontend.SearchPage{}, false, nil
	})
	newer := <-newTurn
	if err != nil || calls != 1 || core.SearchWasSuperseded(newer) {
		t.Fatalf("older search made %d passes, err %v, newer was superseded: %v", calls, err, core.SearchWasSuperseded(newer))
	}
}
