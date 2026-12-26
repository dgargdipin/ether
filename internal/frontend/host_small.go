package frontend

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

// Host configuration snapshots and quality rules exchanged across the
// frontend boundary.
type HostConfig = config.Config
type HostQualityConfig = config.Quality

// ReleaseModeImmediate is the host's release mode without an availability gate.
const ReleaseModeImmediate = config.ModeImmediate

// Operator capabilities checked at frontend request boundaries.
const (
	OperatorDownloads = operatorpolicy.Downloads
	OperatorUpdates   = operatorpolicy.Updates
)

// ServerIdentity describes how this server presents its machine and build
// identity. Empty fields fall back to HostConfig or runtime defaults.
type ServerIdentity struct {
	MachineID       string
	FriendlyName    string
	Version         string // Plex-compatible server version, for Plex clients
	EtherVersion    string // Ether's own release version, for Ether-native clients
	Platform        string
	PlatformVersion string
}

// Cluster coordination primitives used by protocol adapters when clustered.
type ClusterBus = clusterbus.Bus
type ClusterNode = clusterbus.Node

const (
	ClusterTopicResync    = clusterbus.TopicResync
	ClusterMaxPayload     = clusterbus.MaxPayload
	ClusterPublishTimeout = clusterbus.PublishTimeout
)

func NewClusterOrigin() string                         { return clusterbus.NewOrigin() }
func TagClusterMessage(origin string, b []byte) []byte { return clusterbus.Tag(origin, b) }
func UntagClusterMessage(msg []byte) (string, []byte)  { return clusterbus.Untag(msg) }
func StandaloneClusterNode(id string) ClusterNode      { return clusterbus.NewHub().Node(id) }

// WithDatabaseTiming measures the database work in one frontend operation.
// An outer request observer continues to record the same queries.
func WithDatabaseTiming(ctx context.Context) (context.Context, func() time.Duration) {
	ctx, stats := store.WithQueryStats(ctx)
	return ctx, stats.DBTime
}

// Store helpers exposed across the frontend boundary.
func RegisterMigration(component string, version int, sql string) {
	store.Register(component, version, sql)
}

// RegisterPostgresMigration supplies the PostgreSQL form of a frontend migration.
func RegisterPostgresMigration(component string, version int, sql string) {
	store.RegisterDialect(component, version, store.Postgres, sql)
}

// DatabaseLockWait reports the write-lock wait recorded so far for the unit of
// work ctx measures (one HTTP request in production), and false when ctx
// carries no measurement. Callers log the difference between two readings.
func DatabaseLockWait(ctx context.Context) (time.Duration, bool) {
	stats := store.QueryStatsFrom(ctx)
	if stats == nil {
		return 0, false
	}
	return stats.LockWait(), true
}

func CarryQueryStats(ctx, request context.Context) context.Context {
	return store.CarryQueryStats(ctx, request)
}

func DetachQueryStats(ctx context.Context) context.Context {
	return store.DetachQueryStats(ctx)
}

func SQLPlaceholders(n int) string {
	return store.Placeholders(n)
}

// PostgresDatabase reports whether db is a PostgreSQL store.
func PostgresDatabase(db *sql.DB) bool { return store.DialectOf(db) == store.Postgres }

// BackgroundDatabase returns the pool reserved for background work, or db.
func BackgroundDatabase(db *sql.DB) *sql.DB { return store.BackgroundDB(db) }

// DiskUsage reports the total and free bytes on the volume holding path. If a
// subdirectory has not been created yet, it inspects the nearest existing
// ancestor on the same path.
func DiskUsage(path string) (total, free int64, err error) {
	if path == "" {
		return 0, 0, fs.ErrNotExist
	}
	cur := filepath.Clean(path)
	for {
		total, free, err = datafs.Usage(cur)
		if !errors.Is(err, fs.ErrNotExist) {
			return total, free, err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return 0, 0, err
		}
		cur = parent
	}
}
