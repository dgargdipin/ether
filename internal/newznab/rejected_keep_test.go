package newznab

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// gatedVault holds every put that keeps a rejected record until released.
type gatedVault struct {
	vault.Store
	gate chan struct{}
}

func (g gatedVault) Put(ctx context.Context, req vault.PutRequest) (vault.Key, error) {
	if req.KeepRejected {
		<-g.gate
	}
	return g.Store.Put(ctx, req)
}

// Keeping an unplayable NZB never sits on the caller's path: with the vault
// writer held, the fetch answers at once, and the record is kept afterwards.
func TestUnplayableNZBRetentionNeverDelaysTheFetch(t *testing.T) {
	for _, body := range []struct{ xml, reason string }{
		{unplayableSparseNZB, vault.RejectSparse},
		{unplayableExecutableNZB, vault.RejectExecutable},
	} {
		for _, path := range []string{"direct", "sync", "queued", "postgres"} {
			t.Run(body.reason+" "+path, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body.xml) }))
				t.Cleanup(server.Close)
				ctx := t.Context()
				vaultDB := store.OpenTest(t)
				if path == "postgres" && store.DialectOf(vaultDB) != store.Postgres {
					t.Skip("PostgreSQL not configured")
				}
				lib, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: vaultDB})
				if err != nil {
					t.Fatal(err)
				}
				gate := make(chan struct{})
				released := false
				release := func() {
					if !released {
						released = true
						close(gate)
					}
				}
				t.Cleanup(release)
				opts := Options{Vault: gatedVault{Store: lib, gate: gate}}
				var c *Client
				switch path {
				case "direct":
					c = New(testConfig(server.URL), nil, opts)
				case "postgres":
					c = New(testConfig(server.URL), vaultDB, opts)
					ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
				default:
					db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { db.Close() })
					c = New(testConfig(server.URL), db, opts)
					if path == "queued" {
						ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
					}
				}
				if c.cacheWriter != nil {
					t.Cleanup(c.cacheWriter.close)
				}
				done := make(chan error, 1)
				go func() {
					_, err := c.FetchNZB(ctx, core.Release{ID: "r1", GUID: "g1", Name: "Movie.2020.1080p", NZBURL: server.URL + "/nzb?id=g1"})
					done <- err
				}()
				// The fetch answers while the vault is still held; one that
				// waited for the keep would never get here.
				<-done
				release()
				deadline := time.Now().Add(10 * time.Second)
				for {
					o, found, err := lib.(vault.OutcomeReader).OutcomeByAlias(ctx, "idx1", "r1")
					if err != nil {
						t.Fatal(err)
					}
					if found {
						if o.State != vault.OutcomeRejected || o.Reason != body.reason {
							t.Fatalf("outcome %+v", o)
						}
						return
					}
					if time.Now().After(deadline) {
						t.Fatal("the rejected document was never kept")
					}
					time.Sleep(10 * time.Millisecond)
				}
			})
		}
	}
}

// The background keep is not the caller's work: none of its statements are
// counted on the fetch's context.
func TestUnplayableNZBRetentionIsNotCountedOnTheFetch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, unplayableSparseNZB) }))
	t.Cleanup(server.Close)
	db := store.OpenTest(t)
	lib, err := vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	c := New(testConfig(server.URL), db, Options{Vault: gatedVault{Store: lib, gate: gate}})
	t.Cleanup(c.cacheWriter.close)
	ctx, stats := store.WithQueryStats(t.Context())
	if _, err := c.FetchNZB(ctx, core.Release{ID: "r1", GUID: "g1", Name: "Movie.2020.1080p", NZBURL: server.URL + "/nzb?id=g1"}); err != nil {
		t.Fatal(err)
	}
	before := stats.Queries()
	close(gate)
	waitRejectedKeeps(t, c)
	if _, found, err := lib.(vault.OutcomeReader).OutcomeByAlias(t.Context(), "idx1", "r1"); err != nil || !found {
		t.Fatalf("not kept: %v", err)
	}
	if after := stats.Queries(); after != before {
		t.Fatalf("the fetch's statements grew from %d to %d after it returned", before, after)
	}
}

// heldVault holds every rejected put until released or cancelled, and counts
// the puts still running.
type heldVault struct {
	vault.Store
	gate    chan struct{}
	started chan struct{}
	running *atomic.Int32
}

func (h heldVault) Put(ctx context.Context, req vault.PutRequest) (vault.Key, error) {
	if !req.KeepRejected {
		return h.Store.Put(ctx, req)
	}
	h.running.Add(1)
	defer h.running.Add(-1)
	h.started <- struct{}{}
	select {
	case <-h.gate:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return h.Store.Put(ctx, req)
}

func heldKeeper(t *testing.T) (*Client, heldVault) {
	t.Helper()
	lib, err := vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: store.OpenTest(t)})
	if err != nil {
		t.Fatal(err)
	}
	h := heldVault{Store: lib, gate: make(chan struct{}), started: make(chan struct{}, 64), running: new(atomic.Int32)}
	c := New(testConfig("https://idx.invalid"), store.OpenTest(t), Options{Vault: h})
	t.Cleanup(c.cacheWriter.close)
	return c, h
}

// The document being written still counts against the queue's byte bound.
func TestRejectedKeeperCountsTheDocumentBeingWritten(t *testing.T) {
	c, h := heldKeeper(t)
	t.Cleanup(func() { close(h.gate) })
	doc := make([]byte, rejectedQueueBytes/2+1)
	c.keepRejected(t.Context(), vault.PutRequest{NZB: doc})
	<-h.started // the first document left the queue and is being written
	c.keepRejected(t.Context(), vault.PutRequest{NZB: doc})
	c.rejected.mu.Lock()
	queued, dropped := len(c.rejected.queue), c.rejected.dropped
	c.rejected.mu.Unlock()
	if queued != 0 || dropped != 1 {
		t.Fatalf("queued %d dropped %d while a document of half the bound is written, want the second dropped", queued, dropped)
	}
}

// Closing stops the keepers of every client of one cache writer at one
// shared deadline: writes still running are cancelled and joined before
// close returns.
func TestRejectedKeepersStopAtOneDeadline(t *testing.T) {
	g := &rejectedKeepers{}
	var held []heldVault
	for range 3 {
		lib, err := vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: store.OpenTest(t)})
		if err != nil {
			t.Fatal(err)
		}
		h := heldVault{Store: lib, gate: make(chan struct{}), started: make(chan struct{}, 64), running: new(atomic.Int32)}
		c := New(testConfig("https://idx.invalid"), nil, Options{Vault: h, keepers: g})
		c.keepRejected(t.Context(), vault.PutRequest{NZB: []byte(unplayableSparseNZB)})
		c.keepRejected(t.Context(), vault.PutRequest{NZB: []byte(unplayableSparseNZB)})
		<-h.started
		held = append(held, h)
	}
	// The deadline has passed when close starts: the running writes are
	// cancelled at once, and close returns once they have ended. A close
	// that waited for the writes without cancelling them would never
	// return.
	deadline := make(chan struct{})
	close(deadline)
	g.close(deadline)
	for i, h := range held {
		if n := h.running.Load(); n != 0 {
			t.Fatalf("client %d: %d rejected writes still running after close", i, n)
		}
	}
}

// Writes that do not return on cancel never hold close for good, and the
// grace after the cancel is spent once for all clients, not once each.
func TestRejectedKeeperCloseIsBoundedWhenAWriteIgnoresCancel(t *testing.T) {
	g := &rejectedKeepers{}
	gate := make(chan struct{})
	t.Cleanup(func() { close(gate) })
	for range 3 {
		lib, err := vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: store.OpenTest(t)})
		if err != nil {
			t.Fatal(err)
		}
		c := New(testConfig("https://idx.invalid"), nil, Options{Vault: gatedVault{Store: lib, gate: gate}, keepers: g})
		c.keepRejected(t.Context(), vault.PutRequest{NZB: []byte(unplayableSparseNZB)})
	}
	var graces int
	g.grace = func() <-chan time.Time {
		graces++
		ch := make(chan time.Time)
		close(ch) // the grace runs out at once
		return ch
	}
	deadline := make(chan struct{})
	close(deadline)
	g.close(deadline)
	// Three writes still running past the grace: it was waited once, not
	// once per client.
	if graces != 1 {
		t.Fatalf("%d grace waits for three clients, want 1", graces)
	}
}
