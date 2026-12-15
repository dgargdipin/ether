package localmedia

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A mid-play read failure must surface as ErrSourceUnavailable (the
// recoverable class the playback manager fails over on) and fire
// the offline hook exactly once.
func TestMultiFileSourceReadFailureClassification(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "part.mkv")
	if err := os.WriteFile(p, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	fires := 0
	src, err := openMultiFileSource([]string{p}, "part.mkv", "rel", func() { fires++ }, os.Open)
	if err != nil {
		t.Fatal(err)
	}
	// Break the backing file: reads now fail the way a dropped
	// share's reads do.
	if err := src.files[0].Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := src.ReadAt(make([]byte, 4), 0); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("read err = %v", err)
	}
	if _, err := src.ReadAt(make([]byte, 4), 0); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("second read err = %v", err)
	}
	if fires != 1 {
		t.Fatalf("offline hook fired %d times", fires)
	}
}
