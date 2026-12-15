package newznab

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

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
