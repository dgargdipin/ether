package collections

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type cardSampleSource interface {
	CollectionCardSample(context.Context, core.Filter, int64, string, string, *core.FilterGroup, string, int) (core.Title, error)
}

type cardCountSource interface {
	CollectionCardCount(context.Context, core.Filter, int64, string, string, *core.FilterGroup, string, int, int) (int, error)
}

type cardMemberSource interface {
	CollectionCardMembers(context.Context, core.Filter, int64, string, string, *core.FilterGroup, string, int, int64, int) ([]core.CollectionCardMember, error)
}

func cardFacet(spec core.CollectionSpec) (facet, value string, local bool) {
	if path, ok := localFacetSpec(spec); ok {
		_, rest, _ := strings.Cut(path, "|")
		facet, value, _ = strings.Cut(rest, "|")
		return facet, value, true
	}
	return "", "", false
}

func cardTypes(spec core.CollectionSpec) []core.MediaType {
	if spec.MediaType == MediaMixed {
		return []core.MediaType{core.TypeMovie, core.TypeShow}
	}
	return []core.MediaType{core.MediaType(spec.MediaType)}
}

// WithCollectionCardFilter installs the same indexed viewer predicates used
// for library browsing, including the viewer's share and availability rules.
func WithCollectionCardFilter(filter func(context.Context, *core.User, core.MediaType) (core.Filter, bool, error)) Option {
	return func(s *Service) { s.cardFilter = filter }
}

// CollectionCardHeaders reads shared collection metadata and proves it
// has visible content without building or materializing its members.
func (s *Service) CollectionCardHeaders(ctx context.Context, user *core.User, keys []core.RatingKey) (map[core.RatingKey]*core.Collection, error) {
	return s.collectionCardHeaders(ctx, user, keys, false, false)
}

func (s *Service) CollectionReadHeaders(ctx context.Context, user *core.User, keys []core.RatingKey, count bool) (map[core.RatingKey]*core.Collection, error) {
	return s.collectionCardHeaders(ctx, user, keys, true, count)
}

func (s *Service) collectionCardHeaders(ctx context.Context, user *core.User, keys []core.RatingKey, extended, exactCount bool) (map[core.RatingKey]*core.Collection, error) {
	out := make(map[core.RatingKey]*core.Collection, len(keys))
	byBase := make(map[core.RatingKey][]core.RatingKey, len(keys))
	probe, ok := s.cat.(cardSampleSource)
	if !ok || s.cardFilter == nil || user == nil || len(keys) == 0 {
		return out, nil
	}
	ctx = core.WithCatalogViewer(ctx, user)
	ids := make([]int64, 0, len(keys))
	for _, key := range keys {
		base, section := key.CollectionSection()
		if base.Kind() == core.KindSmart && (extended || section == "") && !key.IsEphemeral() {
			ids = append(ids, base.TMDB())
			byBase[base] = append(byBase[base], key)
		}
	}
	rows, err := s.rowsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	type policy struct {
		filter core.Filter
		fits   bool
	}
	filters := make(map[core.MediaType]policy, 2)
	for _, row := range rows {
		if !visible(row, user) || (!extended && (row.owner != 0 || !row.spec.BrowseInApps)) {
			continue
		}
		if _, dynamic := etherSource(row.spec); dynamic {
			for _, key := range byBase[row.key()] {
				card, _, err := s.etherRowCard(ctx, row, user, key)
				if err != nil {
					return nil, err
				}
				if card.ChildCount > 0 {
					out[key] = &card
				}
			}
			continue
		}
		facet, value, local := cardFacet(row.spec)
		if !local && (row.itemCount == 0 || row.buildHash == "") {
			continue
		}
		for _, key := range byBase[row.key()] {
			_, section := key.CollectionSection()
			if section != "" && row.spec.MediaType != MediaMixed {
				continue
			}
			var visibleCount int
			for _, typ := range cardTypes(row.spec) {
				if section != "" && section != typ {
					continue
				}
				p, ok := filters[typ]
				if !ok {
					p.filter, p.fits, err = s.cardFilter(ctx, user, typ)
					if err != nil {
						return nil, err
					}
					filters[typ] = p
				}
				if !p.fits {
					continue
				}
				filter := p.filter
				var anyPersonal *core.FilterGroup
				filter.Group, anyPersonal = cardPersonalRules(row.spec, user.ID)
				sample, err := probe.CollectionCardSample(ctx, filter, row.id, facet, value, anyPersonal, row.spec.ReleaseMode, row.spec.LookaheadDays)
				if err != nil {
					return nil, err
				}
				if sample.Key == 0 {
					continue
				}
				if exactCount {
					counter, ok := s.cat.(cardCountSource)
					if !ok {
						return nil, core.ErrNotAvailable
					}
					count, err := counter.CollectionCardCount(ctx, filter, row.id, facet, value, anyPersonal, row.spec.ReleaseMode, row.spec.LookaheadDays, collectionReadLimit(row.spec))
					if err != nil {
						return nil, err
					}
					visibleCount += count
					if out[key] != nil {
						continue
					}
				}
				c := s.collectionWithArt(ctx, row, "", nil, nil)
				c.Type = sample.Type
				// The cached count is a hint for the owner. For other
				// viewers the probe only proves one visible member.
				c.ChildCount = 1
				if user.IsOwner {
					c.ChildCount = max(1, row.itemCount)
				}
				if c.RankedTop10 {
					c.ChildCount = min(c.ChildCount, 10)
				}
				if c.PosterPath == "" {
					c.PosterPath = sample.PosterPath
				}
				if c.BackdropPath == "" {
					c.BackdropPath = sample.BackdropPath
				}
				c.Key = key
				out[key] = &c
				if !exactCount {
					break
				}
			}
			if c := out[key]; exactCount && c != nil {
				c.ChildCount = min(visibleCount, collectionReadLimit(row.spec))
			}
		}
	}
	return out, nil
}

// CollectionCardPage reads only the requested window of a shared Home card.
// The mixed page merges movie and show visibility in the stored member order.
func (s *Service) CollectionCardPage(ctx context.Context, user *core.User, key core.RatingKey, after int64, offset, limit int) ([]core.CollectionCardMember, string, error) {
	return s.collectionCardPage(ctx, user, key, after, offset, limit, false, nil)
}

func (s *Service) CollectionReadPage(ctx context.Context, user *core.User, key core.RatingKey, after int64, offset, limit int) ([]core.CollectionCardMember, string, error) {
	return s.collectionCardPage(ctx, user, key, after, offset, limit, true, nil)
}

func (s *Service) collectionCardPage(ctx context.Context, user *core.User, key core.RatingKey, after int64, offset, limit int, extended bool, layout *core.Collection) ([]core.CollectionCardMember, string, error) {
	source, ok := s.cat.(cardMemberSource)
	base, section := key.CollectionSection()
	if !ok || s.cardFilter == nil || user == nil || base.Kind() != core.KindSmart || (!extended && section != "") || key.IsEphemeral() {
		return nil, "", core.ErrNotFound
	}
	ctx = core.WithCatalogViewer(ctx, user)
	row, err := s.rowByKey(ctx, base)
	if err != nil {
		return nil, "", err
	}
	if !visible(row, user) || (!extended && (row.owner != 0 || !row.spec.BrowseInApps)) || (section != "" && row.spec.MediaType != MediaMixed) {
		return nil, "", core.ErrNotFound
	}
	if _, dynamic := etherSource(row.spec); dynamic {
		card, keys, err := s.etherRowCard(ctx, row, user, key)
		if err != nil {
			return nil, "", err
		}
		if layout != nil {
			*layout = card
			limit = maxMembers
		}
		members := make([]core.CollectionCardMember, 0, min(len(keys), max(0, limit)))
		for i, key := range keys {
			if int64(i) <= after || i < offset {
				continue
			}
			if len(members) >= limit {
				break
			}
			members = append(members, core.CollectionCardMember{Position: int64(i), Key: key})
		}
		return members, card.MembershipRevision, nil
	}
	facet, value, local := cardFacet(row.spec)
	if !local && (row.itemCount == 0 || row.buildHash == "") {
		return nil, "", core.ErrNotFound
	}
	if layout == nil {
		limit = min(limit, 101)
	} else {
		*layout = s.collectionWithArt(ctx, row, "", nil, nil)
		if row.spec.MediaType == MediaMixed {
			layout.Type = ""
		}
		limit = maxMembers
	}
	cap := row.spec.Limit
	if extended {
		cap = collectionReadLimit(row.spec)
	}
	if cap > 0 {
		limit = min(limit, cap-offset)
	}
	if row.spec.RankedTop10 {
		limit = min(limit, 10-offset)
	}
	revision := row.buildHash + ":" + strconv.FormatInt(row.stamp().UnixNano(), 10)
	if limit <= 0 {
		return nil, revision, nil
	}
	var members []core.CollectionCardMember
	for _, typ := range cardTypes(row.spec) {
		if section != "" && section != typ {
			continue
		}
		filter, fits, err := s.cardFilter(ctx, user, typ)
		if err != nil {
			return nil, "", err
		}
		if !fits {
			continue
		}
		var anyPersonal *core.FilterGroup
		filter.Group, anyPersonal = cardPersonalRules(row.spec, user.ID)
		var window []core.CollectionCardMember
		if layout == nil {
			window, err = source.CollectionCardMembers(ctx, filter, row.id, facet, value, anyPersonal, row.spec.ReleaseMode, row.spec.LookaheadDays, after, limit)
		} else {
			read, ok := s.cat.(collectionLayoutMemberSource)
			if !ok {
				return nil, "", core.ErrNotAvailable
			}
			window, err = read.CollectionLayoutMembers(ctx, filter, row.id, facet, value, anyPersonal, row.spec.ReleaseMode, row.spec.LookaheadDays, limit, maxMembers)
		}
		if err != nil {
			return nil, "", err
		}
		members = append(members, window...)
	}
	slices.SortFunc(members, func(a, b core.CollectionCardMember) int { return cmp.Compare(a.Position, b.Position) })
	return members[:min(len(members), limit)], revision, nil
}

// etherRowCard uses the viewer's generated row members. These built-ins
// have no materialized membership for the indexed card queries to read.
func (s *Service) etherRowCard(ctx context.Context, row *specRow, user *core.User, key core.RatingKey) (core.Collection, []core.RatingKey, error) {
	titles, err := s.etherRowTitles(ctx, row.view(), user)
	if err != nil {
		return core.Collection{}, nil, err
	}
	_, section := key.CollectionSection()
	limit := collectionReadLimit(row.spec)
	var keys []core.RatingKey
	art := make(map[core.RatingKey]core.Title)
	for _, title := range titles {
		if section != "" && title.Type != section && !(section == core.TypeShow && (title.Type == core.TypeEpisode || title.Type == core.TypeSeason)) {
			continue
		}
		if len(keys) >= limit {
			break
		}
		keys = append(keys, title.Key)
		art[title.Key] = title
	}
	card := s.collectionWithArt(ctx, row, "", keys, art)
	card.Key = key
	if section != "" {
		card.Type = section
	}
	card.MembershipRevision = buildHash(row.spec, keys, nil)
	return card, keys, nil
}

type collectionLayoutMemberSource interface {
	CollectionLayoutMembers(context.Context, core.Filter, int64, string, string, *core.FilterGroup, string, int, int, int) ([]core.CollectionCardMember, error)
}

func (s *Service) CollectionLayoutMembers(ctx context.Context, viewer *core.User, key core.RatingKey) (core.Collection, []core.CollectionCardMember, error) {
	var collection core.Collection
	members, _, err := s.collectionCardPage(ctx, viewer, key, -1, 0, maxMembers, false, &collection)
	return collection, members, err
}

func collectionReadLimit(spec core.CollectionSpec) int {
	limit := maxMembers
	if spec.Limit > 0 {
		limit = min(limit, spec.Limit)
	}
	if spec.RankedTop10 {
		limit = min(limit, 10)
	}
	return limit
}

func cardPersonalRules(spec core.CollectionSpec, viewer int64) (required, anyPersonal *core.FilterGroup) {
	var all, any []core.FilterGroup
	for _, rules := range []struct {
		rules   []core.CollectionRule
		exclude bool
	}{{spec.Rules, false}, {spec.Exclude, true}} {
		compiled, _ := compileRules(rules.rules)
		for _, rule := range compiled {
			if !rule.personal() {
				continue
			}
			match := rule.boolVal != ((rule.op == "isNot") != rules.exclude)
			watched := core.FilterGroup{UserID: viewer, StateField: "viewCount", StateOperator: ">"}
			zeroCount := watched
			zeroCount.StateOperator = "="
			noHistory := false
			unwatched := core.FilterGroup{Operator: "or", Children: []core.FilterGroup{
				zeroCount, {UserID: viewer, History: &noHistory},
			}}
			g := unwatched
			if match {
				g = watched
			}
			if rule.field == "inProgress" {
				offset := core.FilterGroup{UserID: viewer, StateField: "viewOffset", StateOperator: ">"}
				if match {
					g = core.FilterGroup{Operator: "and", Children: []core.FilterGroup{offset, unwatched}}
				} else {
					offset.StateOperator = "<="
					g = core.FilterGroup{Operator: "or", Children: []core.FilterGroup{offset, watched}}
				}
			}
			if spec.Match == MatchAny && !rules.exclude {
				any = append(any, g)
			} else {
				all = append(all, g)
			}
		}
	}
	if len(all) > 0 {
		required = &core.FilterGroup{Operator: "and", Children: all}
	}
	if len(any) > 0 {
		anyPersonal = &core.FilterGroup{Operator: "or", Children: any}
	}
	return
}

// CustomCardArtwork is the owner console's preview of assigned artwork. It
// shares the image policy and sizing of Collection Studio.
func (s *Service) CustomCardArtwork(ctx context.Context, id string, width int) ([]byte, string, time.Time, error) {
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	if row.owner != 0 || row.spec.Artwork.Mode != "custom" || row.spec.Artwork.URL == "" {
		return nil, "", time.Time{}, core.ErrNotFound
	}
	return s.artworkFor(ctx, row, nil, width)
}

// PersonalCollectionKeysAfter reads profile-owned collection identities in
// stable order. CollectionReadHeaders resolves their current visibility.
func (s *Service) PersonalCollectionKeysAfter(ctx context.Context, viewer *core.User, after int64, limit int) ([]core.RatingKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM collections_specs
		WHERE owner_user_id=? AND browse_mode<>0 AND id>? ORDER BY id LIMIT ?`, viewer.ID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		keys = append(keys, core.SmartKey(id))
	}
	return keys, rows.Err()
}

func init() {
	store.Register("collections_personal_reads", 1, `SELECT 1;`)
}
