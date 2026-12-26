package app

import (
	"context"
	"database/sql/driver"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// startupMigrationLockKey is a dedicated PostgreSQL session advisory lock key
// for non-SQL startup data migrations. It uses PostgreSQL's single-key int64
// lock space (disjoint from the two-key locks in store.migrationLockKey and
// cluster.DefaultLockKey) with a unique key name under store.LockHash.
var startupMigrationLockKey = store.LockHash("app:startup-data-migrations")

// withStartupMigrationLock serializes non-SQL startup data migrations across
// clustered PostgreSQL nodes so simultaneous boots on upgrade never race on
// shared settings, rules, or credential blobs. On SQLite or standalone servers
// it executes fn directly.
func (a *App) withStartupMigrationLock(ctx context.Context, fn func() error) error {
	if a == nil || !a.clustered() || a.db == nil || store.DialectOf(a.db) != store.Postgres {
		return fn()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	conn, err := a.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("startup migration lock: acquire connection: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(CAST(? AS BIGINT))`, startupMigrationLockKey); err != nil {
		// A canceled acquire may have reached the server; discard the session.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
		return fmt.Errorf("startup migration lock: acquire: %w", err)
	}
	defer func() {
		uctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(uctx, `SELECT pg_advisory_unlock(CAST(? AS BIGINT))`, startupMigrationLockKey); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}()
	return fn()
}
