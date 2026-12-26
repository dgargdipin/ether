package store

import (
	"container/list"
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
)

type catalogueReadGateKey struct{}
type sqliteCatalogueReaderKey struct{}
type bulkCatalogueReadKey struct{}
type catalogueReadLeaseKey struct{}

type catalogueReadClass uint8

const (
	interactiveRead catalogueReadClass = iota
	finishingRead
	bulkRead
)

// CatalogueReadGate orders checkouts on one SQLite catalogue pool. Waiting
// bulk statements get a guaranteed share of released slots. Interactive
// statements have priority above that share and keep capacity bulk cannot use.
type CatalogueReadGate struct {
	clients            atomic.Int64
	db                 *sql.DB
	primary            *sql.DB
	mu                 sync.Mutex
	free               int
	bulkInUse          int
	bulkShare          int
	interactiveReserve int
	singleConnection   bool
	interactive        list.List
	finishing          list.List
	bulk               list.List
}

func NewCatalogueReadGate(primary, db *sql.DB) *CatalogueReadGate {
	capacity := db.Stats().MaxOpenConnections
	g := &CatalogueReadGate{
		db:                 db,
		primary:            primary,
		free:               capacity,
		bulkShare:          max(1, capacity/4),
		interactiveReserve: min(capacity-1, max(1, capacity/4)),
		singleConnection:   capacity == 1,
	}
	if gate := gateOfDB(context.Background(), primary); gate != nil {
		gate.clients.Store(g)
	}
	return g
}

func (g *CatalogueReadGate) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, catalogueReadGateKey{}, g)
}

// ReaderContext routes independent auxiliary reads for a shelf to the same
// read-only pool as the catalogue statements, away from SQLite's writer.
func (g *CatalogueReadGate) ReaderContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, sqliteCatalogueReaderKey{}, g)
}

func WithBulkCatalogueRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, bulkCatalogueReadKey{}, true)
}

func BulkCatalogueRead(ctx context.Context) bool {
	bulk, _ := ctx.Value(bulkCatalogueReadKey{}).(bool)
	return bulk
}

func catalogueReadGate(ctx context.Context, db *sql.DB) *CatalogueReadGate {
	g, _ := ctx.Value(catalogueReadGateKey{}).(*CatalogueReadGate)
	if g != nil && g.db == db {
		return g
	}
	return nil
}

func (g *CatalogueReadGate) acquire(ctx context.Context, class catalogueReadClass) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	bulk := class == bulkRead
	g.mu.Lock()
	if g.free > 0 && (!bulk || g.canAdmitBulkLocked()) {
		g.takeLocked(bulk)
		g.mu.Unlock()
		return nil
	}
	queue := &g.interactive
	switch class {
	case bulkRead:
		queue = &g.bulk
	case finishingRead:
		queue = &g.finishing
	}
	ready := make(chan struct{})
	waiter := queue.PushBack(ready)
	g.mu.Unlock()

	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		g.mu.Lock()
		defer g.mu.Unlock()
		select {
		case <-ready:
			// Release handed us the slot concurrently with cancellation.
			g.releaseLocked(bulk)
		default:
			queue.Remove(waiter)
		}
		return ctx.Err()
	}
}

func (g *CatalogueReadGate) takeLocked(bulk bool) {
	g.free--
	if bulk {
		g.bulkInUse++
	}
}

func (g *CatalogueReadGate) release(bulk bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.releaseLocked(bulk)
}

func (g *CatalogueReadGate) releaseLocked(bulk bool) {
	g.free++
	if bulk {
		g.bulkInUse--
	}
	// Refill the guaranteed bulk share first. A borrowed slot must leave
	// the interactive reserve idle, even if there are interactive waiters.
	queue := &g.finishing
	if queue.Len() == 0 {
		queue = &g.interactive
	}
	serveBulk := g.bulk.Len() > 0 && g.canAdmitBulkLocked()
	if queue.Len() != 0 {
		if g.singleConnection {
			// A one-connection host cannot keep a reserve. Alternate when
			// both classes are waiting so neither can monopolize it.
			serveBulk = serveBulk && !bulk
		} else {
			serveBulk = serveBulk && g.bulkInUse < g.bulkShare
		}
	}
	if serveBulk {
		queue = &g.bulk
	}
	if waiter := queue.Front(); waiter != nil {
		g.takeLocked(serveBulk)
		close(queue.Remove(waiter).(chan struct{}))
	}
}

func (g *CatalogueReadGate) canAdmitBulkLocked() bool {
	return g.bulkInUse < g.bulkShare || g.free > g.interactiveReserve
}

// LeaseContext lets a request keep one interactive slot across its catalogue
// statements. Physical connections are still checked out per statement.
func (g *CatalogueReadGate) LeaseContext(ctx context.Context) (context.Context, func()) {
	lease := &catalogueReadLease{gate: g}
	stop := context.AfterFunc(ctx, lease.finish)
	return context.WithValue(ctx, catalogueReadLeaseKey{}, lease), func() {
		stop()
		lease.finish()
	}
}

// HasCatalogueReadLease reports whether the request uses a local reader
// lease. Such reads must not join work waiting for another request's slot.
func HasCatalogueReadLease(ctx context.Context) bool {
	_, ok := ctx.Value(catalogueReadLeaseKey{}).(*catalogueReadLease)
	return ok
}

type catalogueReadLease struct {
	gate     *CatalogueReadGate
	mu       sync.Mutex
	held     bool
	finished bool
	active   int
}

func (l *catalogueReadLease) acquire(ctx context.Context) (func(), error) {
	l.mu.Lock()
	if l.finished {
		l.mu.Unlock()
		// Outgoing pages may still need artwork queries. Let them finish
		// before admitting another full listing on the released slot.
		return l.gate.acquireStatement(ctx, finishingRead)
	}
	defer l.mu.Unlock()
	if !l.held {
		if err := l.gate.acquire(ctx, interactiveRead); err != nil {
			return nil, err
		}
		l.held = true
	}
	l.active++
	return l.releaseRead, nil
}

func (l *catalogueReadLease) releaseRead() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active--
	l.releaseIfDone()
}

func (l *catalogueReadLease) finish() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.finished = true
	l.releaseIfDone()
}

func (l *catalogueReadLease) releaseIfDone() {
	if l.finished && l.active == 0 && l.held {
		l.held = false
		l.gate.release(false)
	}
}

func (g *CatalogueReadGate) acquireRead(ctx context.Context) (func(), error) {
	if lease, ok := ctx.Value(catalogueReadLeaseKey{}).(*catalogueReadLease); ok && lease.gate == g {
		return lease.acquire(ctx)
	}
	class := interactiveRead
	if BulkCatalogueRead(ctx) {
		class = bulkRead
	}
	return g.acquireStatement(ctx, class)
}

func (g *CatalogueReadGate) acquireStatement(ctx context.Context, class catalogueReadClass) (func(), error) {
	if err := g.acquire(ctx, class); err != nil {
		return nil, err
	}
	return func() { g.release(class == bulkRead) }, nil
}

// ClientRequest counts a client request from the moment it waits for
// admission, so work that waits for a quiet server (the post-upgrade
// integrity check) sees it even when the pool is full.
func (g *CatalogueReadGate) ClientRequest() func() {
	g.clients.Add(1)
	return func() { g.clients.Add(-1) }
}

func (g *CatalogueReadGate) ClientBusy() bool {
	return g != nil && g.clients.Load() > 0
}

// LegacyWatchEntitySQL groups native encoded episodes by their series.
func LegacyWatchEntitySQL(key string) string {
	return "CASE WHEN " + key + ">=4000000000000000 AND " + key + "<5000000000000000 THEN 2000000000000000+(" + key + "-4000000000000000)/10000000 ELSE " + key + " END"
}
