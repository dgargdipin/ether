package plex

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const historyChunkSize = 500

type historyPosition struct {
	raw     frontend.HistoryCursor
	visible int
}

// historyIterator reads raw history in storage order. Its caller advances
// the visible position only after checking access and resolving the title.
type historyIterator struct {
	state     frontend.State
	store     frontend.HistoryStore
	ordered   frontend.OrderedHistoryReader
	query     frontend.HistoryQuery
	account   int64
	since     time.Time
	position  historyPosition
	rawOffset int
	exhausted bool
}

func newHistoryIterator(state frontend.State, query frontend.HistoryQuery, account int64, since time.Time) historyIterator {
	store, _ := state.(frontend.HistoryStore)
	ordered, _ := state.(frontend.OrderedHistoryReader)
	return historyIterator{state: state, store: store, ordered: ordered, query: query, account: account, since: since}
}

func rawHistoryCursor(h frontend.HistoryEntry) frontend.HistoryCursor {
	return frontend.HistoryCursor{Second: h.ViewedAt.UnixNano() / int64(time.Second), ID: h.ID}
}

func (it *historyIterator) next(ctx context.Context) ([]frontend.HistoryEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var rows []frontend.HistoryEntry
	var err error
	switch {
	case it.ordered != nil:
		rows, err = it.ordered.QueryHistoryAfter(ctx, it.query, it.position.raw)
	case it.store != nil:
		it.query.Offset = it.rawOffset
		rows, err = it.store.QueryHistory(ctx, it.query)
	default:
		rows, err = it.state.History(ctx, it.account, it.since, historyChunkSize)
	}
	if err != nil {
		return nil, err
	}
	rows = rows[:min(len(rows), historyChunkSize)]
	it.exhausted = len(rows) < historyChunkSize || (it.ordered == nil && it.store == nil)
	it.rawOffset += len(rows)
	if len(rows) > 0 {
		it.position.raw = rawHistoryCursor(rows[len(rows)-1])
	}
	return rows, nil
}

type historyBoundaryKey struct {
	scope, filters string
	account        int64
	fresh          frontend.PageFreshness
}

type historyBoundary struct {
	position historyPosition
	expires  time.Time
}

// Cache only the position, so every returned row is resolved and checked
// against current policy. Host freshness changes invalidate the positions.
func (s *Server) historyBoundary(key historyBoundaryKey, start int) historyPosition {
	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	entry := s.historyBoundaries[key]
	if entry.position.visible <= start && s.now().Before(entry.expires) {
		return entry.position
	}
	return historyPosition{}
}

func (s *Server) rememberHistoryBoundary(key historyBoundaryKey, position historyPosition) {
	if key.scope == "" {
		return
	}
	now := s.now()
	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	if s.historyBoundaries == nil {
		s.historyBoundaries = make(map[historyBoundaryKey]historyBoundary)
	}
	if len(s.historyBoundaries) >= 128 {
		for old := range s.historyBoundaries {
			delete(s.historyBoundaries, old)
			break
		}
	}
	s.historyBoundaries[key] = historyBoundary{position: position, expires: now.Add(30 * time.Second)}
}
