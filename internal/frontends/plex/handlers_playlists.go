package plex

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// maxExpand caps how many items a URI may expand to (a whole section).
const maxExpand = frontend.PlaylistExpandLimit

var (
	reSectionOnDeckPath = regexp.MustCompile(`^/library/sections/(\d+)/onDeck$`)
	reSectionResumePath = regexp.MustCompile(`^/hubs/sections/(\d+)/continueWatching/items$`)
	reItemOnDeckPath    = regexp.MustCompile(`^/library/metadata/(\d+)/onDeck$`)
	reMetadataPath      = regexp.MustCompile(`^/library/metadata/([\d,]+)(?:/(children|allLeaves|grandchildren))?/?$`)
	reCollectionPath    = regexp.MustCompile(`^/library/collections/(\d+)(?:/(children|items))?/?$`)
	rePlaylistPath      = regexp.MustCompile(`^/playlists/(\d+)(?:/items)?/?$`)
	reSectionPath       = regexp.MustCompile(`^/library/sections/(\d+)/(all|allLeaves|unwatched|newest|recentlyAdded|recentlyViewedShows)$`)
)

// uriPath extracts the library path (and query) from a Plex content URI:
//
//	server://{machineId}/com.plexapp.plugins.library/library/metadata/1,2
//	library://{sectionUUID}/item/%2Flibrary%2Fmetadata%2F123
//	library://{sectionUUID}/directory/%2Flibrary%2Fsections%2F1%2Fall%3Ftype%3D1
//	/library/metadata/123
func uriPath(uri string) (string, error) {
	switch {
	case strings.HasPrefix(uri, "server://"):
		rest := strings.TrimPrefix(uri, "server://")
		_, rest, ok := strings.Cut(rest, "/") // machine id
		if !ok {
			return "", fmt.Errorf("bad uri %q", uri)
		}
		_, rest, ok = strings.Cut(rest, "/") // provider
		if !ok {
			return "", fmt.Errorf("bad uri %q", uri)
		}
		p := "/" + rest
		if dec, err := url.PathUnescape(p); err == nil && strings.Contains(p, "%2F") {
			p = dec
		}
		return p, nil
	case strings.HasPrefix(uri, "library://"):
		rest := strings.TrimPrefix(uri, "library://")
		_, rest, ok := strings.Cut(rest, "/")
		if !ok {
			return "", fmt.Errorf("bad uri %q", uri)
		}
		_, enc, ok := strings.Cut(rest, "/") // "item" or "directory"
		if !ok {
			return "", fmt.Errorf("bad uri %q", uri)
		}
		p, err := url.PathUnescape(enc)
		if err != nil {
			return "", err
		}
		return p, nil
	case strings.HasPrefix(uri, "/"):
		return uri, nil
	}
	return "", fmt.Errorf("unsupported uri %q", uri)
}

// expandKey expands containers (show, season, collection, playlist) into
// playable items.
func (s *Server) expandKey(ctx context.Context, pr *Request, k frontend.RatingKey) ([]frontend.RatingKey, error) {
	return s.expandKeyForQueue(ctx, pr, k, nil)
}

func (s *Server) expandKeyForQueue(ctx context.Context, pr *Request, k frontend.RatingKey, start *frontend.RatingKey) ([]frontend.RatingKey, error) {
	if k.Kind() == frontend.KindPlaylist {
		pl, err := s.playlist(ctx, pr.User, k)
		if err != nil {
			return nil, err
		}
		return s.expandPlaylist(ctx, pr, pl)
	}
	if s.isExpKindKey(k) {
		t, err := s.metadataTitle(frontend.WithNoContainerExpand(ctx), pr, k)
		if err != nil {
			return nil, err
		}
		if t == nil || !s.canSeePluginTitle(ctx, pr.User, t) {
			return nil, frontend.ErrNotFound
		}
		if s.plexTypeFor(ctx, t) == "playlist" {
			tracks, err := s.pluginPlaylistTracks(ctx, pr, k)
			return titleKeys(tracks), err
		}
		base, _ := s.kindSectionBaseForTitle(ctx, t)
		excludeVideo := base == plexBaseArtist || (t.MediaClass != "" && t.MediaClass != frontend.MediaClassVideo)
		var titles []frontend.Title
		switch t.Type {
		case frontend.TypeShow, frontend.TypeSeason:
			titles, err = s.metadataGrandchildrenOf(ctx, pr, t)
		default:
			if s.isSpokenAlbum(ctx, t) {
				titles, err = s.kindChildrenForParent(ctx, pr, t)
				break
			}
			if !s.pluginAwarePlayable(ctx, pr.User, t) {
				return nil, frontend.ErrNotFound
			}
			return []frontend.RatingKey{k}, nil
		}
		if err != nil {
			return nil, err
		}
		if start != nil && s.isTVShow(ctx, t) {
			titles = s.filterShowQueue(ctx, pr, titles, *start)
		}
		out := make([]frontend.RatingKey, 0, len(titles))
		for _, title := range titles {
			if title.Type == frontend.TypeShow || title.Type == frontend.TypeSeason {
				continue
			}
			if excludeVideo && title.MediaClass == frontend.MediaClassVideo {
				continue
			}
			if s.canSeePluginTitle(ctx, pr.User, &title) && s.pluginAwarePlayable(ctx, pr.User, &title) {
				out = append(out, title.Key)
			}
		}
		return capKeys(out), nil
	}
	selection := s.exp().NewPlaylistSelection(frontend.PlaylistSelectionOptions{Playlists: s.playlists(), Collections: s.collections(), Visibility: s.visibilityCtx(ctx), Children: func(ctx context.Context, key frontend.RatingKey) ([]frontend.Title, error) {
		return s.metadataChildren(ctx, pr, key)
	}, Grandchildren: func(ctx context.Context, key frontend.RatingKey) ([]frontend.Title, error) {
		titles, err := s.metadataGrandchildren(ctx, pr, key)
		if err == nil && start != nil && key.Kind() == frontend.KindShow {
			titles = s.filterShowQueue(ctx, pr, titles, *start)
		}
		return titles, err
	}})
	if k.Kind() == frontend.KindShow || k.Kind() == frontend.KindSeason {
		ctx = s.exp().NoProviderWait(ctx)
	}
	return selection.Expand(ctx, pr.User, k)
}

func (s *Server) expandPlaylist(ctx context.Context, pr *Request, pl *frontend.Playlist) ([]frontend.RatingKey, error) {
	if pl.SmartURI == "" {
		return append([]frontend.RatingKey(nil), pl.Items...), nil
	}
	copyRequest := *pr
	copyRequest.HasPage, copyRequest.Start, copyRequest.Size = true, 0, maxExpand
	titles, _, _, err := s.smartPlaylistBrowse(ctx, &copyRequest, pl.SmartURI)
	if err != nil {
		return nil, err
	}
	noExpandCtx := frontend.WithNoContainerExpand(ctx)
	var out []frontend.RatingKey
	for _, title := range titles {
		keys, err := s.expandKey(noExpandCtx, pr, title.Key)
		if err == nil {
			out = append(out, keys...)
		}
		if len(out) >= maxExpand {
			break
		}
	}
	return capKeys(out), nil
}

// smartSectionURI keeps only a local section query, without client credentials.
func (s *Server) smartSectionURI(u *frontend.User, uri string) (string, error) {
	if !s.playlistItemURI(uri) {
		return "", frontend.ErrNotFound
	}
	p, err := uriPath(uri)
	if err != nil {
		return "", err
	}
	path, raw, _ := strings.Cut(p, "?")
	m := reSectionPath.FindStringSubmatch(path)
	if len(m) == 0 || m[2] != "all" {
		return "", frontend.ErrNotFound
	}
	id, _ := strconv.Atoi(m[1])
	sec, ok := s.sectionByID(id)
	if !ok || !s.canSeeSection(u, id) {
		return "", frontend.ErrNotFound
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return "", err
	}
	t := typeFromParam(q.Get("type"))
	audio := sec.PluginID != "" && string(sec.Type) == plexBaseArtist
	if audio {
		if q.Has("type") && t != plexBaseTrack {
			return "", frontend.ErrBadPlaylist
		}
		if _, err := smartAudioQuery(sec, q); err != nil {
			return "", err
		}
	} else if sec.PluginID != "" {
		return "", frontend.ErrBadPlaylist
	}
	if !audio && t != "" && t != sec.Type && !(sec.Type == frontend.TypeShow && (t == frontend.TypeSeason || t == frontend.TypeEpisode)) {
		return "", frontend.ErrNotFound
	}
	var safe []string
	for _, pair := range strings.Split(raw, "&") {
		key, _, _ := strings.Cut(pair, "=")
		key, err = url.QueryUnescape(key)
		if err != nil {
			return "", err
		}
		if strings.HasPrefix(strings.ToLower(key), "x-plex-") || strings.HasPrefix(strings.ToLower(key), "x-ether-") {
			continue
		}
		if pair != "" {
			safe = append(safe, pair)
		}
	}
	if audio && !q.Has("type") {
		safe = append(safe, "type="+strconv.Itoa(typeNumTrack))
	}
	return path + "?" + strings.Join(safe, "&"), nil
}

func (s *Server) smartPlaylistRequest(ctx context.Context, pr *Request, uri string) (browseRequest, error) {
	p, err := s.smartSectionURI(pr.User, uri)
	if err != nil {
		return browseRequest{}, err
	}
	path, raw, _ := strings.Cut(p, "?")
	m := reSectionPath.FindStringSubmatch(path)
	id, _ := strconv.Atoi(m[1])
	sec, _ := s.sectionByID(id)
	q, _ := url.ParseQuery(raw)
	t := typeFromParam(q.Get("type"))
	if t == "" {
		t = sec.Type
	}
	br, _ := s.sectionBrowseRequest(ctx, sec, t, pr.User, q, raw, m[2])
	if br.policyErr != nil {
		return browseRequest{}, br.policyErr
	}
	br.q.Filter, _ = s.sectionBrowseScope(ctx, sec, pr.User, br.q.Filter)
	if t == frontend.TypeShow {
		// Select episodes by the complete show predicate in SQL. Do not
		// reinterpret show title/year/watch rules as episode rules or expand
		// all matching shows in memory before paging.
		show := br.q.Filter
		show.Group = andBrowseGroup(show.Group, s.browseState(pr.User, br))
		br.unwatched, br.inProgress = nil, nil
		br.lastViewedAfter, br.lastViewedBefore = 0, 0
		episode := frontend.Filter{
			Type: frontend.TypeEpisode, CatalogueSources: show.CatalogueSources,
			Group: &frontend.FilterGroup{ParentOnly: true, Filter: &show},
		}
		var empty bool
		br.q.Filter, empty, err = s.plexListingFilter(ctx, pr.User, episode, frontend.TypeEpisode, true)
		if err != nil {
			return browseRequest{}, err
		}
		br.none = br.none || empty
	}
	return br, nil
}

func (s *Server) smartPlaylistBrowse(ctx context.Context, pr *Request, uri string) ([]frontend.Title, int, int, error) {
	if id := smartAudioSection(uri); id != 0 {
		sec, ok := s.sectionByID(id)
		if !ok || sec.PluginID == "" || string(sec.Type) != plexBaseArtist || !s.canSeeSection(pr.User, id) {
			return nil, 0, 0, frontend.ErrNotFound
		}
		_, raw, _ := strings.Cut(uri, "?")
		q, _ := url.ParseQuery(raw)
		return s.smartAudioBrowse(ctx, pr, sec, q)
	}
	br, err := s.smartPlaylistRequest(ctx, pr, uri)
	if err != nil {
		return nil, 0, 0, err
	}
	return s.browse(ctx, pr, br)
}

func titleKeys(ts []frontend.Title) []frontend.RatingKey {
	out := make([]frontend.RatingKey, len(ts))
	for i := range ts {
		out[i] = ts[i].Key
	}
	return out
}

// resolveURI turns a content URI into playable rating keys, capped to maxExpand.
func (s *Server) resolveURI(ctx context.Context, pr *Request, uri string) ([]frontend.RatingKey, error) {
	keys, err := s.expandURI(ctx, pr, uri)
	return capKeys(keys), err
}

// expandURI turns a content URI into playable rating keys before play-queue
// windowing or playlist capping.
func (s *Server) expandURI(ctx context.Context, pr *Request, uri string) ([]frontend.RatingKey, error) {
	return s.expandURIWith(ctx, pr, uri, false, func(ctx context.Context, k frontend.RatingKey) ([]frontend.RatingKey, error) {
		return s.expandKey(ctx, pr, k)
	})
}

// queueResumeSource resolves the native Play sources used by the on-deck
// and Continue Watching responses before the generic URI grammar.
func (s *Server) queueResumeSource(ctx context.Context, pr *Request, path, raw string) ([]frontend.RatingKey, bool, error) {
	var titles []frontend.Title
	switch path {
	case "/hubs/continueWatching", "/hubs/continueWatching/items", "/hubs/home/continueWatching", movedContinueItemURL:
		if !s.homeContinueEnabled(ctx, pr) {
			return nil, true, frontend.ErrNotFound
		}
		variant := cwGlobal
		if path == "/hubs/home/continueWatching" || path == movedContinueItemURL {
			variant = cwHome
		}
		q, err := url.ParseQuery(raw)
		if err != nil {
			return nil, true, err
		}
		directory := q.Get("contentDirectoryID")
		var sec Section
		var ids []int
		if directory != "" {
			ids = s.allowedSectionIDs(ctx, pr.User, parseSectionList(directory))
			if len(ids) == 0 {
				return nil, true, frontend.ErrNotFound
			}
			ctx = withPreferredSections(ctx, ids...)
			if len(ids) == 1 {
				if candidate, ok := s.sectionByIDCtx(ctx, ids[0]); ok && isKindSection(candidate) && isVideoSection(candidate) {
					sec = candidate
					ctx = s.withSectionVisibilityScope(ctx, sec, pr.User)
				}
			}
		}
		if variant == cwGlobal {
			titles = s.readGlobalContinueHub(ctx, pr, sec, ids, plexOnDeckLimit).Items
		} else {
			titles = s.continueHub(ctx, pr, variant, sec, plexOnDeckLimit).Items
			if directory != "" {
				titles = s.continueDirectoryItems(ctx, titles, ids)
			}
		}
	case "/library/onDeck", "/hubs/home/onDeck":
		if path == "/hubs/home/onDeck" && !s.homeContinueEnabled(ctx, pr) {
			return nil, true, frontend.ErrNotFound
		}
		items, state := s.continueExperience(pr).Row(ctx, pr.User, "", plexOnDeckLimit)
		matches := func(t *frontend.Title) bool {
			return isPlayable(t.Type) && (path != "/hubs/home/onDeck" || t.Type == frontend.TypeEpisode)
		}
		for _, t := range s.onDeckWindowed(items, state) {
			if matches(&t) {
				titles = append(titles, t)
			}
		}
	default:
		section := reSectionResumePath.FindStringSubmatch(path)
		if section == nil {
			section = reSectionOnDeckPath.FindStringSubmatch(path)
		}
		switch {
		case section != nil:
			id, _ := strconv.Atoi(section[1])
			sec, ok := s.sectionByIDCtx(ctx, id)
			if !ok || !s.canSeeSectionCtx(ctx, pr.User, id) {
				return nil, true, frontend.ErrNotFound
			}
			ctx = s.withSectionVisibilityScope(ctx, sec, pr.User)
			if strings.HasSuffix(path, "/onDeck") {
				items, state := s.inProgressTitles(ctx, pr, sec.Type, plexOnDeckLimit)
				titles = s.filterSectionMembers(ctx, sec, s.onDeckWindowed(items, state))
			} else {
				titles = s.continueHub(ctx, pr, cwSection, sec, maxExpand).Items
			}
		case reItemOnDeckPath.MatchString(path):
			key := keyFromPath(path)
			parent, err := s.metadataTitle(ctx, pr, key)
			if err != nil {
				return nil, true, err
			}
			if parent == nil || parent.Type != frontend.TypeShow || !s.visibleOrWatchlistTitle(ctx, pr, parent) {
				return nil, true, frontend.ErrNotFound
			}
			if ep, _ := s.showOnDeck(ctx, pr, key, nil); ep != nil {
				titles = append(titles, *ep)
			}
		default:
			return nil, false, nil
		}
	}

	titles, _ = s.visibleOrWatchlistTitles(ctx, pr, titles)
	return capKeys(titleKeys(titles)), true, ctx.Err()
}

func (s *Server) expandURIWith(ctx context.Context, pr *Request, uri string, forQueue bool, expand func(context.Context, frontend.RatingKey) ([]frontend.RatingKey, error)) ([]frontend.RatingKey, error) {
	p, err := uriPath(uri)
	if err != nil {
		return nil, err
	}
	path, rawQuery, _ := strings.Cut(p, "?")
	if forQueue {
		if keys, handled, err := s.queueResumeSource(ctx, pr, path, rawQuery); handled {
			return keys, err
		}
	}
	switch {
	case path == "/hubs/items" || strings.HasPrefix(path, "/hubs/items/"):
		q, err := url.ParseQuery(rawQuery)
		if err != nil {
			return nil, err
		}
		if generation := q.Get(shelfGenerationParam); forQueue && generation != "" {
			g, total, ok := s.shelfPageSource(ctx, generation)
			if !ok || g.expires < s.now().Unix() || g.path != path {
				return nil, frontend.ErrNotFound
			}
			scope, authorized := s.shelfAuthorizationScope(ctx, pr)
			if !authorized || g.scope != scope {
				return nil, frontend.ErrNotFound
			}
			keys, err := s.shelfPageKeys(ctx, generation, g, 0, min(total, maxExpand))
			if err != nil {
				return nil, err
			}
			titles, _ := s.visibleOrWatchlistTitles(ctx, pr, s.getTitles(withStoredPolicy(ctx), keys))
			allowed := make(map[frontend.RatingKey]bool, len(titles))
			for _, title := range titles {
				allowed[title.Key] = true
			}
			var out []frontend.RatingKey
			for _, key := range keys {
				if !allowed[key] {
					continue
				}
				if sub, err := expand(frontend.WithNoContainerExpand(ctx), key); err == nil {
					out = append(out, sub...)
				}
				if len(out) >= maxExpand {
					break
				}
			}
			return capKeys(out), ctx.Err()
		}
		id := q.Get("identifier")
		if path != "/hubs/items" {
			id, err = url.PathUnescape(strings.TrimPrefix(path, "/hubs/items/"))
			if err != nil {
				return nil, err
			}
		}
		sections := parseSectionList(q.Get("contentDirectoryID"))
		var h hubSpec
		var ok bool
		if revision := cmp.Or(q.Get(shelfGenerationParam), q.Get(publishedHubRevisionParam)); revision != "" {
			h, ok, err = s.resolvePublishedHub(ctx, pr, id, revision, q.Get("metadataID"), sections, false)
		} else if h, ok, err = s.readPublishedHub(ctx, pr, id, "", q.Get("metadataID"), sections, false); err == nil && !ok {
			h, ok, err = s.findHub(ctx, pr, id, sections, q.Get("metadataID"), maxExpand)
		}
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, frontend.ErrNotFound
		}
		// Use the rendered row so availability and viewer restrictions match
		// the items the client was offered, including episode parent policy.
		noExpandCtx := frontend.WithNoContainerExpand(ctx)
		var out []frontend.RatingKey
		for _, md := range s.renderHub(ctx, pr, h, hubCtx{}).Metadata {
			k, err := frontend.ParseRatingKey(md.RatingKey)
			if err != nil {
				continue
			}
			sub, err := expand(noExpandCtx, k)
			if err == nil {
				out = append(out, sub...)
			}
			if len(out) >= maxExpand {
				break
			}
		}
		return out, nil
	case reMetadataPath.MatchString(path):
		m := reMetadataPath.FindStringSubmatch(path)
		keys, err := parseKeys(m[1])
		if err != nil {
			return nil, err
		}
		// Explicit single-container playback may trigger container expansion;
		// multi-key URIs stay on stored rows to avoid expansion storms.
		expandCtx := ctx
		if len(keys) > 1 {
			expandCtx = frontend.WithNoContainerExpand(ctx)
		}
		var out []frontend.RatingKey
		for _, k := range keys {
			// An addressed title (or the show above it) the viewer may
			// not see never reaches a playlist or play queue. Policy only:
			// discovery evidence hides a recent title from lists but must
			// not stop a viewer queueing it to play.
			switch k.Kind() {
			case frontend.KindShow, frontend.KindSeason, frontend.KindMovie, frontend.KindEpisode:
				if t, err := s.metadataTitle(ctx, pr, k); err == nil && !s.playableTitle(ctx, pr.User, t) {
					return nil, frontend.ErrNotFound
				}
			}
			sub, err := expand(expandCtx, k)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
			if len(keys) > 1 && len(out) >= 20*maxExpand {
				break
			}
		}
		return out, nil
	case reCollectionPath.MatchString(path):
		m := reCollectionPath.FindStringSubmatch(path)
		k, err := frontend.ParseRatingKey(m[1])
		if err != nil {
			return nil, err
		}
		return expand(ctx, k)
	case rePlaylistPath.MatchString(path):
		m := rePlaylistPath.FindStringSubmatch(path)
		k, err := frontend.ParseRatingKey(m[1])
		if err != nil {
			return nil, err
		}
		if k.IsPluginKey() {
			if _, err := s.pluginPlaylistTitle(ctx, pr, k); err != nil {
				return nil, err
			}
			tracks, err := s.pluginPlaylistTracks(ctx, pr, k)
			return titleKeys(tracks), err
		}
		if k.Kind() != frontend.KindPlaylist {
			return nil, frontend.ErrNotFound
		}
		return expand(ctx, k)
	case reSectionPath.MatchString(path):
		m := reSectionPath.FindStringSubmatch(path)
		id, _ := strconv.Atoi(m[1])
		sec, ok := s.sectionByID(id)
		if !ok || !s.canSeeSection(pr.User, id) {
			return nil, frontend.ErrNotFound
		}
		q, _ := url.ParseQuery(rawQuery)
		sub := m[2]
		if sec.PluginID != "" {
			query := frontend.ItemQuery{Limit: maxExpand, Recursive: sub == "allLeaves"}
			tp := pluginSectionRequestedType(sec, sub, q.Get("type"))
			if sub == "recentlyViewedShows" {
				browseType := sec.Type
				if tp != "" && tp != "collection" {
					browseType = tp
				}
				br, _ := s.sectionBrowseRequest(ctx, sec, browseType, pr.User, q, rawQuery, sub)
				queueRequest := *pr
				queueRequest.HasPage, queueRequest.Start, queueRequest.Size = true, 0, maxExpand
				query, _, _ = s.browseItemQuery(&queueRequest, br)
			}
			if tp != "" && tp != "collection" {
				query.Recursive = true
				query.Types = []frontend.MediaType{tp}
			}
			query = sanitizePluginSectionQuery(sec, q, query)
			page, err := s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), query)
			if err != nil {
				return nil, err
			}
			noExpandCtx := frontend.WithNoContainerExpand(ctx)
			musicSection := string(sec.Type) == plexBaseArtist
			var out []frontend.RatingKey
			for _, t := range page.Items {
				if musicSection && t.MediaClass == frontend.MediaClassVideo {
					continue
				}
				if t.Type == frontend.TypeShow || t.Type == frontend.TypeSeason {
					sub, err := expand(noExpandCtx, t.Key)
					if err == nil {
						out = append(out, sub...)
					}
				} else if s.canSeePluginTitle(ctx, pr.User, &t) && s.pluginAwarePlayable(noExpandCtx, pr.User, &t) {
					out = append(out, t.Key)
				}
				if len(out) >= maxExpand {
					break
				}
			}
			return capKeys(out), nil
		}
		t := typeFromParam(q.Get("type"))
		if sub == "unwatched" && q.Has("type") && t != sec.Type {
			return nil, nil
		}
		if t == "" {
			t = sec.Type
			if sub == "allLeaves" && t == frontend.TypeShow {
				t = frontend.TypeEpisode
			}
		}
		if t != sec.Type && !(sec.Type == frontend.TypeShow && (t == frontend.TypeSeason || t == frontend.TypeEpisode)) {
			return nil, nil
		}
		br, _ := s.sectionBrowseRequest(ctx, sec, t, pr.User, q, rawQuery, sub)
		if isKindSection(sec) {
			if query := strings.TrimSpace(q.Get("query")); query != "" {
				br.q.Filter.Query = query
			}
		}
		ctx = withPreferredSections(ctx, sec.ID)
		var scoped bool
		br.q.Filter, scoped = s.sectionBrowseScope(ctx, sec, pr.User, br.q.Filter)
		if scoped {
			ctx = frontend.WithLibraryVisibilityScope(ctx, br.q.Filter)
		}
		queueRequest := *pr
		queueRequest.HasPage, queueRequest.Start, queueRequest.Size = true, 0, maxExpand
		items, _, _, err := s.browse(ctx, &queueRequest, br)
		if err != nil {
			return nil, err
		}
		var out []frontend.RatingKey
		for _, t := range items {
			sub, err := expand(ctx, t.Key)
			if err == nil {
				out = append(out, sub...)
			}
			if len(out) >= maxExpand {
				break
			}
		}
		return capKeys(out), nil
	}
	return nil, fmt.Errorf("unsupported uri path %q", path)
}

func capKeys(ks []frontend.RatingKey) []frontend.RatingKey {
	if len(ks) > maxExpand {
		return ks[:maxExpand]
	}
	return ks
}

// windowKeys caps ks to maxExpand items around startIdx (maxExpand/2 before
// and the rest after, clamped to [0, len(ks)]), returning the windowed slice
// and the counts of omitted items before and after it.
func windowKeys(ks []frontend.RatingKey, startIdx int) (window []frontend.RatingKey, before, after int) {
	if len(ks) <= maxExpand {
		return ks, 0, 0
	}
	lo := startIdx - maxExpand/2
	if lo+maxExpand > len(ks) {
		lo = len(ks) - maxExpand
	}
	if lo < 0 {
		lo = 0
	}
	hi := lo + maxExpand
	return ks[lo:hi], lo, len(ks) - hi
}

// ---------------------------------------------------------------------------
// Playlists

func (s *Server) playlist(ctx context.Context, u *frontend.User, k frontend.RatingKey) (*frontend.Playlist, error) {
	return (s.exp().NewPlaylistSelection(frontend.PlaylistSelectionOptions{Playlists: s.playlists()})).Get(ctx, u, k)
}

func (s *Server) playlistMetadata(ctx context.Context, pl *frontend.Playlist, omitState ...bool) model.Metadata {
	return s.playlistMetadataOfType(ctx, pl, s.playlistType(ctx, pl), s.playlistRuntimeRows(ctx, pl.Items), omitState...)
}

func playlistComposite(pl *frontend.Playlist) string {
	stamp := unixOrZero(pl.UpdatedAt)
	if pl.PosterTag != "" {
		stamp = pl.UpdatedAt.UnixNano()
	}
	if stamp <= 0 {
		stamp = 1
	}
	return "/playlists/" + pl.Key.String() + "/composite/" + strconv.FormatInt(stamp, 10)
}

func (s *Server) playlistMetadataOfType(ctx context.Context, pl *frontend.Playlist, playlistType string, known map[frontend.RatingKey]frontend.Title, omitState ...bool) model.Metadata {
	count := len(pl.Items)
	duration := s.playlistDurationFromRows(pl.Items, known)
	if pl.SmartURI != "" {
		if total, seconds, err := s.smartPlaylistSummary(ctx, FromContext(ctx), pl.SmartURI); err == nil {
			count, duration = total, seconds*1000
		}
	}
	return s.playlistMetadataFromSummary(ctx, pl, playlistType, count, duration, omitState...)
}

func (s *Server) playlistMetadataFromSummary(ctx context.Context, pl *frontend.Playlist, playlistType string, count int, duration int64, omitState ...bool) model.Metadata {
	rk := pl.Key.String()

	m := model.Metadata{
		RatingKey:    rk,
		Key:          "/playlists/" + rk + "/items",
		GUID:         "com.plexapp.agents.none://playlist-" + rk,
		Type:         "playlist",
		Title:        pl.Title,
		TitleSort:    pl.TitleSort,
		Summary:      pl.Summary,
		Smart:        model.Ptr(pl.Smart),
		PlaylistType: playlistType,
		Composite:    playlistComposite(pl),
		LeafCount:    model.Ptr(count),
		AddedAt:      unixOrZero(pl.AddedAt),
		UpdatedAt:    unixOrZero(pl.UpdatedAt),
	}
	if pl.GUID != "" {
		m.GUID = pl.GUID
	}
	if m.AddedAt == 0 {
		m.AddedAt = unixOrZero(pl.UpdatedAt)
	}
	if pl.PosterTag != "" {
		m.Thumb = playlistPosterPath(pl.Key, pl.PosterTag)
	} else if count == 0 {
		m.Composite = ""
	}
	if pl.Smart {
		m.Icon = "playlist://image.smart"
	}
	m.Duration = duration
	if len(omitState) > 0 && !omitState[0] {
		s.applyListWatch(ctx, &m, pl.Key)
	}
	return m
}

// playlistRuntimeRows loads persisted runtimes in batches for the requested
// membership. Missing runtimes are never fetched from a provider here.
func (s *Server) playlistRuntimeRows(ctx context.Context, keys []frontend.RatingKey) map[frontend.RatingKey]frontend.Title {
	cat, ok := s.catalog().(playlistTitleRowsCatalog)
	if !ok || len(keys) == 0 {
		return nil
	}
	pr := FromContext(ctx)
	var storedKeys []frontend.RatingKey
	for _, key := range keys {
		if !s.isExpKindKey(key) {
			storedKeys = append(storedKeys, key)
		}
	}
	rows, _ := cat.PlaylistTitleRows(frontend.WithCatalogViewer(ctx, pr.User), storedKeys, 0)
	return rows
}

func (s *Server) playlistDurationFromRows(items []frontend.RatingKey, known map[frontend.RatingKey]frontend.Title) int64 {
	if len(known) == 0 {
		return s.playlistDuration(items)
	}
	var seconds int64
	var missing []frontend.RatingKey
	for _, key := range items {
		if runtime := known[key].Runtime; runtime > 0 {
			seconds += runtime.Milliseconds() / 1000
		} else {
			missing = append(missing, key)
		}
	}
	return seconds*1000 + s.playlistDuration(missing)
}

// playlistDuration sums the runtimes already in the title-detail cache.
func (s *Server) playlistDuration(items []frontend.RatingKey) int64 {
	titles := s.titleDetails()
	if titles == nil {
		return 0
	}
	var seconds int64
	for _, key := range items {
		title := titles.get(key)
		if title == nil || title.Runtime <= 0 {
			continue
		}
		// PMS truncates each member before summing; truncating the total
		// instead incorrectly carries fractional seconds between members.
		seconds += title.Runtime.Milliseconds() / 1000
	}
	return seconds * 1000
}

func (s *Server) handlePlaylists(w http.ResponseWriter, r *http.Request) {
	s.writePlaylistListing(w, r)
}

func (s *Server) requirePlaylists(w http.ResponseWriter, r *http.Request) bool {
	if s.playlists() == nil || FromContext(r.Context()).User == nil {
		writeHTTPError(w, http.StatusNotFound)
		return false
	}
	return true
}

func (s *Server) handlePlaylistCreate(w http.ResponseWriter, r *http.Request) {
	if !s.requirePlaylists(w, r) {
		return
	}
	ctx := r.Context()
	pr := FromContext(ctx)
	q := r.URL.Query()
	if !q.Has("title") || !q.Has("type") || (!q.Has("uri") && !q.Has("playQueueID")) {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	mediaType := q.Get("type")
	if mediaType != "video" && mediaType != "audio" && mediaType != "photo" {
		writeHTTPError(w, http.StatusInternalServerError)
		return
	}
	title := q.Get("title")
	if mediaType == "photo" {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	if q.Get("smart") == "1" {
		uri, err := s.smartSectionURI(pr.User, q.Get("uri"))
		store, ok := s.playlists().(frontend.SmartPlaylists)
		if err != nil || !ok || (mediaType == "audio") != (smartAudioSection(uri) != 0) {
			writeHTTPError(w, http.StatusBadRequest)
			return
		}
		pl, err := store.CreateSmartPlaylist(ctx, pr.User.ID, title, uri)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		s.notifyPlaylistLifecycle(pl, true)
		s.write(w, r, &model.MediaContainer{Size: 1, Metadata: []model.Metadata{s.playlistMetadata(ctx, pl, true)}})
		return
	}
	var keys []frontend.RatingKey
	if uri := q.Get("uri"); uri != "" {
		// Unresolvable sources are valid empty playlist creations.
		if s.playlistItemURI(uri) {
			var err error
			keys, err = s.resolveURI(ctx, pr, uri)
			if errors.Is(err, frontend.ErrDetailPending) && errors.Is(err, frontend.ErrNotAvailable) {
				s.writePendingDetail(w, r, err)
				return
			}
		}
	} else if pqID, err := strconv.ParseInt(q.Get("playQueueID"), 10, 64); err == nil {
		if pq, ok := s.queues.Get(pqID, pr.User.ID); ok {
			for _, it := range pq.Items {
				keys = append(keys, it.Key)
			}
		}
	}
	playlistType := playlistMembershipType(keys, s.playlistTrackKeys(ctx, keys))
	if mediaType != playlistType {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	pl, err := s.playlists().Create(ctx, pr.User.ID, title, keys)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.notifyPlaylistLifecycle(pl, true)
	mc := &model.MediaContainer{Size: 1, Metadata: []model.Metadata{s.playlistMetadataOfType(ctx, pl, playlistType, s.playlistRuntimeRows(ctx, pl.Items), true)}}
	s.write(w, r, mc)
}

func (s *Server) playlistItemURI(uri string) bool {
	return strings.HasPrefix(uri, "server://"+s.identity().MachineIdentifier+"/") ||
		strings.HasPrefix(uri, "library://") || strings.HasPrefix(uri, "/")
}

func (s *Server) playlistFromParam(w http.ResponseWriter, r *http.Request) (*frontend.Playlist, bool) {
	if !s.requirePlaylists(w, r) {
		return nil, false
	}
	k, err := keyParam(r)
	if err != nil || k.Kind() != frontend.KindPlaylist {
		writeHTTPError(w, http.StatusNotFound)
		return nil, false
	}
	pl, err := s.playlist(r.Context(), FromContext(r.Context()).User, k)
	if err != nil {
		s.writeErr(w, r, err)
		return nil, false
	}
	return pl, true
}

func (s *Server) handlePlaylist(w http.ResponseWriter, r *http.Request) {
	if key, err := keyParam(r); err == nil && key.IsPluginKey() {
		ctx := r.Context()
		pr := FromContext(ctx)
		title, err := s.pluginPlaylistTitle(ctx, pr, key)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		md := s.metadata(ctx, pr, title, renderOpts{storedOnly: true})
		s.write(w, r, &model.MediaContainer{Size: 1, Metadata: []model.Metadata{md}})
		return
	}
	pl, ok := s.playlistFromParam(w, r)
	if !ok {
		return
	}
	md := s.playlistMetadata(r.Context(), pl, true)
	if pl.SmartURI != "" {
		md.Content = "library://x/directory/" + url.QueryEscape(pl.SmartURI)
	}
	s.write(w, r, &model.MediaContainer{Size: 1, Metadata: []model.Metadata{md}})
}

// handlePlaylistEdit persists explicitly supplied playlist metadata.
func (s *Server) handlePlaylistEdit(w http.ResponseWriter, r *http.Request) {
	pl, ok := s.playlistFromParam(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	edit := frontend.PlaylistEdit{}
	for _, field := range []struct {
		name   string
		target **string
	}{{"title", &edit.Title}, {"titleSort", &edit.TitleSort}, {"summary", &edit.Summary}} {
		if q.Has(field.name + ".value") {
			value := q.Get(field.name + ".value")
			*field.target = &value
		} else if q.Has(field.name) {
			value := q.Get(field.name)
			*field.target = &value
		}
	}
	if edit.Title == nil && edit.TitleSort == nil && edit.Summary == nil {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	store, ok := s.playlists().(frontend.PlaylistEditor)
	if !ok {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	var err error
	pl, err = store.EditPlaylist(r.Context(), FromContext(r.Context()).User.ID, pl.Key, edit)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.write(w, r, &model.MediaContainer{Size: 1, Metadata: []model.Metadata{s.playlistMetadata(r.Context(), pl)}})
}

func (s *Server) handlePlaylistDelete(w http.ResponseWriter, r *http.Request) {
	pl, ok := s.playlistFromParam(w, r)
	if !ok {
		return
	}
	if err := s.playlists().Delete(r.Context(), FromContext(r.Context()).User.ID, pl.Key); err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.notifyPlaylistLifecycle(pl, false)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePlaylistItems(w http.ResponseWriter, r *http.Request) {
	if key, err := keyParam(r); err == nil && key.IsPluginKey() {
		title, err := s.pluginPlaylistTitle(r.Context(), FromContext(r.Context()), key)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		s.writePluginPlaylistItems(w, r, title)
		return
	}
	ctx := r.Context()
	pr := FromContext(ctx)
	q := r.URL.Query()
	query, status := parsePlaylistQuery(q, true)
	if status == 0 && s.writeStaticMoviePlaylistPage(w, r, pr, query) {
		return
	}
	pl, ok := s.playlistFromParam(w, r)
	if !ok {
		return
	}
	if status != 0 {
		writeHTTPError(w, status)
		return
	}
	// The SQL path applies projections, predicates and pagination in the catalogue.
	audioSmart := smartAudioSection(pl.SmartURI) != 0
	if pl.SmartURI != "" && !audioSmart && s.smartPlaylistSQLAvailable(pr) {
		s.writeSmartPlaylistItems(w, r, pl, query)
		return
	}
	if audioSmart || pl.SmartURI != "" && (q.Get("type") == "" || q.Get("type") == "-1") && !playlistHasItemFilters(q) && len(query.sorts) == 0 && query.limit == 0 {
		var duration int64
		browse := pr
		if audioSmart {
			all := *pr
			all.HasPage, all.Start, all.Size = true, 0, maxExpand
			browse = &all
		}
		titles, total, offset, err := s.smartPlaylistBrowse(ctx, browse, pl.SmartURI)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		if audioSmart {
			if q.Has("type") && q.Get("type") != "-1" && q.Get("type") != strconv.Itoa(typeNumTrack) {
				titles, total = nil, 0
			}
			s.sortPlaylistTitles(ctx, pr, titles, query)
			total = query.total(total)
			titles = titles[:min(total, len(titles))]
			duration = playlistRuntimeSeconds(titles)
			startOffset, size := pr.pageOf(0)
			offset = startOffset
			start := min(offset, len(titles))
			titles = titles[start:min(start+size, len(titles))]
		} else {
			_, duration, _ = s.smartPlaylistSummary(ctx, pr, pl.SmartURI)
		}
		mc := &model.MediaContainer{RatingKey: pl.Key.String(), Title1: pl.Title, PlaylistType: s.playlistType(ctx, pl), Smart: model.Ptr(true), LeafCount: model.Ptr(total)}
		storedOnly := len(titles) > 0 && titles[0].Type == frontend.TypeEpisode
		sqlAvailability, _ := s.catalog().(frontend.SQLAvailabilityCatalog)
		mc.Metadata = s.renderTitles(ctx, pr, titles, renderOpts{media: true, storedOnly: storedOnly, availabilityInSQL: sqlAvailability != nil && sqlAvailability.BrowseAvailabilityInSQL()})
		if total > 0 || pl.PosterTag != "" {
			mc.Composite = playlistComposite(pl)
		}
		mc.Duration = duration
		if q.Get("includeMeta") == "1" {
			types := map[frontend.MediaType]bool{}
			for _, t := range titles {
				typ := frontend.MediaType(s.plexTypeFor(ctx, &t))
				types[typ] = true
				if typ == frontend.TypeEpisode {
					types[frontend.TypeShow] = true
					types[frontend.TypeSeason] = true
				}
			}
			mc.Meta = playlistItemsMeta(r, types)
		}
		mc.Size = len(mc.Metadata)
		if pr.HasPage {
			mc.SetPage(offset, total)
		}
		s.write(w, r, mc)
		return
	}
	page, err := s.playlistItemRows(ctx, pr, pl, q, query, r.URL.RawQuery)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.writePlaylistItemRows(w, r, pr, pl, page)
}

func (s *Server) writePlaylistItemRows(w http.ResponseWriter, r *http.Request, pr *Request, pl *frontend.Playlist, page playlistRows) {
	total := page.total
	mc := &model.MediaContainer{RatingKey: pl.Key.String(), Key: "/playlists/" + pl.Key.String() + "/items", Title1: pl.Title, PlaylistType: page.playlistType, Smart: model.Ptr(pl.Smart), LeafCount: model.Ptr(total), Metadata: page.rows}
	if total > 0 || pl.PosterTag != "" {
		mc.Composite = playlistComposite(pl)
	}
	mc.Duration = page.durationSec
	if r.URL.Query().Get("includeMeta") == "1" {
		mc.Meta = playlistItemsMeta(r, page.types)
	}
	mc.Size = len(mc.Metadata)
	if pr.HasPage {
		mc.SetPage(page.lo, total)
	}
	s.write(w, r, mc)
}

func (s *Server) handlePlaylistAdd(w http.ResponseWriter, r *http.Request) {
	pl, ok := s.playlistFromParam(w, r)
	if !ok {
		return
	}
	if pl.SmartURI != "" {
		uri, err := s.smartSectionURI(FromContext(r.Context()).User, r.URL.Query().Get("uri"))
		store, ok := s.playlists().(frontend.PlaylistEditor)
		if err != nil || !ok || (smartAudioSection(pl.SmartURI) != 0) != (smartAudioSection(uri) != 0) {
			writeHTTPError(w, http.StatusBadRequest)
			return
		}
		updated, err := store.EditPlaylist(r.Context(), FromContext(r.Context()).User.ID, pl.Key, frontend.PlaylistEdit{SmartURI: &uri})
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		s.write(w, r, &model.MediaContainer{Size: 1, Metadata: []model.Metadata{s.playlistMetadata(r.Context(), updated)}})
		return
	}
	ctx := r.Context()
	pr := FromContext(ctx)
	uri := r.URL.Query().Get("uri")
	var keys []frontend.RatingKey
	if s.playlistItemURI(uri) {
		var err error
		keys, err = s.resolveURI(ctx, pr, uri)
		if errors.Is(err, frontend.ErrDetailPending) && errors.Is(err, frontend.ErrNotAvailable) {
			s.writePendingDetail(w, r, err)
			return
		}
	}
	if store, ok := s.playlists().(frontend.PlaylistMutator); ok {
		updated, added, err := store.MutatePlaylist(ctx, pr.User.ID, pl.Key, frontend.PlaylistMutation{Operation: "add", Items: keys})
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		s.write(w, r, &model.MediaContainer{Size: 1, Extra: []model.Attr{model.A("leafCountAdded", added), model.A("leafCountRequested", len(keys))}, Metadata: []model.Metadata{s.playlistMetadata(ctx, updated)}})
		return
	}
	if err := s.playlists().Add(ctx, pr.User.ID, pl.Key, keys); err != nil {
		s.writeErr(w, r, err)
		return
	}
	if updated, err := s.playlist(ctx, pr.User, pl.Key); err == nil {
		pl = updated
	}
	md := s.playlistMetadata(ctx, pl)
	s.write(w, r, &model.MediaContainer{Size: 1, Extra: []model.Attr{model.A("leafCountAdded", len(keys)), model.A("leafCountRequested", len(keys))}, Metadata: []model.Metadata{md}})
}

func itemIndexParam(r *http.Request, pl *frontend.Playlist) (int, bool) {
	id, err := strconv.Atoi(chi.URLParam(r, "item"))
	if len(pl.ItemIDs) == len(pl.Items) && len(pl.ItemIDs) > 0 {
		if err != nil {
			return 0, false
		}
		for i, itemID := range pl.ItemIDs {
			if int64(id) == itemID {
				return i, true
			}
		}
		return 0, false
	}
	if err != nil || id < 1 || id > len(pl.Items) {
		return 0, false
	}
	return id - 1, true
}

func (s *Server) handlePlaylistRemove(w http.ResponseWriter, r *http.Request) {
	pl, ok := s.playlistFromParam(w, r)
	if !ok {
		return
	}
	if pl.SmartURI != "" {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	if store, ok := s.playlists().(frontend.PlaylistMutator); ok {
		item, _ := strconv.ParseInt(chi.URLParam(r, "item"), 10, 64)
		after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		updated, _, err := store.MutatePlaylist(r.Context(), FromContext(r.Context()).User.ID, pl.Key, frontend.PlaylistMutation{Operation: "remove", ItemID: item, AfterID: after})
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		s.write(w, r, &model.MediaContainer{Size: 1, Metadata: []model.Metadata{s.playlistMetadata(r.Context(), updated)}})
		return
	}
	ctx := r.Context()
	uid := FromContext(ctx).User.ID
	idx, ok := itemIndexParam(r, pl)
	if !ok {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if err := s.playlists().Remove(ctx, uid, pl.Key, idx); err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.handlePlaylistItemsAfterChange(w, r, pl.Key)
}

func (s *Server) handlePlaylistClear(w http.ResponseWriter, r *http.Request) {
	pl, ok := s.playlistFromParam(w, r)
	if !ok {
		return
	}
	if pl.SmartURI != "" {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	if store, ok := s.playlists().(frontend.PlaylistMutator); ok {
		item, _ := strconv.ParseInt(chi.URLParam(r, "item"), 10, 64)
		after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		updated, _, err := store.MutatePlaylist(r.Context(), FromContext(r.Context()).User.ID, pl.Key, frontend.PlaylistMutation{Operation: "clear", ItemID: item, AfterID: after})
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		s.write(w, r, &model.MediaContainer{Size: 1, Metadata: []model.Metadata{s.playlistMetadata(r.Context(), updated)}})
		return
	}
	ctx := r.Context()
	uid := FromContext(ctx).User.ID
	for i := len(pl.Items) - 1; i >= 0; i-- {
		if err := s.playlists().Remove(ctx, uid, pl.Key, i); err != nil {
			s.writeErr(w, r, err)
			return
		}
	}
	s.handlePlaylistItemsAfterChange(w, r, pl.Key)
}

func (s *Server) handlePlaylistMove(w http.ResponseWriter, r *http.Request) {
	pl, ok := s.playlistFromParam(w, r)
	if !ok {
		return
	}
	if pl.SmartURI != "" {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	if store, ok := s.playlists().(frontend.PlaylistMutator); ok {
		item, _ := strconv.ParseInt(chi.URLParam(r, "item"), 10, 64)
		var after int64
		if raw := r.URL.Query().Get("after"); raw != "" {
			var err error
			after, err = strconv.ParseInt(raw, 10, 64)
			if err != nil || after < 0 {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
		}
		updated, _, err := store.MutatePlaylist(r.Context(), FromContext(r.Context()).User.ID, pl.Key, frontend.PlaylistMutation{Operation: "move", ItemID: item, AfterID: after})
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		s.write(w, r, &model.MediaContainer{Size: 1, Metadata: []model.Metadata{s.playlistMetadata(r.Context(), updated)}})
		return
	}
	ctx := r.Context()
	uid := FromContext(ctx).User.ID
	from, ok := itemIndexParam(r, pl)
	if !ok {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	to := 0
	if after, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64); err == nil {
		anchor := -1
		if len(pl.ItemIDs) == len(pl.Items) && len(pl.ItemIDs) > 0 {
			for i, id := range pl.ItemIDs {
				if id == after {
					anchor = i
					break
				}
			}
		} else if after >= 1 && after <= int64(len(pl.Items)) {
			anchor = int(after) - 1
		}
		if anchor >= 0 {
			to = anchor
			if from > anchor {
				to++
			}
		}
	}

	if from != to {
		if err := s.playlists().Move(ctx, uid, pl.Key, from, to); err != nil {
			s.writeErr(w, r, err)
			return
		}
	}
	s.handlePlaylistItemsAfterChange(w, r, pl.Key)
}

// handlePlaylistItemsAfterChange answers a mutation with the updated items,
// as PMS does.
func (s *Server) handlePlaylistItemsAfterChange(w http.ResponseWriter, r *http.Request, k frontend.RatingKey) {
	pl, err := s.playlist(r.Context(), FromContext(r.Context()).User, k)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.write(w, r, &model.MediaContainer{Size: 1, Metadata: []model.Metadata{s.playlistMetadata(r.Context(), pl)}})
}
