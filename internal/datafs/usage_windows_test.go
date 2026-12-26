package datafs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

func TestUsageWindowsLongDirectory(t *testing.T) {
	dir := t.TempDir()
	for len(utf16.Encode([]rune(dir))) <= windows.MAX_PATH {
		dir = filepath.Join(dir, strings.Repeat("Library #100% 日本語", 4))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	total, free, err := Usage(dir)
	if err != nil {
		t.Fatalf("Usage(%q): %v", dir, err)
	}
	if total <= 0 || free < 0 || free > total {
		t.Fatalf("Usage(%q): total=%d, free=%d", dir, total, free)
	}
	missing := filepath.Join(dir, "missing")
	if _, _, err := Usage(missing); err == nil {
		t.Fatalf("Usage(%q) succeeded for a missing directory", missing)
	}
}
