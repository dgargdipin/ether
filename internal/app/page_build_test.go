package app

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestAwaitIdleLetsClientsGoFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var busy atomic.Bool
		busy.Store(true)
		time.AfterFunc(5*time.Second, func() { busy.Store(false) })
		start := time.Now()
		if err := awaitIdle(t.Context(), busy.Load); err != nil || time.Since(start) < 5*time.Second {
			t.Errorf("went on after %s: %v", time.Since(start), err)
		}
		busy.Store(true)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if awaitIdle(ctx, busy.Load) == nil {
			t.Error("a stop did not end the wait")
		}
	})
}
