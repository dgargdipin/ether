package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func init() {
	store.Register("catalog_network_artwork", 1, `
		CREATE TABLE catalog_network_artwork (
			name TEXT PRIMARY KEY,
			tmdb_id INTEGER NOT NULL,
			logo_path TEXT NOT NULL
		);
	`)
	store.Register("catalog_network_artwork", 2, `
		CREATE INDEX catalog_network_artwork_tmdb_logo ON catalog_network_artwork(tmdb_id, name)
		WHERE logo_path<>'';
	`)
}

// NetworkArtwork reads the latest known logo from show details by indexed name.
func (c *Catalog) NetworkArtwork(ctx context.Context, name string) (id int, path string, err error) {
	err = c.db.QueryRowContext(ctx, "SELECT tmdb_id, logo_path FROM catalog_network_artwork WHERE name=?", name).Scan(&id, &path)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

// NetworkArtworkByID resolves explicitly configured network IDs, even when
// the collection title is different from the network name.
func (c *Catalog) NetworkArtworkByID(ctx context.Context, id int) (path string, err error) {
	err = c.db.QueryRowContext(ctx, `SELECT logo_path FROM catalog_network_artwork
		WHERE tmdb_id=? AND logo_path<>'' ORDER BY name LIMIT 1`, id).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

func posterBrand(id int, name, path string) *core.PosterBrand {
	if !core.ValidArtworkPath(path) || !(strings.HasSuffix(path, ".png") || strings.HasSuffix(path, ".svg")) {
		path = ""
	}
	return &core.PosterBrand{ID: id, Name: name, LogoPath: path}
}

func (c *Catalog) rememberNetworkArtwork(ctx context.Context, networks []tmdb.Network) {
	if c.db == nil || len(networks) == 0 {
		return
	}
	var values []string
	var args []any
	seen := map[string]bool{}
	for _, network := range networks {
		name := strings.ToLower(strings.TrimSpace(network.Name))
		if network.ID <= 0 || name == "" || seen[name] {
			continue
		}
		seen[name] = true
		path := network.LogoPath
		if !core.ValidArtworkPath(path) || !(strings.HasSuffix(path, ".png") || strings.HasSuffix(path, ".svg")) {
			path = ""
		}
		values = append(values, "(?,?,?)")
		args = append(args, name, network.ID, path)
	}
	if len(values) == 0 {
		return
	}
	_, err := c.db.ExecContext(ctx, `INSERT INTO catalog_network_artwork(name, tmdb_id, logo_path) VALUES `+
		strings.Join(values, ",")+` ON CONFLICT(name) DO UPDATE SET tmdb_id=excluded.tmdb_id, logo_path=excluded.logo_path
		WHERE (excluded.logo_path<>'' OR catalog_network_artwork.logo_path='')
		AND (catalog_network_artwork.tmdb_id<>excluded.tmdb_id OR catalog_network_artwork.logo_path<>excluded.logo_path)`, args...)
	if err != nil && ctx.Err() == nil {
		c.log.DebugContext(ctx, "catalog: store network artwork", "err", err)
	}
}
