package perfbudget

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExceededWritesEvidenceWithoutFailing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ETHER_TEST_WORK_REPORT_DIR", dir)
	Exceeded(t, "queries=%d, limit=%d", 42, 20)
	Exceeded(t, "writes=%d, limit=%d", 3, 1)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("report entries: %v, err: %v", entries, err)
	}
	found := map[string]bool{}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		found[string(data)] = true
	}
	for _, want := range []string{"queries=42, limit=20", "writes=3, limit=1"} {
		if !found[t.Name()+": "+want+"\n"] {
			t.Errorf("missing report for %q", want)
		}
	}
}
