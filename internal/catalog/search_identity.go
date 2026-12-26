package catalog

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Index entries contain the catalogue key that search can carry into a
	// canonical match. PostgreSQL can build these covering indexes after
	// readiness because the existing external-ID indexes also serve the lookup.
	store.RegisterAfter("catalog_search_identity", "catalog")
	store.Register("catalog_search_identity", 1, `
CREATE INDEX IF NOT EXISTS catalog_search_imdb_identity ON catalog_titles(imdb,type,key)
 WHERE manual_type='' AND imdb<>'' AND type IN ('movie','show');
CREATE INDEX IF NOT EXISTS catalog_search_tvdb_identity ON catalog_titles(tvdb,type,key)
 WHERE manual_type='' AND tvdb>0 AND type IN ('movie','show');`)
}

func (c *Catalog) searchIdentityInputs(titles []core.Title) (string, string, error) {
	type input [7]any
	wanted := make([]input, 0, len(titles))
	for i, title := range titles {
		kind := sourceTitleKind(title.Type)
		var packed core.RatingKey
		if title.IDs.TMDB > 0 && kind != 0 {
			packed = packedTitleKey(title.Type, title.IDs.TMDB)
		}
		wanted = append(wanted, input{
			title.Key, title.Type, title.IDs.TMDB, strings.ToLower(strings.TrimSpace(title.IDs.IMDB)),
			title.IDs.TVDB, packed, i,
		})
	}
	data, err := json.Marshal(wanted)
	if err != nil {
		return "", "", err
	}
	source := `SELECT value->>0,value->>1,value->>2,value->>3,value->>4,value->>5,value->>6 FROM json_each(?)`
	if store.DialectOf(c.db) == store.Postgres {
		source = `SELECT CAST(value->>0 AS BIGINT),value->>1,CAST(value->>2 AS BIGINT),
			value->>3,CAST(value->>4 AS BIGINT),CAST(value->>5 AS BIGINT),CAST(value->>6 AS INTEGER)
			FROM json_array_elements(CAST(? AS JSON))`
	}
	return `WITH wanted(source_key,type,tmdb,imdb,tvdb,packed,ordinal) AS (` + source + `), ` +
		canonicalSearchMatchesSQL(), string(data), nil
}

// searchCanonicalKeys resolves one identity per bounded live result.
func (c *Catalog) searchCanonicalKeys(ctx context.Context, titles []core.Title) ([]core.RatingKey, error) {
	if len(titles) == 0 {
		return nil, nil
	}
	prefix, data, err := c.searchIdentityInputs(titles)
	if err != nil {
		return nil, err
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), prefix+" SELECT ordinal,canonical_key FROM matches", data)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make([]core.RatingKey, len(titles))
	for rows.Next() {
		var ordinal int
		var key core.RatingKey
		if err := rows.Scan(&ordinal, &key); err != nil {
			return nil, err
		}
		keys[ordinal] = key
	}
	return keys, rows.Err()
}

// canonicalSearchMatchesSQL resolves external identities from current catalogue
// rows. A registry entry can point to an earlier choice after another title
// appears with the same external ID, so it cannot prove uniqueness.
func canonicalSearchMatchesSQL() string {
	unique := func(column, value string) string {
		return `(SELECT CASE WHEN COUNT(*)=1 THEN MIN(key) WHEN COUNT(*)>1 THEN 0 END FROM (
			SELECT t.key FROM catalog_titles t
			WHERE t.type=w.type AND t.type IN ('movie','show') AND t.manual_type=''
			AND t.` + column + `=` + value + `
			AND ` + searchWithoutAlias("t.key") + ` LIMIT 2
		) AS candidates)`
	}
	return `identity_candidates AS (
		SELECT w.ordinal,w.source_key,w.type,w.imdb,w.tvdb,
			CASE WHEN w.packed<>0 THEN
				COALESCE((SELECT t.key FROM catalog_titles t
					WHERE t.key=w.packed AND t.type=w.type AND t.tmdb_id=w.tmdb
					AND t.manual_type='' AND ` + searchWithoutAlias("t.key") + `),
					NULLIF(` + unique("tmdb_id", "w.tmdb") + `,0),w.packed)
			END AS tmdb_key,
			CASE WHEN w.packed=0 AND w.type IN ('movie','show') AND w.imdb<>''
				THEN ` + unique("imdb", "w.imdb") + ` END AS imdb_key,
			CASE WHEN w.packed=0 AND w.type IN ('movie','show') AND w.tvdb>0
				THEN ` + unique("tvdb", "w.tvdb") + ` END AS tvdb_key
		FROM wanted w
	), imdb_peers AS (
		SELECT type,imdb,COALESCE(MIN(tmdb_key),MIN(source_key)) AS key
		FROM identity_candidates WHERE imdb<>'' AND type IN ('movie','show')
		GROUP BY type,imdb HAVING COUNT(*)>1 AND COUNT(DISTINCT tmdb_key)<=1
			AND (COUNT(tmdb_key)>0 OR COUNT(DISTINCT NULLIF(tvdb,0))<=1)
	), tvdb_peers AS (
		SELECT type,tvdb,COALESCE(MIN(tmdb_key),MIN(source_key)) AS key
		FROM identity_candidates WHERE tvdb>0 AND type IN ('movie','show')
		GROUP BY type,tvdb HAVING COUNT(*)>1 AND COUNT(DISTINCT tmdb_key)<=1
			AND (COUNT(tmdb_key)>0 OR COUNT(DISTINCT NULLIF(imdb,''))<=1)
	), identity_evidence AS (
		SELECT c.ordinal,c.source_key,c.tmdb_key,
			NULLIF(COALESCE(c.imdb_key,i.key),0) AS imdb_key,
			NULLIF(COALESCE(c.tvdb_key,v.key),0) AS tvdb_key
		FROM identity_candidates c LEFT JOIN imdb_peers i ON i.type=c.type AND i.imdb=c.imdb
		LEFT JOIN tvdb_peers v ON v.type=c.type AND v.tvdb=c.tvdb
	), matches AS MATERIALIZED (
		SELECT ordinal,CASE
			WHEN tmdb_key IS NOT NULL THEN tmdb_key
			WHEN imdb_key IS NOT NULL AND tvdb_key IS NOT NULL AND imdb_key<>tvdb_key THEN source_key
			ELSE COALESCE(imdb_key,tvdb_key,source_key)
		END AS canonical_key
		FROM identity_evidence
	)`
}
