package overlays

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestPosterDiskPressureEvictsOldDesignBeforeCurrentLRU(t *testing.T) {
	data := cacheTestImage(t)
	dir := t.TempDir()
	cache := newPosterCache(Options{CacheDir: dir, MemoryCacheBytes: -1})
	cache.observeStyle("current")
	current := cache.styledPosterKey(cacheTestKey("current title"))
	old := versionedPosterKey(cacheTestKey("previous title"), diskVersion("previous design"))
	incoming := cache.styledPosterKey(cacheTestKey("next title"))

	// Hold a measured floor cap equivalent to two posters, without filling
	// a real disk. The old design is deliberately newer than the current one.
	size := int64(len(data) + cacheHeaderSize)
	cache.diskUsage = func(string) (total, free int64, err error) {
		return 100 * size, 7*size - cache.diskBytes, nil
	}
	for _, key := range []string{current, old, incoming} {
		if _, err := cache.get(context.Background(), key, func(context.Context) ([]byte, error) {
			return data, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, old+".jpg")); !os.IsNotExist(err) {
		t.Fatalf("old design still on disk: %v", err)
	}
	for _, key := range []string{current, incoming} {
		if _, err := os.Stat(filepath.Join(dir, key+".jpg")); err != nil {
			t.Fatalf("current design missing: %v", err)
		}
	}
	stats := cache.stats()
	if stats.DiskBytes != 2*size || stats.DiskEntries != 2 || stats.DiskEvictions != 1 {
		t.Fatalf("unexpected disk accounting: %+v", stats)
	}
}
