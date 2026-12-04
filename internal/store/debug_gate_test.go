package store

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/debuggate"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The default logger enables Debug (as the console buffer does) while the
// configured level, reported by the gate, does not: the writer-gate and
// migration debug paths must stay silent and skip their timers.
func TestWriterAndMigrationDebugFollowGate(t *testing.T) {
	for _, tc := range []struct {
		name string
		gate func(context.Context) bool
		want bool
	}{
		{"configured Info", func(context.Context) bool { return false }, false},
		{"configured Debug", func(context.Context) bool { return true }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			regMu.Lock()
			orig := append([]migration(nil), migrations...)
			regMu.Unlock()
			t.Cleanup(func() {
				regMu.Lock()
				migrations = orig
				regMu.Unlock()
			})

			// A new database starts from a memoised migrated image, so create
			// one first and register the probe afterwards: reopening it then
			// has a pending migration to apply.
			path := filepath.Join(t.TempDir(), "ether.db")
			quiet := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
			first, err := openSQLiteWithLog(context.Background(), path, quiet, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			first.Close()
			Register("gateprobe", 1, `CREATE TABLE gateprobe(id INTEGER PRIMARY KEY)`)

			var out syncBuf
			dbg := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
			prev := slog.Default()
			slog.SetDefault(dbg)
			debuggate.Set(tc.gate)
			defer slog.SetDefault(prev)
			defer debuggate.Set(nil)

			g := &writeGate{slot: make(chan struct{}, 1)}
			if err := g.acquire(context.Background()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(70 * time.Millisecond)
			g.release()

			db, err := openSQLiteWithLog(context.Background(), path, dbg, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			got := out.String()
			for _, msg := range []string{"sqlite writer held", "store: applying migration", "store: applied migration"} {
				if has := strings.Contains(got, msg); has != tc.want {
					t.Errorf("%q logged = %v, want %v\n%s", msg, has, tc.want, got)
				}
			}
		})
	}
}

func TestPostgresMigrationDebugFollowsGate(t *testing.T) {
	rawURL := pgURL(t)
	ctx := t.Context()
	defer debuggate.Set(nil)
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		t.Run(level.String(), func(t *testing.T) {
			db, err := OpenTestPostgres(ctx, rawURL)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.ExecContext(ctx, `DROP TABLE storetest_queue, storetest_child, storetest_links, storetest_settings;
DELETE FROM schema_migrations WHERE component='storetest'`); err != nil {
				t.Fatal(err)
			}
			var out syncBuf
			logger := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
			debuggate.Set(func(context.Context) bool { return level == slog.LevelDebug })
			if err := migratePostgresWithLog(ctx, db, logger, nil, nil); err != nil {
				t.Fatal(err)
			}
			for _, msg := range []string{"store: applying migration", "store: applied migration"} {
				if got := strings.Contains(out.String(), msg); got != (level == slog.LevelDebug) {
					t.Errorf("%q at %v: logged = %v", msg, level, got)
				}
			}
		})
	}
}
