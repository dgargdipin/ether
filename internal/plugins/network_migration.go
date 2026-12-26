package plugins

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

// Public IP literals used to be covered by the manifest alone. They now need
// an exact local-host entry. Migrate only public literals: declarations never
// conferred permission to dial a private address without a separate grant.
const publicIPGrantsBackfill = "plugins_public_ip_grants_backfill"

func publicIPGrantsChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	r, err := store.NextKeyRange(ctx, tx, "plugins_installed", "i", "id", cursor, 64)
	if err != nil {
		return "", false, err
	}
	if err := migrateDeclaredPublicIPGrants(ctx, tx, r.Where, r.Args); err != nil {
		return "", false, err
	}
	return r.Next, r.Last, nil
}

// migrateDeclaredPublicIPGrants keeps the public IP literals declared by the
// installed plugins i that match where.
func migrateDeclaredPublicIPGrants(ctx context.Context, tx *sql.Tx, where string, args []any) error {
	rows, err := tx.QueryContext(ctx, `SELECT i.id, i.manifest, COALESCE(g.grants,'{}')
		FROM plugins_installed i LEFT JOIN plugins_grants g ON g.plugin=i.id WHERE `+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	type update struct{ id, grants string }
	var updates []update
	for rows.Next() {
		var id, manifest, grants string
		if err := rows.Scan(&id, &manifest, &grants); err != nil {
			return err
		}
		// Use the saved declaration so current manifest validation does not
		// reject otherwise readable records from older versions.
		var man Manifest
		var g Grants
		if json.Unmarshal([]byte(manifest), &man) != nil || man.Ether == nil ||
			json.Unmarshal([]byte(grants), &g) != nil {
			continue
		}
		if !keepDeclaredPublicIPGrants(man, &g) {
			continue
		}
		raw, err := json.Marshal(g)
		if err != nil {
			return err
		}
		updates = append(updates, update{id, string(raw)})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, u := range updates {
		if _, err := tx.ExecContext(ctx, `INSERT INTO plugins_grants(plugin,grants) VALUES(?,?)
			ON CONFLICT(plugin) DO UPDATE SET grants=excluded.grants`, u.id, u.grants); err != nil {
			return err
		}
	}
	return nil
}

func keepDeclaredPublicIPGrants(man Manifest, g *Grants) bool {
	if man.Ether == nil || g.revoked("network") {
		return false
	}
	before := len(g.LocalHosts)
	for _, entry := range DeclaredLocalHosts(man) {
		host := entry
		if name, _, err := net.SplitHostPort(entry); err == nil {
			host = name
		}
		ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
		if err == nil && safefetch.IsPublicIP(ip) && !slices.Contains(g.LocalHosts, entry) {
			g.LocalHosts = append(g.LocalHosts, entry)
		}
	}
	return len(g.LocalHosts) != before
}
