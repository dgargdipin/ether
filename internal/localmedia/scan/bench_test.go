package scan

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// BenchmarkRescanUnchanged100k builds 100,000 files (1,000 folders of 100)
// under ~/.scratch/tmp when present, scans once, then benchmarks rescans
// in which nothing changed. It is a report, not a timing gate: run with
//
//	go test -bench RescanUnchanged100k -benchmem -run xxx ./internal/localmedia/scan/
//
// The tree is deleted afterwards.
func BenchmarkRescanUnchanged100k(b *testing.B) {
	base := scratchBase(b)
	root, err := os.MkdirTemp(base, "scanbench-")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = os.RemoveAll(root) })
	old := testNow.Add(-time.Hour)
	for d := range 1000 {
		dir := filepath.Join(root, fmt.Sprintf("dir%04d", d))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		for f := range 100 {
			p := filepath.Join(dir, fmt.Sprintf("file%03d.mkv", f))
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				b.Fatal(err)
			}
			if err := os.Chtimes(p, old, old); err != nil {
				b.Fatal(err)
			}
		}
		if err := os.Chtimes(dir, old, old); err != nil {
			b.Fatal(err)
		}
	}
	_ = os.Chtimes(root, old, old)
	st := newMemState()
	s := newScanner(st, root)
	if _, err := s.ScanRoot(context.Background(), "r1"); err != nil {
		b.Fatal(err)
	}
	st.drain()
	st.snapshotCount()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		sum, err := s.ScanRoot(context.Background(), "r1")
		if err != nil {
			b.Fatal(err)
		}
		if sum.Changes != 0 {
			b.Fatalf("unchanged rescan emitted %d changes", sum.Changes)
		}
	}
}

func scratchBase(b *testing.B) string {
	home, err := os.UserHomeDir()
	if err == nil {
		p := filepath.Join(home, ".scratch", "tmp", "scanbench")
		if err := os.MkdirAll(p, 0o755); err == nil {
			return p
		}
	}
	return b.TempDir()
}
