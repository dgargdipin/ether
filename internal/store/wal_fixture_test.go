package store

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// Leave enough room for a bulk turn to cross the serving threshold and
// reclaim the WAL. A fixture writer must stop if two such turns' worth
// remain on disk instead of letting a stuck fixture fill the volume.
const fixtureWALLimit = 2 * journalSizeLimit

func checkFixtureWAL(path string) error {
	bytes, err := measureWAL(path)
	if err != nil {
		return fmt.Errorf("measure fixture WAL: %w", err)
	}
	if bytes > fixtureWALLimit {
		return fmt.Errorf("fixture WAL %s reached %d bytes, above the %d-byte limit", path, bytes, fixtureWALLimit)
	}
	return nil
}

func runFixtureCheckpointer(t *testing.T, db *sql.DB) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunCheckpointer(t.Context(), db, nil, func(err error) {
			t.Errorf("checkpoint: %v", err)
		})
	}()
	t.Cleanup(func() { <-done })
}

func fixtureWriterContext(t *testing.T) (context.Context, context.CancelCauseFunc) {
	t.Helper()
	ctx := t.Context()
	// Let the writer return and the fixture close its files before the Go
	// test alarm panics and skips cleanup.
	if deadline, ok := t.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-5*time.Second))
		t.Cleanup(cancel)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	t.Cleanup(func() { cancel(nil) })
	return ctx, cancel
}
