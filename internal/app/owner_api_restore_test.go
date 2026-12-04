package app

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

// ownerAPIServer is a started server with a local owner and one owner API
// token, returned as its secret.
func ownerAPIServer(t *testing.T, dataDir string) (*App, string) {
	t.Helper()
	ctx := context.Background()
	a, err := New(ctx, Options{DataDir: dataDir, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := local.CreateOwner(ctx, "owner", "owner test password")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := grants.IssueOwnerAPI(ctx, owner, "monitor", identity.ScopeRead, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := grants.ResolveOwnerAPI(ctx, token); err != nil {
		t.Fatal(err)
	}
	return a, token
}

func ownerAPIRefused(t *testing.T, a *App, token string) {
	t.Helper()
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := grants.ResolveOwnerAPI(context.Background(), token); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("an owner API token from the backup still works after the restore: %v", err)
	}
	var live, revoked int
	if err := a.db.QueryRow(`SELECT COALESCE(SUM(1-revoked),0),COALESCE(SUM(revoked),0) FROM identity_grants WHERE surface='owner-api'`).Scan(&live, &revoked); err != nil || live != 0 || revoked != 1 {
		t.Fatalf("owner API rows after the restore: live=%d revoked=%d %v", live, revoked, err)
	}
}

// Restoring a database image brings back the backup's grant rows; every
// owner API token among them is revoked before the server serves.
func TestRestoreRevokesOwnerAPITokens(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	a, token := ownerAPIServer(t, dataDir)
	snap, err := backup.New(a.db, a.cfg.Path(), filepath.Join(dataDir, "backups"), 7).Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	st, err := backup.StageLocal(ctx, dataDir, snap.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := backup.RequestStaged(dataDir, st.ID); err != nil {
		t.Fatal(err)
	}
	restored, err := New(ctx, Options{DataDir: dataDir, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if !restored.restoreApplied() {
		t.Fatalf("restore not applied: %+v", restored.restored)
	}
	ownerAPIRefused(t, restored, token)
}

// A restored dump imported at start (the PostgreSQL bundle format, which
// imports with triggers suspended) gets the same treatment.
func TestLogicalRestoreRevokesOwnerAPITokens(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	a, token := ownerAPIServer(t, src)
	dataDir := t.TempDir()
	dump, err := os.Create(filepath.Join(dataDir, backup.LogicalDumpFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ExportLogical(ctx, a.db, dump); err != nil {
		t.Fatal(err)
	}
	dump.Close()
	a.Close()
	for _, name := range []string{"config.json", config.CredentialKeyFile} {
		raw, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dataDir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	restored, err := New(ctx, Options{DataDir: dataDir, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if !restored.dumpImported {
		t.Fatal("dump not imported")
	}
	ownerAPIRefused(t, restored, token)
}

// A standalone dump import that stops once its transaction has committed
// and the dump is renamed, before the start goes any further, leaves no
// restored token working: the next start does not import again and still
// refuses it.
func TestInterruptedLogicalRestoreRefusesOwnerAPIToken(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	a, token := ownerAPIServer(t, src)
	dataDir := t.TempDir()
	dump, err := os.Create(filepath.Join(dataDir, backup.LogicalDumpFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ExportLogical(ctx, a.db, dump); err != nil {
		t.Fatal(err)
	}
	dump.Close()
	a.Close()
	for _, name := range []string{"config.json", config.CredentialKeyFile} {
		raw, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dataDir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The import step of a start, and then the process stops.
	db, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	imported, err := backup.ImportPending(ctx, db, dataDir)
	db.Close()
	if err != nil || !imported {
		t.Fatalf("import: %v %v", imported, err)
	}
	restored, err := New(ctx, Options{DataDir: dataDir, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if restored.dumpImported {
		t.Fatal("the dump was imported again")
	}
	ownerAPIRefused(t, restored, token)
}

// Tokens are created only while every live node knows them; a node that
// predates the migration report counts as not knowing them.
func TestOwnerAPINodesReady(t *testing.T) {
	current := map[string]int{"identity_grants": identity.OwnerAPISchema}
	older := map[string]int{"identity_grants": identity.OwnerAPISchema - 1}
	for _, c := range []struct {
		name  string
		nodes []cluster.Node
		ok    bool
	}{
		{"solo", []cluster.Node{{Name: "a", Live: true, Migrations: current}}, true},
		{"older live node", []cluster.Node{{Name: "a", Live: true, Migrations: current}, {Name: "b", Live: true, Migrations: older}}, false},
		{"node without a report", []cluster.Node{{Name: "a", Live: true, Migrations: current}, {Name: "b", Live: true}}, false},
		{"older node not live", []cluster.Node{{Name: "a", Live: true, Migrations: current}, {Name: "b", Migrations: older}}, true},
	} {
		err := ownerAPINodesReady(c.nodes)
		if (err == nil) != c.ok || (err != nil && !errors.Is(err, ErrOwnerAPINodesOld)) {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	a, err := New(context.Background(), Options{DataDir: t.TempDir(), Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.ownerAPIUnderstood(context.Background()); err != nil {
		t.Fatalf("a standalone server: %v", err)
	}
}

// stageImageRestore snapshots a's database, closes a and requests the
// snapshot's restore for the next start.
func stageImageRestore(t *testing.T, a *App, dataDir string) {
	t.Helper()
	ctx := context.Background()
	snap, err := backup.New(a.db, a.cfg.Path(), filepath.Join(dataDir, "backups"), 7).Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	st, err := backup.StageLocal(ctx, dataDir, snap.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := backup.RequestStaged(dataDir, st.ID); err != nil {
		t.Fatal(err)
	}
}

// fileOwnerAPIRows counts the owner API rows a database file holds on its
// own, without the WAL beside it: what is left of it after a power loss
// that loses every unsynced WAL frame.
func fileOwnerAPIRows(t *testing.T, path string) (live, revoked int) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	alone := filepath.Join(t.TempDir(), "ether.db")
	if err := os.WriteFile(alone, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", alone)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT COALESCE(SUM(1-revoked),0),COALESCE(SUM(revoked),0) FROM identity_grants WHERE surface='owner-api'`).Scan(&live, &revoked); err != nil {
		t.Fatal(err)
	}
	return live, revoked
}

// stageWALRestore requests, as the next start's restore, a copy of a's
// data directory taken while a runs, after its token was revoked: the
// database file holds the token live and only the WAL beside it holds the
// revocation, as when a server stops before a checkpoint. Original data
// that an undo puts back can look like this.
func stageWALRestore(t *testing.T, a *App, dataDir string) {
	t.Helper()
	ctx := context.Background()
	if _, err := a.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `UPDATE identity_grants SET revoked=1 WHERE surface='owner-api'`); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(dataDir, backup.StagedPrefix+"wal")
	if err := os.Mkdir(staged, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"config.json", config.CredentialKeyFile, "ether.db", "ether.db-wal"} {
		raw, err := os.ReadFile(filepath.Join(dataDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(staged, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a.Close()
	if live, _ := fileOwnerAPIRows(t, filepath.Join(staged, "ether.db")); live != 1 {
		t.Fatalf("the staged database file should hold the token live: %d", live)
	}
	if err := backup.RequestRestore(dataDir, backup.Pending{Staged: filepath.Base(staged), Kind: "snapshot", Source: "wal"}); err != nil {
		t.Fatal(err)
	}
}

// Confirming an image restore durably removes its record, so by then the
// revocation must be in the synced database file itself, not only in a
// WAL frame a power loss can drop. That holds when the revocation changed
// the token's row, and when the token was already revoked in a WAL that
// came with the restored files, where the revocation writes nothing.
func TestRestoreRevocationInDatabaseFile(t *testing.T) {
	for _, c := range []struct {
		name  string
		stage func(*testing.T, *App, string)
	}{
		{"snapshot", stageImageRestore},
		{"revoked in the restored WAL", stageWALRestore},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			dataDir := t.TempDir()
			a, token := ownerAPIServer(t, dataDir)
			c.stage(t, a, dataDir)
			restored, err := New(ctx, Options{DataDir: dataDir, Logger: quietLog()})
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			if !restored.restoreApplied() {
				t.Fatalf("restore not applied: %+v", restored.restored)
			}
			ownerAPIRefused(t, restored, token)
			if live, revoked := fileOwnerAPIRows(t, filepath.Join(dataDir, "ether.db")); live != 0 || revoked != 1 {
				t.Fatalf("the database file before the restore is confirmed: live=%d revoked=%d", live, revoked)
			}
		})
	}
}

// The full checkpoint runs once, after the revocation and while the
// restore is still unconfirmed, also when the revocation changed no row.
func TestRestoreCheckpointFollowsRevocation(t *testing.T) {
	for _, c := range []struct {
		name  string
		stage func(*testing.T, *App, string)
	}{
		{"snapshot", stageImageRestore},
		{"revoked in the restored WAL", stageWALRestore},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			dataDir := t.TempDir()
			a, token := ownerAPIServer(t, dataDir)
			c.stage(t, a, dataDir)
			calls := 0
			restoreCheckpoint = func(ctx context.Context, db *sql.DB) error {
				calls++
				var live int
				if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM identity_grants WHERE surface='owner-api' AND revoked=0`).Scan(&live); err != nil || live != 0 {
					t.Errorf("checkpoint before the revocation: live=%d %v", live, err)
				}
				if p, err := backup.ReadPending(dataDir); err != nil || p == nil || !p.Applied {
					t.Errorf("checkpoint without an unconfirmed restore: %+v %v", p, err)
				}
				return store.CheckpointFull(ctx, db)
			}
			t.Cleanup(func() { restoreCheckpoint = store.CheckpointFull })
			restored, err := New(ctx, Options{DataDir: dataDir, Logger: quietLog()})
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			if calls != 1 {
				t.Fatalf("full checkpoints during the restored start: %d", calls)
			}
			ownerAPIRefused(t, restored, token)
		})
	}
}

// A full checkpoint that fails or is held off leaves the restore
// unconfirmed: the start fails and the original data is put back.
func TestRestoreCheckpointFailureLeavesRestoreUnconfirmed(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	a, token := ownerAPIServer(t, dataDir)
	stageImageRestore(t, a, dataDir)
	restoreCheckpoint = func(context.Context, *sql.DB) error { return store.ErrCheckpointBusy }
	t.Cleanup(func() { restoreCheckpoint = store.CheckpointFull })
	if b, err := New(ctx, Options{DataDir: dataDir, Logger: quietLog()}); err == nil || !errors.Is(err, errRestoreRolledBack) {
		if b != nil {
			b.Close()
		}
		t.Fatalf("start on a restore whose checkpoint was held off: %v", err)
	}
	restoreCheckpoint = store.CheckpointFull
	if p, err := backup.ReadPending(dataDir); err != nil || p != nil {
		t.Fatalf("restore record after the rollback: %+v %v", p, err)
	}
	if rep, err := backup.ReadReport(dataDir); err != nil || rep == nil || rep.Status != "failed" || !rep.RolledBack {
		t.Fatalf("report after the held-off checkpoint: %+v %v", rep, err)
	}
	original, err := New(ctx, Options{DataDir: dataDir, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	if original.restoreApplied() {
		t.Fatal("the restore was applied again")
	}
	grants, err := identity.NewGrants(original.db, original.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := grants.ResolveOwnerAPI(ctx, token); err != nil {
		t.Fatalf("the original server's token after the rollback: %v", err)
	}
}

// A revocation that cannot commit leaves the restore unconfirmed: the
// start fails and the original data is put back.
func TestRestoreRevocationFailureLeavesRestoreUnconfirmed(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	a, token := ownerAPIServer(t, dataDir)
	if _, err := a.db.ExecContext(ctx, `CREATE TRIGGER owner_api_revoke_fails BEFORE UPDATE OF revoked ON identity_grants BEGIN SELECT RAISE(ABORT,'disk I/O error'); END`); err != nil {
		t.Fatal(err)
	}
	snap, err := backup.New(a.db, a.cfg.Path(), filepath.Join(dataDir, "backups"), 7).Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Only the backup fails to revoke.
	if _, err := a.db.ExecContext(ctx, `DROP TRIGGER owner_api_revoke_fails`); err != nil {
		t.Fatal(err)
	}
	a.Close()
	st, err := backup.StageLocal(ctx, dataDir, snap.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := backup.RequestStaged(dataDir, st.ID); err != nil {
		t.Fatal(err)
	}
	if b, err := New(ctx, Options{DataDir: dataDir, Logger: quietLog()}); err == nil || !errors.Is(err, errRestoreRolledBack) {
		if b != nil {
			b.Close()
		}
		t.Fatalf("start on a restore whose revocation failed: %v", err)
	}
	if p, err := backup.ReadPending(dataDir); err != nil || p != nil {
		t.Fatalf("restore record after the rollback: %+v %v", p, err)
	}
	if rep, err := backup.ReadReport(dataDir); err != nil || rep == nil || rep.Status != "failed" || !rep.RolledBack {
		t.Fatalf("report after the failed revocation: %+v %v", rep, err)
	}
	original, err := New(ctx, Options{DataDir: dataDir, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	if original.restoreApplied() {
		t.Fatal("the restore was applied again")
	}
	var triggers int
	if err := original.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name='owner_api_revoke_fails'`).Scan(&triggers); err != nil || triggers != 0 {
		t.Fatalf("the restored image is still in place: %d %v", triggers, err)
	}
	grants, err := identity.NewGrants(original.db, original.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := grants.ResolveOwnerAPI(ctx, token); err != nil {
		t.Fatalf("the original server's token after the rollback: %v", err)
	}
}
