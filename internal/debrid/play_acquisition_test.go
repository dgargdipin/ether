package debrid

import (
	"context"
	"database/sql"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPlayClaimError(t *testing.T) {
	// An empty database fails the claim independently of the request context.
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := clusterNodeSvc(t, db, clusterbus.NewHub().Node("one"), newFakeProvider("realdebrid", newMediaServer(t, 1024), movieFiles(1024)), time.Now)
	e := s.active()[0]
	if _, _, err := s.claimAdd(core.WithKeepAdd(t.Context()), e, testHash); err == nil {
		t.Fatal("Keep dispatched without a claim")
	}
	id, release, err := s.claimAdd(core.WithExplicitPlay(t.Context()), e, testHash)
	defer release()
	if err != nil || id != "" {
		t.Fatal("Play did not proceed unclaimed", id, err)
	}
}

func TestPlayParallelAcquisition(t *testing.T) {
	for _, kind := range []string{config.DebridDebridge, config.DebridTorrin} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &accountPacer{kind: kind}
				gate := make(chan struct{})
				var arrived atomic.Int32
				acquire := func(context.Context, AcquireRequest) (*Acquired, error) {
					arrived.Add(1)
					<-gate
					return &Acquired{}, nil
				}
				run := func() {
					_, err := p.acquireUnderHash(core.WithExplicitPlay(t.Context()), AcquireRequest{InfoHash: testHash}, acquire)
					if err != nil {
						t.Error(err)
					}
				}
				go run()
				synctest.Wait()
				go run()
				synctest.Wait()
				if arrived.Load() != 2 {
					t.Error("Play serialized behind another Play")
				}
				close(gate)
				synctest.Wait()
			})
		})
	}
}

func TestPlayReconcilerLostClaim(t *testing.T) {
	db := store.OpenTest(t)
	_, err := db.Exec(`INSERT INTO debrid_torrents(provider_id,info_hash,torrent_id,cached,checked_at,claimed_by,claimed_at) VALUES ('rd',?,'',1,0,'sent/keep/a',?)`, testHash, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	prov := newFakeProvider("realdebrid", newMediaServer(t, 1024), movieFiles(1024))
	prov.cached[testHash] = true
	prov.acqDelay = 1
	prov.sleep = func(time.Duration) {
		res, err := db.Exec(`UPDATE debrid_torrents SET claimed_by='other', torrent_id='newer' WHERE info_hash=? AND claimed_by LIKE 'reconcile/%'`, testHash)
		if err != nil {
			t.Error(err)
			return
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			t.Error("no reconciler", err)
		}
	}
	s := clusterNodeSvc(t, db, clusterbus.NewHub().Node("two"), prov, time.Now)
	if _, err := s.Acquire(core.WithExplicitPlay(t.Context()), keepRelease()); err != nil {
		t.Fatal("lost claim rejected playable result", err)
	}
	var id string
	if err := db.QueryRow(`SELECT torrent_id FROM debrid_torrents WHERE info_hash=?`, testHash).Scan(&id); err != nil || id != "newer" {
		t.Fatal("overwrote replacement", id, err)
	}
}
