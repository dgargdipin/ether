package plugins

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// The KV quota reads a running per-plugin tally instead of summing every
// stored value inside the write; puts, overwrites, deletes and uninstall
// keep that tally equal to what the plugin actually stores.
func TestKVUsageTallyFollowsWrites(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { testKVUsageTally(t, store.OpenTest(t)) })
	t.Run("postgres", func(t *testing.T) {
		raw := os.Getenv(store.TestPostgresEnv)
		if raw == "" {
			t.Skip("set " + store.TestPostgresEnv + " to run PostgreSQL tests")
		}
		db, err := store.OpenTestPostgres(context.Background(), raw)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		testKVUsageTally(t, db)
	})
}

func testKVUsageTally(t *testing.T, db *sql.DB) {
	ctx := context.Background()
	st := &storage{db: db, now: time.Now}
	for _, p := range []string{"a", "b"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO plugins_grants(plugin,grants) VALUES(?,'{}')`, p); err != nil {
			t.Fatal(err)
		}
	}
	check := func(plugin string) {
		t.Helper()
		var bytes, keys int64
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(size),0),COUNT(*) FROM plugins_kv WHERE plugin=?`, plugin).Scan(&bytes, &keys); err != nil {
			t.Fatal(err)
		}
		u, err := st.kvUsage(ctx, plugin)
		if err != nil {
			t.Fatal(err)
		}
		if u.Keys != keys || u.Bytes != bytes+keys*KVKeyChargeBytes {
			t.Fatalf("%s usage = %+v, stored %d bytes in %d keys", plugin, u, bytes, keys)
		}
	}
	put := func(plugin, key string, n int) {
		t.Helper()
		if err := st.kvPut(ctx, plugin, key, make([]byte, n)); err != nil {
			t.Fatal(err)
		}
	}
	put("a", "one", 100)
	put("a", "two", 50)
	put("b", "one", 7)
	put("a", "one", 10) // overwrite shrinks
	check("a")
	check("b")
	if err := st.kvDelete(ctx, "a", "two"); err != nil {
		t.Fatal(err)
	}
	if err := st.kvDelete(ctx, "a", "missing"); err != nil {
		t.Fatal(err)
	}
	check("a")
	if err := st.kvPut(ctx, "a", "huge", make([]byte, KVQuotaBytes)); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("over-quota put = %v", err)
	}
	check("a")
	if err := st.kvPut(ctx, "nogrant", "k", []byte("v")); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("put without grants = %v", err)
	}
	if err := st.purge(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	check("a")
	check("b")
}

func TestKVListUnicodePrefix(t *testing.T) {
	env := newTestEnv(t)
	rec := env.installHello(t, "1.0.0")
	ctx := context.Background()
	for _, key := range []string{"日本/", "日本/abc", "日本語"} {
		if err := env.m.store.kvPut(ctx, rec.ID, key, []byte("value")); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := env.m.store.kvList(ctx, rec.ID, "日本/")
	if err != nil || len(keys) != 2 || keys[0] != "日本/" || keys[1] != "日本/abc" {
		t.Fatalf("prefix keys: %q, %v", keys, err)
	}
}

func TestStreamKVWriteReportsSQLiteWriterWait(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var logs bytes.Buffer
	m, err := New(Deps{DB: db, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	const plugin = "community.example.hello"
	if err := m.store.upsert(ctx, Record{ID: plugin, Name: "Hello", Version: "1.0.0", Enabled: true, ManifestRaw: helloManifest("1.0.0")}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO plugins_grants(plugin,grants) VALUES(?,'{}')`, plugin); err != nil {
		t.Fatal(err)
	}
	h := m.HostFor(plugin)
	const key, initial = "private-key", "private-value"
	streamCtx := WithCallContext(ctx, "/stream/movie/private-title.json", "")
	if err := h.KVPut(streamCtx, key, []byte(initial)); err != nil {
		t.Fatal(err)
	}
	if logs.Len() != 0 {
		t.Fatalf("uncontended put logged: %s", &logs)
	}

	holder, err := db.BeginTx(store.WithSQLiteBackgroundWriter(ctx), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	for _, tc := range []struct {
		operation string
		write     func(context.Context) error
	}{
		{"put", func(ctx context.Context) error { return h.KVPut(ctx, key, []byte("replacement")) }},
		{"delete", func(ctx context.Context) error { return h.KVDelete(ctx, key) }},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			logs.Reset()
			callCtx, cancel := context.WithTimeout(streamCtx, 500*time.Millisecond)
			defer cancel()
			if err := tc.write(callCtx); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, store.ErrWriteGateBusy) {
				t.Fatalf("write under held writer = %v, want writer wait deadline", err)
			}
			got := logs.String()
			for _, field := range []string{"plugin=" + plugin, "operation=" + tc.operation, "writer_wait=", "failed=true", "deadline_exceeded=true"} {
				if !strings.Contains(got, field) {
					t.Errorf("missing %q in %s", field, got)
				}
			}
			for _, private := range []string{key, initial, "replacement", "private-title"} {
				if strings.Contains(got, private) {
					t.Errorf("write diagnostic contains %q", private)
				}
			}
		})
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := h.KVGet(streamCtx, key); err != nil || !ok || string(got) != initial {
		t.Fatalf("KV after deadline = %q, %t, %v", got, ok, err)
	}
	if err := h.KVDelete(streamCtx, key); err != nil {
		t.Fatal(err)
	}
	if usage, err := h.KVUsage(streamCtx); err != nil || usage.Bytes != 0 || usage.Keys != 0 {
		t.Fatalf("KV usage after delete = %+v, %v", usage, err)
	}
}
