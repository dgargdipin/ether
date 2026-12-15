package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSourcesFileIndexerTimeoutSeconds(t *testing.T) {
	read := func(t *testing.T, row string) (Config, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "sources.json")
		body := `{"indexers":[{"id":"i1","name":"Mounted","url":"https://indexer.example.com","apiKey":"k"` + row + `}]}`
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return readSourcesFile(path)
	}

	for _, tc := range []struct {
		name string
		row  string
		want int
	}{
		{"omitted is automatic", ``, 0},
		{"zero is automatic", `,"timeoutSeconds":0`, 0},
		{"lower bound", `,"timeoutSeconds":1`, 1},
		{"typical", `,"timeoutSeconds":75`, 75},
		{"upper bound", `,"timeoutSeconds":300`, MaxIndexerTimeoutSeconds},
	} {
		t.Run("valid "+tc.name, func(t *testing.T) {
			cfg, err := read(t, tc.row)
			if err != nil {
				t.Fatalf("readSourcesFile: %v", err)
			}
			if len(cfg.Indexers) != 1 || cfg.Indexers[0].TimeoutSeconds != tc.want {
				t.Fatalf("indexers = %+v, want TimeoutSeconds %d", cfg.Indexers, tc.want)
			}
		})
	}

	cfg, err := read(t, `,"tvCategories":[5000],"movieCategories":[5070]`)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Indexers) != 1 || !slices.Equal(cfg.Indexers[0].TVCategories, []int{5000}) ||
		!slices.Equal(cfg.Indexers[0].MovieCategories, []int{5070}) {
		t.Fatalf("sources file category selections changed: %+v", cfg.Indexers)
	}

	for _, tc := range []struct{ name, row string }{
		{"negative", `,"timeoutSeconds":-1`},
		{"over the cap", `,"timeoutSeconds":301`},
		{"huge", `,"timeoutSeconds":1000000`},
	} {
		t.Run("invalid "+tc.name, func(t *testing.T) {
			_, err := read(t, tc.row)
			if err == nil || !strings.Contains(err.Error(), "indexers[0].timeoutSeconds") {
				t.Fatalf("err = %v, want an indexers[0].timeoutSeconds error", err)
			}
		})
	}
}

func TestIndexerTimeoutProblemMatchesConsoleRange(t *testing.T) {
	for sec, bad := range map[int]bool{-1: true, 0: false, 1: false, 300: false, 301: true} {
		if got := IndexerTimeoutProblem(sec) != ""; got != bad {
			t.Fatalf("IndexerTimeoutProblem(%d) problem = %v, want %v", sec, got, bad)
		}
	}
}
