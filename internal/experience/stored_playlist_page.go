package experience

import (
	"context"
	"reflect"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) indexedStoredPlaylist(ctx context.Context, v *core.User, key core.RatingKey, q frontend.ItemQuery) (core.Page, bool, error) {
	if !q.MediaBrowserTypes || s.d.StoredPlaylistPage == nil || s.d.PageExclusions == nil || s.d.Visibility.SectionFor == nil ||
		q.Sort != "" || q.StartAt != 0 || q.AdjacentTo != 0 || q.Limit <= 0 || q.Watched != nil ||
		q.Favorite != nil || q.Resumable || q.FilterByProviderIDs || q.Season != nil || q.Level != "" || q.Role != "" ||
		len(q.Types)+len(q.ExcludedTypes)+len(q.UnservedTypes) != 0 || !reflect.ValueOf(q.Filter).IsZero() {
		return core.Page{}, false, nil
	}
	headers, ok := s.d.Playlists.(interface {
		GetHeader(context.Context, int64, core.RatingKey) (*core.Playlist, error)
	})
	if !ok {
		return core.Page{}, false, nil
	}
	header, err := headers.GetHeader(ctx, v.ID, key)
	if err != nil {
		return core.Page{}, true, err
	}
	if header == nil || header.Key != key || header.UserID != v.ID || header.Smart {
		return core.Page{}, false, nil
	}
	var filters []core.Filter
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		section, ok := s.d.Visibility.SectionFor(typ)
		if !ok || !SectionAllowed(v, section) {
			continue
		}
		ex := s.d.PageExclusions(ctx, v, typ)
		if ex.Err != nil {
			return core.Page{}, true, ex.Err
		}
		filter, fits, none := viewerBrowseFilter(core.Filter{Type: typ}, v, ex, typ)
		if !fits || !ex.AvailabilityInSQL {
			return core.Page{}, false, nil
		}
		if !none {
			filters = append(filters, filter)
		}
	}
	page, handled, err := s.d.StoredPlaylistPage(ctx, v.ID, key, filters, max(q.Offset, 0), q.Limit)
	if !handled || err != nil {
		return core.Page{}, handled, err
	}
	// SQL eligibility is conservative. Preserve the ordinary reader for
	// sources or admission rules it cannot represent.
	items, err := s.allowTitles(ctx, v, page.Items)
	if err != nil || len(items) != len(page.Items) {
		return core.Page{}, false, err
	}
	page.Items = items
	return page, true, nil
}
