package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
)

func init() {
	// The catalogue and viewer state share this ancestry index. Allocated
	// keys have no decodable parent, even after metadata is withdrawn.
	Register("catalog_identity_ancestry", 1, `
CREATE TABLE catalog_allocated_child (
 key INTEGER PRIMARY KEY,
 show_key INTEGER NOT NULL,
 parent_key INTEGER NOT NULL,
 kind INTEGER NOT NULL,
 season INTEGER NOT NULL,
 episode INTEGER NOT NULL
);
CREATE INDEX catalog_allocated_child_show ON catalog_allocated_child(show_key,kind,season,episode,key);
CREATE INDEX catalog_allocated_child_parent ON catalog_allocated_child(parent_key,kind,key);`)
}

// RatingKeyKindSQL returns the semantic key kind for a trusted SQL column.
func RatingKeyKindSQL(key string) string {
	return fmt.Sprintf("(CASE WHEN %[1]s>%[2]d AND %[1]s<%[3]d THEN %[4]d ELSE %[1]s/1000000000000000 END)",
		key, core.AllocatedEpisodeBase, core.AllocatedEpisodeBase+core.AllocatedKeyMaxSeq, core.KindEpisode)
}

// CatalogShowKeySQL resolves show and child keys. allocatedShow is the show_key
// from a left join to catalog_allocated_child on key.
func CatalogShowKeySQL(key, allocatedShow string) string {
	return fmt.Sprintf(`COALESCE(%[2]s, CASE
		WHEN %[1]s/1000000000000000=2 THEN %[1]s
		WHEN %[1]s>=3000000000000000 AND %[1]s<3900000000000000 THEN 2000000000000000+%[1]s%%1000000000000000/10000
		WHEN %[1]s/1000000000000000=4 THEN 2000000000000000+%[1]s%%1000000000000000/10000000 END)`, key, allocatedShow)
}

// ChildCoordinates returns durable catalog coordinates for a season or
// episode. An unknown allocated key has zero coordinates.
func ChildCoordinates(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, key core.RatingKey) (show, parent core.RatingKey, season, episode int, err error) {
	if !key.Allocated() {
		return core.ShowKey(key.TMDB()), key.Parent(), key.Season(), key.Episode(), nil
	}
	err = db.QueryRowContext(ctx, `SELECT show_key,parent_key,season,episode FROM catalog_allocated_child WHERE key=?`, key).
		Scan(&show, &parent, &season, &episode)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}
