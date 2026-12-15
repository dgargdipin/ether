package migrate

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/flight"
)

// PMS's owner history endpoint includes every account unless explicitly scoped.
// The source's local account ID is distinct from a plex.tv account ID (the PMS
// owner, for example, is account 1). Never infer it from the destination row ID.
func (s *Service) sourceAccount(ctx context.Context, base, token string, v Viewer) (int64, error) {
	accounts, err := s.get(ctx, base, token, "/accounts")
	if err != nil {
		return 0, err
	}
	name := v.Name
	if name == "" {
		if user, err := s.viewer(ctx, v.LocalUserID); err == nil {
			name = user.Username
		}
	}
	for _, account := range accounts.Accounts {
		if account.ID <= 0 {
			continue
		}
		if v.SourceAccountID > 0 {
			if account.ID == v.SourceAccountID {
				return account.ID, nil
			}
		} else if (name != "" && strings.EqualFold(account.Name, name)) || (v.PlexID > 0 && account.ID == v.PlexID) {
			return account.ID, nil
		}
	}
	return 0, errors.New("could not identify the source Plex history account")
}

// One preview can contain thousands of episodes of the same show. Resolve each
// source show once, and reuse the identity for history entries lacking GUIDs.
// The maps are shared by the preview's worker pool.
type sourceMapper struct {
	service             *Service
	base, token         string
	mu                  sync.Mutex
	keys, parents       map[string]core.RatingKey
	titleToGrandparents map[string][]string
	libraryByKey        map[string]media
	moviesByTitleYear   map[string][]media
	moviesByTitle       map[string][]media
	flights             flight.Group[string, core.RatingKey]
	itemFlights         flight.Group[itemEvidence, core.RatingKey]
}

func foldTitle(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func titleYearKey(title string, year int) string {
	return foldTitle(title) + "\x00" + strconv.Itoa(year)
}

func (m *sourceMapper) indexLibrary(items []media) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.libraryByKey == nil {
		m.libraryByKey = map[string]media{}
	}
	if m.titleToGrandparents == nil {
		m.titleToGrandparents = map[string][]string{}
	}
	if m.moviesByTitleYear == nil {
		m.moviesByTitleYear = map[string][]media{}
	}
	if m.moviesByTitle == nil {
		m.moviesByTitle = map[string][]media{}
	}
	for _, item := range items {
		if item.Key != "" {
			m.libraryByKey[item.Key] = item
		}
		switch item.Type {
		case "episode":
			m.noteShowParentLocked(item.GrandparentTitle, item.grandparentID())
		case "movie":
			ft := foldTitle(item.Title)
			if ft != "" {
				m.moviesByTitle[ft] = append(m.moviesByTitle[ft], item)
				if y := item.effectiveYear(); y > 0 {
					ty := titleYearKey(item.Title, y)
					m.moviesByTitleYear[ty] = append(m.moviesByTitleYear[ty], item)
				}
			}
		}
	}
}

func (m *sourceMapper) indexHistory(items []media, accountID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.titleToGrandparents == nil {
		m.titleToGrandparents = map[string][]string{}
	}
	for _, item := range items {
		if item.AccountID != accountID {
			continue
		}
		if item.Type == "episode" {
			m.noteShowParentLocked(item.GrandparentTitle, item.grandparentID())
		}
	}
}

func (m *sourceMapper) noteShowParentLocked(title, gp string) {
	ft := foldTitle(title)
	if ft == "" || gp == "" {
		return
	}
	for _, existing := range m.titleToGrandparents[ft] {
		if existing == gp {
			return
		}
	}
	m.titleToGrandparents[ft] = append(m.titleToGrandparents[ft], gp)
}

func (m *sourceMapper) enrichFromLibrary(item media) media {
	if item.Key == "" {
		return item
	}
	m.mu.Lock()
	lib, ok := m.libraryByKey[item.Key]
	m.mu.Unlock()
	if !ok {
		return item
	}
	return mergeMedia(item, lib)
}

func mergeMedia(dst, src media) media {
	if dst.Type == "" {
		dst.Type = src.Type
	}
	if dst.Title == "" {
		dst.Title = src.Title
	}
	if dst.OrigTitle == "" {
		dst.OrigTitle = src.OrigTitle
	}
	if dst.Year == 0 {
		dst.Year = src.Year
	}
	if dst.AirDate == "" {
		dst.AirDate = src.AirDate
	}
	if dst.GUID == "" {
		dst.GUID = src.GUID
	}
	if len(dst.GUIDs) == 0 {
		dst.GUIDs = src.GUIDs
	}
	if dst.Grandparent == "" {
		dst.Grandparent = src.Grandparent
	}
	if dst.GrandparentKey == "" {
		dst.GrandparentKey = src.GrandparentKey
	}
	if dst.GrandparentTitle == "" {
		dst.GrandparentTitle = src.GrandparentTitle
	}
	if dst.ParentKey == "" {
		dst.ParentKey = src.ParentKey
	}
	if !dst.hasSeason() {
		dst.Season, dst.seasonPresent = src.Season, src.seasonPresent
	}
	if !dst.hasEpisode() {
		dst.Episode, dst.episodePresent = src.Episode, src.episodePresent
	}
	return dst
}

func (m *sourceMapper) cached(source string) core.RatingKey {
	if source == "" {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.keys[source]
}

// Only concurrent attempts with the same identity evidence share an unresolved
// result. Preview's HTTP and catalogue memo still amortize repeated lookups.
type itemEvidence struct {
	key, typ, title, originalTitle   string
	guid, guids, parent, parentTitle string
	year, season, episode            int
	hasSeason, hasEpisode, fetched   bool
}

func (m *sourceMapper) resolve(ctx context.Context, item media, fetched bool) (core.RatingKey, error) {
	if item.Key == "" {
		return m.resolveBody(ctx, item, fetched)
	}
	if key := m.cached(item.Key); key != 0 {
		return key, nil
	}
	item = m.enrichFromLibrary(item)
	var guids strings.Builder
	for _, g := range item.GUIDs {
		guids.WriteString(strconv.Quote(g.ID))
	}
	evidence := itemEvidence{
		key: item.Key, typ: item.Type, title: item.Title, originalTitle: item.OrigTitle,
		guid: item.GUID, guids: guids.String(), parent: item.grandparentID(), parentTitle: item.GrandparentTitle,
		year: item.effectiveYear(), season: item.Season, episode: item.Episode,
		hasSeason: item.hasSeason(), hasEpisode: item.hasEpisode(), fetched: fetched,
	}
	return m.itemFlights.Do(ctx, evidence, func(ctx context.Context) (core.RatingKey, error) {
		key, err := m.resolveBody(ctx, item, fetched)
		if err == nil && key != 0 {
			m.mu.Lock()
			if m.keys == nil {
				m.keys = map[string]core.RatingKey{}
			}
			m.keys[item.Key] = key
			m.mu.Unlock()
		}
		return key, err
	})
}

func (m *sourceMapper) resolveBody(ctx context.Context, item media, fetched bool) (core.RatingKey, error) {
	item = m.enrichFromLibrary(item)
	// Resolve episode GUIDs before deriving an episode from the PMS parent.
	key, err := m.service.mapMediaGUIDs(ctx, item)
	if err == nil && key != 0 {
		return key, nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return 0, err
	}
	if gp := item.grandparentID(); item.Type == "episode" && gp != "" && item.hasEpisodeCoordinates() {
		show, ok := m.showFor(ctx, gp)
		if !ok && ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if key := pmsEpisodeKey(show, item.Season, item.Episode); key != 0 {
			return key, nil
		}
	}
	if !fetched && item.Key != "" {
		c, e := m.service.get(ctx, m.base, m.token, "/library/metadata/"+url.PathEscape(item.Key)+"?includeGuids=1")
		if errors.Is(e, context.Canceled) {
			return 0, e
		}
		if e == nil {
			for _, itemDetail := range c.Items {
				if !itemDetail.isMetadata() {
					continue
				}
				detail := mergeMedia(itemDetail, item)
				// Resolve the fetched record directly so this worker never waits
				// on an in-flight key (even if PMS aliases two ratingKeys).
				key, err = m.resolveBody(ctx, detail, true)
				if err == nil && key != 0 {
					return key, nil
				}
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return 0, err
				}
				break
			}
		}
	}
	switch item.Type {
	case "episode":
		if item.hasEpisodeCoordinates() && item.GrandparentTitle != "" {
			show, ok := m.showForTitle(ctx, item.GrandparentTitle, item.effectiveYear(), item.Season)
			if !ok && ctx.Err() != nil {
				return 0, ctx.Err()
			}
			if key := pmsEpisodeKey(show, item.Season, item.Episode); ok && key != 0 {
				return key, nil
			}
		}
	case "movie":
		if k, ok := m.movieFromLibrary(ctx, item.Title, item.effectiveYear(), item.Key); ok {
			return k, nil
		} else if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return m.service.mapMediaSearch(ctx, item)
	case "show":
		return m.service.mapMediaSearch(ctx, item)
	}
	return key, err
}

func (m *sourceMapper) movieFromLibrary(ctx context.Context, title string, year int, excludeKey string) (core.RatingKey, bool) {
	ft := foldTitle(title)
	if ft == "" {
		return 0, false
	}
	m.mu.Lock()
	var candidates []media
	if year > 0 {
		candidates = append(candidates, m.moviesByTitleYear[titleYearKey(title, year)]...)
	}
	if len(candidates) == 0 {
		all := m.moviesByTitle[ft]
		if year == 0 && len(all) == 1 {
			candidates = append(candidates, all[0])
		} else if year > 0 {
			for _, cand := range all {
				cy := cand.effectiveYear()
				if cy > 0 && (cy == year-1 || cy == year+1) {
					candidates = append(candidates, cand)
				}
			}
		}
	}
	m.mu.Unlock()

	var resolved core.RatingKey
	for _, cand := range candidates {
		if cand.Key != "" && cand.Key == excludeKey {
			continue
		}
		k := m.cached(cand.Key)
		if k == 0 {
			var err error
			k, err = m.service.mapMediaGUIDs(ctx, cand)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return 0, false
				}
				continue
			}
		}
		if k == 0 {
			continue
		}
		if resolved != 0 && resolved != k {
			return 0, false
		}
		resolved = k
	}
	return resolved, resolved != 0
}

func (m *sourceMapper) showForTitle(ctx context.Context, title string, maxAirYear, season int) (core.RatingKey, bool) {
	ft := foldTitle(title)
	if ft == "" {
		return 0, false
	}
	// searchShow's preview memo includes both constraints. A parent resolved
	// for another episode supplies no title-only decision for this row.
	t, err := m.service.searchShow(ctx, title, maxAirYear, season)
	if err == nil && t != nil && t.Key != 0 {
		return t.Key, true
	}
	if ctx.Err() != nil {
		return 0, false
	}

	// Stripped history can still use a show indexed from the PMS library,
	// including shows absent from catalogue search.
	m.mu.Lock()
	gps := append([]string(nil), m.titleToGrandparents[ft]...)
	m.mu.Unlock()
	var show core.RatingKey
	for _, gp := range gps {
		cand, ok := m.showFor(ctx, gp)
		if !ok {
			if ctx.Err() != nil {
				return 0, false
			}
			continue
		}
		if m.service.catalog != nil {
			t, err := m.service.catalogGet(ctx, cand)
			if err == nil && t != nil && ((maxAirYear > 0 && t.Year > maxAirYear+1) ||
				(t.ChildCount > 0 && t.ChildCount < season)) {
				continue
			}
			if ctx.Err() != nil {
				return 0, false
			}
		}
		if show != 0 && show != cand {
			return 0, false
		}
		show = cand
	}
	return show, show != 0
}

func (m *sourceMapper) showFor(ctx context.Context, grandparent string) (core.RatingKey, bool) {
	const prefix = "gp\x00"
	id := prefix + grandparent
	m.mu.Lock()
	if show, seen := m.parents[grandparent]; seen {
		m.mu.Unlock()
		return show, show != 0
	}
	m.mu.Unlock()
	show, err := m.flights.Do(ctx, id, func(ctx context.Context) (core.RatingKey, error) {
		var show core.RatingKey
		c, e := m.service.get(ctx, m.base, m.token, "/library/metadata/"+url.PathEscape(grandparent)+"?includeGuids=1")
		if e == nil {
			for _, item := range c.Items {
				if !item.isMetadata() {
					continue
				}
				item.Type = "show"
				show, _ = m.service.mapMedia(ctx, item)
				if show != 0 {
					break
				}
			}
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if ctx.Err() != nil && show == 0 {
			return 0, ctx.Err()
		}
		m.parents[grandparent] = show
		return show, nil
	})
	return show, err == nil && show != 0
}
