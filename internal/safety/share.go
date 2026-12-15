package safety

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/sharefilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// PlexShare is the cached plex.tv grant for one viewer. Ether owner policy
// for that viewer overrides every field here.
type PlexShare struct {
	FilterMovies     string
	FilterTelevision string
	AllowSync        *bool
}

// LabelMapNote records what a Plex share label can match on Ether.
const LabelMapNote = "Label filters match collection names and tags."

type shareClause struct {
	negate bool
	lte    bool
	gte    bool
	values []string
}

type compiledFilter struct {
	allowRatings, denyRatings []string
	maxRating, minRating      string
	allowLabels, denyLabels   []string
}

type compiledShare struct {
	movies, tv compiledFilter
	allowSync  *bool
}

type cachedShare struct {
	src PlexShare
	out compiledShare
}

func (s *Service) SetPlexShare(fn func(*core.User) PlexShare) {
	s.mu.Lock()
	s.plexShare = fn
	s.shareCache = nil
	s.mu.Unlock()
}

func (s *Service) SetFriendsDownloads(fn func() bool) {
	s.mu.Lock()
	s.friendsDownloads = fn
	s.mu.Unlock()
}

func (s *Service) shareFor(u *core.User) PlexShare {
	if s == nil || u == nil {
		return PlexShare{}
	}
	s.mu.RLock()
	fn := s.plexShare
	s.mu.RUnlock()
	if fn == nil {
		return PlexShare{}
	}
	return fn(u)
}

func (s *Service) compiledFor(u *core.User) compiledShare {
	if s == nil || u == nil {
		return compiledShare{}
	}
	raw := s.shareFor(u)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shareCache == nil {
		s.shareCache = map[int64]cachedShare{}
	}
	if have, ok := s.shareCache[u.ID]; ok && shareSame(have.src, raw) {
		return have.out
	}
	out := compileShare(raw)
	if have, ok := s.shareCache[u.ID]; !ok || !compiledSame(have.out, out) {
		if ok {
			s.gen.Add(1)
		}
	}
	s.shareCache[u.ID] = cachedShare{src: raw, out: out}
	return out
}

func shareSame(a, b PlexShare) bool {
	if a.FilterMovies != b.FilterMovies || a.FilterTelevision != b.FilterTelevision {
		return false
	}
	if a.AllowSync == nil && b.AllowSync == nil {
		return true
	}
	return a.AllowSync != nil && b.AllowSync != nil && *a.AllowSync == *b.AllowSync
}

func compiledSame(a, b compiledShare) bool {
	return filterSame(a.movies, b.movies) && filterSame(a.tv, b.tv) && shareSame(PlexShare{AllowSync: a.allowSync}, PlexShare{AllowSync: b.allowSync})
}

func filterSame(a, b compiledFilter) bool {
	return strings.Join(a.allowRatings, "\x00") == strings.Join(b.allowRatings, "\x00") &&
		strings.Join(a.denyRatings, "\x00") == strings.Join(b.denyRatings, "\x00") &&
		a.maxRating == b.maxRating && a.minRating == b.minRating &&
		strings.Join(a.allowLabels, "\x00") == strings.Join(b.allowLabels, "\x00") &&
		strings.Join(a.denyLabels, "\x00") == strings.Join(b.denyLabels, "\x00")
}

func compileShare(s PlexShare) compiledShare {
	return compiledShare{
		movies:    compileFilter(s.FilterMovies),
		tv:        compileFilter(s.FilterTelevision),
		allowSync: s.AllowSync,
	}
}

func compileFilter(spec string) compiledFilter {
	var out compiledFilter
	for _, c := range sharefilter.Parse(spec) {
		switch c.Field {
		case "contentRating":
			switch {
			case c.LTE && len(c.Values) > 0:
				out.maxRating = c.Values[0]
			case c.GTE && len(c.Values) > 0:
				out.minRating = c.Values[0]
			case c.Negate:
				out.denyRatings = append(out.denyRatings, c.Values...)
			default:
				out.allowRatings = append(out.allowRatings, c.Values...)
			}
		case "label":
			if c.Negate {
				out.denyLabels = append(out.denyLabels, c.Values...)
			} else {
				out.allowLabels = append(out.allowLabels, c.Values...)
			}
		}
	}
	return out
}

func (c compiledFilter) forType(typ core.MediaType, ownerRating bool) core.Filter {
	var f core.Filter
	if !ownerRating {
		f.ContentRatings = append([]string(nil), c.allowRatings...)
		f.ExcludeContentRatings = append([]string(nil), c.denyRatings...)
		f.MaxContentRating = c.maxRating
		f.MinContentRating = c.minRating
	}
	f.IncludeCollectionNames = append([]string(nil), c.allowLabels...)
	f.ExcludeCollectionNames = append([]string(nil), c.denyLabels...)
	_ = typ
	return f
}

func shareFilterFor(t *core.Title, share compiledShare) compiledFilter {
	if t == nil {
		return compiledFilter{}
	}
	switch t.Type {
	case core.TypeShow, core.TypeSeason, core.TypeEpisode:
		return share.tv
	default:
		return share.movies
	}
}

func (s *Service) sharePassesCompiled(t *core.Title, f compiledFilter) bool {
	if t == nil {
		return true
	}
	enf := contentrating.EffectiveEnforcement(t.EnforcementRating, t.ContentRating, t.Adult, t.Keywords)
	if !ratingCompiledPasses(t.ContentRating, enf, f) {
		return false
	}
	return s.labelCompiledPasses(t, f)
}

func (f compiledFilter) hasRatingRestriction() bool {
	return f.maxRating != "" || f.minRating != "" || len(f.allowRatings) > 0 || len(f.denyRatings) > 0
}

func ratingCompiledPasses(rating, enf string, f compiledFilter) bool {
	if f.hasRatingRestriction() && enf == contentrating.UncertifiedAdult {
		return false
	}
	if f.maxRating != "" {
		if !ratingClausePasses(rating, enf, shareClause{lte: true, values: []string{f.maxRating}}) {
			return false
		}
	}
	if f.minRating != "" {
		if !ratingClausePasses(rating, enf, shareClause{gte: true, values: []string{f.minRating}}) {
			return false
		}
	}
	if len(f.allowRatings) > 0 && !ratingClausePasses(rating, enf, shareClause{values: f.allowRatings}) {
		return false
	}
	if len(f.denyRatings) > 0 && !ratingClausePasses(rating, enf, shareClause{negate: true, values: f.denyRatings}) {
		return false
	}
	return true
}

func (s *Service) labelCompiledPasses(t *core.Title, f compiledFilter) bool {
	if len(f.allowLabels)+len(f.denyLabels) == 0 {
		return true
	}
	if s.ownerTags != nil {
		return s.taggedLabelPasses(t, f)
	}
	if len(f.denyLabels) > 0 && !labelClausePasses(t, shareClause{negate: true, values: f.denyLabels}) {
		return false
	}
	allow := len(f.allowLabels) == 0 || labelClausePasses(t, shareClause{values: f.allowLabels})
	key := t.Key
	if t.Type == core.TypeSeason || t.Type == core.TypeEpisode {
		key = t.ShowKey
	}
	if !s.ownerCollectionLabels || !key.IsTitleKey() || (allow && len(f.denyLabels) == 0) {
		return allow
	}
	var predicates []string
	var args []any
	for _, part := range []struct {
		labels []string
		deny   bool
	}{{f.allowLabels, false}, {f.denyLabels, true}} {
		if (allow && !part.deny) || len(part.labels) == 0 {
			continue
		}
		pred, bind := sharefilter.OwnerCollectionMatchSQL(store.DialectOf(s.db), "CAST(? AS BIGINT)", part.labels)
		if part.deny {
			pred = "NOT " + pred
		}
		predicates = append(predicates, pred)
		args = append(args, key)
		args = append(args, bind...)
	}
	var matches bool
	err := s.db.QueryRowContext(context.Background(), "SELECT "+strings.Join(predicates, " AND "), args...).Scan(&matches)
	return err == nil && matches
}

func (s *Service) taggedLabelPasses(t *core.Title, f compiledFilter) bool {
	var predicates []string
	var args []any
	keySQL := ""
	if s.ownerCollectionLabels {
		keySQL = "COALESCE(NULLIF(facts.show_key,0),facts.title_key)"
	}
	for _, part := range []struct {
		labels []string
		deny   bool
	}{{f.allowLabels, false}, {f.denyLabels, true}} {
		if len(part.labels) == 0 {
			continue
		}
		pred, bind := sharefilter.CollectionLabelPredicateSQL(store.DialectOf(s.db), "facts.name", keySQL, part.labels, part.deny, "facts.title_key", "facts.show_key")
		predicates = append(predicates, pred)
		args = append(args, bind...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	args = append(args, t.CollectionName, int64(t.Key), int64(t.ShowKey))
	var matches bool
	err := s.db.QueryRowContext(ctx, "SELECT "+strings.Join(predicates, " AND ")+
		" FROM (SELECT CAST(? AS TEXT) AS name, CAST(? AS BIGINT) AS title_key, CAST(? AS BIGINT) AS show_key) facts", args...).Scan(&matches)
	return err == nil && matches
}

func ratingClausePasses(rating, enf string, c shareClause) bool {
	if c.lte || c.gte {
		if len(c.values) == 0 {
			return true
		}
		limit := contentrating.EnforceLevelOf(c.values[0])
		have := contentrating.EnforceLevelOf(enf)
		if have == contentrating.Unrated {
			have = contentrating.EnforceLevelOf(rating)
		}
		if limit == contentrating.Unrated || have == contentrating.Unrated {
			return false
		}
		if c.lte {
			return have <= limit
		}
		return have >= limit
	}
	match := ratingValueMatch(rating, enf, c.values)
	if c.negate {
		return !match
	}
	return match
}

func ratingValueMatch(rating, enf string, values []string) bool {
	have := strings.TrimSpace(rating)
	haveLevel := contentrating.EnforceLevelOf(enf)
	if haveLevel == contentrating.Unrated {
		haveLevel = contentrating.EnforceLevelOf(have)
	}
	nonUSOrUnratedDisplay := have == "" || contentrating.IsNotRated(have) || contentrating.Parse(have).Country != "US"
	for _, want := range values {
		w := strings.TrimSpace(want)
		if isNoneRating(w) {
			if enf == "" && haveLevel == contentrating.Unrated && (have == "" || contentrating.IsNotRated(have)) {
				return true
			}
			continue
		}
		if strings.EqualFold(have, w) {
			return true
		}
		if nonUSOrUnratedDisplay && contentrating.Parse(w).Country == "US" {
			wantLevel := contentrating.EnforceLevelOf(w)
			if wantLevel == contentrating.Unrated {
				continue
			}
			if haveLevel == wantLevel {
				return true
			}
			if strings.EqualFold(w, "TV-MA") && haveLevel == contentrating.Adult {
				return true
			}
		}
	}
	return false
}

func isNoneRating(v string) bool {
	return strings.EqualFold(v, "None") || strings.EqualFold(v, "NR")
}

func labelClausePasses(t *core.Title, c shareClause) bool {
	have := strings.TrimSpace(t.CollectionName)
	if have == "" {
		// Unmappable: no TMDB collection name. Do not hide the title.
		return true
	}
	match := false
	for _, want := range c.values {
		if want != "" && strings.EqualFold(have, want) {
			match = true
			break
		}
	}
	if c.negate {
		return !match
	}
	return match
}

func ownerSetsRating(u *core.User) bool {
	return u != nil && strings.TrimSpace(u.MaxContentRating) != ""
}

// AllowDownloads implements core.DownloadAccessPolicy. An owner-set Ether
// flag wins; otherwise plex.tv allowSync=0 refuses the queue. Friends then
// follow the owner's AllowFriends setting.
func (s *Service) AllowDownloads(u *core.User) bool {
	if u == nil {
		return false
	}
	if u.IsOwner {
		return true
	}
	p := s.Get(u.ID)
	if p.AllowDownloads != nil {
		return *p.AllowDownloads
	}
	share := s.compiledFor(u)
	if share.allowSync != nil && !*share.allowSync {
		return false
	}
	s.mu.RLock()
	fn := s.friendsDownloads
	s.mu.RUnlock()
	if fn != nil {
		return fn()
	}
	return true
}

// ShareFilterPart is one owner-readable clause of a plex.tv share filter.
type ShareFilterPart = sharefilter.Part
