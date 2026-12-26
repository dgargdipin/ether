package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("frontend_clients", 1, `CREATE TABLE frontend_clients_seen (surface TEXT NOT NULL, device_hash TEXT NOT NULL, last_seen INTEGER NOT NULL, PRIMARY KEY(surface,device_hash)); CREATE INDEX frontend_clients_seen_time ON frontend_clients_seen(surface,last_seen);`)
	store.Register("frontend_clients", 2, `CREATE INDEX frontend_clients_seen_retention ON frontend_clients_seen(last_seen);`)
}

type clientDevice struct {
	surface frontend.Protocol
	hash    string
}

type clientObservation struct {
	clientDevice
	seen int64
}

const (
	clientObservationInterval = int64(time.Minute / time.Second)
	clientObservationCacheCap = 16_384
	frontendClientCountBatch  = 64
)

type frontendClientCount struct {
	count int
	known bool
}

// frontendClients records authenticated device identifiers without putting
// database latency on the request path. Cluster nodes share the same table.
type frontendClients struct {
	db         *sql.DB
	log        *slog.Logger
	now        func() time.Time
	writes     *store.Outbox[clientDevice, clientObservation]
	mu         sync.Mutex
	incomplete map[frontend.Protocol]int64
	lastQueued map[clientDevice]int64
	lastPrune  int64
}

func newFrontendClients(db *sql.DB, log *slog.Logger, now func() time.Time) *frontendClients {
	if now == nil {
		now = time.Now
	}
	c := &frontendClients{
		db: db, log: log, now: now,
		incomplete: make(map[frontend.Protocol]int64),
		lastQueued: make(map[clientDevice]int64),
	}
	if store.HasBookkeeping(db) {
		return c
	}
	c.writes = store.NewOutbox(store.OutboxOptions[clientDevice, clientObservation]{
		SQLiteDB: db,
		Name:     "frontend device observations", Logger: log, Cap: 1024, Timeout: time.Second,
		MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
		Merge: func(old, next clientObservation) clientObservation {
			if old.seen > next.seen {
				return old
			}
			return next
		},
		Apply: c.record,
		Discard: func(o clientObservation, _ error) {
			if o.hash != "" {
				c.markIncomplete(o.surface, o.seen)
			}
		},
	})
	return c
}

func (c *frontendClients) markIncomplete(surface frontend.Protocol, seen int64) {
	c.mu.Lock()
	c.incomplete[surface] = max(c.incomplete[surface], seen)
	c.mu.Unlock()
}

func (c *frontendClients) observe(surface frontend.Protocol, deviceID string) {
	deviceID = strings.TrimSpace(deviceID)
	if surface == "" {
		return
	}
	now := c.now().Unix()
	if deviceID == "" || len(deviceID) > 512 {
		c.markIncomplete(surface, now)
		return
	}
	hash := sha256.Sum256([]byte(deviceID))
	key := clientDevice{surface, hex.EncodeToString(hash[:])}
	c.mu.Lock()
	prune := now-c.lastPrune >= int64(time.Hour/time.Second)
	if prune {
		c.lastPrune = now
		for device, seen := range c.lastQueued {
			if now-seen >= clientObservationInterval {
				delete(c.lastQueued, device)
			}
		}
	}
	last, cached := c.lastQueued[key]
	enqueue := !cached || now-last >= clientObservationInterval
	// At capacity, keep counting new devices through the existing write path.
	if enqueue && (cached || len(c.lastQueued) < clientObservationCacheCap) {
		c.lastQueued[key] = now
	}
	c.mu.Unlock()

	// Enqueue can synchronously report a discard, which takes c.mu.
	// Persist timestamps from admission without calling the clock on replay.
	if c.writes == nil {
		if enqueue && !store.QueueBookkeeping(c.db, store.BookkeepingKey{Kind: clientObservationKind(surface), ID: key.hash}, store.BookkeepingWrite{
			Value: clientObservation{key, now}, ObservedAt: now,
			Apply: func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, clientObservationSQL, string(surface), key.hash, now)
				return err
			},
		}) {
			c.markIncomplete(surface, now)
		}
		return
	}
	if enqueue {
		c.writes.Enqueue(key, clientObservation{key, now})
	}
	if prune {
		c.writes.Enqueue(clientDevice{}, clientObservation{seen: now})
	}
}

func clientObservationKind(surface frontend.Protocol) string {
	return "frontend device observation " + string(surface)
}

const clientObservationSQL = `INSERT INTO frontend_clients_seen(surface,device_hash,last_seen) VALUES(?,?,?) ON CONFLICT(surface,device_hash) DO UPDATE SET last_seen=CASE WHEN excluded.last_seen > frontend_clients_seen.last_seen THEN excluded.last_seen ELSE frontend_clients_seen.last_seen END`

func (c *frontendClients) record(ctx context.Context, _ clientDevice, o clientObservation) error {
	if o.hash == "" {
		_, err := c.db.ExecContext(ctx, `DELETE FROM frontend_clients_seen WHERE last_seen < ?`, o.seen-int64(30*24*time.Hour/time.Second))
		return err
	}
	_, err := c.db.ExecContext(ctx, clientObservationSQL, string(o.surface), o.hash, o.seen)
	return err
}

func (c *frontendClients) counts(ctx context.Context, surfaces []frontend.Protocol) map[frontend.Protocol]frontendClientCount {
	counts := make(map[frontend.Protocol]frontendClientCount, len(surfaces))
	if len(surfaces) == 0 {
		return counts
	}
	cutoff := c.now().Add(-24 * time.Hour).Unix()
	pending := make(map[frontend.Protocol][]string, len(surfaces))
	for _, surface := range surfaces {
		pending[surface] = nil
	}

	// Take the pending snapshot before reading durable rows so a write
	// committing in between cannot disappear from both sources.
	if c.writes == nil {
		for surface := range pending {
			for _, value := range store.PendingBookkeepingValues(c.db, clientObservationKind(surface)) {
				o := value.(clientObservation)
				if o.surface == surface && o.seen >= cutoff {
					pending[surface] = append(pending[surface], o.hash)
				}
			}
		}
	} else {
		for _, o := range c.writes.PendingValues() {
			if hashes, requested := pending[o.surface]; requested && o.seen >= cutoff {
				pending[o.surface] = append(hashes, o.hash)
			}
		}
	}
	c.mu.Lock()
	for surface, hashes := range pending {
		lastIncomplete, failed := c.incomplete[surface]
		counts[surface] = frontendClientCount{count: len(hashes), known: !failed || lastIncomplete < cutoff}
	}
	c.mu.Unlock()

	for batch := range store.Chunks(surfaces, frontendClientCountBatch) {
		committed, err := c.committedCounts(ctx, batch, cutoff, pending)
		for _, surface := range batch {
			counts[surface] = frontendClientCount{
				count: len(pending[surface]) + committed[surface],
				known: err == nil && counts[surface].known,
			}
		}
	}
	return counts
}

// committedCounts returns only the durable devices missing from the pending
// snapshot. Subtract the overlap in the same read as the durable counts.
func (c *frontendClients) committedCounts(ctx context.Context, surfaces []frontend.Protocol, cutoff int64, pending map[frontend.Protocol][]string) (map[frontend.Protocol]int, error) {
	countSQL := "COUNT(*)"
	var overlap strings.Builder
	args := make([]any, 0, 3*len(surfaces)+1)
	for _, surface := range surfaces {
		if hashes := pending[surface]; len(hashes) > 0 {
			keys, arg := store.TextKeyRows(store.DialectOf(c.db), hashes)
			overlap.WriteString(" WHEN surface=? AND device_hash IN (" + keys + ") THEN 1")
			args = append(args, string(surface), arg)
		}
	}
	if overlap.Len() > 0 {
		countSQL += " - COUNT(CASE" + overlap.String() + " END)"
	}
	for _, surface := range surfaces {
		args = append(args, string(surface))
	}
	args = append(args, cutoff)
	rows, err := c.db.QueryContext(ctx, `SELECT surface,`+countSQL+`
FROM frontend_clients_seen WHERE surface IN (`+store.Placeholders(len(surfaces))+`) AND last_seen>=? GROUP BY surface`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := make(map[frontend.Protocol]int, len(surfaces))
	for rows.Next() {
		var surface string
		var count int
		if err := rows.Scan(&surface, &count); err != nil {
			return nil, err
		}
		counts[frontend.Protocol(surface)] = count
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return counts, nil
}

func (c *frontendClients) Close() {
	if c.writes == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.writes.Close(ctx); err != nil {
		c.log.Warn("frontend devices still pending at shutdown", "err", err)
	}
}
