package plex

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type spokenLeafCounts struct {
	total, viewed int
}

// spokenAlbumCounts uses the same children and track watch status as Plex's
// track listing. Only the requested albums' stored children are read.
func (s *Server) spokenAlbumCounts(ctx context.Context, pr *Request, titles []frontend.Title) map[frontend.RatingKey]spokenLeafCounts {
	if pr == nil || pr.User == nil {
		return nil
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	var byKey map[frontend.RatingKey]spokenLeafCounts
	var books []spokenBookTracks
	var tracks []frontend.Title
	var keys []frontend.RatingKey
	for i := range titles {
		t := &titles[i]
		if !s.isSpokenAlbum(ctx, t) {
			continue
		}
		if _, seen := byKey[t.Key]; seen {
			continue
		}
		book, err := s.spokenBookTracks(ctx, pr, t.Key, t)
		if err != nil {
			continue
		}
		if byKey == nil {
			byKey = make(map[frontend.RatingKey]spokenLeafCounts)
		}
		byKey[t.Key] = spokenLeafCounts{}
		books = append(books, book)
		keys = append(keys, t.Key)
		for _, track := range book.tracks {
			keys = append(keys, track.Key)
			tracks = append(tracks, track)
		}
	}
	if len(books) == 0 {
		return nil
	}
	states := s.watchStates(ctx, pr, keys)
	visible := make(map[frontend.RatingKey]bool, len(tracks))
	for _, track := range s.openableTitles(ctx, pr.User, tracks, false) {
		visible[track.Key] = true
	}
	for _, book := range books {
		var counts spokenLeafCounts
		for i := range book.tracks {
			t := &book.tracks[i]
			if !visible[t.Key] {
				continue
			}
			counts.total++
			status := states[t.Key]
			if track, ok := book.trackProgress(t); ok {
				status = track.watchStatus(t.Key, status, states[track.book])
			}
			if status.ViewCount > 0 {
				counts.viewed++
			}
		}
		byKey[book.book.Key] = counts
	}
	return byKey
}

func spokenAudioClass(class frontend.MediaClass) bool {
	return class == frontend.MediaClassAudiobook || class == frontend.MediaClassPodcast
}

func spokenAuthorFacet(v frontend.View) string {
	if !spokenAudioClass(v.Media) {
		return ""
	}
	for _, name := range []string{"authors", "author", "hosts", "host", "creators", "creator"} {
		for _, facet := range v.Facets {
			if facet.ID == name && facet.Type == "people" {
				return name
			}
		}
	}
	return ""
}

func spokenCreditID(credit frontend.MediaCredit) int64 {
	if frontend.IsPluginPersonID(credit.TMDB) {
		return credit.TMDB
	}
	return frontend.PluginPersonID(credit.Name)
}

func spokenCredit(t *frontend.Title, role string, id int64) (string, int64) {
	for _, c := range t.MediaCredits {
		if c.Role == role && c.Name != "" && (id == 0 || spokenCreditID(c) == id) {
			return c.Name, spokenCreditID(c)
		}
	}
	return "", 0
}

func spokenArtistMetadata(t *frontend.Title, counts *spokenLeafCounts) model.Metadata {
	id := t.Key.String()
	m := model.Metadata{
		Type: plexBaseArtist, RatingKey: id, Key: metadataKey(t.Key, frontend.TypeShow),
		GUID: localAgentGUID(t.Key), Title: t.Title, ChildCount: model.Ptr(t.ChildCount),
		LibrarySectionID: int(t.LibraryID),
	}
	if counts != nil {
		m.LeafCount, m.ViewedLeafCount = model.Ptr(counts.total), model.Ptr(counts.viewed)
	}
	return m
}

func spokenAuthorQuery(q frontend.ItemQuery, sec Section, person int64) frontend.ItemQuery {
	q.Filter.Facets = map[string][]string{sec.AuthorFacet: {strconv.FormatInt(person, 10)}}
	q.SuppressExpand = true
	return q
}

// Count only this person's indexed album matches, using the same field and
// viewer scope as the author's children. A narrator credit in another field
// cannot contribute to the author tally.
func (s *Server) spokenAuthorCounts(ctx context.Context, pr *Request, sec Section, person int64) *spokenLeafCounts {
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	const batchSize = 200
	q := spokenAuthorQuery(frontend.ItemQuery{Limit: batchSize, NoTotal: true}, sec, person)
	var counts spokenLeafCounts
	for {
		page, err := s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), q)
		if err != nil || page.ScanTruncated {
			return nil
		}
		albums := s.openableTitles(ctx, pr.User, page.Items, false)
		leaves := s.spokenAlbumCounts(ctx, pr, albums)
		for i := range albums {
			if !s.isSpokenAlbum(ctx, &albums[i]) {
				continue
			}
			album, ok := leaves[albums[i].Key]
			if !ok {
				return nil
			}
			counts.total += album.total
			counts.viewed += album.viewed
		}
		if len(page.Items) < batchSize || page.TotalExact && q.Offset+len(page.Items) >= page.Total {
			return &counts
		}
		q.Offset += len(page.Items)
	}
}

func (s *Server) spokenArtistDetail(ctx context.Context, pr *Request, key frontend.RatingKey) (*frontend.Title, model.Metadata, error) {
	t, err := s.spokenAuthorTitle(ctx, pr, key)
	if err != nil {
		return nil, model.Metadata{}, err
	}
	_, person, _ := key.PluginArtist()
	var counts *spokenLeafCounts
	if sec, ok := s.sectionForLibraryCtx(ctx, t.LibraryID); ok {
		counts = s.spokenAuthorCounts(ctx, pr, sec, person)
	}
	return t, spokenArtistMetadata(t, counts), nil
}

func (s *Server) writeSpokenAuthors(w http.ResponseWriter, r *http.Request, pr *Request, sec Section) {
	mc := s.sectionContainer(sec)
	mc.ViewGroup, mc.ViewMode = plexBaseArtist, viewModeList
	offset, size := pr.pageOf(0)
	if reader, ok := s.exp().(frontend.LibraryFacetPeople); ok {
		ctx := r.Context()
		if !reqmemo.Active(ctx) {
			ctx = reqmemo.With(ctx)
		}
		page, err := reader.LibraryFacetPeople(ctx, pr.User, plexDevice(pr), sec.IDString(), sec.AuthorFacet, "name", frontend.PageQuery{
			Offset: offset, Limit: max(size, 1), Query: strings.TrimSpace(r.URL.Query().Get("query")),
		})
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		if size > 0 {
			for _, item := range page.Items {
				t := frontend.Title{Key: frontend.PluginArtistKey(sec.LibraryID, item.Person.TMDB), Title: item.Person.Name, LibraryID: sec.LibraryID, ChildCount: item.ItemCount}
				counts := s.spokenAuthorCounts(ctx, pr, sec, item.Person.TMDB)
				mc.Metadata = append(mc.Metadata, spokenArtistMetadata(&t, counts))
			}
		}
		mc.SetPage(offset, page.Total)
	}
	mc.Size = len(mc.Metadata)
	if r.URL.Query().Get("includeMeta") == "1" {
		mc.Meta = s.meta(sec, plexBaseArtist, r.URL.Query().Get("sort"))
	}
	s.write(w, r, mc)
}

// spokenAuthorAlbums uses a field-specific person predicate so a narrator's
// other credits do not become albums under that person's author entry.
func (s *Server) spokenAuthorAlbums(ctx context.Context, pr *Request, key frontend.RatingKey, q frontend.ItemQuery) (*frontend.Title, frontend.Page, error) {
	lib, person, ok := key.PluginArtist()
	if !ok {
		return nil, frontend.Page{}, frontend.ErrNotFound
	}
	for _, sec := range s.userSectionsCtx(ctx, pr.User) {
		if !sec.SpokenAudio || sec.AuthorFacet == "" || lib != 0 && sec.LibraryID != lib {
			continue
		}
		query := spokenAuthorQuery(q, sec, person)
		role := strings.TrimSuffix(sec.AuthorFacet, "s")
		page, err := s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), query)
		if err != nil {
			return nil, frontend.Page{}, err
		}
		sample := page.Items
		if len(sample) == 0 && q.Offset > 0 && page.Total > 0 {
			query.Offset, query.Limit = 0, 1
			head, err := s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), query)
			if err != nil {
				return nil, frontend.Page{}, err
			}
			sample = head.Items
		}
		if len(sample) > 0 {
			if name, _ := spokenCredit(&sample[0], role, person); name != "" {
				return &frontend.Title{
					Key: key, Title: name, LibraryID: sec.LibraryID, Type: frontend.TypeShow,
					MediaClass: sample[0].MediaClass, MediaRole: frontend.MediaRoleArtist, ChildCount: page.Total,
				}, page, nil
			}
		}
	}
	return nil, frontend.Page{}, frontend.ErrNotFound
}

func (s *Server) spokenAuthorTitle(ctx context.Context, pr *Request, key frontend.RatingKey) (*frontend.Title, error) {
	t, _, err := s.spokenAuthorAlbums(ctx, pr, key, frontend.ItemQuery{Limit: 1})
	return t, err
}

func (s *Server) writeSpokenAuthorChildren(w http.ResponseWriter, r *http.Request, pr *Request, key frontend.RatingKey) {
	ctx := r.Context()
	offset, size := pr.pageOf(0)
	parent, page, err := s.spokenAuthorAlbums(ctx, pr, key, frontend.ItemQuery{Offset: offset, Limit: max(size, 1)})
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	mc := s.titleContainer(ctx, parent)
	mc.Key, mc.ViewGroup, mc.ViewMode = key.String(), plexBaseAlbum, viewModeList
	mc.ParentTitle = parent.Title
	if size > 0 {
		mc.Metadata = s.renderTitles(ctx, pr, page.Items, renderOpts{inSection: true, storedOnly: true})
		for i := range mc.Metadata {
			setSpokenArtistParent(&mc.Metadata[i], parent.Title, key)
		}
	}
	mc.Size = len(mc.Metadata)
	mc.SetPage(offset, page.Total)
	s.write(w, r, mc)
}

func (s *Server) isSpokenAlbum(ctx context.Context, t *frontend.Title) bool {
	return t != nil && spokenAudioClass(t.MediaClass) && s.plexTypeFor(ctx, t) == plexBaseAlbum
}

func setSpokenArtistParent(m *model.Metadata, name string, key frontend.RatingKey) {
	m.ParentTitle, m.ParentRatingKey = name, key.String()
	m.ParentKey, m.ParentGUID = metadataKey(key, frontend.TypeMovie), localAgentGUID(key)
}

func (s *Server) stampSpokenAudio(ctx context.Context, t *frontend.Title, m *model.Metadata, counts map[frontend.RatingKey]spokenLeafCounts) {
	var name string
	var artist frontend.RatingKey
	if sec, ok := s.sectionForLibraryCtx(ctx, t.LibraryID); ok && sec.AuthorFacet != "" {
		n, id := spokenCredit(t, strings.TrimSuffix(sec.AuthorFacet, "s"), 0)
		if id != 0 {
			name, artist = n, frontend.PluginArtistKey(t.LibraryID, id)
		}
	}
	if m.Type == plexBaseAlbum {
		m.Key = metadataKey(t.Key, frontend.TypeSeason)
		if leaves, ok := counts[t.Key]; ok {
			m.ChildCount, m.LeafCount = model.Ptr(leaves.total), model.Ptr(leaves.total)
			m.ViewedLeafCount = model.Ptr(leaves.viewed)
		} else if t.ChildCount > 0 {
			m.ChildCount = model.Ptr(t.ChildCount)
			m.LeafCount = model.Ptr(max(t.LeafCount, t.ChildCount))
		}
		if artist != 0 {
			setSpokenArtistParent(m, name, artist)
		}
		var narrators []string
		for _, c := range t.MediaCredits {
			if c.Role == "narrator" && c.Name != "" {
				narrators = append(narrators, c.Name)
			}
		}
		if len(narrators) > 0 {
			m.Summary = strings.TrimSpace(strings.Join(narrators, ", ") + "\n\n" + m.Summary)
		}
		return
	}
	m.Index, m.ParentIndex = model.Ptr(max(t.ItemIndex, t.Episode, 1)), model.Ptr(max(t.Disc, 1))
	if t.ParentKey != 0 {
		m.ParentRatingKey, m.ParentTitle = t.ParentKey.String(), t.ParentTitle
		m.ParentKey, m.ParentGUID = metadataKey(t.ParentKey, frontend.TypeMovie), localAgentGUID(t.ParentKey)
		if m.Thumb != "" {
			m.ParentThumb = m.Thumb
		}
	}
	if artist != 0 {
		m.GrandparentTitle, m.GrandparentRatingKey = name, artist.String()
		m.GrandparentKey, m.GrandparentGUID = metadataKey(artist, frontend.TypeMovie), localAgentGUID(artist)
	}
}

func addSpokenChapterMarkers(t *frontend.Title, m *model.Metadata) {
	if t.Audio == nil || len(t.Audio.Chapters) == 0 {
		return
	}
	chapters := t.Audio.Chapters
	for i, c := range chapters {
		end := max(c.End, c.Start)
		if end == c.Start && i+1 < len(chapters) {
			end = max(end, chapters[i+1].Start)
		}
		if end == c.Start && i == len(chapters)-1 {
			end = max(end, t.Runtime)
		}
		m.Chapter = append(m.Chapter, model.Chapter{
			ID: tagID("chapter", t.Key.String()+"/"+strconv.Itoa(i)), Index: i + 1, Title: c.Title,
			StartTimeOffset: c.Start.Milliseconds(), EndTimeOffset: end.Milliseconds(),
		})
	}
	m.ChapterSource = "media"
}
