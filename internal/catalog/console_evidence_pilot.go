package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const consoleEvidenceWindow = 4096

func init() {
	const component = "catalog_console_evidence_probe"
	store.RegisterAfter(component, "catalog")
	store.Register(component, 1, `
CREATE INDEX catalog_release_evidence_title_cache ON catalog_release_evidence(rating_key,policy,cache_until,cached);
CREATE INDEX catalog_release_audio_title_lang ON catalog_release_audio_langs(rating_key,policy,lang,verified_until);
`)
	store.Register(component, 2, `CREATE INDEX catalog_release_cache_boundary ON catalog_release_evidence(policy,cache_until) WHERE cached>=0;`)
}

// The candidate query can drive from a selective evidence set. The ordered
// pilot already has a title key, so it uses title-first existence probes.
var consoleEvidenceProbes = strings.NewReplacer(
	"t.key NOT IN (SELECT ev.rating_key FROM catalog_release_evidence ev WHERE ", "NOT EXISTS (SELECT 1 FROM catalog_release_evidence ev WHERE ev.rating_key=t.key AND ",
	"t.key IN (SELECT ev.rating_key FROM catalog_release_evidence ev WHERE ", "EXISTS (SELECT 1 FROM catalog_release_evidence ev WHERE ev.rating_key=t.key AND ",
	"t.key IN (SELECT al.rating_key FROM catalog_release_audio_langs al WHERE ", "EXISTS (SELECT 1 FROM catalog_release_audio_langs al WHERE al.rating_key=t.key AND ",
)

type consoleEvidencePilotRow struct {
	key        core.RatingKey
	popularity any
}

// The ordered pilot visits a fixed number of physical index entries, then
// applies the complete filter/policy. A full page is globally correct because
// every key outside the window follows it. An incomplete window falls back to
// the selective candidate query; an exhausted window needs no second query.
func (c *Catalog) consoleEvidencePilot(ctx context.Context, typ core.MediaType, where string, args []any, seek consoleSeekRange, limit int) ([]consoleEvidencePilotRow, bool, error) {
	query := `WITH console_window AS MATERIALIZED (
 SELECT t.key,t.popularity FROM catalog_titles t` + c.indexedBy("catalog_titles_console_pop_page") + `
 WHERE t.type=? AND t.browsable=1 AND t.adult=0` + seek.predicate + `
 ORDER BY t.popularity DESC,t.key ASC LIMIT 4096
 ), console_matches AS MATERIALIZED (
 SELECT t.key,t.popularity FROM console_window w CROSS JOIN catalog_titles t
 WHERE t.key=w.key AND (` + consoleEvidenceProbes.Replace(where) + `) ORDER BY t.popularity DESC,t.key ASC LIMIT ?
 ) SELECT key,popularity,-1 FROM console_matches
 UNION ALL SELECT 0,0,COUNT(*) FROM console_window`
	values := []any{string(typ)}
	values = append(values, seek.args...)
	values = append(values, args...)
	values = append(values, limit)
	rows, err := c.db.QueryContext(ctx, query, values...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	matches := make([]consoleEvidencePilotRow, 0, limit)
	scanned := consoleEvidenceWindow
	for rows.Next() {
		var r consoleEvidencePilotRow
		var count int
		if err := rows.Scan(&r.key, &r.popularity, &count); err != nil {
			return nil, false, err
		}
		if count >= 0 {
			scanned = count
		} else {
			matches = append(matches, r)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return matches, len(matches) >= limit || scanned < consoleEvidenceWindow, nil
}
