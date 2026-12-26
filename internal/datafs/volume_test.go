package datafs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSameVolumeChecked(t *testing.T) {
	dir := t.TempDir()
	child := filepath.Join(dir, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	if same, err := SameVolumeChecked(dir, child); !same || err != nil {
		t.Fatalf("matching volume: same=%v, err=%v", same, err)
	}
	if same, err := SameVolumeChecked(dir, filepath.Join(dir, "missing")); same || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing path: same=%v, err=%v", same, err)
	}
}
