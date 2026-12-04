package adapters

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestRefusedSourcesMemory(t *testing.T) {
	t0 := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	key := refusedKey("pk:p:kind:item", nil)

	var s refusedSources
	if got := s.get(key, t0); got != nil {
		t.Fatalf("empty get = %v", got)
	}
	s.note(key, []string{"a", "", "b", "a"}, t0)
	if got := s.get(key, t0); !slices.Equal(got, []string{"b", "a"}) {
		t.Fatalf("de-duplicated ids = %v, want [b a]", got)
	}
	// get returns a copy.
	s.get(key, t0)[0] = "mutated"
	if got := s.get(key, t0); !slices.Equal(got, []string{"b", "a"}) {
		t.Fatalf("get leaked its slice: %v", got)
	}
	var nilSet *refusedSources
	nilSet.note(key, []string{"x"}, t0)
	if nilSet.get(key, t0) != nil {
		t.Fatal("nil memory returned ids")
	}

	// A nil part index and part 0 are different keys.
	zero := 0
	if refusedKey("pk:p:kind:item", nil) == refusedKey("pk:p:kind:item", &zero) {
		t.Fatal("nil part and part 0 share a key")
	}

	// At most refusedMaxIDs ids, newest kept.
	key2 := refusedKey("pk:p:kind:many", nil)
	for i := 0; i < 12; i++ {
		s.note(key2, []string{fmt.Sprintf("id%d", i)}, t0)
	}
	got := s.get(key2, t0)
	if len(got) != refusedMaxIDs || got[0] != "id4" || got[len(got)-1] != "id11" {
		t.Fatalf("capped ids = %v, want id4..id11", got)
	}

	// Expiry at the TTL; a note after expiry starts a fresh entry.
	if got := s.get(key, t0.Add(refusedTTL-time.Second)); len(got) != 2 {
		t.Fatalf("before TTL = %v", got)
	}
	if got := s.get(key, t0.Add(refusedTTL)); got != nil {
		t.Fatalf("at TTL = %v, want none", got)
	}
	s.note(key2, []string{"fresh"}, t0.Add(refusedTTL+time.Minute))
	if got := s.get(key2, t0.Add(refusedTTL+time.Minute)); !slices.Equal(got, []string{"fresh"}) {
		t.Fatalf("note after expiry kept stale ids: %v", got)
	}
}

func TestRefusedSourcesKeyCap(t *testing.T) {
	t0 := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	var s refusedSources
	for i := 0; i < refusedMaxKeys+10; i++ {
		s.note(fmt.Sprintf("k%d", i), []string{"x"}, t0.Add(time.Duration(i)*time.Millisecond))
	}
	if n := len(s.m); n != refusedMaxKeys {
		t.Fatalf("keys = %d, want %d", n, refusedMaxKeys)
	}
	now := t0.Add(time.Second)
	if s.get("k0", now) != nil || s.get("k9", now) != nil {
		t.Fatal("oldest keys were not dropped first")
	}
	if s.get(fmt.Sprintf("k%d", refusedMaxKeys+9), now) == nil {
		t.Fatal("newest key was dropped")
	}

	// Expired entries go before older live ones.
	var s2 refusedSources
	s2.note("old", []string{"x"}, t0)
	for i := 1; i < refusedMaxKeys; i++ {
		s2.note(fmt.Sprintf("k%d", i), []string{"x"}, t0.Add(refusedTTL-time.Minute+time.Duration(i)*time.Millisecond))
	}
	later := t0.Add(refusedTTL + time.Second)
	s2.note("new", []string{"x"}, later)
	if _, ok := s2.m["old"]; ok {
		t.Fatal("expired entry survived eviction")
	}
	if _, ok := s2.m["k1"]; !ok {
		t.Fatal("live entry was evicted before the expired one")
	}
}

func TestMergeExcludeDoesNotMutate(t *testing.T) {
	base := make([]string, 2, 10)
	base[0], base[1] = "a", "b"
	got := mergeExclude(base, []string{"b", "c", ""})
	if !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("merged = %v", got)
	}
	if base[:3][2] != "" {
		t.Fatal("mergeExclude wrote into the caller's backing array")
	}
}

func TestRefusedReaskWait(t *testing.T) {
	if got := refusedReaskWait(0, false, time.Second); got != refusedReaskMaxWait {
		t.Fatalf("no deadline, early = %v", got)
	}
	if got := refusedReaskWait(0, false, refusedReaskMaxElapsed); got != 0 {
		t.Fatalf("no deadline, late = %v", got)
	}
	if got := refusedReaskWait(2*time.Second, true, 0); got != 0 {
		t.Fatalf("2 s left = %v, want no re-ask", got)
	}
	if got := refusedReaskWait(30*time.Second, true, 0); got != refusedReaskMaxWait {
		t.Fatalf("30 s left = %v, want the cap", got)
	}
	got := refusedReaskWait(refusedReaskMinLeft+1500*time.Millisecond, true, 0)
	if got != 1500*time.Millisecond {
		t.Fatalf("5.5 s left = %v, want 1.5 s", got)
	}
}
