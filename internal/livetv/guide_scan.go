package livetv

import (
	"container/heap"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const guideScanBatch = 512

type guideScanRow struct {
	Programme
	order int
}

// ScanGuide visits authorized programmes in start-time and lineup order.
// The caller supplies the viewer's permitted lineup. The scan retains a
// bounded provider batch and one head per virtual schedule.
func (s *Service) ScanGuide(ctx context.Context, u *core.User, channels []Channel, from, until, minStart time.Time, partialVirtual bool, visit func(Programme) error) error {
	if len(channels) == 0 {
		return nil
	}
	ctx, _, err := s.withPolicy(ctx, u)
	if err != nil {
		return err
	}
	ctx, err = s.withVirtualGuide(ctx, channels)
	if err != nil {
		return err
	}
	virtual := &virtualGuideHeads{}
	keys := make([][2]string, len(channels))
	hasProvider := false
	for n, c := range channels {
		if !s.audienceAllowed(ctx, u, c) {
			continue
		}
		if c.Kind == "virtual" {
			next, err := s.virtualGuideScan(ctx, c, u, from, until, partialVirtual)
			if err != nil {
				return err
			}
			if p, ok := next(); ok {
				heap.Push(virtual, virtualGuideHead{guideScanRow{p, n}, next})
			}
		} else if c.GuideID != "" {
			keys[n] = [2]string{guideSource(c), c.GuideID}
			hasProvider = true
		}
	}
	emit := func(row guideScanRow) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.allowedProgramme(ctx, u, channels[row.order], &row.Programme) {
			return visit(row.Programme)
		}
		return nil
	}
	emitVirtual := func() error {
		head := (*virtual)[0]
		if err := emit(head.guideScanRow); err != nil {
			return err
		}
		if p, ok := head.next(); ok {
			(*virtual)[0].Programme = p
			heap.Fix(virtual, 0)
		} else {
			heap.Pop(virtual)
		}
		return nil
	}
	if hasProvider {
		err := s.scanProviderGuide(ctx, channels, keys, from, until, minStart, func(row guideScanRow) error {
			for virtual.Len() > 0 && guideScanLess((*virtual)[0].guideScanRow, row) {
				if err := emitVirtual(); err != nil {
					return err
				}
			}
			return emit(row)
		})
		if err != nil {
			return err
		}
	}
	for virtual.Len() > 0 {
		if err := emitVirtual(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) scanProviderGuide(ctx context.Context, channels []Channel, keys [][2]string, from, until, minStart time.Time, emit func(guideScanRow) error) error {
	payload, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	set := `SELECT CAST(key AS INTEGER), json_extract(value, '$[0]'), json_extract(value, '$[1]') FROM json_each(?)`
	if store.DialectOf(s.o.DB) == store.Postgres {
		set = `SELECT ordinality-1, value->>0, value->>1 FROM json_array_elements(CAST(? AS json)) WITH ORDINALITY`
	}
	query := `WITH selected(pos, source, guide) AS (` + set + `)
		SELECT p.start_ms, s.pos, p.data FROM selected s
		JOIN livetv_programmes p ON p.source_id=s.source AND p.channel_id=s.guide
		WHERE s.guide<>'' AND p.end_ms>? AND p.start_ms<? AND p.start_ms>=?
		AND (p.start_ms, s.pos)>(?,?)
		ORDER BY p.start_ms, s.pos LIMIT ?`

	startCeiling := ceilMillis(until)
	startFloor := int64(-1 << 63)
	if !minStart.IsZero() {
		startFloor = minStart.UnixMilli()
	}
	cursorTime, cursorOrder := int64(-1<<63), -1
	batch := make([]guideScanRow, 0, guideScanBatch)
	for {
		batch = batch[:0]
		rows, err := s.o.DB.QueryContext(ctx, query, string(payload), from.UnixMilli(), startCeiling, max(startFloor, cursorTime), cursorTime, cursorOrder, guideScanBatch)
		if err != nil {
			return err
		}
		for rows.Next() {
			var raw []byte
			var row guideScanRow
			if err = rows.Scan(&cursorTime, &row.order, &raw); err == nil {
				err = json.Unmarshal(raw, &row.Programme)
			}
			if err != nil {
				rows.Close()
				return err
			}
			cursorOrder = row.order
			row.ChannelID = channels[row.order].ID
			row.guideArtworkSource = keys[row.order][0]
			row.ID = fmt.Sprintf("%s-%d", row.ChannelID, row.Start.UnixMilli())
			batch = append(batch, row)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		// Policy checks may query the same database. Release the read cursor first.
		for _, row := range batch {
			if err := emit(row); err != nil {
				return err
			}
		}
		if len(batch) < guideScanBatch {
			return nil
		}
	}
}

func (s *Service) virtualGuideScan(ctx context.Context, c Channel, u *core.User, from, until time.Time, partial bool) (func() (Programme, bool), error) {
	if c.Personal != nil {
		s.demandPersonalReadiness(c, u)
		var batch []Programme
		return func() (Programme, bool) {
			if len(batch) == 0 && from.Before(until) {
				batch, _ = s.personalProgrammesLimit(ctx, c, u, from, until, 32)
				batch = s.readyProgrammes(c, batch)
				if len(batch) < 32 {
					from = until
				} else {
					from = batch[len(batch)-1].End
				}
			}
			if len(batch) == 0 {
				return Programme{}, false
			}
			p := batch[0]
			batch = batch[1:]
			return p, true
		}, nil
	}
	if !partial {
		if err := s.checkVirtualWindow(c, from, until); err != nil {
			return nil, err
		}
	}
	s.virtualGuide.mu.RLock()
	entry := s.virtualGuide.entries[c.ID]
	s.virtualGuide.mu.RUnlock()
	var schedule *compactProgrammes
	if entry != nil {
		if from.Before(entry.from) {
			from = entry.from
		}
		if until.After(entry.until) {
			until = entry.until
		}
		if until.After(from) {
			schedule = entry.guide
		}
	}
	first, end := schedule.bounds(from, until)
	s.mu.Lock()
	s.demandReadinessLocked(c.ID, 24*time.Hour)
	s.mu.Unlock()
	return func() (Programme, bool) {
		if first == end {
			return Programme{}, false
		}
		p := schedule.programme(c.ID, first)
		first++
		s.mu.Lock()
		sub, ok := s.programmeSubs[programmeReadinessKey(p)]
		s.mu.Unlock()
		if ok {
			sub.End = p.End
			p = sub
		}
		return p, true
	}, nil
}

type virtualGuideHead struct {
	guideScanRow
	next func() (Programme, bool)
}

type virtualGuideHeads []virtualGuideHead

func guideScanLess(a, b guideScanRow) bool {
	if !a.Start.Equal(b.Start) {
		return a.Start.Before(b.Start)
	}
	return a.order < b.order
}

func (h virtualGuideHeads) Len() int { return len(h) }
func (h virtualGuideHeads) Less(i, j int) bool {
	return guideScanLess(h[i].guideScanRow, h[j].guideScanRow)
}
func (h virtualGuideHeads) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *virtualGuideHeads) Push(x any)   { *h = append(*h, x.(virtualGuideHead)) }
func (h *virtualGuideHeads) Pop() any {
	last := len(*h) - 1
	head := (*h)[last]
	(*h)[last] = virtualGuideHead{}
	*h = (*h)[:last]
	return head
}
