package plex

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// Playlist search never expands a smart query or scans the catalogue. Section
// membership comes from stored member identities or the smart query's section.
func (s *Server) searchPlaylists(ctx context.Context, pr *Request, query, directories string, limit int) []model.Metadata {
	if s.playlists() == nil || pr.User == nil || query == "" {
		return nil
	}
	var lists []frontend.Playlist
	headers, indexed := s.playlists().(frontend.PlaylistHeaderLister)
	loader, batch := s.playlists().(frontend.PlaylistMemberLoader)
	var err error
	if indexed && batch {
		lists, err = headers.ListHeaders(ctx, pr.User.ID)
	} else {
		lists, err = s.playlists().List(ctx, pr.User.ID)
	}
	if err != nil {
		return nil
	}
	lists = slices.DeleteFunc(lists, func(pl frontend.Playlist) bool {
		return pl.UserID != pr.User.ID || playlistSearchScore(pl.Title, query) == 0
	})
	membersLoaded := !indexed || !batch
	if directories != "" && !membersLoaded {
		lists, err = loader.LoadPlaylistMembers(ctx, pr.User.ID, lists)
		if err != nil {
			return nil
		}
		membersLoaded = true
	}

	var entrySecs map[frontend.RatingKey]Section
	if directories != "" {
		// Entries' sections for every candidate playlist in one pass.
		var keys []frontend.RatingKey
		for i := range lists {
			if lists[i].UserID == pr.User.ID && playlistSearchScore(lists[i].Title, query) != 0 {
				keys = append(keys, lists[i].Items...)
			}
		}
		entrySecs = s.keySections(withPreferredSections(ctx, sectionIDList(directories)...), keys)
	}
	if directories != "" {
		lists = slices.DeleteFunc(lists, func(pl frontend.Playlist) bool {
			return !s.playlistInDirectories(&pl, directories, entrySecs)
		})
	}
	score := func(title string) string {
		return strconv.FormatFloat(playlistSearchScore(title, query), 'f', 5, 64)
	}
	sort.SliceStable(lists, func(i, j int) bool {
		left, right := score(lists[i].Title), score(lists[j].Title)
		if left != right {
			return left > right
		}
		return strings.ToLower(lists[i].Title) < strings.ToLower(lists[j].Title)
	})
	lists = lists[:min(len(lists), limit)]
	if !membersLoaded {
		lists, err = loader.LoadPlaylistMembers(ctx, pr.User.ID, lists)
		if err != nil {
			return nil
		}
	}
	var keys, playlistKeys []frontend.RatingKey
	for _, pl := range lists {
		keys = append(keys, pl.Items...)
		playlistKeys = append(playlistKeys, pl.Key)
	}
	pluginTitles := s.playlistPluginTitles(ctx, keys)
	tracks := s.playlistTrackTypes(ctx, pluginTitles)
	known := s.playlistRuntimeRows(ctx, keys)
	var states map[frontend.RatingKey]frontend.WatchStatus
	if len(playlistKeys) != 0 && s.state() != nil {
		states, _ = s.state().GetMany(ctx, pr.User.ID, playlistKeys)
	}
	var out []model.Metadata
	for i := range lists {
		pl := &lists[i]
		typ := playlistMembershipType(pl.Items, tracks)
		if smartAudioSection(pl.SmartURI) != 0 {
			typ = "audio"
		}
		st, hasState := states[pl.Key]
		m := s.playlistListingMetadataWithState(ctx, pl, typ, st, hasState, known)
		m.Score = score(pl.Title)
		out = append(out, m)
	}

	return out
}

func (s *Server) playlistInSection(pl *frontend.Playlist, section string, entrySecs map[frontend.RatingKey]Section) bool {
	return len(pl.Items) == 0 && pl.SmartURI == "" || playlistMatchesSections(pl, strings.Split(section, ","), entrySecs)
}

func (s *Server) playlistInDirectories(pl *frontend.Playlist, raw string, entrySecs map[frontend.RatingKey]Section) bool {
	wants := strings.Split(raw, ",")
	for _, want := range wants {
		if strings.EqualFold(strings.TrimSpace(want), "playlists") {
			return true
		}
	}
	return playlistMatchesSections(pl, wants, entrySecs)
}

func playlistMatchesSections(pl *frontend.Playlist, wants []string, entrySecs map[frontend.RatingKey]Section) bool {
	matches := func(id int) bool {
		for _, want := range wants {
			if strconv.Itoa(id) == want {
				return true
			}
		}
		return false
	}
	if pl.SmartURI != "" {
		path, err := uriPath(pl.SmartURI)
		if err != nil {
			return false
		}
		u, err := url.Parse(path)
		if err != nil {
			return false
		}
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) >= 3 && parts[0] == "library" && parts[1] == "sections" {
			id, _ := strconv.Atoi(parts[2])
			return matches(id)
		}
	}
	for _, key := range pl.Items {
		if sec, ok := entrySecs[key]; ok && matches(sec.ID) {
			return true
		}
	}
	return false
}

// PMS's playlist search ladder sits below title results at each match class.
func playlistSearchScore(title, query string) float64 {
	t, q := searchFoldName(title), searchFoldName(query)
	if q == "" {
		return 0
	}
	if t == q {
		return .92
	}
	if strings.HasPrefix(t, q) {
		return .72
	}
	words, terms := strings.Fields(strings.ToLower(title)), strings.Fields(strings.ToLower(query))
	if len(terms) == 0 {
		return 0
	}
	for start := range words {
		if start+len(terms) > len(words) {
			break
		}
		match := true
		for i, term := range terms {
			if !strings.HasPrefix(searchFoldName(words[start+i]), searchFoldName(term)) {
				match = false
				break
			}
		}
		if match {
			if start == 0 {
				return .52
			}
			return .32
		}
	}
	return 0
}

func (s *Server) homePlaylistCards(ctx context.Context, pr *Request, sec Section, count int) ([]model.Metadata, []frontend.HomePlaylistCard, bool, bool) {
	reader := s.getHost().HomePlaylists
	if reader == nil {
		return nil, nil, false, false
	}
	var filter *frontend.Filter
	if sec.ID > 0 {
		if scope, scoped := s.sectionBrowseScope(ctx, sec, pr.User, frontend.Filter{Type: sec.Type}); scoped {
			filter = &scope
		}
	}
	cards, err := reader.HomePlaylistCards(ctx, pr.User.ID, sec.ID, sec.LibraryID, sec.Type, filter, count+1)
	if errors.Is(err, frontend.ErrUnsupported) {
		return nil, nil, false, false
	}
	if err != nil {
		responseexpiry.Note(ctx, s.now())
		s.log.WarnContext(ctx, "read Home playlists", "err", err)
		return nil, nil, false, true
	}
	more := len(cards) > count
	cards = cards[:min(len(cards), count)]
	keys := make([]frontend.RatingKey, 0, len(cards))
	for _, card := range cards {
		keys = append(keys, card.Playlist.Key)
	}
	var states map[frontend.RatingKey]frontend.WatchStatus
	if s.state() != nil && len(keys) > 0 {
		states, err = s.state().GetMany(ctx, pr.User.ID, keys)
		if err != nil {
			responseexpiry.Note(ctx, s.now())
			s.log.WarnContext(ctx, "read Home playlist progress", "err", err)
			return nil, nil, false, true
		}
	}
	items := make([]model.Metadata, 0, len(cards))
	for _, card := range cards {
		pl := &card.Playlist
		typ := "video"
		if card.Audio || smartAudioSection(pl.SmartURI) != 0 {
			typ = "audio"
		}
		if pl.SmartURI != "" {
			total, seconds, err := s.smartPlaylistSummary(ctx, pr, pl.SmartURI)
			if err != nil {
				responseexpiry.Note(ctx, s.now())
				s.log.WarnContext(ctx, "read Home smart playlist", "err", err)
				continue
			}
			card.Count, card.Duration = total, seconds*1000
		}
		md := s.playlistMetadataFromSummary(ctx, pl, typ, card.Count, card.Duration)
		st, present := states[pl.Key]
		applyPlaylistListingWatch(&md, pl, st, present)
		items = append(items, md)
	}
	return items, cards, more, true
}

func (s *Server) sectionPlaylistsHub(ctx context.Context, pr *Request, section, count int) (model.Hub, bool) {
	return s.readSectionPlaylistsHub(ctx, pr, section, count)
}

func (s *Server) readSectionPlaylistsHub(ctx context.Context, pr *Request, section, count int) (model.Hub, bool) {
	h := model.Hub{Title: rowtext.Label("Recent Playlists").Render(pr.RowLocale, "Recent Playlists"), Type: "playlist", HubIdentifier: "recent.library.playlists." + strconv.Itoa(section), Style: "shelf"}
	h.Key = "/playlists/all?type=15&playlistType=video&sort=lastViewedAt:desc&sectionID=" + strconv.Itoa(section)
	if pr.User == nil || s.playlists() == nil {
		return h, false
	}
	sec, _ := s.sectionByIDCtx(ctx, section)
	sec.ID = section
	if items, _, more, indexed := s.homePlaylistCards(ctx, pr, sec, count); indexed {
		h.Metadata, h.More = items, more
	} else {
		pls, err := s.playlists().List(ctx, pr.User.ID)
		if err != nil {
			responseexpiry.Note(ctx, s.now())
			return h, false
		}
		var keys []frontend.RatingKey
		for i := range pls {
			if pls[i].UserID == pr.User.ID {
				keys = append(keys, pls[i].Items...)
			}
		}
		entrySecs := s.keySections(withPreferredSections(ctx, section), keys)
		for _, pl := range pls {
			if pl.UserID != pr.User.ID {
				continue
			}
			if !s.playlistInSection(&pl, strconv.Itoa(section), entrySecs) {
				continue
			}
			h.Metadata = append(h.Metadata, s.playlistListingMetadata(ctx, &pl))
		}
		sort.SliceStable(h.Metadata, func(i, j int) bool { return h.Metadata[i].LastViewedAt > h.Metadata[j].LastViewedAt })
		h.More = len(h.Metadata) > count
		if h.More {
			h.Metadata = h.Metadata[:count]
		}
	}
	h.Size = len(h.Metadata)
	hubKeys := make([]string, 0, h.Size)
	for _, md := range h.Metadata {
		hubKeys = append(hubKeys, md.RatingKey)
	}
	if len(hubKeys) > 0 {
		h.HubKey = "/library/metadata/" + strings.Join(hubKeys, ",")
	}
	return h, h.Size > 0
}
