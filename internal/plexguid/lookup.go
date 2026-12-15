package plexguid

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ErrAmbiguous reports conflicting local mappings or provider IDs for one
// Plex GUID, including a stored key whose kind disagrees with the GUID.
var ErrAmbiguous = errors.New("plexguid: ambiguous identity")

// ExactKey returns the single local title already stored for guid.
// It does not call Plex and it does not derive an episode from a show's
// TMDB id. A miss is core.ErrNotFound.
func (s *Service) ExactKey(ctx context.Context, guid string) (core.RatingKey, error) {
	kind, ok := guidKind(guid)
	if !ok {
		return 0, core.ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx, `SELECT rating_key FROM plexguid_mappings WHERE guid=? LIMIT 2`, guid)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var found core.RatingKey
	n := 0
	for rows.Next() {
		var k core.RatingKey
		if err = rows.Scan(&k); err != nil {
			return 0, err
		}
		found = k
		n++
	}
	if err = rows.Err(); err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, core.ErrNotFound
	}
	if n != 1 || !found.Valid() || found.Kind() != kind {
		return 0, ErrAmbiguous
	}
	// A legacy row on a namesake title is not a usable identity: withhold it
	// and let the priority repair prove or drop it.
	if s.withheldLegacy(ctx, found) {
		return 0, core.ErrNotFound
	}
	// A served identity predating the credit check is re-verified soon.
	s.recheckStaleCredits(ctx, found)
	return found, nil
}

func guidKind(guid string) (core.KeyKind, bool) {
	switch {
	case validKindGUID(guid, "movie"):
		return core.KindMovie, true
	case validKindGUID(guid, "show"):
		return core.KindShow, true
	case validKindGUID(guid, "season"):
		return core.KindSeason, true
	case validKindGUID(guid, "episode"):
		return core.KindEpisode, true
	default:
		return 0, false
	}
}

// Lookup reverses a verified Plex movie/show identity. It returns an identity,
// not a visibility decision: callers must load and authorize the title.
// A cold lookup accepts only an exact provider GUID with one TMDB identity.
func (s *Service) Lookup(ctx context.Context, guid string) (core.RatingKey, error) {
	kind := "movie"
	keyFor := core.MovieKey
	if validKindGUID(guid, "show") {
		kind, keyFor = "show", core.ShowKey
	} else if !validKindGUID(guid, kind) {
		return 0, core.ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx, `SELECT m.rating_key FROM plexguid_mappings m WHERE m.guid=? AND m.checked_at>? AND `+identityVerified+` AND `+identityCurrent+` LIMIT 2`, guid, time.Now().Add(-cacheTTL).Unix())
	if err != nil {
		return 0, err
	}
	var cached core.RatingKey
	for rows.Next() {
		var k core.RatingKey
		if err = rows.Scan(&k); err != nil {
			break
		}
		if !k.Valid() || k.Kind() != keyFor(1).Kind() || cached != 0 {
			err = ErrAmbiguous
			break
		}
		cached = k
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return 0, err
	}
	if cached != 0 {
		return cached, nil
	}
	if s.o.Token == nil || s.o.Token() == "" {
		return 0, core.ErrNotFound
	}
	items, err := s.getItems(ctx, "/library/metadata/"+guidHex(guid, kind), url.Values{"includeGuids": {"1"}})
	if err != nil {
		return 0, err
	}
	var found core.RatingKey
	for _, item := range items {
		if item.GUID != guid || item.Type != kind {
			continue
		}
		for _, id := range item.IDs {
			if !strings.HasPrefix(id.ID, "tmdb://") {
				continue
			}
			raw := strings.TrimPrefix(id.ID, "tmdb://")
			n, e := strconv.ParseInt(raw, 10, 64)
			if e != nil || n <= 0 || strconv.FormatInt(n, 10) != raw {
				continue
			}
			k := keyFor(n)
			if !k.Valid() || k.TMDB() != n || k.Kind() != keyFor(1).Kind() {
				continue
			}
			if found != 0 && found != k {
				return 0, ErrAmbiguous
			}
			found = k
		}
	}
	if found == 0 {
		s.dropUnprovenByGUID(ctx, guid, 0)
		return 0, core.ErrNotFound
	}
	// The reverse direction must not be looser than forward resolution: the
	// canonical record must carry the same title and a year that cannot be a
	// namesake, and the identity it proves is what gets stored. Reuse the
	// record already fetched rather than calling Plex a second time.
	li := s.localIdentity(ctx, found)
	if li.year <= 0 && s.o.EnsureTitle != nil {
		err := s.o.EnsureTitle(ctx, found)
		if err == nil || errors.Is(err, core.ErrNotFound) {
			li = s.localIdentity(ctx, found)
		} else {
			return 0, err
		}
	}
	id := s.verifyItems(ctx, found, kind, guid, items, li)
	if id.GUID == "" {
		s.dropUnprovenByGUID(ctx, guid, 0)
		return 0, core.ErrNotFound
	}
	if err := s.storeMappingIdentity(ctx, found, id, time.Now().Unix(), 0, "", true); err != nil {
		return 0, err
	}
	s.dropUnprovenByGUID(ctx, guid, found)
	return found, nil
}

// dropUnprovenByGUID removes pre-rule-2 rows claiming guid (excluding keep
// when non-zero) once live verification has proven another owner or rejected
// the record, so stale legacy mappings never linger or create false ambiguity.
func (s *Service) dropUnprovenByGUID(ctx context.Context, guid string, keep core.RatingKey) {
	if keep != 0 {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM plexguid_mappings WHERE guid=? AND rating_key<>? AND NOT EXISTS (SELECT 1 FROM plexguid_identity i WHERE i.rating_key=plexguid_mappings.rating_key AND i.guid=plexguid_mappings.guid AND i.credits_rule=2)`, guid, int64(keep))
		return
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM plexguid_mappings WHERE guid=? AND NOT EXISTS (SELECT 1 FROM plexguid_identity i WHERE i.rating_key=plexguid_mappings.rating_key AND i.guid=plexguid_mappings.guid AND i.credits_rule=2)`, guid)
}

// Verified is one stored title whose plex:// GUID passed verification.
type Verified struct {
	Key  core.RatingKey
	GUID string
}

var verifiedKeyKind = store.RatingKeyKindSQL("m.rating_key")

// VerifiedRange scans one local page, returning its raw cursor even if every
// mapping in the page needs repair. A zero cursor marks exhaustion.
func (s *Service) VerifiedRange(ctx context.Context, after, below core.RatingKey, limit int) ([]Verified, core.RatingKey, error) {
	return s.verifiedPage(ctx, "m.rating_key>? AND m.rating_key<?", []any{after, below}, limit)
}

// VerifiedEpisodes pages through the verified episode mappings for a show,
// including provider-allocated children whose keys do not encode their show.
func (s *Service) VerifiedEpisodes(ctx context.Context, show, after core.RatingKey, limit int) ([]Verified, core.RatingKey, error) {
	bounds := "m.rating_key IN (SELECT key FROM catalog_allocated_child WHERE show_key=? AND kind=?)"
	args := []any{after, show, core.KindEpisode}
	if !show.Allocated() {
		bounds = "(" + bounds + " OR (m.rating_key>=? AND m.rating_key<?))"
		args = append(args, core.EpisodeKey(show.TMDB(), 0, 0), core.EpisodeKey(show.TMDB()+1, 0, 0))
	}
	return s.verifiedPage(ctx, "m.rating_key>? AND "+bounds, args, limit)
}

func (s *Service) verifiedPage(ctx context.Context, filter string, args []any, limit int) ([]Verified, core.RatingKey, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `SELECT m.rating_key, m.guid, `+identityExists+`, `+staleCreditsRule+` FROM plexguid_mappings m
		WHERE `+filter+` AND m.guid<>'' AND `+identityVerified+`
		  AND (`+verifiedKeyKind+` NOT IN (3,4)
		       OR EXISTS (SELECT 1 FROM plexguid_parentage p WHERE p.rating_key=m.rating_key))
		ORDER BY m.rating_key LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, 0, err
	}
	// Read every row before consulting the namesake lookup: the latter issues
	// its own queries, and a cursor must not be open across them.
	type candidate struct {
		key          core.RatingKey
		guid         string
		hasIdentity  bool
		staleCredits bool
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.key, &c.guid, &c.hasIdentity, &c.staleCredits); err != nil {
			rows.Close()
			return nil, 0, err
		}
		cands = append(cands, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, 0, err
	}
	out := make([]Verified, 0, len(cands))
	for _, c := range cands {
		// A legacy row on a namesake title must not be imported as this
		// title's identity: the guid may name the other work. Withhold it and
		// enqueue it for priority repair like the other read paths. (Credit-
		// unchecked rows are queued below; a per-row namesake check here would
		// make the range scale with the library.)
		if !c.hasIdentity || c.staleCredits {
			s.enqueuePriority(c.key)
			continue
		}
		if kind, ok := guidKind(c.guid); ok && kind == c.key.Kind() {
			out = append(out, Verified{Key: c.key, GUID: c.guid})
		}
	}
	if len(cands) == 0 {
		return out, 0, nil
	}
	return out, cands[len(cands)-1].key, nil
}
