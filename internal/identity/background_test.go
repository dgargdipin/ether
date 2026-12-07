package identity

import (
	"database/sql"
	"testing"
	"testing/synctest"
)

func TestCloseDrainsBackgroundWritesForStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := new(sql.DB)
		stop := TrackBackgroundWrites(db)
		writes := backgroundFor(db)
		release := make(chan struct{})
		if !writes.start(func() { <-release }) {
			t.Fatal("the store rejected work before shutdown")
		}
		done := make(chan struct{})
		go func() {
			stop()
			close(done)
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Error("shutdown returned while a writer was active")
		default:
		}
		if writes.start(func() {}) {
			t.Error("shutdown admitted another writer")
		}
		close(release)
		<-done
	})
}
