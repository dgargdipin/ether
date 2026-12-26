package availability

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	versionCandidateLimit    = 24
	versionCandidateOrder    = `a.first_seen,a.id,a.source_id`
	versionCandidateVerified = `a.state='verified' AND a.policy=? AND a.verified_at>0`
	versionCandidateEvidence = `ev.rating_key=a.rating_key AND ev.release_id=a.id AND ev.source_id=a.source_id
				AND ev.policy=? AND ev.cached=1 AND ev.cache_until>? AND ev.info_hash<>''`
	versionCandidatePageLimit = 40
)

type candidateSource struct{ id, generation string }

func (s *Service) candidateSources() []candidateSource {
	feeds := s.feedSources()
	sources := make([]candidateSource, 0, len(feeds))
	for _, feed := range feeds {
		sources = append(sources, candidateSource{feed.ID, feed.Generation})
	}
	return sources
}

func candidateSourceFilter(prefix string, sources []candidateSource, args []any) (string, []any) {
	allowed := []string{"(" + prefix + "source_id='probe' AND " + prefix + "generation='probe')"}
	for _, source := range sources {
		allowed = append(allowed, "("+prefix+"source_id=? AND "+prefix+"generation=?)")
		args = append(args, source.id, source.generation)
	}
	return "(" + strings.Join(allowed, " OR ") + ")", args
}

type versionCandidatePageKey struct{}

type versionCandidatePage struct {
	service  *Service
	policy   string
	sources  []candidateSource
	revision uint64
	readAt   int64
	titles   map[core.RatingKey]versionCandidateRows
}

type versionCandidateRows struct {
	payloads []string
	expires  sql.NullInt64
}

// WithVersionCandidatePage loads the saved descriptors of an admitted On Deck
// page. It keeps the single-title limit before decoding and leaves resolver
// checks and ranking to the individual slot reads.
func (s *Service) WithVersionCandidatePage(ctx context.Context, keys []core.RatingKey) context.Context {
	if len(keys) == 0 || len(keys) > versionCandidatePageLimit || ctx.Err() != nil {
		return ctx
	}
	page := versionCandidatePage{
		service:  s,
		policy:   s.policy(),
		sources:  s.candidateSources(),
		revision: s.VisibilityGeneration(),
		readAt:   s.now().Unix(),
		titles:   make(map[core.RatingKey]versionCandidateRows, len(keys)),
	}
	unique := make([]core.RatingKey, 0, len(keys))
	for _, key := range keys {
		if _, ok := page.titles[key]; !ok {
			unique = append(unique, key)
			page.titles[key] = versionCandidateRows{}
		}
	}
	if len(unique) < 2 {
		return ctx
	}
	raw, err := json.Marshal(unique)
	if err != nil {
		return ctx
	}
	allowed, args := candidateSourceFilter("a.", page.sources, []any{string(raw), page.policy, page.policy, page.readAt, page.policy})
	args = append(args, versionCandidateLimit)
	dialect := store.DialectOf(s.db)
	// A cache verdict is unique by title, release and source. The join also
	// supplies the expiry for rows admitted solely by that verdict.
	payload := `a.payload, CASE WHEN NOT (` + versionCandidateVerified + `) THEN ev.cache_until END AS expires_at`
	torrentEvidence := `a.protocol='torrent' AND ` + versionCandidateEvidence
	filter := ` WHERE a.rating_key=wanted.rating_key AND ((` + versionCandidateVerified + `) OR ev.cache_until IS NOT NULL) AND ` + allowed
	query := `WITH wanted(rating_key) AS (` + ratingKeyJSONSet(dialect) + `) `
	if dialect == store.Postgres {
		evidence := ` LEFT JOIN LATERAL (
			SELECT ev.cache_until FROM catalog_release_evidence ev WHERE ` + torrentEvidence + ` OFFSET 0
		) ev ON TRUE`
		query += `SELECT wanted.rating_key, picked.payload, picked.expires_at
			FROM wanted CROSS JOIN LATERAL (
				SELECT ` + payload + `,a.first_seen,a.id,a.source_id FROM availability_releases a` + evidence + filter + `
				ORDER BY ` + versionCandidateOrder + ` LIMIT ?
			) picked ORDER BY wanted.rating_key,picked.first_seen,picked.id,picked.source_id`
	} else {
		evidence := ` LEFT JOIN catalog_release_evidence ev ON ` + torrentEvidence
		query += `SELECT rating_key,payload,expires_at FROM (
			SELECT a.rating_key,` + payload + `,
				ROW_NUMBER() OVER (PARTITION BY a.rating_key ORDER BY ` + versionCandidateOrder + `) AS candidate_rank
			FROM wanted CROSS JOIN availability_releases a` + evidence + filter + `
		) ranked WHERE candidate_rank <= ? ORDER BY rating_key,candidate_rank`
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return ctx
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var payload string
		var expires sql.NullInt64
		if err := rows.Scan(&key, &payload, &expires); err != nil {
			return ctx
		}
		entry := page.titles[key]
		entry.payloads = append(entry.payloads, payload)
		if expires.Valid && (!entry.expires.Valid || expires.Int64 < entry.expires.Int64) {
			entry.expires = expires
		}
		page.titles[key] = entry
	}
	if rows.Err() != nil {
		return ctx
	}
	return context.WithValue(ctx, versionCandidatePageKey{}, page)
}

func (s *Service) versionCandidatesFromPage(ctx context.Context, key core.RatingKey) ([]core.Release, bool) {
	page, ok := ctx.Value(versionCandidatePageKey{}).(versionCandidatePage)
	if !ok || page.service != s || ctx.Err() != nil {
		return nil, false
	}
	entry, read := page.titles[key]
	now := s.now().Unix()
	if !read || now < page.readAt || (entry.expires.Valid && now >= entry.expires.Int64) ||
		page.revision != s.VisibilityGeneration() || page.policy != s.policy() || !slices.Equal(page.sources, s.candidateSources()) {
		return nil, false
	}
	// Each consumer owns its descriptors, including nested release data.
	var out []core.Release
	for _, raw := range entry.payloads {
		if r, err := s.decode(raw); err == nil {
			out = append(out, r)
		}
	}
	return out, true
}
