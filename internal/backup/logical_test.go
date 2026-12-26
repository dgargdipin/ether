package backup

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// TestLogicalSnapshotRestoreAndImport covers the PostgreSQL bundle: a
// logical dump with a dialect-marked manifest, validated on restore and
// imported into an empty database on the next start. It runs against
// PostgreSQL when ETHER_TEST_POSTGRES is set and is skipped otherwise.
func TestLogicalSnapshotRestoreAndImport(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("set " + store.TestPostgresEnv + " to run PostgreSQL tests")
	}
	ctx := context.Background()
	dir := t.TempDir()
	db := store.OpenTest(t)
	conf := filepath.Join(dir, "config.json")
	if e := os.WriteFile(conf, []byte(`{"server":{"friendlyName":"test"}}`), 0600); e != nil {
		t.Fatal(e)
	}
	s := New(db, conf, filepath.Join(dir, "backups"), 3)
	if e := s.Configure(ctx, Settings{Retain: 3, IntervalHours: 6}); e != nil {
		t.Fatal(e)
	}
	snap, e := s.Create(ctx)
	if e != nil {
		t.Fatal(e)
	}
	f, e := os.Open(filepath.Join(s.dir, snap.Name))
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	target := filepath.Join(dir, "restored")
	if e = RestoreBundle(ctx, f, target); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(filepath.Join(target, "ether.db")); e == nil {
		t.Fatal("postgres bundle should not contain ether.db")
	}
	raw, e := os.ReadFile(filepath.Join(target, "manifest.json"))
	if e != nil || !strings.Contains(string(raw), `"dialect":"postgres"`) {
		t.Fatalf("manifest %s %v", raw, e)
	}

	fresh := store.OpenTest(t)
	imported, e := ImportPending(ctx, fresh, target)
	if e != nil || !imported {
		t.Fatalf("import: %v %v", imported, e)
	}
	got, e := New(fresh, conf, s.dir, 3).Settings(ctx)
	if e != nil || got.IntervalHours != 6 || got.Retain != 3 {
		t.Fatalf("restored settings %+v %v", got, e)
	}
	if _, e = os.Stat(filepath.Join(target, LogicalDumpFile+".imported")); e != nil {
		t.Fatal("dump not marked imported")
	}
	if imported, e = ImportPending(ctx, fresh, target); e != nil || imported {
		t.Fatalf("second start re-imported: %v %v", imported, e)
	}
}

func TestImportPendingSQLiteNoFile(t *testing.T) {
	db := store.OpenTest(t)
	if imported, e := ImportPending(context.Background(), db, t.TempDir()); e != nil || imported {
		t.Fatalf("%v %v", imported, e)
	}
}

func TestLogicalRestoreReportsWorkInOrder(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dump, err := os.Create(filepath.Join(dataDir, LogicalDumpFile))
	if err != nil {
		t.Fatal(err)
	}
	err = store.ExportLogical(ctx, store.OpenTest(t), dump)
	closeErr := dump.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("write backup: %v, close: %v", err, closeErr)
	}

	var stages []string
	ctx = store.WithWorkProgress(ctx, func(name string, done, total int) {
		if len(stages) == 0 || stages[len(stages)-1] != name {
			stages = append(stages, name)
		}
		if done < 0 || done > total {
			t.Errorf("%s: invalid progress %d/%d", name, done, total)
		}
	})
	imported, err := ImportPending(ctx, store.OpenTest(t), dataDir)
	if err != nil || !imported {
		t.Fatalf("import: %v, imported: %t", err, imported)
	}
	want := []string{"restore_read", "restore_indexes", "restore_components"}
	if !slices.Equal(stages, want) {
		t.Fatalf("restore stages %v, want %v", stages, want)
	}
}

func TestStageLocalReportsCheckProgress(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	conf := filepath.Join(dir, "config.json")
	if err := os.WriteFile(conf, []byte(`{"server":{"friendlyName":"test"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(store.OpenTest(t), conf, filepath.Join(dir, "backups"), 3)
	snap, err := s.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	type sample struct{ done, total int64 }
	var got []sample
	checkCtx := WithCheckProgress(ctx, func(done, total int64) {
		if done < 0 || (total > 0 && done > total) {
			t.Errorf("invalid check progress %d/%d", done, total)
		}
		got = append(got, sample{done, total})
	})
	if _, err := StageLocal(checkCtx, dir, snap.Name); err != nil {
		t.Fatalf("stage local: %v", err)
	}
	if len(got) < 3 {
		t.Fatalf("expected initial, read, and indeterminate check progress, got %v", got)
	}
	if got[0].done != 0 || got[0].total <= 0 {
		t.Fatalf("first progress = %+v, want 0/size", got[0])
	}
	if last := got[len(got)-1]; last.done != 0 || last.total != 0 {
		t.Fatalf("last progress = %+v, want indeterminate 0/0", last)
	}
}
