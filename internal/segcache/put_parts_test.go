package segcache

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func openSharedT(t *testing.T, dir string, budget int64, node string) (*Cache, *Cache) {
	t.Helper()
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	a, err := OpenShared(dir, budget, db, node, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	b, err := OpenShared(dir, budget, db, node+"-peer", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return a, b
}

// PutParts must leave the very file Put writes for the joined bytes, in the
// local and the shared layout, and account the same size. Heads around and
// above the inline header buffer take both write paths.
func TestPutPartsMatchesPut(t *testing.T) {
	shared, peer := openSharedT(t, t.TempDir(), 1<<20, "node-a")
	splits := []int{0, 1, 27, 500, segmentHeadInline, segmentHeadInline + 1, 3000, 4000}
	for name, c := range map[string]*Cache{"local": openT(t, t.TempDir(), 0), "shared": shared} {
		t.Run(name, func(t *testing.T) {
			for seg, split := range splits {
				whole := payload("rel", seg, 1, 4000)
				if err := c.Put("joined", seg, whole); err != nil {
					t.Fatal(err)
				}
				if err := c.PutParts("split", seg, whole[:split], whole[split:]); err != nil {
					t.Fatal(err)
				}
				got, ok := c.Get("split", seg)
				if !ok || !bytes.Equal(got, whole) {
					t.Fatalf("split at %d: read back differs (found=%v)", split, ok)
				}
				if a, b := os.ReadFile(segmentFile(t, c, "joined", seg)); !bytes.Equal(a, mustRead(t, segmentFile(t, c, "split", seg))) || b != nil {
					t.Fatalf("split at %d: segment files differ (%v)", split, b)
				}
			}
			want := int64(len(splits) * 4000)
			if a, b := c.ReleaseBytes("joined"), c.ReleaseBytes("split"); a != b || a != want {
				t.Fatalf("release bytes joined=%d split=%d, want %d", a, b, want)
			}
			if err := c.PutParts("split", 100, nil, nil); err != nil {
				t.Fatal(err)
			}
			if got, ok := c.Get("split", 100); !ok || len(got) != 0 {
				t.Fatalf("empty segment: %d bytes, found=%v", len(got), ok)
			}
		})
	}
	// The other node sees the split writes and their size.
	for seg := range splits {
		if got, ok := peer.Get("split", seg); !ok || !bytes.Equal(got, payload("rel", seg, 1, 4000)) {
			t.Fatalf("peer segment %d differs (found=%v)", seg, ok)
		}
	}
	if got := peer.ReleaseBytes("split"); got != int64(len(splits)*4000) {
		t.Fatalf("peer release bytes %d", got)
	}
}

// segmentFile returns the path of a stored segment in either layout.
func segmentFile(t *testing.T, c *Cache, id string, seg int) string {
	t.Helper()
	if c.shared == nil {
		return filepath.Join(c.dir, dataDirName, releaseDirRel(id), segName(seg))
	}
	var file string
	if err := c.shared.db.QueryRow(`SELECT file FROM segcache_segments WHERE release_id=? AND segment=?`, id, seg).Scan(&file); err != nil {
		t.Fatal(err)
	}
	return c.shared.path(file)
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Replacing a segment through PutParts charges the new combined size.
func TestPutPartsReplacementAccounting(t *testing.T) {
	shared, peer := openSharedT(t, t.TempDir(), 1<<20, "node-a")
	for name, c := range map[string]*Cache{"local": openT(t, t.TempDir(), 1<<20), "shared": shared} {
		t.Run(name, func(t *testing.T) {
			if err := c.PutParts("film", 1, make([]byte, 30), make([]byte, 970)); err != nil {
				t.Fatal(err)
			}
			if err := c.PutParts("film", 1, make([]byte, 40), make([]byte, 160)); err != nil {
				t.Fatal(err)
			}
			if got := c.ReleaseBytes("film"); got != 200 {
				t.Fatalf("release bytes %d, want 200", got)
			}
			if used, _ := c.Usage(); used != 200 {
				t.Fatalf("usage %d, want 200", used)
			}
		})
	}
	if got := peer.ReleaseBytes("film"); got != 200 {
		t.Fatalf("peer release bytes %d, want 200", got)
	}
}

// The budget check and the media pool reservation see head and data together.
func TestPutPartsChargesBothParts(t *testing.T) {
	shared, _ := openSharedT(t, t.TempDir(), 100, "node-a")
	for name, c := range map[string]*Cache{"local": openT(t, t.TempDir(), 100), "shared": shared} {
		t.Run(name, func(t *testing.T) {
			if err := c.PutParts("film", 0, make([]byte, 60), make([]byte, 50)); !errors.Is(err, ErrTooLarge) {
				t.Fatalf("110 bytes against a budget of 100: %v", err)
			}
			if c.Has("film", 0) || c.ReleaseBytes("film") != 0 {
				t.Fatal("rejected segment was stored")
			}
			if err := c.PutParts("film", 0, make([]byte, 40), make([]byte, 50)); err != nil {
				t.Fatal(err)
			}
			if used, _ := c.Usage(); used != 90 {
				t.Fatalf("usage %d, want 90", used)
			}
		})
	}
	shared, _ = openSharedT(t, t.TempDir(), 1000, "node-b")
	for name, c := range map[string]*Cache{"local": openT(t, t.TempDir(), 1000), "shared": shared} {
		t.Run("pool-"+name, func(t *testing.T) {
			// Media files hold 900 of 1000 bytes; 110 do not fit, 90 do.
			c.SetFilePool(&fixedFilePool{accounted: 900})
			if err := c.PutParts("film", 0, make([]byte, 60), make([]byte, 50)); !errors.Is(err, ErrPoolFull) {
				t.Fatalf("110 bytes reserved into 100 free bytes: %v", err)
			}
			if err := c.PutParts("film", 0, make([]byte, 40), make([]byte, 50)); err != nil {
				t.Fatal(err)
			}
			if c.shared == nil && c.segmentReserved != 0 {
				t.Fatalf("reservation left behind: %d", c.segmentReserved)
			}
		})
	}
}

type fixedFilePool struct{ accounted int64 }

func (p *fixedFilePool) WithAllocation(_ context.Context, fn func(int64, int64, FileCandidates) error) error {
	return fn(p.accounted, 0, nil)
}

func (p *fixedFilePool) FileUsage() (int64, int64, error) { return p.accounted, 0, nil }
