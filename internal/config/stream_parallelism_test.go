package config

import "testing"

func TestUsenetStreamParallelismDefaultsAndBounds(t *testing.T) {
	var u Usenet
	if ra, r, p := u.StreamParallelism(); ra != 8 || r != 16 || p != 4 {
		t.Fatalf("defaults %d/%d/%d, want 8/16/4", ra, r, p)
	}
	if got := u.PrefetchFraction(); got != 0.25 {
		t.Fatalf("default prefetch fraction %v, want 0.25", got)
	}
	u = Usenet{ReadAheadParallel: 32, ReadParallel: 24, PrefetchParallel: 16, PrefetchSharePercent: 50}
	if ra, r, p := u.StreamParallelism(); ra != 32 || r != 24 || p != 16 {
		t.Fatalf("set %d/%d/%d, want 32/24/16", ra, r, p)
	}
	if got := u.PrefetchFraction(); got != 0.5 {
		t.Fatalf("prefetch fraction %v, want 0.5", got)
	}
	u = Usenet{ReadAheadParallel: 999, ReadParallel: 999, PrefetchParallel: 999, PrefetchSharePercent: 999}
	if ra, r, p := u.StreamParallelism(); ra != MaxUsenetReadAheadParallel || r != MaxUsenetReadParallel || p != MaxUsenetPrefetchParallel {
		t.Fatalf("clamped %d/%d/%d", ra, r, p)
	}
	if got := u.PrefetchFraction(); got != 0.9 {
		t.Fatalf("clamped prefetch fraction %v, want 0.9", got)
	}
	u.PrefetchSharePercent = 2
	if got := u.PrefetchFraction(); got != 0.05 {
		t.Fatalf("prefetch fraction %v for 2%%, want the 5%% minimum", got)
	}
}

// The node-local streaming parallelism is not shared policy: changing it
// (or nodes disagreeing on it) never bumps the policy epoch, while a shared
// Usenet setting still does.
func TestStreamParallelismIsNotPolicy(t *testing.T) {
	a := Defaults(t.TempDir())
	b := a
	b.Usenet.ReadAheadParallel, b.Usenet.ReadParallel, b.Usenet.PrefetchParallel, b.Usenet.PrefetchSharePercent = 32, 32, 16, 50
	if !samePolicy(a, b) {
		t.Fatal("changing the streaming parallelism changed the policy")
	}
	b.Usenet.LoadMode = UsenetLoadBalanced
	if samePolicy(a, b) {
		t.Fatal("a shared Usenet setting no longer changes the policy")
	}
}
