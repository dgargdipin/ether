package newznab

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// unkeptVault refuses to keep rejected records: the put answers like a
// vault whose rejected write failed (the plain parse error).
type unkeptVault struct{ vault.Store }

func (u unkeptVault) Put(ctx context.Context, req vault.PutRequest) (vault.Key, error) {
	req.KeepRejected = false
	return u.Store.Put(ctx, req)
}

// The download record notes the vault's verdict on an unplayable NZB
// whether or not the rejected copy is kept: with its key once kept, with
// no key when the keep was dropped or failed.
func TestFetchRecordNotesUnplayableWithoutRetention(t *testing.T) {
	for _, body := range []struct{ xml, reason string }{
		{unplayableSparseNZB, vault.RejectSparse},
		{unplayableExecutableNZB, vault.RejectExecutable},
	} {
		for _, path := range []string{"sync", "queued", "postgres"} {
			for _, keep := range []string{"kept", "dropped", "failed"} {
				t.Run(fmt.Sprint(body.reason, " ", path, " ", keep), func(t *testing.T) {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body.xml) }))
					t.Cleanup(server.Close)
					ctx := t.Context()
					lib, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: store.OpenTest(t)})
					if err != nil {
						t.Fatal(err)
					}
					var v vault.Store = lib
					if keep == "failed" {
						v = unkeptVault{lib}
					}
					var db *sql.DB
					if path == "postgres" {
						db = store.OpenTest(t)
						if store.DialectOf(db) != store.Postgres {
							t.Skip("PostgreSQL not configured")
						}
					} else {
						if db, err = store.OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db")); err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { db.Close() })
					}
					c := New(testConfig(server.URL), db, Options{Vault: v})
					if keep == "dropped" {
						c.keepers.mu.Lock()
						c.keepers.closed = true // every keep is dropped, as with a full queue
						c.keepers.mu.Unlock()
					}
					if path != "sync" {
						ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
					}
					_, _ = c.FetchNZB(ctx, core.Release{ID: "r1", GUID: "g1", Name: "Movie.2020.1080p", NZBURL: server.URL + "/nzb?id=g1"})
					c.cacheWriter.close() // drains payloads, keepers and the record
					var outcome, key string
					if err := db.QueryRowContext(t.Context(), `SELECT outcome,vault_key FROM newznab_fetches`).Scan(&outcome, &key); err != nil {
						t.Fatal(err)
					}
					wantKey := ""
					if keep == "kept" {
						wantKey = vault.RejectedKeyPrefix + body.reason + ":"
					}
					if outcome != fetchRejected+body.reason || (wantKey == "") != (key == "") || !strings.HasPrefix(key, wantKey) {
						t.Fatalf("record %q %q, want %s%s with key %q...", outcome, key, fetchRejected, body.reason, wantKey)
					}
				})
			}
		}
	}
}

// One indexer's records page from their own index, newest first, without
// sorting the record.
func TestFetchRecordIndexerPagesReadTheirIndex(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	pg := store.DialectOf(db) == store.Postgres
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3000 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO newznab_fetches(id,fetched_at,duration_ms,indexer_id,release_id,link_alias,name,size,title_key,show_key,purpose,requests,outcome,status,vault_key)
			VALUES(?,?,0,?,?,'','',0,0,0,'',1,'downloaded',200,'')`, fmt.Sprint("id", i), i, fmt.Sprint("idx", i%20), fmt.Sprint("r", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "ANALYZE"); err != nil {
		t.Fatal(err)
	}
	m := NewManager(db, nil, Options{})
	t.Cleanup(m.Close)
	// Pages follow the cursor without gaps or repeats.
	seen, cursor := 0, ""
	for {
		page, err := m.Fetches(ctx, FetchQuery{IndexerID: "idx3", Limit: 40, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range page.Fetches {
			if want := fmt.Sprint("id", 2983-seen*20); f.ID != want {
				t.Fatalf("record %d of idx3: %s, want %s", seen, f.ID, want)
			}
			seen++
		}
		if cursor = page.Next; cursor == "" {
			break
		}
	}
	if seen != 150 {
		t.Fatalf("%d records of idx3, want 150", seen)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	explain := "EXPLAIN QUERY PLAN "
	if pg {
		explain = "EXPLAIN "
		if _, err := conn.ExecContext(ctx, "SET enable_seqscan=off"); err != nil {
			t.Fatal(err)
		}
		defer conn.ExecContext(context.Background(), "RESET enable_seqscan")
	}
	rows, err := conn.QueryContext(ctx, explain+`SELECT id FROM newznab_fetches WHERE 1=1 AND (fetched_at<? OR (fetched_at=? AND id<?)) AND indexer_id=? ORDER BY fetched_at DESC, id DESC LIMIT ?`, 2000, 2000, "id2000", "idx3", 41)
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		cols, _ := rows.Columns()
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, fmt.Sprint(vals[len(vals)-1]))
	}
	rows.Close()
	text := strings.Join(plan, "\n")
	t.Logf("plan:\n%s", text)
	// SQLite walks the index in order. PostgreSQL may still prefer a top-N
	// sort of one indexer's rows at this size; only its use of the index is
	// checked there, not the planner's cost choice.
	if !strings.Contains(text, "newznab_fetches_indexer") || strings.Contains(text, "TEMP B-TREE") || strings.Contains(text, "Seq Scan") {
		t.Fatalf("indexer page does not walk its index:\n%s", text)
	}
}
