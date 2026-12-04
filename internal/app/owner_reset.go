package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

// ResetOwnerPassword is an offline shell recovery operation for an existing
// installation. Use the service's data directory, user and database settings.
func ResetOwnerPassword(ctx context.Context, dataDir, username, password string) (string, error) {
	if _, err := os.Stat(filepath.Join(dataDir, "config.json")); err != nil {
		return "", fmt.Errorf("locate existing Ether configuration: %w", err)
	}
	lock, err := acquireInstanceLock(dataDir)
	if err != nil {
		return "", fmt.Errorf("stop Ether before resetting the owner password: %w", err)
	}
	defer lock.Release()

	cfg, err := config.Read(dataDir)
	if err != nil {
		return "", err
	}
	dbCfg := cfg.Database.Effective(os.Getenv)
	if !dbCfg.IsPostgres() {
		if _, err := os.Stat(filepath.Join(dataDir, "ether.db")); err != nil {
			return "", fmt.Errorf("locate existing Ether database: %w", err)
		}
	}
	db, _, err := store.OpenWith(ctx, store.Options{
		DataDir: dataDir, Driver: dbCfg.Driver, URL: dbCfg.URL,
		MigrationGate: func(context.Context, store.Querier, []string) error {
			return errors.New("start Ether to finish database migrations before resetting the owner password")
		},
	})
	if err != nil {
		return "", err
	}
	defer db.Close()
	local, err := identity.NewLocal(db)
	if err != nil {
		return "", err
	}
	return local.ResetOwnerPassword(ctx, username, password)
}
