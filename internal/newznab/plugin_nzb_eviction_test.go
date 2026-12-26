package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

type heldPluginDescriptorVault struct {
	vault.Store
	startOnce      sync.Once
	putStarted     chan struct{}
	releasePut     chan struct{}
	committed      func()
	holdQueuedOnly bool
	fail           bool
}

func (v *heldPluginDescriptorVault) Hold(ids ...string) func() { return vault.Hold(v.Store, ids...) }

func (v *heldPluginDescriptorVault) Put(ctx context.Context, req vault.PutRequest) (vault.Key, error) {
	// The playback queue carries the originating grab's fetch record. The
	// plugin's inline persistence uses its own request context.
	if !v.holdQueuedOnly || fetchRecordFrom(ctx) != nil {
		v.startOnce.Do(func() { close(v.putStarted) })
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-v.releasePut:
		}
	}
	if v.fail {
		return "", errors.New("synthetic vault write failure")
	}
	key, err := v.Store.Put(ctx, req)
	if err == nil {
		v.committed()
	}
	return key, err
}

func TestPluginPlaybackWaitsForDurableNativeNZB(t *testing.T) {
	wantDoc, err := nzb.Parse([]byte(fakeNZB))
	if err != nil {
		t.Fatal(err)
	}
	want := vault.ContentKey(wantDoc)
	matches := func(data []byte) bool {
		doc, err := nzb.Parse(data)
		return err == nil && vault.ContentKey(doc) == want
	}
	for _, name := range []string{"first play", "write fails", "canceled then replayed", "joins queued movie write", "movie shares failing plugin write"} {
		t.Run(name, func(t *testing.T) {
			const indexer = "fixture-indexer"
			joinsQueued := name == "joins queued movie write"
			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			var wireGrabs atomic.Int32
			wireStarted, releaseWire := make(chan struct{}), make(chan struct{})
			releaseHTTP := sync.OnceFunc(func() { close(releaseWire) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("t") {
				case "caps":
					fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/></searching></caps>`)
				case "get":
					grab := wireGrabs.Add(1)
					if name == "movie shares failing plugin write" && grab == 1 {
						close(wireStarted)
						<-releaseWire
					}
					fmt.Fprint(w, fakeNZB)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			t.Cleanup(releaseHTTP)
			db := store.OpenTest(t)
			if joinsQueued && store.DialectOf(db) != store.SQLite {
				t.Skip("ordinary PostgreSQL playback already commits before releasing its grab")
			}
			lib, err := vault.Open(ctx, vault.Options{DB: db, Dir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			sealer, err := config.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			durable := make(chan struct{})
			wrapped := &heldPluginDescriptorVault{
				Store: lib, putStarted: make(chan struct{}), releasePut: make(chan struct{}),
				committed: sync.OnceFunc(func() { close(durable) }), holdQueuedOnly: joinsQueued,
				fail: name == "write fails" || name == "movie shares failing plugin write",
			}
			m := NewManager(db, []config.Indexer{{ID: indexer, Name: "Fixture", URL: server.URL, Enabled: true}},
				Options{Vault: wrapped, PluginReferences: sealer})
			t.Cleanup(m.Close)
			release := sync.OnceFunc(func() { close(wrapped.releasePut) })
			t.Cleanup(release)
			waitForHeldPut := func() {
				t.Helper()
				select {
				case <-wrapped.putStarted:
				case <-time.After(5 * time.Second):
					t.Fatal("descriptor write did not start")
				}
			}
			hint := core.Release{IndexerID: indexer, GUID: "fixture", Protocol: core.ProtocolUsenet}
			if joinsQueued {
				movie := hint
				movie.ID = releaseID(indexer, movie.GUID, "")
				if payload, err := m.FetchNZB(ctx, movie); err != nil || string(payload) != fakeNZB {
					t.Fatalf("ordinary movie grab failed while queuing persistence: %v", err)
				}
				waitForHeldPut()
			}
			type result struct {
				data []byte
				ref  string
				err  error
			}
			done := make(chan result, 1)
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() {
				data, ref, err := m.RequestPluginNZB(callCtx, "", hint)
				done <- result{data, ref, err}
			}()
			wait := func() result {
				t.Helper()
				select {
				case got := <-done:
					return got
				case <-time.After(5 * time.Second):
					t.Fatal("plugin descriptor request did not finish")
					return result{}
				}
			}
			if name == "movie shares failing plugin write" {
				select {
				case <-wireStarted:
				case <-time.After(5 * time.Second):
					t.Fatal("plugin grab did not reach the indexer")
				}
				movie := hint
				movie.ID = releaseID(indexer, movie.GUID, "")
				movieDone := make(chan result, 1)
				go func() {
					data, err := m.FetchNZB(callCtx, movie)
					movieDone <- result{data: data, err: err}
				}()
				client := m.Clients()[0]
				deadline := time.Now().Add(5 * time.Second)
				for {
					client.nzbFlightMu.Lock()
					flight := client.nzbFlights[movie.ID]
					shared := flight != nil && flight.readers == 2
					client.nzbFlightMu.Unlock()
					if shared {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("movie did not join the outstanding plugin grab")
					}
					time.Sleep(time.Millisecond)
				}
				releaseHTTP()
				if store.DialectOf(db) != store.SQLite {
					release()
				}
				select {
				case got := <-movieDone:
					if got.err != nil || !matches(got.data) {
						t.Fatalf("movie lost the shared payload: bytes=%d, err=%v", len(got.data), got.err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("ordinary movie request did not finish")
				}
				release()
			}
			if !joinsQueued {
				waitForHeldPut()
			}
			var got result
			if joinsQueued {
				got = wait()
				if got.err == nil {
					select {
					case <-durable:
					default:
						t.Fatal("plugin descriptor returned before its inline write committed")
					}
				}
			} else if name == "movie shares failing plugin write" {
				got = wait()
			} else {
				select {
				case early := <-done:
					t.Fatalf("descriptor returned before commit: bytes=%d, ref=%t, err=%v", len(early.data), early.ref != "", early.err)
				case <-time.After(50 * time.Millisecond):
				}
				if name == "canceled then replayed" {
					cancel()
					abandoned := wait()
					if !errors.Is(abandoned.err, context.Canceled) || abandoned.data != nil || abandoned.ref != "" {
						t.Fatalf("canceled request supplied playable bytes or a reference: %+v", abandoned)
					}
					release()
					select {
					case <-durable:
					case <-time.After(5 * time.Second):
						t.Fatal("shared grab did not finish saving the descriptor")
					}
					got.data, got.ref, got.err = m.RequestPluginNZB(ctx, "", hint)
				} else {
					release()
					got = wait()
				}
			}
			if name == "write fails" || name == "movie shares failing plugin write" {
				if !errors.Is(got.err, core.ErrSourceUnavailable) || got.data != nil || got.ref != "" || wireGrabs.Load() != 1 {
					t.Fatalf("failed write: bytes=%d, ref=%t, grabs=%d, err=%v", len(got.data), got.ref != "", wireGrabs.Load(), got.err)
				}
				return
			}
			if got.err != nil || got.ref == "" || !matches(got.data) {
				t.Fatalf("durable descriptor: bytes=%d, ref=%t, err=%v", len(got.data), got.ref != "", got.err)
			}
			id, _ := m.PluginReleaseIndexer(ctx, core.Release{NZBRef: got.ref})
			replay, _, err := m.RequestPluginNZB(ctx, got.ref, core.Release{})
			if id != indexer || err != nil || !matches(replay) || wireGrabs.Load() != 1 {
				t.Fatalf("stored descriptor: owner=%q, bytes=%d, grabs=%d, err=%v", id, len(replay), wireGrabs.Load(), err)
			}
		})
	}
}

type evictingEntryVault struct {
	vault.Store
	onEntry func(context.Context, vault.Key)
	once    sync.Once
}

func (v *evictingEntryVault) Hold(ids ...string) func() {
	return vault.Hold(v.Store, ids...)
}

func (v *evictingEntryVault) Entry(ctx context.Context, key vault.Key) (vault.Entry, error) {
	if v.onEntry != nil {
		v.once.Do(func() { v.onEntry(ctx, key) })
	}
	return v.Store.Entry(ctx, key)
}

func TestRequestPluginNZBInFlightProtectedFromConcurrentEviction(t *testing.T) {
	ctx := t.Context()
	const nzbA = `<nzb><file subject="InFlight.flac"><groups><group>test</group></groups><segments><segment bytes="100" number="1">inflight@test</segment></segments></file></nzb>`
	const nzbB = `<nzb><file subject="Concurrent.flac"><groups><group>test</group></groups><segments><segment bytes="100" number="1">concurrent@test</segment></segments></file></nzb>`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("t") {
		case "caps":
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/></searching></caps>`)
		case "get":
			fmt.Fprint(w, nzbA)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db := store.OpenTest(t)
	lib, err := vault.Open(ctx, vault.Options{DB: db, Dir: t.TempDir(), CapBytes: 1})
	if err != nil {
		t.Fatal(err)
	}

	var concurrentPutErr error
	wrapped := &evictingEntryVault{
		Store: lib,
		onEntry: func(callCtx context.Context, _ vault.Key) {
			// Simulate a concurrent grab writing another NZB under a 1-byte cap
			// while RequestPluginNZB is still verifying its own just-grabbed NZB.
			_, concurrentPutErr = lib.Put(callCtx, vault.PutRequest{
				Release: core.Release{ID: "other-rel", IndexerID: "test-indexer"},
				NZB:     []byte(nzbB),
			})
		},
	}

	mgr := NewManager(db, []config.Indexer{{ID: "test-indexer", Name: "Test", URL: server.URL, Enabled: true}},
		Options{Vault: wrapped, PluginReferences: sealer})
	t.Cleanup(mgr.Close)

	body, storeRef, err := mgr.RequestPluginNZB(ctx, "", core.Release{
		IndexerID: "test-indexer",
		GUID:      "inflight-guid",
	})
	if concurrentPutErr != nil {
		t.Fatalf("concurrent Put failed: %v", concurrentPutErr)
	}
	if err != nil {
		t.Fatalf("in-flight RequestPluginNZB failed under concurrent 1-byte cap eviction: %v", err)
	}
	if storeRef == "" || !strings.Contains(string(body), "InFlight.flac") {
		t.Fatalf("unexpected RequestPluginNZB result: ref=%q len=%d", storeRef, len(body))
	}
}

func TestPluginNZBUsesNextIndexerAfterGrabBudgetRefusal(t *testing.T) {
	ctx := t.Context()
	primary, alternate := newFakeIndexer(t, ""), newFakeIndexer(t, "")
	first, second := testConfig(primary.server.URL), testConfig(alternate.server.URL)
	first.ID, first.Name, first.DailyGrabs, first.Priority = "atlas", "Atlas", 1, 1
	second.ID, second.Name, second.Priority = "beacon", "Beacon", 2
	db := store.OpenTest(t)
	lib, err := vault.Open(ctx, vault.Options{DB: db, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(db, []config.Indexer{second, first}, Options{Vault: lib, PluginReferences: sealer})
	t.Cleanup(m.Close)
	results, err := m.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: "The Signal", Year: 1999})
	if err != nil || len(results) == 0 || results[0].IndexerID != first.ID || len(results[0].Fallbacks) == 0 {
		t.Fatalf("expected the priority-ordered copies, got %v, %v", results, err)
	}
	if err := m.Clients()[0].reserve(ctx, "grab"); err != nil {
		t.Fatal(err)
	}
	refs, _ := m.PluginReleaseReferences(ctx, results[:1])
	nzb, ref, err := m.RequestPluginNZB(ctx, refs[0], core.Release{})
	if err != nil || ref == "" || string(nzb) != fakeNZB {
		t.Fatalf("alternate copy: ref=%q bytes=%d err=%v", ref, len(nzb), err)
	}
	id, _ := m.PluginReleaseIndexer(ctx, core.Release{Protocol: core.ProtocolUsenet, NZBRef: ref})
	if id != second.ID {
		t.Fatalf("grab came from %q, want %q", id, second.ID)
	}
}
