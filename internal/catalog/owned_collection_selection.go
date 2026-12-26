package catalog

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// OwnedCollectionSelection proves ordinary persisted collections by indexed
// membership. Its exception IDs need the collection engine's serving rules.
type OwnedCollectionSelection struct {
	db            *sql.DB
	base, witness string
	args          []any
	scoped        bool
	// counted says the release totals hold every collection
	// (collectionReleaseBackfill); until then the page counts its rows.
	counted    bool
	now, owner int64
	typ        core.MediaType
	// scopeTotal answers a scoped total from the maintained scope counts.
	// ok is false when the scope is not a catalogue tally shape.
	scopeTotal func(ctx context.Context, witness string, witnessArgs []any, now int64) (total int, ok bool, err error)
	// scopeCandidates lists, by index, a superset of the scoped
	// collections whose witness can fail. ok is false when the scope is
	// not a catalogue tally shape.
	scopeCandidates func(ctx context.Context, now int64) (query string, args []any, ok bool, err error)
}

func (s *OwnedCollectionSelection) order(ctx context.Context) string {
	return store.CollectionOrderSQL(store.DialectOf(s.db), core.RequestedCollectionOrder(ctx))
}

// OwnedCollectionSelection builds the membership proof for Plex's unscoped
// collection listing.
func (m *Mirror) OwnedCollectionSelection(owner int64, typ core.MediaType) *OwnedCollectionSelection {
	return newOwnedCollectionSelection(m.db, m.now(), owner, typ, "", nil)
}

// ScopedOwnedCollectionSelection adds the exact SQL scope already used to
// count the viewer's shared collection members.
func (c *Catalog) ScopedOwnedCollectionSelection(ctx context.Context, owner int64, typ core.MediaType, filter core.Filter) (*OwnedCollectionSelection, error) {
	where, args, err := c.collectionMemberPredicate(ctx, filter)
	if err != nil {
		return nil, err
	}
	selection := newOwnedCollectionSelection(c.db, c.now(), owner, typ, where, args)
	// The same filter collectionMemberPredicate compiled.
	paged := c.viewerPaging(ctx, normalizeConsoleFilter(filter))
	selection.scopeTotal = func(ctx context.Context, witness string, witnessArgs []any, now int64) (int, bool, error) {
		return c.collectionScopeTotal(ctx, owner, typ, paged, witness, witnessArgs, now)
	}
	selection.scopeCandidates = func(ctx context.Context, now int64) (string, []any, bool, error) {
		return c.collectionScopeExceptionCandidates(ctx, owner, typ, paged, now)
	}
	return selection, nil
}

func newOwnedCollectionSelection(db *sql.DB, now time.Time, owner int64, typ core.MediaType, scope string, scopeArgs []any) *OwnedCollectionSelection {
	base := ` FROM collections_specs s WHERE (owner_user_id=0 OR owner_user_id=?)
		AND (browse_mode<0 OR (browse_mode>0 AND (?='' OR browse_type IN (?, 'mixed'))))`
	witness := `(browse_mode=1 AND last_built_at<>0 AND build_hash<>'' AND EXISTS (
		SELECT 1 FROM collections_members cm JOIN catalog_titles t ON t.key=cm.key
		WHERE cm.spec_id=s.id AND t.adult=0 AND ` + collectionMemberReleasedSQL + ` LIMIT 1 OFFSET 0
	)`
	args := []any{owner, typ, typ, now.Unix()}
	// An upgrade fills the projection after the server listens; until it
	// has, the witness reads the members, as a scoped selection does.
	projected, _ := store.Applied(context.Background(), db, collectionReleaseBackfill, 1)
	if scope == "" && projected {
		witness = `EXISTS(SELECT 1 FROM collections_release_projection p WHERE p.id=s.id AND p.release_at<=?)`
		if store.DialectOf(db) == store.Postgres {
			// A collection with a queued member write is read from its
			// source until the fold refreshes its projection.
			witness = `(CASE WHEN s.id IN (` + collectionReleasePendingSpecs + `)
				THEN EXISTS(SELECT 1 FROM collections_release_source r WHERE r.id=s.id AND r.release_at<=?)
				ELSE EXISTS(SELECT 1 FROM collections_release_projection p WHERE p.id=s.id AND p.release_at<=?) END)`
			args = append(args, now.Unix())
		}
	} else {
		args = append(args, now.Unix())
	}
	if scope != "" {
		witness += ` AND EXISTS (
			SELECT 1 FROM collections_members cm JOIN catalog_titles t ON t.key=cm.key
			WHERE cm.spec_id=s.id AND cm.shared=1 AND (` + scope + `) LIMIT 1 OFFSET 0
		)`
		args = append(args, scopeArgs...)
		witness += ")"
	}
	return &OwnedCollectionSelection{db: db, base: base, witness: witness, args: args, scoped: scope != "", counted: scope == "" && projected,
		now: now.Unix(), owner: owner, typ: typ}
}

// collectionExceptionSpecs lists the collections that are not plain built
// membership collections, by their partial index.
const collectionExceptionSpecs = `SELECT id FROM collections_specs WHERE owner_user_id IN (0,?) AND (browse_mode<>1 OR last_built_at=0 OR build_hash='')`

// ExceptionIDs lists the collections the witness cannot prove. Once the
// scope projection's indexes exist, it reads them from index ranges that
// follow the exceptions (rule collections, collections no member admits yet,
// and those holding a title the catalogue tally re-checks), never every
// collection the viewer can see, and judges only those by the witness.
func (s *OwnedCollectionSelection) ExceptionIDs(ctx context.Context) ([]int64, error) {
	indexed, err := store.Applied(ctx, s.db, collectionScopeComponent, collectionScopeAiredVersion)
	if err != nil {
		return nil, err
	}
	if !s.scoped && core.PublishedCollectionReads(ctx) {
		// A plain published collection without a released member cannot
		// contribute a header. An edited collection can still have its prior
		// membership while its replacement is queued.
		where, args := s.base, s.args[:3]
		if indexed {
			where += ` AND s.id IN (` + collectionExceptionSpecs + `)`
			args = append(append([]any(nil), args...), s.owner)
		}
		return s.ids(ctx, where+` AND (browse_mode<>1 OR (last_built_at<>0 AND build_hash=''))`+s.order(ctx), args)
	}
	where, args := s.base, append([]any(nil), s.args[:3]...)
	var candidates string
	var candidateArgs []any
	switch {
	case !indexed:
	case s.scoped && s.scopeCandidates != nil:
		var ok bool
		candidates, candidateArgs, ok, err = s.scopeCandidates(ctx, s.now)
		if err != nil {
			return nil, err
		}
		if !ok {
			candidates = ""
		}
	case !s.scoped:
		// The unscoped witness is the release projection's instant.
		candidates = collectionExceptionSpecs + `
			UNION ALL SELECT id FROM collections_release_projection WHERE owner_user_id IN (0,?) AND release_at IS NULL
			UNION ALL SELECT id FROM collections_release_projection WHERE owner_user_id IN (0,?) AND release_at>?`
		if store.DialectOf(s.db) == store.Postgres {
			// The witness reads a queued collection from its source.
			candidates += `
			UNION ALL ` + collectionReleasePendingSpecs
		}
		candidateArgs = []any{s.owner, s.owner, s.owner, s.now}
	}
	if candidates != "" {
		where += ` AND s.id IN (` + candidates + `)`
		args = append(args, candidateArgs...)
	}
	args = append(args, s.args[3:]...)
	return s.ids(ctx, where+` AND NOT `+s.witness+`
		AND (browse_mode<>1 OR last_built_at=0 OR build_hash='' OR
		     EXISTS(SELECT 1 FROM collections_members cm WHERE cm.spec_id=s.id LIMIT 1 OFFSET 0))`+s.order(ctx), args)
}

func (s *OwnedCollectionSelection) Page(ctx context.Context, visibleExceptions []int64, offset, limit int) ([]int64, int, error) {
	where := s.base + ` AND (` + s.witness
	if len(visibleExceptions) > 0 {
		// IDs are strongly typed. Using decimal literals avoids the engine's
		// bind-parameter limit when there are many rule-derived collections.
		ids := make([]string, 0, len(visibleExceptions))
		for _, id := range visibleExceptions {
			ids = append(ids, strconv.FormatInt(id, 10))
		}
		where += ` OR s.id IN (` + strings.Join(ids, ",") + `)`
	}
	where += ")"
	var total int
	if s.scoped {
		counted := false
		if s.scopeTotal != nil {
			// The base arguments are the owner and the two type binds.
			n, ok, err := s.scopeTotal(ctx, s.witness, s.args[3:], s.now)
			if err != nil {
				return nil, 0, err
			}
			total, counted = n+len(visibleExceptions), ok
		}
		if !counted {
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*)`+where, s.args...).Scan(&total); err != nil {
				return nil, 0, err
			}
		}
	} else if !s.counted {
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*)`+where, s.args...).Scan(&total); err != nil {
			return nil, 0, err
		}
	} else {
		typ, mixed := s.typ, core.MediaType("mixed")
		if typ == "" {
			typ, mixed = "*", "*"
		}
		// Exception IDs are selected from outside the ordinary witness.
		// Their serving-time visibility was already established by the caller.
		query := `WITH owners(id) AS (SELECT CAST(0 AS BIGINT) UNION SELECT CAST(? AS BIGINT)),
			types(kind) AS (SELECT CAST(? AS TEXT) UNION SELECT CAST(? AS TEXT))
			SELECT COALESCE(SUM((SELECT total FROM collections_release_totals r
			WHERE r.owner_user_id=owners.id AND r.browse_type=types.kind AND r.release_at<=?
			ORDER BY r.release_at DESC LIMIT 1)),0)
			FROM owners CROSS JOIN types`
		args := []any{s.owner, typ, mixed, s.now}
		if store.DialectOf(s.db) == store.Postgres {
			// The cumulative counts lack collections whose member writes
			// are still queued. Replace their projected entry with the one
			// their source gives now, in the same snapshot; owner and type
			// are never queued.
			query = `SELECT (` + query + `)+(SELECT COALESCE(SUM(
				CASE WHEN r.release_at<=? THEN 1 ELSE 0 END-CASE WHEN p.release_at<=? THEN 1 ELSE 0 END),0)
				FROM (SELECT DISTINCT spec_id FROM (` + collectionReleasePendingSpecs + `) queued) d
				JOIN collections_release_source r ON r.id=d.spec_id
				LEFT JOIN collections_release_projection p ON p.id=d.spec_id
				WHERE r.owner_user_id IN (0,?) AND (?='*' OR r.browse_type IN (?,?)))`
			args = append(args, s.now, s.now, s.owner, typ, typ, mixed)
		}
		if err := s.db.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
			return nil, 0, err
		}
		total += len(visibleExceptions)
	}
	if limit <= 0 || offset >= total {
		return nil, total, nil
	}
	ids, err := s.ids(ctx, where+s.order(ctx)+` LIMIT ? OFFSET ?`, append(s.args, limit, offset))
	return ids, total, err
}

func (s *OwnedCollectionSelection) ids(ctx context.Context, where string, args []any) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.id`+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
