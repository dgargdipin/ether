package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestAutoSpecialistRuntimePreparationAndValidation(t *testing.T) {
	pgClustered := config.Database{Driver: "pgx", URL: "postgres://db.internal/ether"}
	pgStandalone := config.Database{Driver: "pgx", URL: "postgres://db.internal/ether", Mode: config.DatabaseModeStandalone}
	sqliteDB := config.Database{}

	for _, role := range []config.NodeRole{
		config.RoleServer,
		config.RoleSource,
		config.RoleTranscode,
		config.RoleDelivery,
	} {
		t.Run("clustered_"+string(role), func(t *testing.T) {
			cfg := config.Defaults(t.TempDir())
			cfg.Server.NodeRoles = config.NodeRoles{role}
			cfg.Transcode.MaxTranscodes = 12

			a := &App{log: quietLog()}
			a.prepareAutoSpecialistRuntime(cfg, pgClustered)
			if a.deployment == nil || !a.deployment.autoManaged {
				t.Fatalf("expected auto-managed deploymentRuntime for %s", role)
			}
			if !slices.Equal(a.deployment.settings.Roles, config.NodeRoles{role}) {
				t.Fatalf("deployment roles = %v, want [%s]", a.deployment.settings.Roles, role)
			}
			if a.deployment.settings.Capacity != 12 {
				t.Fatalf("capacity = %d, want 12", a.deployment.settings.Capacity)
			}
			if a.deployment.settings.ClockSkewMillis != 2000 || !a.deployment.settings.ClockBoundKnown {
				t.Fatalf("clock bound = (%dms, %v), want (2000ms, true)",
					a.deployment.settings.ClockSkewMillis, a.deployment.settings.ClockBoundKnown)
			}
			if err := a.validateRuntimeSettings(cfg.Server, pgClustered); err != nil {
				t.Fatalf("validateRuntimeSettings(%s) failed: %v", role, err)
			}
		})

		t.Run("standalone_rejected_"+string(role), func(t *testing.T) {
			for _, db := range []config.Database{sqliteDB, pgStandalone} {
				cfg := config.Defaults(t.TempDir())
				cfg.Server.NodeRoles = config.NodeRoles{role}
				a := &App{log: quietLog()}
				a.prepareAutoSpecialistRuntime(cfg, db)
				if a.deployment != nil {
					t.Fatalf("standalone db %+v must not prepare auto specialist runtime", db)
				}
				if err := a.validateRuntimeSettings(cfg.Server, db); err == nil {
					t.Fatalf("standalone db %+v accepted specialist role %s", db, role)
				}
			}
		})
	}

	// Unsupported subsets and background-only stay fail-closed even on clustered Postgres.
	for _, roles := range []config.NodeRoles{
		{config.RoleBackground},
		{config.RoleServer, config.RoleDelivery},
		{config.RoleSource, config.RoleTranscode},
		{"unknown"},
	} {
		cfg := config.Defaults(t.TempDir())
		cfg.Server.NodeRoles = roles
		a := &App{log: quietLog()}
		a.prepareAutoSpecialistRuntime(cfg, pgClustered)
		if a.deployment != nil {
			t.Fatalf("unsupported roles %v prepared auto deploymentRuntime", roles)
		}
		if err := a.validateRuntimeSettings(cfg.Server, pgClustered); err == nil {
			t.Fatalf("unsupported roles %v accepted", roles)
		}
	}

	// Full servers stay dormant during prepareAutoSpecialistRuntime so buildCluster
	// keeps clock bound (0, false) unless offload or a specialist peer activates it.
	fullCfg := config.Defaults(t.TempDir())
	a := &App{log: quietLog()}
	a.prepareAutoSpecialistRuntime(fullCfg, pgClustered)
	if a.deployment != nil {
		t.Fatal("full server must remain dormant during prepareAutoSpecialistRuntime")
	}
	if err := a.validateRuntimeSettings(fullCfg.Server, pgClustered); err != nil {
		t.Fatalf("full server rejected: %v", err)
	}
}

func TestClusterWantsAutoPrivateSwitchOffAndSpecialistActivation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfgStore, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cfgStore.Close()

	solo := cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "self", Name: "full-1"}}, nil)
	fm := &liveMembers{fakeMembers: fakeMembers{Solo: solo}}
	a := &App{cfg: cfgStore, cluster: fm, log: quietLog()}

	// Dormant switch-off promise: full server with only non-accepting full-server peer.
	fm.set(
		cluster.Node{ID: "self", Live: true},
		cluster.Node{ID: "peer-full", Live: true, Caps: cluster.Caps{AcceptRemoteTranscodes: false}},
	)
	if active, known := a.clusterWantsAutoPrivate(ctx); !known || active {
		t.Fatalf("dormant full cluster got (active=%v, known=%v), want (false, true)", active, known)
	}

	// A draining or offline specialist peer must not wake a dormant full server.
	fm.set(
		cluster.Node{ID: "self", Live: true},
		cluster.Node{ID: "worker-draining", Live: true, Draining: true, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleTranscode}}},
		cluster.Node{ID: "worker-offline", Live: false, Caps: cluster.Caps{Roles: config.NodeRoles{config.RoleDelivery}}},
	)
	if active, known := a.clusterWantsAutoPrivate(ctx); !known || active {
		t.Fatalf("draining/offline specialist got (active=%v, known=%v), want (false, true)", active, known)
	}

	// Any live non-draining specialist peer activates the full server's auto private runtime.
	for _, role := range []config.NodeRole{config.RoleServer, config.RoleSource, config.RoleTranscode, config.RoleDelivery} {
		fm.set(
			cluster.Node{ID: "self", Live: true},
			cluster.Node{ID: "spec-1", Live: true, Caps: cluster.Caps{Roles: config.NodeRoles{role}}},
		)
		if active, known := a.clusterWantsAutoPrivate(ctx); !known || !active {
			t.Fatalf("live %s specialist peer got (active=%v, known=%v), want (true, true)", role, active, known)
		}
	}

	// Loopback-bound full server without explicit InternalAddress stays blocked.
	if err := cfgStore.Update(func(c *config.Config) error {
		c.Server.BindAddress = "127.0.0.1"
		c.Server.InternalAddress = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if active, known := a.clusterWantsAutoPrivate(ctx); !known || active {
		t.Fatalf("loopback-blocked full server got (active=%v, known=%v), want (false, true)", active, known)
	}

	// A specialist node itself always wants auto private runtime.
	if err := cfgStore.Update(func(c *config.Config) error {
		c.Server.BindAddress = ""
		c.Server.NodeRoles = config.NodeRoles{config.RoleTranscode}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fm.set(cluster.Node{ID: "self", Live: true})
	if active, known := a.clusterWantsAutoPrivate(ctx); !known || !active {
		t.Fatalf("self specialist got (active=%v, known=%v), want (true, true)", active, known)
	}
}

func TestPendingRoleChangeRollbackAndConfirmation(t *testing.T) {
	dir := t.TempDir()
	cfgStore, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cfgStore.Close()

	if err := cfgStore.Update(func(c *config.Config) error {
		c.Server.NodeRoles = config.NodeRoles{config.RoleTranscode}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	writeMarker := func(prev, target config.NodeRoles) {
		t.Helper()
		raw, err := json.Marshal(pendingRoleRecovery{
			PreviousRoles: prev,
			TargetRoles:   target,
			CreatedAt:     time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(rolePendingPath(dir), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	a := &App{cfg: cfgStore, opts: Options{DataDir: dir}, log: quietLog()}

	// Mismatched target roles must not roll back unrelated config.
	writeMarker(nil, config.NodeRoles{config.RoleDelivery})
	if a.rollbackPendingRoleChange(errors.New("boom")) {
		t.Fatal("mismatched pending marker rolled back config")
	}
	if !slices.Equal(cfgStore.Read().Server.NodeRoles, config.NodeRoles{config.RoleTranscode}) {
		t.Fatalf("roles changed on mismatched marker: %v", cfgStore.Read().Server.NodeRoles)
	}

	// Matching pending marker rolls back config.json to previous full-server roles and clears marker.
	writeMarker(nil, config.NodeRoles{config.RoleTranscode})
	if !a.rollbackPendingRoleChange(errors.New("private listener failed")) {
		t.Fatal("expected rollbackPendingRoleChange to revert matching role change")
	}
	if !cfgStore.Read().Server.NodeRoles.FullServer() {
		t.Fatalf("expected reverted full server roles, got %v", cfgStore.Read().Server.NodeRoles)
	}
	if _, err := os.Stat(rolePendingPath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected role_pending.json removed after rollback, got %v", err)
	}
	// Reload from disk to prove persistence.
	reloaded, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close()
	if !reloaded.Read().Server.NodeRoles.FullServer() {
		t.Fatalf("persisted roles not reverted: %v", reloaded.Read().Server.NodeRoles)
	}

	// Confirmation clears role_pending.json without modifying the new active roles.
	if err := cfgStore.Update(func(c *config.Config) error {
		c.Server.NodeRoles = config.NodeRoles{config.RoleSource}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	writeMarker(nil, config.NodeRoles{config.RoleSource})
	a.confirmPendingRoleChange()
	if _, err := os.Stat(rolePendingPath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected role_pending.json removed after confirmation, got %v", err)
	}
	if !slices.Equal(cfgStore.Read().Server.NodeRoles, config.NodeRoles{config.RoleSource}) {
		t.Fatalf("confirmation altered roles: %v", cfgStore.Read().Server.NodeRoles)
	}
}

func TestStandbyDeferMigrationsLeaseGuardAndRenewal(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)

	leaseA := &cluster.UpdateLease{DB: db, NodeID: "node-a", TTL: 2 * time.Minute}
	ok, err := leaseA.Acquire(ctx, "0.4.2")
	if err != nil || !ok {
		t.Fatalf("node-a acquire failed: ok=%v err=%v", ok, err)
	}
	before, err := leaseA.Holder(ctx)
	if err != nil || before == nil {
		t.Fatalf("holder lookup failed: %v", err)
	}

	// Simulate node-a stopping cleanly (its cluster_nodes row is gone) while still
	// holding cluster_update_lease during a standby deferMigrations restart.
	soloB := cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "node-b", Name: "b"}}, nil)
	fmB := &fakeMembers{Solo: soloB, nodes: []cluster.Node{{ID: "node-b", Name: "b", Live: true}}}
	appB := &App{db: db, cluster: fmB, log: quietLog()}
	cuB := &clusterUpdates{a: appB, lease: &cluster.UpdateLease{DB: db, NodeID: "node-b"}}
	if !cuB.mustKeepServing(ctx) {
		t.Fatal("node-b must keep serving while node-a holds cluster_update_lease even after node-a leaves cluster_nodes")
	}

	// Node-b must not renew or steal node-a's lease while deferred.
	if renewed, err := renewUpdateLeaseWhileDeferred(ctx, db, "node-b", "0.4.2"); err != nil || renewed {
		t.Fatalf("node-b unexpectedly renewed node-a lease: renewed=%v err=%v", renewed, err)
	}

	// Node-a renews its own lease while waiting on deferMigrations.
	if renewed, err := renewUpdateLeaseWhileDeferred(ctx, db, "node-a", "0.4.2"); err != nil || !renewed {
		t.Fatalf("node-a failed to renew its lease while deferred: renewed=%v err=%v", renewed, err)
	}
	after, err := leaseA.Holder(ctx)
	if err != nil || after == nil || after.NodeID != "node-a" {
		t.Fatalf("unexpected holder after renewal: %+v err=%v", after, err)
	}
	if after.ExpiresAt.Before(before.ExpiresAt) {
		t.Fatalf("renewal moved expiry backwards: before=%v after=%v", before.ExpiresAt, after.ExpiresAt)
	}

	// Once node-a releases the lease, node-b is no longer held back, and
	// renewUpdateLeaseWhileDeferred will not acquire an unheld lease.
	if err := leaseA.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if cuB.mustKeepServing(ctx) {
		t.Fatal("node-b still held back after node-a released cluster_update_lease")
	}
	if renewed, err := renewUpdateLeaseWhileDeferred(ctx, db, "node-a", "0.4.2"); err != nil || renewed {
		t.Fatalf("renewUpdateLeaseWhileDeferred must not acquire unheld lease: renewed=%v err=%v", renewed, err)
	}

	// Structured deferredMigrationError preserves store.ErrMigrationDeferred and blocking node names.
	derr := &deferredMigrationError{
		blockingNodes: []string{"node-b (0.4.1)"},
		pending:       []string{"catalog/31"},
	}
	if !errors.Is(derr, store.ErrMigrationDeferred) {
		t.Fatal("deferredMigrationError must unwrap to store.ErrMigrationDeferred")
	}
	if !strings.Contains(derr.Error(), "node-b (0.4.1)") || !strings.Contains(derr.Error(), "catalog/31") {
		t.Fatalf("unexpected error text: %s", derr.Error())
	}
	if got := blockingNodesFromMigrationErr(derr); !slices.Equal(got, []string{"node-b (0.4.1)"}) {
		t.Fatalf("blockingNodesFromMigrationErr = %v, want [node-b (0.4.1)]", got)
	}
}
