package newznab

import (
	"errors"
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

const (
	unplayableSparseNZB     = `<nzb><file subject="Movie.2020.1080p.mkv" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">s1@x</segment><segment bytes="500" number="90">s90@x</segment></segments></file></nzb>`
	unplayableExecutableNZB = `<nzb><file subject="Movie.2020.1080p.exe" poster="A"><groups><group>g</group></groups><segments><segment bytes="500" number="1">e1@x</segment><segment bytes="500" number="2">e2@x</segment></segments></file></nzb>`
)

type fetchResult struct {
	err   string // "" or the sentinel the error matches
	body  bool
	grabs int64 // indexer downloads so far
}

// Fetching an NZB that cannot be played downloads it once; later fetches get
// the first answer from the kept document. Before the vault answered known
// releases, every fetch here downloaded again and the answers varied by path
// (sparse: bytes, "payload missing", bytes; executable queued: bytes each
// time).
func TestUnplayableNZBIsDownloadedOnce(t *testing.T) {
	cases := []struct {
		name, body string
		path       string // direct: no database; sync: SQLite, not playback; queued: SQLite playback
		want       [3]fetchResult
	}{
		{"sparse direct", unplayableSparseNZB, "direct", [3]fetchResult{{"", true, 1}, {"", true, 1}, {"", true, 1}}},
		{"sparse sync", unplayableSparseNZB, "sync", [3]fetchResult{{"", true, 1}, {"", true, 1}, {"", true, 1}}},
		{"sparse queued", unplayableSparseNZB, "queued", [3]fetchResult{{"", true, 1}, {"", true, 1}, {"", true, 1}}},
		{"executable direct", unplayableExecutableNZB, "direct", [3]fetchResult{{"not media", false, 1}, {"not media", false, 1}, {"not media", false, 1}}},
		{"executable sync", unplayableExecutableNZB, "sync", [3]fetchResult{{"not media", false, 1}, {"not media", false, 1}, {"not media", false, 1}}},
		{"executable queued", unplayableExecutableNZB, "queued", [3]fetchResult{{"", true, 1}, {"not media", false, 1}, {"not media", false, 1}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, lib := runUnplayableFetches(t, tc.body, tc.path)
			if got != tc.want {
				t.Fatalf("fetches = %+v, want %+v", got, tc.want)
			}
			// Nothing a playable read path uses names the release.
			if key, found, err := lib.ByAlias(t.Context(), "idx1", "r1"); found || err != nil {
				t.Fatalf("alias resolves to %q, %v", key, err)
			}
		})
	}
}

func runUnplayableFetches(t *testing.T, body, path string) ([3]fetchResult, vault.Store) {
	t.Helper()
	var grabs atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grabs.Add(1)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	ctx := t.Context()
	vaultDB := store.OpenTest(t)
	lib, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: vaultDB})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	opts := Options{Vault: lib, Now: func() time.Time { return now }}
	var c *Client
	if path == "direct" {
		c = New(testConfig(server.URL), nil, opts)
	} else {
		db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		c = New(testConfig(server.URL), db, opts)
		t.Cleanup(c.cacheWriter.close)
	}
	if path == "queued" {
		ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
	}
	rel := core.Release{ID: "r1", GUID: "g1", Name: "Movie.2020.1080p", NZBURL: server.URL + "/nzb?id=g1"}
	var out [3]fetchResult
	for i := range out {
		if i == 2 {
			now = now.Add(6 * time.Minute)
		}
		b, err := c.FetchNZB(ctx, rel)
		out[i] = fetchResult{err: fetchErrName(err), body: len(b) > 0, grabs: grabs.Load()}
		if c.cacheWriter != nil {
			waitPayloadWrites(t, c.cacheWriter)
		}
		waitRejectedKeeps(t, c)
	}
	return out, lib
}

func fetchErrName(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, vault.ErrPayloadMissing):
		return "payload missing"
	case errors.Is(err, core.ErrNotMediaFile):
		return "not media"
	case errors.Is(err, core.ErrReleaseRejected):
		return "rejected"
	}
	return err.Error()
}

// waitPayloadWrites waits until the writer has stored every queued payload.
func waitPayloadWrites(t *testing.T, w *searchCacheWriter) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		w.mu.Lock()
		idle := len(w.nzbs) == 0 && w.idle == nil
		w.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("payload writer did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitRejectedKeeps waits until the client has kept every queued rejected
// document.
func waitRejectedKeeps(t *testing.T, c *Client) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.rejected.mu.Lock()
		idle := c.rejected.idle == nil && len(c.rejected.queue) == 0
		c.rejected.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("rejected documents were not kept")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
