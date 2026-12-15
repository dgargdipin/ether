package usenet

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const day = 24 * time.Hour

func TestRetentionModelLearnsFromWholePostMisses(t *testing.T) {
	var m retentionModel
	m.noteHit(30 * day)
	m.noteWholeMiss(20 * day) // younger than a delivered post: not retention
	m.noteWholeMiss(400 * day)
	if m.lacks(450 * day) {
		t.Fatal("one whole-post miss set a retention limit")
	}
	m.noteWholeMiss(500 * day)
	if got := m.learned(); got != 500*day {
		t.Fatalf("learned %v, want %v", got, 500*day)
	}
	if !m.lacks(600*day) || !m.lacks(500*day) {
		t.Fatal("post older than two whole-post misses not past retention")
	}
	if m.lacks(450 * day) {
		t.Fatal("post younger than the second miss treated as past retention")
	}
	// Delivering a 550-day-old article proves the 400/500-day misses were
	// not retention (a takedown, say).
	m.noteHit(550 * day)
	if m.lacks(600*day) || m.learned() != 0 {
		t.Fatal("false evidence kept after an older delivery")
	}
	if m.lacks(0) {
		t.Fatal("unknown post age demoted")
	}
}

func TestDemoteBeyondRetentionKeepsBackfillLast(t *testing.T) {
	providers, _ := providersByPriority(t, 0)
	f := newFetcher(t, providers, Options{})
	for _, id := range []string{"a", "block"} {
		p := poolFor(t, f, id)
		p.retention.noteWholeMiss(300 * day)
		p.retention.noteWholeMiss(310 * day)
	}
	pools, _ := f.orderSnapshot()
	order := func(ps []*pool) string {
		var ids []string
		for _, p := range ps {
			ids = append(ids, p.cfg.ID)
		}
		return fmt.Sprint(ids)
	}
	if got, moved := demoteBeyondRetention(400*day, pools); order(got) != "[b a block]" || moved != 1 {
		t.Fatalf("order %s moved %d, want [b a block] 1", order(got), moved)
	}
	if got, moved := demoteBeyondRetention(100*day, pools); order(got) != "[a b block]" || moved != 0 {
		t.Fatalf("young post reordered: %s %d", order(got), moved)
	}
}

// End to end: a primary that keeps lacking old posts is asked after the
// secondary for an older post, saving its 430, and is still asked when the
// secondary lacks an article too.
func TestRetentionRoutingAsksCoveringProviderFirst(t *testing.T) {
	providers, srv := providersByPriority(t, 0)
	f := newFetcher(t, providers, Options{})
	a := poolFor(t, f, "a")
	now := time.Now()
	fetch := func(h *core.ProviderMissHint, id string) {
		t.Helper()
		if _, err := f.Body(core.WithProviderMissHint(t.Context(), h), id, nil, core.PriorityLive); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	young := &core.ProviderMissHint{}
	young.SetPostedAt(now.Add(-30 * day))
	addSeg(t, srv["a"], "young@x", []byte("y"))
	fetch(young, "young@x")
	for i, days := range []int{400, 500} {
		h := &core.ProviderMissHint{}
		h.SetPostedAt(now.Add(-time.Duration(days) * day))
		for j := range core.ProviderMissDemote {
			id := fmt.Sprintf("old%d-%d@x", i, j)
			addSeg(t, srv["b"], id, []byte("o"))
			fetch(h, id)
		}
		if routed, _ := h.RetentionRouting(); i == 0 && routed != 0 {
			t.Fatalf("routed by retention before it was learned: %d", routed)
		}
	}
	if a.retention.learned() == 0 {
		t.Fatal("no retention learned for a")
	}
	h := &core.ProviderMissHint{}
	h.SetPostedAt(now.Add(-600 * day))
	addSeg(t, srv["b"], "older@x", []byte("z"))
	fetch(h, "older@x")
	if n := srv["a"].BodyRequests("older@x"); n != 0 {
		t.Fatalf("a asked %d times for a post past its retention", n)
	}
	if routed, avoided := h.RetentionRouting(); routed != 1 || avoided != 1 {
		t.Fatalf("routing = %d routed, %d avoided; want 1, 1", routed, avoided)
	}
	// Missing proof is unchanged: a is still asked when b lacks it.
	addSeg(t, srv["a"], "only-a@x", []byte("a"))
	fetch(h, "only-a@x")
	if n := srv["a"].BodyRequests("only-a@x"); n != 1 {
		t.Fatalf("a asked %d times for an article only it has", n)
	}
	if a.retention.lacks(600 * day) {
		t.Fatal("a delivered a 600-day-old article but is still past retention")
	}
	if n := srv["block"].Stats().ArticlesSent; n != 0 {
		t.Fatalf("backfill served %d articles", n)
	}
}
