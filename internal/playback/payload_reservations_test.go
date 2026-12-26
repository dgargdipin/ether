package playback

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestWALPayloadReservationAndEarlyReleaseWithWriterHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		db, err := store.Open(ctx, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		p, err := openPayloadStore(ctx, db, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.close)
		if !p.asyncReservations {
			t.Skip("requires a local data directory with SQLite WAL and reliable locks")
		}
		writer, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback()

		admit, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		playing, err := p.reserve(admit, 1, "plex", "tv", "playing", nzbHash([]byte("playing")), "source-open")
		if err != nil {
			t.Fatal(err)
		}
		stopped, err := p.reserve(admit, 1, "plex", "tv", "stopped", nzbHash([]byte("stopped")), "source-open")
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(p.dir, stopped.hash+".nzb")
		if err := os.WriteFile(path, []byte("stopped"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := p.releaseSourceLater(admit, stopped, 0, nil); !errors.Is(err, errPayloadQueued) {
			t.Fatalf("last source release while writer is held = %v", err)
		}
		retired := make(chan struct{})
		p.queueReleaseAfter(stopped, func() { close(retired) })
		if n := payloadRows(t, p, "playback_payload_owners", p.incarnation); n != 0 {
			t.Fatalf("owners became durable under a held writer: %d", n)
		}
		if err := writer.Rollback(); err != nil {
			t.Fatal(err)
		}
		flush, stop := context.WithTimeout(ctx, 10*time.Second)
		defer stop()
		select {
		case <-playing.state.anchor.reservation.done:
		case <-flush.Done():
			t.Fatal("active reservation did not persist")
		}
		select {
		case <-retired:
		case <-flush.Done():
			t.Fatal("pending release did not settle")
		}
		if n := payloadRows(t, p, "playback_payload_owners", p.incarnation); n != 1 {
			t.Fatalf("owners after release = %d, want the active source only", n)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("released payload still present: %v", err)
		}
		if err := p.release(flush, playing); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPlaybackPreparingPreservesDatabaseContention(t *testing.T) {
	busy := errors.New("database is locked (SQLITE_BUSY)")
	for _, err := range []error{busy, preparingOpen(busy), fmt.Errorf("open failed: %w: %w", errPayloadCommitUnknown, busy)} {
		if !transientDatabaseOpen(err) {
			t.Errorf("writer contention lost in %v", err)
		}
	}
	for _, err := range []error{context.DeadlineExceeded, core.ErrPreparing, errors.Join(busy, core.ErrArticleMissing)} {
		if transientDatabaseOpen(err) {
			t.Errorf("unrelated failure treated as writer contention: %v", err)
		}
	}
}
