package livetv

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
)

// A source change on one node drops that source from the other node's
// cache, and a bus resync drops every source: the cache has no expiry.
func TestSourceCacheFollowsOtherNode(t *testing.T) {
	a, b := testService(t, Options{}), testService(t, Options{})
	hub := clusterbus.NewHub()
	a.SetBus(hub.Node("a"))
	b.SetBus(hub.Node("b"))
	defer a.SetBus(nil)
	defer b.SetBus(nil)
	cached := func(id string) bool {
		b.authCache.mu.Lock()
		defer b.authCache.mu.Unlock()
		_, ok := b.authCache.m[id]
		return ok
	}
	waitFor := func(what string, done func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !done() {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	b.setSourceEntry("one", authEntry{limit: 1})
	b.setSourceEntry("two", authEntry{limit: 2})

	a.forgetSourceAuth("one")
	waitFor("the other node kept the changed source", func() bool { return !cached("one") })
	if !cached("two") {
		t.Fatal("an unchanged source was dropped")
	}

	hub.Resync("b")
	waitFor("a resync kept cached sources", func() bool { return !cached("two") })
}
