package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"

	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

// runBackgroundSync runs the catalogue sync's list phases (syncbench) on the
// served copy's database from this process while replay runs requests, and
// stops replay when the sync ends. The server's own writers queue at
// SQLite's lock, not at this process's write gate, so a request that writes
// waits at least as long as it would behind the server's own sync.
func runBackgroundSync(ctx context.Context, path string, titles int, replay func(context.Context)) (string, error) {
	db, err := store.OpenPath(ctx, path)
	if err != nil {
		return "", err
	}
	defer db.Close()
	replayCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		replay(replayCtx)
	}()
	phases, err := perfharness.RunSyncBench(ctx, db, perfharness.SyncBenchConfig{
		Titles: titles, Seed: 7, Path: path, ListOnly: true,
		Log: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
	})
	stop()
	<-done
	var b bytes.Buffer
	perfharness.WriteSyncBench(&b, phases)
	return "\n\n" + b.String(), err
}
