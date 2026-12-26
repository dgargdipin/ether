package debrid

import (
	"context"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// Ask and Play fetches of one release share one flight. With the claims
// writer stuck or the claims table failing, an Ask leader held inside its
// add and a Play that joins its flight both finish while the writer is
// still stuck, with one add between them, as before claims.
func TestSharedFetchUnaffectedByClaims(t *testing.T) {
	for _, dbState := range []string{"stuck", "failing"} {
		t.Run(dbState, func(t *testing.T) {
			db := store.OpenTest(t)
			f := &fakeTorBox{cached: true}
			base := f.handler(t)
			entered, gate := make(chan struct{}), make(chan struct{})
			var once, opened sync.Once
			open := func() { opened.Do(func() { close(gate) }) }
			svc := torBoxService(t, db, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/torrents/createtorrent" {
					once.Do(func() { close(entered) })
					<-gate // the leader is held inside its add
				}
				base.ServeHTTP(w, r)
			}))
			t.Cleanup(open) // before the server closes, on a failed run too
			release := func() {}
			parked := func() string { return "" }
			if dbState == "stuck" {
				release = stallWriter(t, svc.claims)
				parked = watchClaimHooks() // no add may wait in a claim hook
				defer parked()
			} else if _, err := db.Exec(`DROP TABLE debrid_claims`); err != nil {
				t.Fatal(err)
			}
			x := NewIndexer(nil, svc)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // a hang guard only
			defer cancel()
			askDone, playDone := make(chan error, 1), make(chan error, 1)
			go func() { _, err := x.FetchNZB(askCtx(), tbEpisode); askDone <- err }()
			within(t, entered, "Ask's add reaches the provider") // Ask leads the flight and its add is on the wire
			go func() { _, err := x.FetchNZB(ctx, tbEpisode); playDone <- err }()
			waitFor(t, "Play joins Ask's flight", func() bool { return parkedIn("internal/flight.(*Group[...]).Do(") == 1 })
			open()
			askErr, playErr := within(t, askDone, "Ask finishes"), within(t, playDone, "Play finishes")
			if where := parked(); where != "" {
				t.Fatalf("an add waited in a claim hook with the writer stuck:\n%s", where)
			}
			f.mu.Lock()
			created := f.created
			f.mu.Unlock()
			release()
			if playErr != nil || askErr != nil || created != 1 {
				t.Fatalf("play %v, ask %v, adds %d", playErr, askErr, created)
			}
		})
	}
}

// An acquisition that starts with no id and adopts the id it remembers,
// which turns out gone, adds anew: the re-add has a row of its own, and a
// failing claims table does not stop it.
func TestReaddAfterAdoptedIDRecorded(t *testing.T) {
	for _, failing := range []bool{false, true} {
		db := store.OpenTest(t)
		f := &fakeTorBox{cached: true}
		var gone atomic.Bool
		svc := torBoxService(t, db, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if gone.Load() && r.URL.Path == "/torrents/mylist" && r.URL.Query().Get("id") == "77" {
				gone.Store(false) // the re-add makes it again
				tbOK(w, `null`)
				return
			}
			f.handler(t).ServeHTTP(w, r)
		}))
		if _, err := svc.Acquire(askCtx(), tbEpisode); err != nil { // remembers torrent 77
			t.Fatal(err)
		}
		flushClaims(t, svc.claims)
		gone.Store(true)
		if failing {
			if _, err := db.Exec(`DROP TABLE debrid_claims`); err != nil {
				t.Fatal(err)
			}
		}
		other := tbEpisode
		other.ID = "ep2-again" // no stored payload: the acquisition looks again
		_, err := svc.Acquire(askCtx(), other)
		f.mu.Lock()
		created := f.created
		f.mu.Unlock()
		if err != nil || created != 2 || gone.Load() {
			t.Fatalf("failing=%v: %v, created %d, gone answer used %v", failing, err, created, !gone.Load())
		}
		if failing {
			continue
		}
		flushClaims(t, svc.claims)
		got := claimIDs(t, db, `SELECT claim_id, site || '/' || state || '/' || outcome FROM debrid_claims WHERE lane='ask'`)
		var first, readd int
		for _, v := range got {
			switch {
			case strings.HasPrefix(v, "acquire/acked/"):
				first++
			case strings.HasPrefix(v, "readd/acked/"):
				readd++
			}
		}
		if first != 1 || readd != 1 {
			t.Fatalf("claims %v: want the first add and the re-add", got)
		}
	}
}

// within receives from ch. The bound only keeps a broken run from hanging.
func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(30 * time.Second):
		t.Fatalf("%s: never happened", what)
		var zero T
		return zero
	}
}

// parkedIn counts the goroutines blocked with fn as their innermost frame
// outside the runtime: callers waiting there, not passing through.
func parkedIn(fn string) int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	count := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		lines := strings.Split(g, "\n")
		if len(lines) < 2 || !strings.Contains(lines[0], "[select") && !strings.Contains(lines[0], "[chan receive") {
			continue
		}
		for _, line := range lines[1:] {
			if strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "runtime.") {
				continue
			}
			if strings.Contains(line, fn) {
				count++
			}
			break
		}
	}
	return count
}
