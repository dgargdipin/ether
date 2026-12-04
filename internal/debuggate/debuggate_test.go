package debuggate

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
)

func TestConcurrentSetAndEnabled(t *testing.T) {
	t.Cleanup(func() { Set(nil) })
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 1000 {
			Set(func(context.Context) bool { return false })
			Set(nil)
		}
	})
	wg.Go(func() {
		for range 1000 {
			Enabled(ctx, log)
		}
	})
	wg.Wait()
}
