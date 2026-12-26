package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/updater"
)

// Rolling updates (HA phase 5a).
//
// A clustered node that can update itself installs a release only while it
// holds the cluster update lease (cluster.UpdateLease), so nodes restart
// one at a time. Before installing it drains: its heartbeat says draining,
// so the leader drops its addresses from the published connections (and a
// draining leader hands leadership over); playback admits no new sessions
// on it (clients retry and reach another node); and the updater waits for
// this node's own sessions to end, up to Updates.MaxDrain. At shutdown the
// node releases the leader lock first so another node takes over at once.
// The restarted node renews the lease while confirming its health and
// releases it once confirmed (updater.Coordinator).
//
// Schema: migrations are applied under PostgreSQL's cluster-wide advisory
// lock (store.migratePostgres) before the node joins the cluster, and are
// additive by convention, so nodes still on the previous release keep
// working on the newer schema. Each node heartbeats the migrations its
// binary knows; a node that finds migrations it does not know (the
// database was migrated by a newer node) logs a warning and continues.
// Owners who prefer not to migrate past running older nodes set
// database.deferMigrations; the node then waits at startup until no live
// node lacks the pending migrations. The first Prism identity transition always
// defers past pre-Prism nodes, independent of that setting (see startupMigrationsGate).

// leaseOpTimeout bounds each update-lease query.
const leaseOpTimeout = 5 * time.Second

// clusterUpdates is the updater.Coordinator of a clustered node.
type clusterUpdates struct {
	a     *App
	lease *cluster.UpdateLease
}

var _ updater.DrainPropagator = (*clusterUpdates)(nil)

func (a *App) newClusterUpdates() *clusterUpdates {
	return &clusterUpdates{a: a, lease: &cluster.UpdateLease{DB: a.db, NodeID: a.cluster.Self().ID}}
}

func (c *clusterUpdates) AcquireUpdate(ctx context.Context, version string) (bool, string, error) {
	ctx, cancel := context.WithTimeout(ctx, leaseOpTimeout)
	defer cancel()
	// Another node's turn: report it. Otherwise only take the turn if a
	// peer stays in service while this node restarts.
	if h, err := c.lease.Holder(ctx); err == nil && h != nil && h.NodeID != "" &&
		h.NodeID != c.a.cluster.Self().ID {
		return false, c.a.nodeName(ctx, h.NodeID), nil
	}
	if c.mustKeepServing(ctx) {
		return false, "", nil
	}
	ok, err := c.lease.Acquire(ctx, version)
	if errors.Is(err, cluster.ErrVersionFailed) {
		return false, "", fmt.Errorf("%w: %v", updater.ErrClusterRolledBack, err)
	}
	if err != nil || ok {
		return ok, c.a.cluster.Self().Name, err
	}
	h, err := c.lease.Holder(ctx)
	if err != nil || h == nil {
		return false, "", err
	}
	return false, c.a.nodeName(ctx, h.NodeID), nil
}

func (c *clusterUpdates) ReleaseUpdate(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, leaseOpTimeout)
	defer cancel()
	return c.lease.Release(ctx)
}

func (c *clusterUpdates) ReportFailed(ctx context.Context, version string) error {
	ctx, cancel := context.WithTimeout(ctx, leaseOpTimeout)
	defer cancel()
	return c.lease.ReportFailed(ctx, version)
}

// SetDraining toggles the rolling updater's drain ownership bit without
// overwriting manual, CLI, or shutdown drain ownership.
func (c *clusterUpdates) SetDraining(draining bool) {
	c.a.setDrainOwner(drainOwnerUpdater, draining)
	c.a.applyDrainState("rolling_update")
}

// PropagateDrain flushes this node's draining heartbeat synchronously when the
// cluster backend supports BeatSync, falling back to an asynchronous beat.
func (c *clusterUpdates) PropagateDrain(ctx context.Context) error {
	if c == nil || c.a == nil || c.a.cluster == nil {
		return nil
	}
	if syncer, ok := c.a.cluster.(interface{ BeatSync(context.Context) error }); ok {
		return syncer.BeatSync(ctx)
	}
	if pg, ok := c.a.cluster.(*cluster.Postgres); ok {
		pg.Beat()
	}
	return nil
}

// nodeName is a node's display name, or its ID when unknown.
func (a *App) nodeName(ctx context.Context, id string) string {
	if nodes, err := a.cluster.AllNodes(ctx); err == nil {
		for _, n := range nodes {
			if n.ID == id && n.Name != "" {
				return n.Name
			}
		}
	}
	return id
}

// nodeDraining is this node's heartbeated draining flag.
func (a *App) nodeDraining() bool { return a.draining.Load() }

// stepDownForShutdown withdraws from elections at the start of graceful
// shutdown and releases leadership if this node holds it.
func (a *App) stepDownForShutdown() {
	pg, ok := a.cluster.(*cluster.Postgres)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pg.StepDown(ctx)
}

// warnNewerSchema logs when the shared database holds migrations this
// binary does not know: another node runs a newer release.
func (a *App) warnNewerSchema(ctx context.Context) {
	unknown, err := store.UnknownApplied(ctx, a.db)
	if err != nil || len(unknown) == 0 {
		return
	}
	a.log.Warn("database: the shared schema was migrated by a newer Ether release; continuing because migrations are additive — update this node",
		"version", a.opts.Version, "unknownMigrations", strings.Join(unknown, ","))
}

// deferredMigrationError wraps store.ErrMigrationDeferred with structured
// blocking node names and pending migration identifiers so startup retry
// logging can surface exactly which live nodes block schema advancement.
type deferredMigrationError struct {
	blockingNodes []string
	pending       []string
}

func (e *deferredMigrationError) Error() string {
	return fmt.Sprintf("%s: live node(s) %s run a release without migrations %s (migration deferral required); waiting for them to update or stop",
		store.ErrMigrationDeferred, strings.Join(e.blockingNodes, ", "), strings.Join(e.pending, ","))
}

func (e *deferredMigrationError) Unwrap() error { return store.ErrMigrationDeferred }

func blockingNodesFromMigrationErr(err error) []string {
	var deferred *deferredMigrationError
	if errors.As(err, &deferred) {
		return slices.Clone(deferred.blockingNodes)
	}
	return nil
}

// renewUpdateLeaseWhileDeferred renews cluster_update_lease if this node
// already holds it while waiting on database.deferMigrations at startup.
// It never acquires an unheld lease or takes over another node's lease.
func renewUpdateLeaseWhileDeferred(ctx context.Context, db *sql.DB, selfID, version string) (bool, error) {
	if db == nil || selfID == "" {
		return false, nil
	}
	opCtx, cancel := context.WithTimeout(ctx, leaseOpTimeout)
	defer cancel()
	lease := &cluster.UpdateLease{DB: db, NodeID: selfID}
	holder, err := lease.Holder(opCtx)
	if err != nil || holder == nil || holder.NodeID != selfID {
		return false, err
	}
	leaseVersion := version
	if leaseVersion == "" {
		leaseVersion = holder.Version
	}
	return lease.Acquire(opCtx, leaseVersion)
}

// renewDeferredUpdateLease keeps this node's existing cluster_update_lease alive
// while startup waits on database.deferMigrations, and logs which live older
// nodes are blocking migration advancement.
func (a *App) renewDeferredUpdateLease(ctx context.Context, dbURL, selfID, version string, deferErr error) {
	if dbURL == "" || selfID == "" {
		return
	}
	db, err := sql.Open(store.PostgresDriverName, dbURL)
	if err != nil {
		return
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	renewed, err := renewUpdateLeaseWhileDeferred(ctx, db, selfID, version)
	if err != nil {
		if a != nil && a.log != nil {
			a.log.Warn("database: could not renew cluster update lease while waiting for deferred migrations",
				"err", err, "blockingNodes", strings.Join(blockingNodesFromMigrationErr(deferErr), ", "))
		}
		return
	}
	if renewed && a != nil && a.log != nil {
		a.log.Info("database: renewed cluster update lease while waiting for deferred migrations",
			"blockingNodes", strings.Join(blockingNodesFromMigrationErr(deferErr), ", "))
	}
}

func (a *App) runDeferredPostgresIndexes(ctx context.Context) {
	if store.DialectOf(a.db) != store.Postgres {
		return
	}
	var gate store.MigrationGate
	if a.clustered() {
		gate = startupMigrationsGate(a.cluster.Self().ID, a.cfg.Get().Database.DeferMigrations, clusterLiveAfter, time.Now)
	}
	// A missing-index repair that finds the index-build session taken stops
	// at once, queued (store.RepairMissingIndexes). Each release of the
	// session resumes it, on whichever node it is queued.
	defer a.watchIndexBuildReleases()()
	store.RunDeferredPostgresIndexes(ctx, a.db, gate, a.log)
	if a.availability != nil && ctx.Err() == nil {
		a.availability.WakeSeasonRevisits()
	}
	if a.catalog != nil {
		a.catalog.RunPostgresPersonTitleRank(ctx)
		a.catalog.RunPostgresStoredLexicon(ctx)
	}
	if ctx.Err() == nil {
		// The console drops its progress line now rather than at its next poll.
		a.publishDashboard()
		// The open released the migration lock and the upgrade work above
		// is done: the indexes the database should have and lacks are
		// rebuilt, once.
		a.repairMissingIndexes()
	}
	// The hook stays until the server stops.
	<-ctx.Done()
}

// startupMigrationsGate defers migrations with incompatible data changes
// even when optional deferral is disabled. Old identity writers bypass the
// Prism epoch. The Prism runbook also revokes old
// writer credentials to prevent an older binary restarting after migration.
func startupMigrationsGate(selfID string, deferAll bool, liveAfter time.Duration, now func() time.Time) store.MigrationGate {
	older := olderNodesGate(selfID, liveAfter, now)
	return func(ctx context.Context, q store.Querier, pending []string) error {
		if deferAll {
			return older(ctx, q, pending)
		}
		var incompatible []string
		for _, migration := range pending {
			switch migration {
			case "auth/5":
				incompatible = append(incompatible, migration)
			}
		}
		if len(incompatible) == 0 {
			return nil
		}
		return older(ctx, q, incompatible)
	}
}

// olderNodesGate defers this node's pending migrations while another live
// node runs a binary that does not know them (database.deferMigrations).
// Nodes that predate the migrations report count as not knowing them.
func olderNodesGate(selfID string, liveAfter time.Duration, now func() time.Time) store.MigrationGate {
	return func(ctx context.Context, q store.Querier, pending []string) error {
		var hasTable, hasReport bool
		if err := q.QueryRowContext(ctx, `SELECT to_regclass('cluster_nodes') IS NOT NULL`).Scan(&hasTable); err != nil || !hasTable {
			return err // a new cluster: nobody to wait for
		}
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) > 0 FROM information_schema.columns
WHERE table_schema = current_schema() AND table_name = 'cluster_nodes' AND column_name = 'migrations'`).Scan(&hasReport); err != nil {
			return err
		}
		cols := `name, version, ''`
		if hasReport {
			cols = `name, version, migrations`
		}
		rows, err := q.QueryContext(ctx, `SELECT `+cols+` FROM cluster_nodes WHERE id <> ? AND last_seen >= (`+store.ClockMillisSQL(store.Postgres)+` - ?)`,
			selfID, liveAfter.Milliseconds())
		if err != nil {
			return err
		}
		defer rows.Close()
		var older []string
		for rows.Next() {
			var name, version, raw string
			if err := rows.Scan(&name, &version, &raw); err != nil {
				return err
			}
			known := map[string]int{}
			if raw != "" {
				_ = json.Unmarshal([]byte(raw), &known)
			}
			for _, p := range pending {
				comp, v, _ := strings.Cut(p, "/")
				if n, _ := strconv.Atoi(v); known[comp] < n {
					older = append(older, fmt.Sprintf("%s (%s)", name, version))
					break
				}
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(older) > 0 {
			return &deferredMigrationError{
				blockingNodes: older,
				pending:       slices.Clone(pending),
			}
		}
		return nil
	}
}

// ownerAPIUnderstood reports whether every live node serving this
// database runs a binary that knows owner API tokens (it heartbeats the
// identity_grants migration that came with them). An older node lists
// them with the console sign-ins and revokes them on sign-out everywhere,
// so the console creates none until every live node has been updated.
func (a *App) ownerAPIUnderstood(ctx context.Context) error {
	if a.cluster == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, leaseOpTimeout)
	defer cancel()
	nodes, err := a.cluster.AllNodes(ctx)
	if err != nil {
		return err
	}
	return ownerAPINodesReady(nodes)
}

// ErrOwnerAPINodesOld means a live node does not know owner API tokens yet.
var ErrOwnerAPINodesOld = errors.New("a cluster node runs a release without owner API tokens")

func ownerAPINodesReady(nodes []cluster.Node) error {
	var older []string
	for _, n := range nodes {
		if n.Live && n.Migrations["identity_grants"] < identity.OwnerAPISchema {
			older = append(older, fmt.Sprintf("%s (%s)", n.Name, n.Version))
		}
	}
	if len(older) > 0 {
		return fmt.Errorf("%w: update %s first", ErrOwnerAPINodesOld, strings.Join(older, ", "))
	}
	return nil
}

// UpgradeLeaseInfo describes an active cluster update lease in an UpgradeSummary.
type UpgradeLeaseInfo struct {
	NodeID     string    `json:"nodeId"`
	NodeName   string    `json:"nodeName,omitempty"`
	Version    string    `json:"version"`
	AcquiredAt time.Time `json:"acquiredAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

// UpgradeSummary summarizes release alignment, lagging nodes, schema status,
// and active update-lease ownership across live cluster members.
type UpgradeSummary struct {
	LatestVersion string              `json:"latestVersion,omitempty"`
	Skewed        bool                `json:"skewed"`
	Versions      map[string][]string `json:"versions,omitempty"`
	BehindNodes   []string            `json:"behindNodes,omitempty"`
	SchemaAhead   bool                `json:"schemaAhead,omitempty"`
	Lease         *UpgradeLeaseInfo   `json:"lease,omitempty"`
}

// ClusterUpgradeSummary builds an UpgradeSummary from the cluster's node list,
// current update lease holder (if any), and whether the shared database schema
// is ahead of the local binary. Offline nodes are excluded from version skew
// and lag calculations.
func ClusterUpgradeSummary(nodes []cluster.Node, lease *cluster.LeaseHolder, schemaAhead bool) UpgradeSummary {
	summary := UpgradeSummary{SchemaAhead: schemaAhead}
	versions := map[string][]string{}
	names := make(map[string]string, len(nodes))
	liveNodes := make([]cluster.Node, 0, len(nodes))
	for _, n := range nodes {
		label := n.Name
		if label == "" {
			label = n.ID
		}
		if n.ID != "" {
			names[n.ID] = label
		}
		if !n.Live {
			continue
		}
		liveNodes = append(liveNodes, n)
		versions[n.Version] = append(versions[n.Version], label)
		if summary.LatestVersion == "" || versionAhead(n.Version, summary.LatestVersion) {
			summary.LatestVersion = n.Version
		}
	}
	if len(versions) > 0 {
		for v := range versions {
			slices.Sort(versions[v])
		}
		summary.Versions = versions
	}
	summary.Skewed = len(versions) > 1
	if summary.LatestVersion != "" {
		for _, n := range liveNodes {
			if versionBehind(n.Version, summary.LatestVersion) {
				label := n.Name
				if label == "" {
					label = n.ID
				}
				summary.BehindNodes = append(summary.BehindNodes, label)
			}
		}
		slices.Sort(summary.BehindNodes)
	}
	if lease != nil && lease.NodeID != "" {
		name := names[lease.NodeID]
		if name == "" {
			name = lease.NodeID
		}
		summary.Lease = &UpgradeLeaseInfo{
			NodeID:     lease.NodeID,
			NodeName:   name,
			Version:    lease.Version,
			AcquiredAt: lease.AcquiredAt,
			ExpiresAt:  lease.ExpiresAt,
		}
	}
	return summary
}

func versionAhead(candidate, current string) bool {
	if candidate == current {
		return false
	}
	if updater.Newer(candidate, current) {
		return true
	}
	_, errA := updater.ParseVersion(candidate)
	_, errB := updater.ParseVersion(current)
	return errA != nil && errB != nil && candidate > current
}

func versionBehind(v, latest string) bool {
	if v == latest {
		return false
	}
	if cmp, err := updater.CompareVersions(v, latest); err == nil {
		return cmp < 0
	}
	if updater.Newer(latest, v) {
		return true
	}
	_, errA := updater.ParseVersion(v)
	_, errB := updater.ParseVersion(latest)
	return errA != nil && errB != nil && v < latest
}

// versionWarning names the releases running in the cluster when they
// differ (a rolling update in progress, or a node left behind).
func versionWarning(nodes []cluster.Node) string {
	versions := map[string][]string{}
	var order []string
	for _, n := range nodes {
		if !n.Live {
			continue
		}
		if _, ok := versions[n.Version]; !ok {
			order = append(order, n.Version)
		}
		versions[n.Version] = append(versions[n.Version], n.Name)
	}
	if len(order) < 2 {
		return ""
	}
	parts := make([]string, 0, len(order))
	for _, v := range order {
		parts = append(parts, v+": "+strings.Join(versions[v], ", "))
	}
	return "Nodes run different Ether releases (" + strings.Join(parts, "; ") + "). This is expected during a rolling update; otherwise update the older nodes."
}

// mustKeepServing reports whether this node has to stay up for now because
// restarting it would leave no other node serving clients: other nodes are
// recorded but none is live and accepting sessions (a two-node cluster
// whose peer is down, or whose peer is itself draining), or another node
// currently holds the cluster update lease (for example, while restarting or
// waiting on database.deferMigrations after removing its cluster_nodes row at
// clean shutdown). A node alone in the cluster may update, and a node already
// holding the lease (renewing through its own update) is never held back.
func (c *clusterUpdates) mustKeepServing(ctx context.Context) bool {
	self := c.a.cluster.Self()
	if c.lease != nil {
		if h, err := c.lease.Holder(ctx); err == nil && h != nil && h.NodeID != "" {
			if h.NodeID == self.ID {
				return false
			}
			if c.a != nil && c.a.log != nil {
				c.a.log.Info("updater: waiting to update while another node holds the cluster update lease",
					"holder", c.a.nodeName(ctx, h.NodeID), "version", h.Version)
			}
			return true
		}
	}
	nodes, err := c.a.cluster.AllNodes(ctx)
	if err != nil {
		return true // membership unknown: do not risk taking the last node down
	}
	if !self.ServerEligible() {
		// A specialist restart does not displace public client traffic.
		// Keep the existing live-peer guard for specialist updates.
		return othersUnavailable(nodes, self.ID, false)
	}
	if othersNotServing(nodes, self.ID) {
		c.a.log.Info("updater: waiting to update until another cluster node is serving")
		return true
	}
	return false
}

// othersNotServing reports whether other nodes are recorded but none of
// them is live and accepting new sessions.
func othersNotServing(nodes []cluster.Node, self string) bool {
	return othersUnavailable(nodes, self, true)
}

func othersUnavailable(nodes []cluster.Node, self string, requireServer bool) bool {
	hasPeer := false
	for _, n := range nodes {
		if n.ID == self {
			continue
		}
		hasPeer = true
		if n.Live && !n.Draining && (!requireServer || n.ServerEligible()) {
			return false
		}
	}
	return hasPeer
}
