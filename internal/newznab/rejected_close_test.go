package newznab

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// playbackHeldVault holds the plain store of a queued playback payload until
// released; puts that keep a rejected record go through, counted.
type playbackHeldVault struct {
	vault.Store
	gate    chan struct{}
	waiting chan struct{}
	kept    *atomic.Int32
}

func (h playbackHeldVault) Put(ctx context.Context, req vault.PutRequest) (vault.Key, error) {
	if req.KeepRejected {
		h.kept.Add(1)
		return h.Store.Put(ctx, req)
	}
	h.waiting <- struct{}{}
	<-h.gate
	return h.Store.Put(ctx, req)
}

type closeFixture struct {
	m      *Manager
	lib    vault.Store
	dir    string // the vault's, to open it again after Close
	vdb    *sql.DB
	held   playbackHeldVault
	server *httptest.Server
}

func newCloseFixture(t *testing.T, body string, hold func(vault.Store) vault.Store) closeFixture {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
	t.Cleanup(server.Close)
	ctx := t.Context()
	db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	dir, vdb := t.TempDir(), store.OpenTest(t)
	lib, err := vault.Open(ctx, vault.Options{Dir: dir, DB: vdb})
	if err != nil {
		t.Fatal(err)
	}
	f := closeFixture{lib: lib, dir: dir, vdb: vdb, server: server, held: playbackHeldVault{Store: lib, gate: make(chan struct{}), waiting: make(chan struct{}, 8), kept: new(atomic.Int32)}}
	var v vault.Store = f.held
	if hold != nil {
		v = hold(lib)
	}
	f.m = NewManager(db, []config.Indexer{testConfig(server.URL)}, Options{Vault: v})
	return f
}

func (f closeFixture) client() *Client {
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	return f.m.clients[0]
}

func (f closeFixture) playbackFetch(t *testing.T) {
	t.Helper()
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	_, _ = f.client().FetchNZB(ctx, core.Release{ID: "r1", GUID: "g1", Name: "Movie.2020.1080p", NZBURL: f.server.URL + "/nzb?id=g1"})
}

func (f closeFixture) kept(t *testing.T) bool {
	t.Helper()
	o, found, err := f.lib.(vault.OutcomeReader).OutcomeByAlias(context.Background(), "idx1", "r1")
	if err != nil {
		t.Fatal(err)
	}
	return found && o.State == vault.OutcomeRejected
}

// Shutdown drains in producer order: an unplayable playback payload still
// queued when Close starts is stored, handed to the rejected keeper and kept
// before the keepers close.
func TestManagerCloseKeepsQueuedUnplayablePlayback(t *testing.T) {
	for _, body := range []string{unplayableSparseNZB, unplayableExecutableNZB} {
		t.Run(map[string]string{unplayableSparseNZB: "sparse", unplayableExecutableNZB: "executable"}[body], func(t *testing.T) {
			f := newCloseFixture(t, body, nil)
			f.playbackFetch(t)
			<-f.held.waiting // the queued payload is being stored
			closed := make(chan struct{})
			go func() {
				f.m.Close()
				close(closed)
			}()
			w := f.m.opts.cacheWriter
			for {
				w.mu.Lock()
				closing := w.closed
				w.mu.Unlock()
				if closing {
					break
				}
				time.Sleep(time.Millisecond)
			}
			close(f.held.gate)
			<-closed
			if !f.kept(t) {
				t.Fatalf("unplayable playback payload queued at Close was not kept (keeps %d)", f.held.kept.Load())
			}
			// What Close kept is there for the next start: a vault opened
			// afresh reads the record and its payload.
			reopened, err := vault.Open(context.Background(), vault.Options{Dir: f.dir, DB: f.vdb})
			if err != nil {
				t.Fatal(err)
			}
			o, found, err := reopened.(vault.OutcomeReader).OutcomeByAlias(context.Background(), "idx1", "r1")
			if err != nil || !found || o.State != vault.OutcomeRejected {
				t.Fatalf("after reopening: %+v found=%v err=%v", o, found, err)
			}
			if _, err := reopened.(vault.OutcomeReader).RejectedRecord(context.Background(), o.Key); err != nil {
				t.Fatalf("payload after reopening: %v", err)
			}
		})
	}
}

// A client removed by a reload keeps the payloads it already accepted, and
// Close still cancels and joins its rejected writer.
func TestRemovedIndexerRejectedKeeperIsOwnedUntilClose(t *testing.T) {
	t.Run("payload queued at removal is kept", func(t *testing.T) {
		f := newCloseFixture(t, unplayableSparseNZB, nil)
		t.Cleanup(f.m.Close)
		f.playbackFetch(t)
		<-f.held.waiting
		c := f.client()
		f.m.Reload(nil)
		close(f.held.gate)
		deadline := time.Now().Add(10 * time.Second)
		for !f.kept(t) {
			if time.Now().After(deadline) {
				t.Fatal("payload accepted before the indexer was removed was not kept")
			}
			time.Sleep(5 * time.Millisecond)
		}
		waitRejectedKeeps(t, c)
	})
	for _, reload := range []string{"removed", "retained"} {
		t.Run("writer joined at Close, "+reload, func(t *testing.T) {
			var running *atomic.Int32
			var started chan struct{}
			f := newCloseFixture(t, unplayableSparseNZB, func(lib vault.Store) vault.Store {
				h := heldVault{Store: lib, gate: make(chan struct{}), started: make(chan struct{}, 8), running: new(atomic.Int32)}
				running, started = h.running, h.started
				t.Cleanup(func() { close(h.gate) })
				return h
			})
			f.playbackFetch(t)
			<-started // the rejected write is running
			if reload == "removed" {
				f.m.Reload(nil)
			} else {
				f.m.Reload([]config.Indexer{testConfig(f.server.URL)})
			}
			f.m.Close()
			if n := running.Load(); n != 0 {
				t.Fatalf("%d rejected writes still running after Close", n)
			}
		})
	}
}
