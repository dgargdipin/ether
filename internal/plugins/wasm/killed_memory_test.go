package wasm

import (
	"context"
	"encoding/json"
	"runtime"
	"sync"
	"testing"
	"time"
)

// An instance killed at its deadline or by its caller, in its own code or
// while the host answers it, gives all its memory back. Answers that arrive
// after the kill touch nothing of it, and calls beside it go on.
func TestKilledJSInstancesReleaseTheirMemory(t *testing.T) {
	e := testEngine(t)
	answer := make(chan struct{})
	var asked sync.WaitGroup
	host := HostFunc(func(_ context.Context, name string, _ json.RawMessage) (json.RawMessage, error) {
		if name == "http.fetch" {
			asked.Add(1)
			defer asked.Done()
			<-answer // Long after the call that asked was killed.
			return json.RawMessage(`{"status":200}`), nil
		}
		return json.RawMessage("null"), nil
	})
	p, err := e.LoadJS("test.killed", "1", `
globalThis.handle = function(req) {
  if (req.path === "/ok") return { status: 200, body: "ok" };
  const held = [];
  for (let i = 0; i < 16; i++) held.push("x".repeat(256 * 1024) + i);
  if (req.path === "/ask") ether.http.fetch({ url: "https://example.test" });
  while (true) {}
};`, host, Limits{Deadline: 30 * time.Second, PoolSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	live := func() int64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	kill := func(n int) {
		t.Helper()
		for i := range n {
			path := "/loop"
			ctx, stop := context.WithTimeout(t.Context(), 25*time.Millisecond)
			if i%4 == 1 {
				path = "/ask"
			}
			if i%4 == 3 {
				time.AfterFunc(20*time.Millisecond, stop)
			}
			if _, err := p.Call(ctx, Request{Method: "GET", Path: path}); err == nil {
				t.Fatalf("kill %d: the endless handler answered", i)
			}
			stop()
			if resp, err := p.Call(t.Context(), Request{Method: "GET", Path: "/ok"}); err != nil || resp.Status != 200 {
				t.Fatalf("the call after kill %d: %+v, %v", i, resp, err)
			}
		}
	}
	kill(4)
	before := live()
	const kills = 200
	kill(kills)
	grown := live() - before
	t.Logf("%d kills left %d KiB", kills, grown>>10)
	if grown > 24<<20 {
		t.Errorf("%d killed instances left %d MiB behind", kills, grown>>20)
	}
	close(answer)
	asked.Wait()
	if resp, err := p.Call(t.Context(), Request{Method: "GET", Path: "/ok"}); err != nil || resp.Status != 200 {
		t.Fatalf("after the late answers: %+v, %v", resp, err)
	}
}
