package backup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// clusterNodes returns two backup services sharing one database, each
// with its own data directory, as two cluster nodes would have.
func clusterNodes(t *testing.T) (a, b *Service) {
	t.Helper()
	db := store.OpenTest(t) // PostgreSQL when ETHER_TEST_POSTGRES is set
	node := func(id string) *Service {
		dir := t.TempDir()
		cfg := filepath.Join(dir, "config.json")
		if err := os.WriteFile(cfg, []byte(`{"server":{"friendlyName":"`+id+`"}}`), 0600); err != nil {
			t.Fatal(err)
		}
		s := New(db, cfg, filepath.Join(dir, "backups"), 7)
		s.SetCluster(Node{ID: "id-" + id, Name: id})
		return s
	}
	return node("a"), node("b")
}

func byName(snaps []Snapshot, name string) (Snapshot, bool) {
	for _, s := range snaps {
		if s.Name == name {
			return s, true
		}
	}
	return Snapshot{}, false
}

func TestClusterSharedRetentionSerializesPublication(t *testing.T) {
	a, b := clusterNodes(t)
	if store.DialectOf(a.db) != store.Postgres {
		t.Skip("shared publication uses a PostgreSQL advisory lock")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	if err := a.Configure(ctx, Settings{IntervalHours: 24, Retain: 1, SharedDir: dir, SkipVault: true}); err != nil {
		t.Fatal(err)
	}
	previous, err := a.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	holder, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	defer func() {
		cancel()
		_ = holder.Rollback()
		workers.Wait()
	}()
	key := backupLocationLock(*a.clusterNode(), dir, true)
	if err := store.LockKey(ctx, store.Postgres, holder, key); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 2)
	start := func(s *Service) *store.QueryStats {
		job, stats := store.WithQueryStats(ctx)
		stats.TrackAllStatements()
		workers.Go(func() {
			_, err := s.Create(job)
			finished <- err
		})
		return stats
	}
	waitForPublisher := func(stats *store.QueryStats) {
		t.Helper()
		for {
			for _, statement := range stats.Statements() {
				if strings.Contains(statement.SQL, "pg_try_advisory_lock") {
					return
				}
			}
			select {
			case err := <-finished:
				t.Fatalf("publisher finished before taking the shared lock: %v", err)
			case <-ctx.Done():
				t.Fatalf("waiting for a publisher to take the shared lock: %v", ctx.Err())
			case <-time.After(time.Millisecond):
			}
		}
	}
	waitForPublisher(start(a))
	// The existing archive must still be present until publishing and
	// pruning can hold the same cluster-wide lock as record reconciliation.
	stillThere, err := listArchives(dir)
	if err != nil || len(stillThere) != 1 || stillThere[0].Name != previous.Name {
		t.Errorf("waiting publisher changed the existing archive: %+v, err=%v", stillThere, err)
	}
	waitForPublisher(start(b))
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case err := <-finished:
			if err != nil {
				t.Errorf("shared backup: %v", err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	listed, err := a.Snapshots(ctx)
	if err != nil || len(listed) != 1 {
		t.Fatalf("shared backup records: %+v, err=%v", listed, err)
	}
	files, err := listArchives(dir)
	if err != nil || len(files) != 1 || files[0].Name != listed[0].Name || files[0].Name == previous.Name {
		t.Fatalf("shared backup files: %+v, want the recorded replacement %+v, err=%v", files, listed, err)
	}
}

func TestClusterBackupsListEveryNode(t *testing.T) {
	ctx := context.Background()
	a, b := clusterNodes(t)
	sa, err := a.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := b.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sb.Node != "b" || sb.NodeID != "id-b" || sb.Shared {
		t.Fatalf("created %+v", sb)
	}
	list, err := a.Snapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("list %+v", list)
	}
	if got, _ := byName(list, sa.Name); got.Node != "a" || got.Remote || got.Size == 0 {
		t.Fatalf("own bundle %+v", got)
	}
	if got, _ := byName(list, sb.Name); got.Node != "b" || !got.Remote {
		t.Fatalf("other node's bundle %+v", got)
	}

	// Downloading another node's bundle explains where it is.
	api, _ := backupAPI(t, a, true)
	w := call{method: "POST", path: "/export/" + sb.Name, body: exportBody(testPassword), owner: true}.do(api)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), `node \"b\"`) {
		t.Fatalf("export of b's bundle on a: %d %s", w.Code, w.Body.String())
	}
	w = call{method: "POST", path: "/export/" + sa.Name, body: exportBody(testPassword), owner: true}.do(api)
	if w.Code != http.StatusOK {
		t.Fatalf("export of a's own bundle: %d", w.Code)
	}

	// Listing reads the published records. The node that owns the file
	// publishes the removal during reconciliation.
	if err := os.Remove(filepath.Join(b.dir, sb.Name)); err != nil {
		t.Fatal(err)
	}
	list, err = b.Snapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := byName(list, sb.Name); !ok {
		t.Fatalf("listing reconciled a removed bundle: %+v", list)
	}
	if err := b.ReconcileSnapshots(ctx); err != nil {
		t.Fatal(err)
	}
	list, err = a.Snapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := byName(list, sb.Name); ok || len(list) != 1 {
		t.Fatalf("removed bundle still listed: %+v", list)
	}
}

func TestClusterBackupsSharedDirectory(t *testing.T) {
	ctx := context.Background()
	a, b := clusterNodes(t)
	shared := t.TempDir()
	// Settings are shared (one database): set on a, used by b.
	api, _ := backupAPI(t, a, true)
	w := call{method: "POST", path: "/settings", body: []byte(`{"intervalHours":24,"retain":2,"sharedDir":` + strconv.Quote(shared) + `}`), owner: true}.do(api)
	if w.Code != 200 {
		t.Fatalf("settings: %d %s", w.Code, w.Body.String())
	}
	// A client that does not know the field leaves it alone.
	w = call{method: "POST", path: "/settings", body: []byte(`{"intervalHours":12,"retain":2}`), owner: true}.do(api)
	if st, _ := b.Settings(ctx); w.Code != 200 || st.SharedDir != shared || st.IntervalHours != 12 {
		t.Fatalf("settings after partial update: %+v (%d)", st, w.Code)
	}
	var names []string
	for i := 0; i < 3; i++ {
		sn, err := b.Create(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !sn.Shared {
			t.Fatalf("not written to the shared directory: %+v", sn)
		}
		names = append(names, sn.Name)
	}
	if _, err := os.Stat(filepath.Join(shared, names[2])); err != nil {
		t.Fatal(err)
	}
	if own, _ := b.List(); len(own) != 0 {
		t.Fatalf("bundle written to b's own directory: %+v", own)
	}
	list, err := a.Snapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Retention (2) applies to the shared directory.
	if len(list) != 2 {
		t.Fatalf("list %+v", list)
	}
	got, ok := byName(list, names[2])
	if !ok || !got.Shared || got.Remote || got.Node != "b" {
		t.Fatalf("shared bundle %+v", got)
	}
	// Any node can serve a shared bundle.
	w = call{method: "POST", path: "/export/" + names[2], body: exportBody(testPassword), owner: true}.do(api)
	if w.Code != http.StatusOK {
		t.Fatalf("export of a shared bundle on a: %d", w.Code)
	}
	var body struct {
		Settings Settings `json:"settings"`
	}
	w = call{method: "GET", path: "/", owner: true}.do(api)
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Settings.SharedDir != shared {
		t.Fatalf("settings in listing: %+v %v", body.Settings, err)
	}
	if err := a.Configure(ctx, Settings{IntervalHours: 1, Retain: 1, SharedDir: "relative/dir"}); err == nil {
		t.Fatal("relative shared directory accepted")
	}
}

// A standalone server lists only its own directory, rejects a shared
// directory and returns the same JSON as before.
func TestStandaloneBackupsUnchanged(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfg, []byte(`{"server":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	s := New(store.OpenTest(t), cfg, filepath.Join(dir, "backups"), 7)
	sn, err := s.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sn.Node != "" || sn.NodeID != "" {
		t.Fatalf("standalone snapshot tagged with a node: %+v", sn)
	}
	if err := s.Configure(ctx, Settings{IntervalHours: 1, Retain: 1, SharedDir: dir}); err == nil {
		t.Fatal("standalone server accepted a shared directory")
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	for _, field := range []string{"node", "nodeId", "shared", "remote", "sharedDir"} {
		if strings.Contains(w.Body.String(), `"`+field+`"`) {
			t.Fatalf("standalone listing has %q: %s", field, w.Body.String())
		}
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM backup_files`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("standalone bundle recorded: n=%d err=%v", n, err)
	}
}
