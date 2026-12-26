package stats

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("stats_device_registry", "stats_seen_devices")
	store.Register("stats_device_registry", 3, `ALTER TABLE stats_device_registry ADD COLUMN app_version TEXT NOT NULL DEFAULT '';`)
	store.Register("stats_device_registry", 2, `ALTER TABLE stats_device_registry ADD COLUMN last_seen INTEGER NOT NULL DEFAULT 0;
ALTER TABLE stats_device_registry ADD COLUMN latest_play_id TEXT NOT NULL DEFAULT '';
UPDATE stats_device_registry SET latest_play_id=COALESCE((SELECT p.id FROM stats_plays p WHERE p.platform=stats_device_registry.platform AND p.device=stats_device_registry.name ORDER BY p.updated DESC,p.id DESC LIMIT 1),'') WHERE id<>1;
UPDATE stats_device_registry SET last_seen=COALESCE((SELECT p.updated FROM stats_plays p WHERE p.id=stats_device_registry.latest_play_id),0);
CREATE INDEX stats_device_registry_seen ON stats_device_registry(last_seen DESC,id DESC);`)

	store.Register("stats_device_registry", 1, `
CREATE TABLE stats_device_registry_counter (id INTEGER PRIMARY KEY CHECK(id=1),next_id INTEGER NOT NULL);
INSERT INTO stats_device_registry_counter(id,next_id) VALUES(1,2);
CREATE TABLE stats_device_registry (id INTEGER PRIMARY KEY,client_identifier TEXT NOT NULL UNIQUE,name TEXT NOT NULL,platform TEXT NOT NULL,created_at INTEGER NOT NULL);
INSERT INTO stats_device_registry(id,client_identifier,name,platform,created_at) VALUES(1,'','','',0);
`)
}

type deviceRequest struct {
	device     Device
	allocate   bool
	done       chan deviceResult
	queryStats context.Context
	settled    chan struct{}
}
type deviceResult struct {
	device Device
	err    error
}
type deviceRegistry struct {
	log          *slog.Logger
	seeded       bool
	db           *sql.DB
	requests     chan deviceRequest
	observed     chan func()
	observerDone chan struct{}
	stop         chan struct{}
	done         chan struct{}
	once         sync.Once
	closeOnce    sync.Once
	localWrites  *store.Outbox[int64, Device]
}

func newDeviceRegistry(db *sql.DB, log *slog.Logger) *deviceRegistry {
	return &deviceRegistry{db: db, log: log, requests: make(chan deviceRequest, 64), observed: make(chan func(), 64), observerDone: make(chan struct{}), stop: make(chan struct{}), done: make(chan struct{})}
}
func (r *deviceRegistry) load() ([]Device, error) {
	if err := r.seedHistory(); err != nil {
		return nil, err
	}
	rows, err := r.db.Query(`SELECT id,client_identifier,name,platform,created_at FROM stats_device_registry ORDER BY id LIMIT ?`, maxDevices)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var devices []Device
	for rows.Next() {
		var d Device
		if err = rows.Scan(&d.ID, &d.ClientIdentifier, &d.Name, &d.Platform, &d.CreatedAt); err != nil {
			return nil, err
		}
		devices = append(devices, d)
	}
	return devices, rows.Err()
}

// reserveLocalIDs reserves the whole bounded local registry before the app
// starts serving. Its watermark survives even a crash before device metadata
// flushes, so a previously issued number cannot be attached to another client.
func (r *deviceRegistry) reserveLocalIDs() (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var next int64
	err := r.db.QueryRowContext(ctx, `UPDATE stats_device_registry_counter
SET next_id=MAX(next_id,(SELECT COALESCE(MAX(id),1)+1 FROM stats_device_registry))+?
WHERE id=1 AND MAX(next_id,(SELECT COALESCE(MAX(id),1)+1 FROM stats_device_registry))<=?
RETURNING next_id-?`, maxDevices, int64(^uint64(0)>>1)-maxDevices, maxDevices).Scan(&next)
	if err != nil {
		return 0, err
	}
	r.localWrites = store.NewOutbox(store.OutboxOptions[int64, Device]{
		SQLiteDB: r.db,
		Name:     "playback device registry", Logger: r.log, Cap: maxDevices, Timeout: time.Second,
		MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
		Apply: func(ctx context.Context, _ int64, device Device) error {
			_, err := r.db.ExecContext(ctx, `INSERT INTO stats_device_registry(id,client_identifier,name,platform,created_at)
VALUES(?,?,?,?,?) ON CONFLICT(client_identifier) DO UPDATE SET name=excluded.name,platform=excluded.platform,
created_at=CASE WHEN stats_device_registry.created_at=0 THEN excluded.created_at ELSE stats_device_registry.created_at END`,
				device.ID, device.ClientIdentifier, device.Name, device.Platform, device.CreatedAt)
			return err
		},
	})
	return next, nil
}

// A play write can finish before its device metadata leaves the queue. Upsert
// the device and its latest play together without replacing queued metadata.
func (r *deviceRegistry) noteLocalPlay(ctx context.Context, device Device, at int64, playID, appVersion string) error {
	_, err := r.db.ExecContext(ctx, `INSERT INTO stats_device_registry(id,client_identifier,name,platform,created_at,last_seen,latest_play_id,app_version)
VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(client_identifier) DO UPDATE SET last_seen=excluded.last_seen,latest_play_id=excluded.latest_play_id,
app_version=COALESCE(NULLIF(excluded.app_version,''),stats_device_registry.app_version)
WHERE stats_device_registry.last_seen<=excluded.last_seen`,
		device.ID, device.ClientIdentifier, device.Name, device.Platform, device.CreatedAt, at, playID, appVersion)
	return err
}

func (r *deviceRegistry) start() {
	r.once.Do(func() {
		go r.run()
		go r.runObservations()
	})
}

func (r *deviceRegistry) runObservations() {
	defer close(r.observerDone)
	for {
		select {
		case <-r.stop:
			return
		case observe := <-r.observed:
			observe()
		}
	}
}
func (r *deviceRegistry) allocate(parent context.Context, device Device) (Device, error) {
	r.start()
	done := make(chan deviceResult, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	attribution := perftrace.WithOrigin(context.Background(), perftrace.Origin(parent))
	request := deviceRequest{device: device, allocate: true, done: done,
		queryStats: store.CarryQueryStats(attribution, parent)}
	select {
	case r.requests <- request:
	case <-r.stop:
		return Device{}, errors.New("device registry closed")
	case <-ctx.Done():
		return Device{}, ctx.Err()
	}
	select {
	case result := <-done:
		return result.device, result.err
	case <-r.stop:
		return Device{}, errors.New("device registry closed")
	case <-ctx.Done():
		return Device{}, ctx.Err()
	}
}
func (r *deviceRegistry) update(device Device) {
	if r.localWrites != nil {
		r.localWrites.Enqueue(device.ID, device)
		return
	}
	r.start()
	// Backpressure is limited to metadata writes for the same stripe.
	select {
	case r.requests <- deviceRequest{device: device}:
	case <-r.stop:
	}
}

// waitForAllocations joins requests already accepted by the batch worker,
// including allocations whose callers have stopped waiting for their result.
func (r *deviceRegistry) waitForAllocations(ctx context.Context) error {
	r.start()
	settled := make(chan struct{})
	select {
	case r.requests <- deviceRequest{settled: settled}:
	case <-r.stop:
		return errors.New("device registry closed")
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-settled:
		return ctx.Err()
	case <-r.done:
		return errors.New("device registry closed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *deviceRegistry) close(ctx context.Context) error {
	r.start()
	r.closeOnce.Do(func() { close(r.stop) })
	var err error
	if r.localWrites != nil {
		err = r.localWrites.Close(ctx)
	}
	select {
	case <-r.done:
		select {
		case <-r.observerDone:
			return err
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		}
	case <-ctx.Done():
		return errors.Join(err, ctx.Err())
	}
}
func (r *deviceRegistry) run() {
	defer close(r.done)
	for {
		var batch []deviceRequest
		var settled chan struct{}
		stopping := false
		select {
		case first := <-r.requests:
			if first.settled != nil {
				close(first.settled)
				continue
			}
			batch = append(batch, first)
		case <-r.stop:
			stopping = true
		}
		if !stopping {
			timer := time.NewTimer(2 * time.Millisecond)
			select {
			case <-timer.C:
			case <-r.stop:
				stopping = true
				if !timer.Stop() {
					<-timer.C
				}
			}
		}
		for len(batch) < 64 {
			select {
			case request := <-r.requests:
				if request.settled != nil {
					settled = request.settled
					goto apply
				}
				batch = append(batch, request)
			default:
				goto apply
			}
		}
	apply:
		if len(batch) > 0 {
			r.apply(batch)
		}
		if settled != nil {
			close(settled)
		}
		if stopping && len(r.requests) == 0 {
			return
		}
	}
}
func (r *deviceRegistry) apply(batch []deviceRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	seedErr := r.seedHistory()
	// The batch has one transaction. Keep each device statement with its
	// own caller, and charge the transaction to the first queued operation.
	tx, err := r.db.BeginTx(batch[0].statementContext(ctx), nil)
	if seedErr != nil {
		if tx != nil {
			_ = tx.Rollback()
		}
		tx = nil
		err = seedErr
	}
	results := make([]Device, len(batch))
	if err == nil {
		for i, request := range batch {
			d := request.device
			requestCtx := request.statementContext(ctx)
			if request.allocate {
				// Reserve under the database row lock. A repeated client can burn a number,
				// but a number acknowledged to a caller is never returned to the allocator.
				var id int64
				err = tx.QueryRowContext(requestCtx, `UPDATE stats_device_registry_counter SET next_id=next_id+1 WHERE id=1 RETURNING next_id-1`).Scan(&id)
				if err == nil {
					err = tx.QueryRowContext(requestCtx, `INSERT INTO stats_device_registry(id,client_identifier,name,platform,created_at) SELECT ?,?,?,?,?
WHERE EXISTS (SELECT 1 FROM stats_device_registry WHERE client_identifier=?)
   OR (SELECT COUNT(*) FROM stats_device_registry) < ?
ON CONFLICT(client_identifier) DO UPDATE SET name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE stats_device_registry.name END,platform=CASE WHEN excluded.platform<>'' THEN excluded.platform ELSE stats_device_registry.platform END RETURNING id,client_identifier,name,platform,created_at`, id, d.ClientIdentifier, d.Name, d.Platform, d.CreatedAt, d.ClientIdentifier, maxDevices).Scan(&d.ID, &d.ClientIdentifier, &d.Name, &d.Platform, &d.CreatedAt)
					if errors.Is(err, sql.ErrNoRows) {
						d, err = Device{ID: 1}, nil
					}
				}
			} else {
				_, err = tx.ExecContext(requestCtx, `UPDATE stats_device_registry SET name=?,platform=?,created_at=CASE WHEN created_at=0 THEN ? ELSE created_at END WHERE id=?`, d.Name, d.Platform, d.CreatedAt, d.ID)
			}
			results[i] = d
			if err != nil {
				break
			}
		}
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}
	for i, request := range batch {
		if request.done != nil {
			request.done <- deviceResult{device: results[i], err: err}
		}
	}
	if err != nil {
		r.log.Warn("persist device registry", "err", err)
	}
}

func (r deviceRequest) statementContext(ctx context.Context) context.Context {
	if r.queryStats == nil {
		return ctx
	}
	if origin := perftrace.Origin(r.queryStats); origin != "" {
		ctx = perftrace.WithOrigin(ctx, origin)
	}
	return store.CarryQueryStats(ctx, r.queryStats)
}

// Older history has no client identifier, so its IDs cannot be reconstructed.
// Reserve the full old range instead of ever attaching a new client to it.
func (r *deviceRegistry) seedHistory() error {
	if r.seeded {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var floor int64
	err := r.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(device_id),0) FROM state_history`).Scan(&floor)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if !strings.Contains(msg, "no such table") && !strings.Contains(msg, "no such column") && !strings.Contains(msg, "does not exist") {
			return err
		}
	}
	if floor >= int64(^uint64(0)>>1)-1 {
		return errors.New("device ID space exhausted")
	}
	floor++
	var needsSeed bool
	err = r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stats_device_registry_counter WHERE id=1 AND next_id<?)`, floor).Scan(&needsSeed)
	if err == nil && needsSeed {
		_, err = r.db.ExecContext(ctx, `UPDATE stats_device_registry_counter SET next_id=? WHERE id=1 AND next_id<?`, floor, floor)
	}
	if err == nil {
		r.seeded = true
	}
	return err
}
