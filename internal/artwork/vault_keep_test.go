package artwork

import (
	"context"
	"testing"
	"time"
)

// Keeping an image a request served never waits on the SQLite writer: the
// vault loop writes the promotion. Behind a long catalogue write chunk that
// wait held every Plex poster, and its pool connection, for seconds.
func TestKeptUseDoesNotWaitOnTheWriter(t *testing.T) {
	db := artworkTestDB(t)
	im := NewImages(ImagesOptions{Database: db, Node: "test", PackDir: t.TempDir()})
	defer im.Close()
	<-im.vault.initialized
	const key = "poster/kept-later"
	if err := im.vault.put(context.Background(), artworkKey(key), []byte("poster bytes"), "image/jpeg", false, time.Now(), false); err != nil {
		t.Fatal(err)
	}

	// Hold the writer the way a catalogue chunk does.
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE artwork_entries SET used=used WHERE node=?`, "test"); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		im.recordVaultUse(WithKeptArtwork(context.Background()), key)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		_ = tx.Rollback()
		t.Fatal("a kept use waited on the writer")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	im.Close() // the vault loop writes queued promotions before it exits
	var kept bool
	if err := db.QueryRow(`SELECT kept FROM artwork_entries WHERE node=? AND key=?`, "test", artworkKey(key)).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !kept {
		t.Fatal("the queued promotion was not written")
	}
}

// A promotion batch that cannot be written goes back on the queue instead
// of being lost, and the next flush writes it.
func TestFailedKeepFlushRequeuesItsKeys(t *testing.T) {
	db := artworkTestDB(t)
	im := NewImages(ImagesOptions{Database: db, Node: "test", PackDir: t.TempDir()})
	defer im.Close()
	<-im.vault.initialized
	keys := []string{artworkKey("poster/a"), artworkKey("poster/b")}
	for _, key := range keys {
		if err := im.vault.put(context.Background(), key, []byte("poster bytes"), "image/jpeg", false, time.Now(), false); err != nil {
			t.Fatal(err)
		}
	}
	// A private store over the same entries, with no loop draining its queue.
	v := &packStore{db: db, node: "test", keeps: make(chan string, 8), log: im.vault.log}
	for _, key := range keys {
		v.keeps <- key
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := v.flushKeeps(canceled); err == nil {
		t.Fatal("a failed flush reported success")
	}
	if len(v.keeps) != len(keys) {
		t.Fatalf("%d of %d promotions back on the queue", len(v.keeps), len(keys))
	}
	if err := v.flushKeeps(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		var kept bool
		if err := db.QueryRow(`SELECT kept FROM artwork_entries WHERE node=? AND key=?`, "test", key).Scan(&kept); err != nil {
			t.Fatal(err)
		}
		if !kept {
			t.Fatal("requeued promotion not written", key)
		}
	}
}
