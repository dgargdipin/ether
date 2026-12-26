package plex

import (
	"context"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

type spokenTrackSpan struct {
	start, end, total time.Duration
	last              bool
}

func (span spokenTrackSpan) trackOffset(bookOffset time.Duration) time.Duration {
	if bookOffset >= span.start && bookOffset < span.end {
		return bookOffset - span.start
	}
	return 0
}

type spokenTrackProgress struct {
	book frontend.RatingKey
	span spokenTrackSpan
}

type spokenBookTracks struct {
	book   *frontend.Title
	tracks []frontend.Title
	spans  map[frontend.RatingKey]spokenTrackSpan
}

func (track spokenTrackProgress) watchStatus(key frontend.RatingKey, status, book frontend.WatchStatus) frontend.WatchStatus {
	if book.LastViewedAt.IsZero() || !status.LastViewedAt.Before(book.LastViewedAt) {
		return status
	}
	status.Key, status.LastViewedAt = key, book.LastViewedAt
	status.ViewOffset, status.ViewCount = track.span.trackOffset(book.ViewOffset), book.ViewCount
	if book.ViewCount == 0 && book.ViewOffset >= track.span.end {
		status.ViewCount = 1
	}
	return status
}

func (book spokenBookTracks) trackProgress(t *frontend.Title) (spokenTrackProgress, bool) {
	span, ok := book.spans[t.Key]
	if !ok || span.total <= 0 || !spokenPart(t) || t.ParentKey != book.book.Key {
		return spokenTrackProgress{}, false
	}
	return spokenTrackProgress{book.book.Key, span}, true
}

func (s *Server) spokenBookTrackSpans(ctx context.Context, pr *Request, key frontend.RatingKey) (spokenBookTracks, error) {
	return s.spokenBookTracks(ctx, pr, key, nil)
}

func (s *Server) spokenBookTracks(ctx context.Context, pr *Request, key frontend.RatingKey, book *frontend.Title) (spokenBookTracks, error) {
	if page, ok := ctx.Value(spokenBookPageKey{}).(map[frontend.RatingKey]spokenBookTracks); ok {
		if book, found := page[key]; found {
			return book, nil
		}
		return spokenBookTracks{}, frontend.ErrNotFound
	}
	return reqmemo.Do(ctx, fmt.Sprintf("plex:spoken-book:%d:%d", pr.User.ID, key), func() (spokenBookTracks, error) {
		ctx := frontend.WithNoContainerExpand(ctx)
		if book == nil {
			resolved, err := s.kindItem(ctx, pr, key)
			if err != nil || !s.isSpokenAlbum(ctx, resolved) {
				return spokenBookTracks{}, err
			}
			book = resolved
		}
		tracks, err := s.kindChildrenForParent(ctx, pr, book)
		if err != nil {
			return spokenBookTracks{}, err
		}
		return buildSpokenBookTracks(book, tracks), nil
	})
}

func buildSpokenBookTracks(book *frontend.Title, tracks []frontend.Title) spokenBookTracks {
	result := spokenBookTracks{book: book, tracks: tracks, spans: make(map[frontend.RatingKey]spokenTrackSpan, len(tracks))}
	var cursor time.Duration
	for i, track := range tracks {
		if track.Runtime <= 0 || cursor > time.Duration(1<<63-1)-track.Runtime {
			// With a missing duration there is no reliable offset for the
			// following files. Their own state remains available.
			result.spans = nil
			return result
		}
		start, end := cursor, cursor+track.Runtime
		if audio := track.Audio; audio != nil && audio.Chapter != nil {
			start, end = audio.Chapter.Start, audio.Chapter.End
		}
		result.spans[track.Key] = spokenTrackSpan{start: start, end: end, last: i == len(tracks)-1}
		cursor = end
	}
	for k, span := range result.spans {
		span.total = cursor
		result.spans[k] = span
	}
	return result
}

type spokenBookPageKey struct{}

// homeSpokenFacts loads a summary per visible book and offsets for visible tracks.
func (s *Server) homeSpokenFacts(ctx context.Context, pr *Request, titles []frontend.Title) (context.Context, map[frontend.RatingKey]spokenLeafCounts) {
	reader, ok := s.exp().(frontend.SpokenHomeFactsReader)
	if !ok || pr.User == nil {
		return ctx, nil
	}
	var books, tracks []frontend.RatingKey
	seen := map[frontend.RatingKey]bool{}
	for _, t := range titles {
		book := t.Key
		if spokenPart(&t) {
			book = t.ParentKey
			tracks = append(tracks, t.Key)
		} else if !s.isSpokenAlbum(ctx, &t) {
			continue
		}
		if !seen[book] {
			seen[book] = true
			books = append(books, book)
		}
	}
	if len(books) == 0 {
		return ctx, nil
	}
	markHomePluginRead(ctx)
	facts, err := reader.SpokenHomeFacts(ctx, pr.User, books, tracks)
	page := make(map[frontend.RatingKey]spokenBookTracks, len(facts))
	counts := make(map[frontend.RatingKey]spokenLeafCounts, len(facts))
	if err != nil {
		responseexpiry.Note(ctx, s.now())
		s.log.WarnContext(ctx, "read Home spoken audio progress", "err", err)
	}
	for key, fact := range facts {
		counts[key] = spokenLeafCounts{total: fact.Count, viewed: fact.Viewed}
		book := spokenBookTracks{book: &frontend.Title{Key: key}, spans: make(map[frontend.RatingKey]spokenTrackSpan, len(fact.Tracks))}
		for track, span := range fact.Tracks {
			book.spans[track] = spokenTrackSpan{start: time.Duration(span.Start), end: time.Duration(span.End), total: time.Duration(span.Total), last: span.End == span.Total}
		}
		page[key] = book
	}
	return context.WithValue(ctx, spokenBookPageKey{}, page), counts
}

func spokenPart(t *frontend.Title) bool {
	return t != nil && spokenAudioClass(t.MediaClass) &&
		(t.MediaRole == frontend.MediaRolePart || t.MediaRole == frontend.MediaRoleTrack) &&
		t.ParentKey != 0 && t.ParentKey != t.Key && t.Key.IsPluginKey()
}

func (s *Server) spokenPartState(ctx context.Context, pr *Request, t *frontend.Title) (spokenBookTracks, spokenTrackSpan, bool) {
	if pr == nil || pr.User == nil || !spokenPart(t) {
		return spokenBookTracks{}, spokenTrackSpan{}, false
	}
	book, err := s.spokenBookTrackSpans(ctx, pr, t.ParentKey)
	track, ok := book.trackProgress(t)
	return book, track.span, ok && err == nil
}

func (s *Server) spokenResumeKey(ctx context.Context, pr *Request, book *frontend.Title, keys []frontend.RatingKey) frontend.RatingKey {
	if len(keys) < 2 || !s.isSpokenAlbum(ctx, book) || s.state() == nil {
		return 0
	}
	tracks, err := s.spokenBookTrackSpans(ctx, pr, book.Key)
	if err != nil || len(tracks.spans) == 0 {
		return 0
	}
	state, err := s.state().Get(ctx, pr.User.ID, book.Key)
	if err != nil || state.ViewOffset <= 0 {
		return 0
	}
	for _, key := range keys {
		if span, ok := tracks.spans[key]; ok && state.ViewOffset >= span.start && state.ViewOffset < span.end {
			return key
		}
	}
	return 0
}
