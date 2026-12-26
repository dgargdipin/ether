package newznab

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// keepHeldVault holds the put that keeps a rejected record until released.
type keepHeldVault struct {
	vault.Store
	gate, waiting chan struct{}
}

func (h keepHeldVault) Put(ctx context.Context, req vault.PutRequest) (vault.Key, error) {
	if req.KeepRejected {
		h.waiting <- struct{}{}
		<-h.gate
	}
	return h.Store.Put(ctx, req)
}

// Close settles the download record of an unplayable document still being
// handled when it starts, exactly once and with the vault's verdict and key,
// also for a client a reload removed first: a playback payload still queued
// for the vault, and a grab (stored at once) whose rejected copy is still
// being kept.
func TestManagerCloseSettlesFetchRecords(t *testing.T) {
	for _, body := range []struct{ xml, reason string }{
		{unplayableSparseNZB, vault.RejectSparse},
		{unplayableExecutableNZB, vault.RejectExecutable},
	} {
		for _, path := range []string{"playback", "grab"} {
			for _, reload := range []string{"kept", "removed"} {
				t.Run(body.reason+" "+path+" "+reload, func(t *testing.T) {
					var keep keepHeldVault
					var hold func(vault.Store) vault.Store
					if path == "grab" {
						hold = func(lib vault.Store) vault.Store {
							keep = keepHeldVault{Store: lib, gate: make(chan struct{}), waiting: make(chan struct{}, 1)}
							return keep
						}
					}
					f := newCloseFixture(t, body.xml, hold)
					if path == "grab" {
						_, _ = f.client().FetchNZB(t.Context(), core.Release{ID: "r1", GUID: "g1", Name: "Movie.2020.1080p", NZBURL: f.server.URL + "/nzb?id=g1"})
						<-keep.waiting // the rejected copy is being kept
						f.held.gate = keep.gate
					} else {
						f.playbackFetch(t)
						<-f.held.waiting // the queued payload is being stored
					}
					if reload == "removed" {
						f.m.Reload(nil)
					}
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
					rows, err := f.m.db.QueryContext(t.Context(), `SELECT outcome,vault_key FROM newznab_fetches`)
					if err != nil {
						t.Fatal(err)
					}
					defer rows.Close()
					var got []string
					for rows.Next() {
						var outcome, key string
						if err := rows.Scan(&outcome, &key); err != nil {
							t.Fatal(err)
						}
						got = append(got, outcome+" "+key)
					}
					if len(got) != 1 || !strings.HasPrefix(got[0], fetchRejected+body.reason+" "+vault.RejectedKeyPrefix+body.reason+":") {
						t.Fatalf("records after Close: %q, want one %s%s with its rejected key", got, fetchRejected, body.reason)
					}
					if n := w.fetches.dropped.Load(); n != 0 {
						t.Fatalf("%d records dropped at Close, want none", n)
					}
				})
			}
		}
	}
}
