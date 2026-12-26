package livetv

import (
	"context"
	"database/sql"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type channelMemoKey struct{}

type channelMemo struct {
	mu      sync.Mutex
	decided map[string]bool

	recordLoad snapshotLoadGate
	recordKey  channelRecordKey
	records    map[string]*Channel // nil values are missing IDs at this generation
}

type channelRecordKey struct {
	service    *Service
	reader     *sql.DB
	viewer     int64
	generation int64
}

// WithChannelMemo shares channel lookups within one request. Row admission
// and artwork can check and hydrate the same channel several times.
func WithChannelMemo(ctx context.Context) context.Context {
	if _, ok := channelMemoFrom(ctx); ok {
		return ctx
	}
	return context.WithValue(ctx, channelMemoKey{}, &channelMemo{})
}

func channelMemoFrom(ctx context.Context) (*channelMemo, bool) {
	memo, ok := ctx.Value(channelMemoKey{}).(*channelMemo)
	return memo, ok && memo != nil
}

func (m *channelMemo) get(id string) (bool, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	decided, ok := m.decided[id]
	return decided, ok
}

func rememberChannel(ctx context.Context, id string, allowed bool) {
	memo, ok := channelMemoFrom(ctx)
	if !ok {
		return
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if memo.decided == nil {
		memo.decided = map[string]bool{}
	}
	memo.decided[id] = allowed
}

// rowChannelsByIDs shares stored records between Vela row hydration and
// artwork. Each caller still runs its own programme and viewer checks. As
// with the lineup snapshot, nested channel configuration is read-only.
func (s *Service) rowChannelsByIDs(ctx context.Context, viewer int64, ids []string) (map[string]Channel, error) {
	out := make(map[string]Channel, len(ids))
	memo, ok := channelMemoFrom(ctx)
	if !ok || core.LiveApp(ctx) != "vela" {
		return s.readChannelsByIDs(ctx, ids, out)
	}
	if err := memo.recordLoad.acquire(ctx); err != nil {
		return nil, err
	}
	defer memo.recordLoad.release()
	reader := store.CatalogueReader(ctx, s.o.DB)
	key := channelRecordKey{service: s, reader: reader, viewer: viewer}
	const generationSQL = `SELECT generation FROM livetv_channel_epoch WHERE id=1`
	if err := store.ScanRead(ctx, reader, generationSQL, nil, &key.generation); err != nil {
		return nil, err
	}
	if memo.recordKey != key {
		memo.recordKey = key
		memo.records = make(map[string]*Channel, len(ids))
	}
	var pending []string
	var reused bool
	for _, id := range ids {
		if record, hit := memo.records[id]; hit {
			reused = true
			if record != nil {
				out[id] = *record
			}
		} else {
			pending = append(pending, id)
		}
	}
	if len(pending) == 0 {
		return out, nil
	}
	if _, err := s.readChannelsByIDs(ctx, pending, out); err != nil {
		return nil, err
	}
	// When combining old and new rows, verify the generation across the
	// read. If a write raced the batch, use the ordinary uncached lookup.
	// An all-new batch needs no second check: it reads only stored rows,
	// and the next lookup checks the generation again before any reuse.
	if reused {
		var generation int64
		if err := store.ScanRead(ctx, reader, generationSQL, nil, &generation); err != nil {
			return nil, err
		}
		if generation != key.generation {
			clear(memo.records)
			clear(out)
			return s.readChannelsByIDs(ctx, ids, out)
		}
	}
	for _, id := range pending {
		if record, found := out[id]; found {
			memo.records[id] = &record
		} else {
			memo.records[id] = nil
		}
	}
	return out, nil
}
