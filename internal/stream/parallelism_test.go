package stream

import "testing"

// The owner's usenet.readAheadParallel / readParallel / prefetchParallel
// reach a running engine without a restart and zero keeps the defaults. The
// engine does not cap them: config bounds the owner's values, and tools such
// as usenetbench pass larger ones through, as Options always did.
func TestUpdateParallelismLive(t *testing.T) {
	e := newTestEngine(t, newFakeFetcher(), nil, Options{})
	s := &source{e: e}
	check := func(name string, readAhead, read, prefetch int) {
		t.Helper()
		if got := e.readAheadParallel(); got != readAhead {
			t.Errorf("%s: read-ahead %d, want %d", name, got, readAhead)
		}
		if got := e.readParallel(); got != read {
			t.Errorf("%s: read %d, want %d", name, got, read)
		}
		if got := e.prefetchParallel(); got != prefetch {
			t.Errorf("%s: prefetch %d, want %d", name, got, prefetch)
		}
		// With no rate measured yet a source runs its floor.
		if got := s.raLimit(); got != readAhead {
			t.Errorf("%s: raLimit %d, want %d", name, got, readAhead)
		}
	}
	check("defaults", defaultReadAheadParallel, defaultReadParallel, defaultPrefetchParallel)
	e.UpdateParallelism(32, 24, 16)
	check("raised", 32, 24, 16)
	e.UpdateParallelism(0, -1, 0)
	check("back to defaults", defaultReadAheadParallel, defaultReadParallel, defaultPrefetchParallel)
	e.UpdateParallelism(48, 128, 24)
	check("past the owner's bounds", 48, 128, 24)
}

func TestOptionsCarryConfiguredParallelism(t *testing.T) {
	e := newTestEngine(t, newFakeFetcher(), nil, Options{ReadAheadParallel: 20, ReadParallel: 30, PrefetchParallel: 10})
	if e.readAheadParallel() != 20 || e.readParallel() != 30 || e.prefetchParallel() != 10 {
		t.Fatalf("got %d/%d/%d, want 20/30/10", e.readAheadParallel(), e.readParallel(), e.prefetchParallel())
	}
}

// The disk play-ahead keeps its batch fill until the owner raises the
// read-ahead or prefetch parallelism; the read parallelism alone does not
// change how it fills.
func TestRollingPlayAheadOnlyAboveTheDefaults(t *testing.T) {
	e := newTestEngine(t, newFakeFetcher(), nil, Options{})
	for _, tc := range []struct {
		name                      string
		readAhead, read, prefetch int
		rolling                   bool
	}{
		{"untouched", 0, 0, 0, false},
		{"defaults written out", defaultReadAheadParallel, defaultReadParallel, defaultPrefetchParallel, false},
		{"read only", 0, 32, 0, false},
		{"lowered", 4, 8, 2, false},
		{"read-ahead raised", 32, 0, 0, true},
		{"prefetch raised", 0, 0, 8, true},
		{"fast profile", 32, 32, 16, true},
		{"back to untouched", 0, 0, 0, false},
	} {
		e.UpdateParallelism(tc.readAhead, tc.read, tc.prefetch)
		if got := e.rollingPlayAhead(); got != tc.rolling {
			t.Errorf("%s: rolling %v, want %v", tc.name, got, tc.rolling)
		}
	}
}
