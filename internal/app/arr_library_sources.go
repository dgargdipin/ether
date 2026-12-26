package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type arrServer struct {
	Kind string `json:"kind"`
	URL  string `json:"url"`
}

func arrServerAt(kind, url string) arrServer {
	return arrServer{kind, strings.TrimRight(strings.TrimSpace(url), "/")}
}

func replacementArrSource(previous arrServer, current []config.ArrIntegration) string {
	var replacement string
	for _, row := range current {
		if previous.URL == "" || arrServerAt(row.Kind, row.URL) != previous {
			continue
		}
		if replacement != "" {
			return ""
		}
		replacement = core.ArrCatalogueSourcePrefix + row.ID
	}
	return replacement
}

// Serialize connection removal, startup repair and library creation across
// nodes. The first write also acquires SQLite's writer lock.
func lockArrLibrarySources(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO libraries_state(k,v) VALUES('arr-library-sources','1')
		ON CONFLICT(k) DO UPDATE SET v=excluded.v`)
	return err
}

func (a *App) checkArrSettingsVersion(ctx context.Context, tx *sql.Tx, expected int64) error {
	if !a.clustered() {
		return nil
	}
	current, err := clusterconfig.NewShared(a.db).LockSharedVersion(ctx, tx)
	if err == nil && current != expected {
		return config.ErrSharedConflict
	}
	return err
}

// Include deleted libraries so restoring one cannot revive a broken source.
func rewriteArrLibrarySources(ctx context.Context, tx *sql.Tx, dialect store.Dialect, rewrite func(string) (string, error)) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,sources FROM libraries WHERE sources LIKE '%"arr:%' ORDER BY id`+store.ForUpdate(dialect))
	if err != nil {
		return err
	}
	type librarySources struct {
		id  int64
		raw string
	}
	var libraries []librarySources
	for rows.Next() {
		var lib librarySources
		if err := rows.Scan(&lib.id, &lib.raw); err != nil {
			rows.Close()
			return err
		}
		libraries = append(libraries, lib)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, lib := range libraries {
		var current []string
		if err := json.Unmarshal([]byte(lib.raw), &current); err != nil {
			return err
		}
		next := make([]string, 0, len(current))
		changed := false
		for _, source := range current {
			if !core.IsArrCatalogueSource(source) {
				next = append(next, source)
				continue
			}
			replacement, err := rewrite(source)
			if err != nil {
				return err
			}
			changed = changed || replacement != source
			if replacement == source || replacement != "" &&
				!slices.Contains(current, replacement) && !slices.Contains(next, replacement) {
				next = append(next, replacement)
			}
		}
		if !changed {
			continue
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE libraries SET sources=?,updated_at=? WHERE id=?`, string(raw), time.Now().Unix(), lib.id); err != nil {
			return err
		}
	}
	return nil
}

const arrServerStatePrefix = "arr-library-server:"

func recordArrServer(ctx context.Context, tx *sql.Tx, row config.ArrIntegration) error {
	raw, err := json.Marshal(arrServerAt(row.Kind, row.URL))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO libraries_state(k,v) VALUES(?,?)
		ON CONFLICT(k) DO UPDATE SET v=excluded.v WHERE libraries_state.v<>excluded.v`, arrServerStatePrefix+row.ID, string(raw))
	return err
}

// Run inside the schema migration transaction, after libraries and shared
// settings exist. On PostgreSQL the settings row is read under a write lock,
// so the migration never needs a version from a node's cached settings.
type arrMigrationDirectory struct{}

func init() {
	const component = "arr_library_sources"
	store.RegisterAfter(component, "libraries", "clusterconfig")
	store.Register(component, 1, "SELECT 1;")
	store.RegisterSQLiteApply(component, 1, func(ctx context.Context, tx *sql.Tx) error {
		return repairArrLibrarySources(ctx, tx, store.SQLite)
	})
	store.RegisterPostgresApply(component, 1, func(ctx context.Context, tx *sql.Tx) error {
		return repairArrLibrarySources(ctx, tx, store.Postgres)
	})
	store.RegisterRestore(component, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if !store.BackupRestore(ctx) || store.RestoreSourceVersion(ctx, component) >= 1 {
			return nil, nil
		}
		// A logical restore populates an already migrated database.
		return func(ctx context.Context, tx *sql.Tx) error {
			return repairArrLibrarySources(ctx, tx, store.RestoreDialect(ctx))
		}, nil
	})
}

func repairArrLibrarySources(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	var current []config.ArrIntegration
	var previous []config.ArrIntegration
	if dialect == store.Postgres {
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT doc FROM clusterconfig_shared WHERE id=1 FOR UPDATE`).Scan(&raw)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil // New cluster, with no shared Arr settings yet.
		case err != nil:
			return err
		}
		current, err = arrIdentities([]byte(raw))
		if err != nil {
			return err
		}
	} else {
		dir, _ := ctx.Value(arrMigrationDirectory{}).(string)
		if dir == "" {
			return nil
		}
		var err error
		current, err = readArrIdentities(filepath.Join(dir, "config.json"))
		if err != nil {
			return err
		}
		previous, err = readArrIdentities(filepath.Join(dir, "config.previous.json"))
		if err != nil {
			// A damaged settings backup cannot establish a match.
			previous = nil
		}
	}
	if len(current) == 0 {
		return nil
	}
	return rewriteArrLibrarySources(ctx, tx, dialect, func(source string) (string, error) {
		id := strings.TrimPrefix(source, core.ArrCatalogueSourcePrefix)
		if slices.ContainsFunc(current, func(row config.ArrIntegration) bool { return row.ID == id }) {
			return source, nil
		}
		var prior arrServer
		for _, row := range previous {
			if row.ID == id {
				prior = arrServerAt(row.Kind, row.URL)
				break
			}
		}
		if prior.URL == "" {
			var raw string
			err := tx.QueryRowContext(ctx, `SELECT v FROM libraries_state WHERE k=?`, arrServerStatePrefix+id).Scan(&raw)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
			if err == nil && json.Unmarshal([]byte(raw), &prior) != nil {
				return source, nil
			}
		}
		if replacement := replacementArrSource(prior, current); replacement != "" {
			return replacement, nil
		}
		return source, nil
	})
}

func readArrIdentities(path string) ([]config.ArrIntegration, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return arrIdentities(raw)
}

// Credentials are sealed independently. Read only the public identity fields.
func arrIdentities(raw []byte) ([]config.ArrIntegration, error) {
	var doc struct {
		ArrIntegrations []struct {
			ID, Kind, URL string
		} `json:"arrIntegrations"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	result := make([]config.ArrIntegration, 0, len(doc.ArrIntegrations))
	for _, row := range doc.ArrIntegrations {
		result = append(result, config.ArrIntegration{ID: row.ID, Kind: row.Kind, URL: row.URL})
	}
	return result, nil
}

func (a *App) currentArrIdentities(ctx context.Context) ([]config.ArrIntegration, int64, error) {
	effective := a.cfg.Read()
	if !a.clustered() {
		return effective.ArrIntegrations, 0, nil
	}
	doc, found, err := clusterconfig.NewShared(a.db).LoadShared(ctx)
	if err != nil {
		return nil, 0, err
	}
	if !found {
		return nil, 0, config.ErrSharedMissing
	}
	current, err := arrIdentities([]byte(doc.Doc))
	if err != nil {
		return nil, 0, err
	}
	declared := effective.SourceFileLocks().ArrIntegrations
	for _, row := range effective.ArrIntegrations {
		if slices.Contains(declared, row.ID) {
			current = append(current, row)
		}
	}
	return current, doc.Version, nil
}
