package personalize

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestHomeMemoRepresentativeMemory(t *testing.T) {
	clock := newClock(testNow)
	e := &Engine{opts: Options{Now: clock.Now}, memo: map[memoKey]*memoEntry{}}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < memoMaxEntries; i++ {
		rows := make([]core.HomeRow, 8)
		for j := range rows {
			rows[j].Items = make([]core.Title, 30)
			for k := range rows[j].Items {
				rows[j].Items[k].Title = fmt.Sprintf("title %d %d %d", i, j, k)
			}
		}
		e.memoPut(memoKey{user: int64(i)}, memoEntry{rows: rows})
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	var accounted int64
	for _, v := range e.memo {
		accounted += v.bytes
	}
	t.Logf("entries=%d accounted=%d heap delta=%d bytes", len(e.memo), accounted, int64(after.HeapAlloc)-int64(before.HeapAlloc))
	if accounted > memoMaxBytes {
		t.Fatalf("accounted bytes exceeded limit: %d", accounted)
	}
	runtime.KeepAlive(e)
}

func TestHomeMemoExpiresAndEvictsWithoutTruncatingRows(t *testing.T) {
	clock := newClock(testNow)
	e := &Engine{opts: Options{Now: clock.Now}, memo: map[memoKey]*memoEntry{}}
	// Keep every entry small enough that memoMaxEntries of them stay under
	// memoMaxBytes: this test covers the entry cap, not the byte cap.
	const shelf = 12
	rows := []core.HomeRow{{Items: make([]core.Title, shelf)}}
	for i := 0; i < memoMaxEntries; i++ {
		e.memoPut(memoKey{user: int64(i)}, memoEntry{rows: rows})
		clock.Set(clock.Now().Add(time.Millisecond))
	}
	e.memoPut(memoKey{user: memoMaxEntries + 1000}, memoEntry{rows: rows})
	if len(e.memo) != memoMaxEntries {
		t.Fatalf("entries: %d", len(e.memo))
	}
	if _, ok := e.memoGet(memoKey{user: 0}); ok {
		t.Fatal("oldest entry retained")
	}
	got, ok := e.memoGet(memoKey{user: memoMaxEntries + 1000})
	if !ok || len(got.rows[0].Items) != shelf {
		t.Fatal("full shelf not retained")
	}
	large := []core.HomeRow{{Title: strings.Repeat("x", memoMaxBytes+1)}}
	e.memoPut(memoKey{user: 1001}, memoEntry{rows: large})
	if _, ok := e.memoGet(memoKey{user: 1001}); ok {
		t.Fatal("oversized memo retained")
	}
	clock.Set(clock.Now().Add(memoTTL))
	e.presentations = map[memoKey]presentation{{user: 1}: {at: clock.Now().Add(-presentationTTL)}}
	e.shared.entries = map[string]sharedBrowse{"old": {at: time.Now().Add(-sharedBrowseTTL)}, "new": {at: time.Now()}}
	e.pruneMemos(clock.Now())
	if _, ok := e.shared.entries["new"]; !ok || len(e.shared.entries) != 1 {
		t.Fatalf("%d shared lists are left, want only the one still valid", len(e.shared.entries))
	}
	if len(e.memo) != 0 {
		t.Fatalf("expired entries retained: %d", len(e.memo))
	}
	if len(e.presentations) != 0 {
		t.Fatal("expired presentation retained")
	}
}

func TestAssembledScreensAreMemoised(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := waitGenericReady(h.e, waitCtx); err != nil {
		t.Fatal(err)
	}
	sciFiFan(h, 1)
	u := core.User{ID: 1}
	h.rebuild(u)
	hc := hubContext(testNow, core.DeviceTV)

	first, _ := h.e.HomeHubsFor(ctx, &u, hc, 12)
	gets := h.cat.callCount("get")
	again, _ := h.e.HomeHubsFor(ctx, &u, hc, 12)
	if h.cat.callCount("get") != gets {
		t.Fatal("a repeated Home load re-assembled instead of using the memo")
	}
	if len(first) != len(again) || first[2].ID != again[2].ID {
		t.Fatal("memoised Home differs")
	}
	// The memo hands out copies: a caller reordering its rows does not
	// change the next caller's.
	p1, _ := h.e.PreviewHome(ctx, &u, hc, "", 12)
	p1.Rows[0], p1.Rows[1] = p1.Rows[1], p1.Rows[0]
	p2, _ := h.e.PreviewHome(ctx, &u, hc, "", 12)
	if p2.Rows[0].HubID == p1.Rows[0].HubID {
		t.Fatal("memo shared its slice")
	}

	// Starting something new changes Continue Watching: re-assembled.
	h.start(1, movieKey(1, 3), 0.3, testNow.Add(time.Minute))
	h.e.HomeHubsFor(ctx, &u, hc, 12)
	if h.cat.callCount("get") == gets {
		t.Fatal("Continue Watching changed but the memo was reused")
	}
	// A layout change publishes a new assembly even when the saved page
	// has no rows that need catalogue data.
	memoForLayout := func(layout uint64) *memoEntry {
		h.e.memoMu.Lock()
		defer h.e.memoMu.Unlock()
		var entry *memoEntry
		for key, candidate := range h.e.memo {
			if key.page != core.PageHome || key.user != u.ID || key.layout != layout {
				continue
			}
			if entry != nil {
				t.Fatalf("multiple Home assemblies for layout revision %d", layout)
			}
			entry = candidate
		}
		return entry
	}
	previousLayout := h.e.layoutVersion()
	mustSavePage(t, h.e, rpage(core.PageHome))
	layout := h.e.layoutVersion()
	if layout == previousLayout || memoForLayout(layout) != nil {
		t.Fatal("saving a layout should advance its revision without assembling Home")
	}
	hubs, _ := h.e.HomeHubsFor(ctx, &u, hc, 12)
	for _, hb := range hubs {
		if hb.ID == "home.top10" {
			t.Fatal("layout change ignored by the memo")
		}
	}
	entry := memoForLayout(layout)
	if entry == nil {
		t.Fatal("layout change did not publish a new assembly")
	}
	h.e.HomeHubsFor(ctx, &u, hc, 12)
	if memoForLayout(layout) != entry {
		t.Fatal("a repeated Home load replaced the assembly for the same layout revision")
	}
}

// A viewer who stays away does not keep a model in memory: it is several
// megabytes for each of them. Their next Home reads the same one again.
func TestAbsentViewersModelLeavesMemory(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	sciFiFan(h, 1)
	sciFiFan(h, 2)
	away, active := core.User{ID: 1}, core.User{ID: 2}
	h.rebuild(away)
	h.rebuild(active)
	held := func(id int64) *userModel {
		h.e.mu.Lock()
		defer h.e.mu.Unlock()
		return h.e.models[id]
	}
	settle := func() {
		for {
			h.e.mu.Lock()
			var pending *flight
			for _, pending = range h.e.flights {
				break
			}
			h.e.mu.Unlock()
			if pending == nil {
				return
			}
			<-pending.done
		}
	}
	visit := func(u core.User) *userModel {
		m, _ := h.e.modelForPage(ctx, &u, hubContext(h.clock.Now(), core.DeviceTV), "", false)
		return m
	}
	visit(away)
	visit(active)
	settle()
	if err := waitGenericReady(h.e, ctx); err != nil {
		t.Fatal(err)
	}
	h.clock.Set(h.clock.Now().Add(modelIdle - time.Minute))
	visit(active)
	settle()
	h.e.pruneMemos(h.clock.Now())
	if held(1) == nil {
		t.Fatal("a viewer's model went before a day without a request was over")
	}
	h.clock.Set(h.clock.Now().Add(time.Minute))
	h.e.pruneMemos(h.clock.Now())
	if held(1) != nil {
		t.Fatal("the model of a viewer away for a day is still in memory")
	}
	if held(2) == nil || held(genericID) == nil {
		t.Fatalf("a model in use went: viewer %t, shared %t", held(2) == nil, held(genericID) == nil)
	}
	// A change of the library rebuilds it, but does not bring it back to stay.
	last := h.rebuild(away)
	h.e.pruneMemos(h.clock.Now())
	if held(1) != nil {
		t.Fatal("a background rebuild keeps an absent viewer's model in memory")
	}
	if m := visit(away); m == nil || m.version != last.version || len(m.rows) != len(last.rows) {
		t.Fatal("the first page after the pause does not use the viewer's own model")
	}
}
