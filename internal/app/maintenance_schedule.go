package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/plugins/catalogue"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/updater"
)

const maintenancePoll = 5 * time.Second
const retentionRunLimit = 15 * time.Minute

func init() {
	store.Register("maintenance", 1, `
		CREATE TABLE maintenance_task (
			id TEXT PRIMARY KEY,
			last_run BIGINT NOT NULL,
			next_due BIGINT NOT NULL,
			failure TEXT NOT NULL
		);
	`)
}

type maintenanceControl struct {
	mu             sync.Mutex
	running        string
	request        *maintenanceRequest
	wake           chan struct{}
	backupAlerts   backupAlerts
	backupAttempts backup.ScheduledAttempts
}

type maintenanceRequest struct {
	id        string
	confirmed bool
}

type maintenanceTask struct {
	id        string
	interval  time.Duration
	allowBusy bool
	run       func(context.Context) error
}

type maintenanceRow struct {
	ID      string     `json:"id"`
	LastRun *time.Time `json:"lastRun,omitempty"`
	NextRun *time.Time `json:"nextRun,omitempty"`
	Running bool       `json:"running"`
	Failure string     `json:"failure,omitempty"`
	due     time.Time
}

const (
	collectionRefreshTask   = "collections"
	maintenanceFailureDelay = 15 * time.Minute
)

func (task maintenanceTask) needsWindow() bool {
	return task.id != collectionRefreshTask
}

func (a *App) collectionRefresh() maintenanceTask {
	return maintenanceTask{collectionRefreshTask, 15 * time.Minute, false, func(ctx context.Context) error {
		if updater.InMaintenanceWindow(time.Now(), a.cfg.Read().Updates) {
			a.collections.RunDue(ctx)
		} else {
			a.collections.RunDueRebuilds(ctx)
		}
		return ctx.Err()
	}}
}

func (a *App) maintenanceTasks(ctx context.Context) ([]maintenanceTask, error) {
	tasks := []maintenanceTask{
		{"retention", 24 * time.Hour, true, a.runPruners},
		{"database", 24 * time.Hour, false, a.maintainDatabase},
	}
	if a.cache != nil && a.cfg.OperatorPolicy().Allows(operatorpolicy.PersistentCache) {
		tasks = append(tasks, maintenanceTask{"media-cache", 24 * time.Hour, false, a.maintainMediaCache})
	}
	if a.collections != nil {
		tasks = append(tasks, a.collectionRefresh())
	}
	if a.catalog != nil && parityRunCatalogueWorkers() {
		tasks = append(tasks, maintenanceTask{"catalogue", a.catalog.MaintenanceInterval(), false, a.catalog.Maintain})
	}
	if a.backups != nil {
		v, err := a.backups.Settings(ctx)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, maintenanceTask{"backup", time.Duration(v.IntervalHours) * time.Hour, false, func(ctx context.Context) error {
			_, err := a.backups.Create(ctx)
			return err
		}})
	}
	if a.pluginsRT != nil && a.pluginsRT.mgr != nil {
		tasks = append(tasks, maintenanceTask{"plugin-updates", catalogue.DefaultRefreshInterval, false, func(ctx context.Context) error {
			err := a.pluginsRT.mgr.RefreshManifests(ctx)
			if ctx.Err() != nil || a.pluginsRT.cat == nil || !a.pluginsRT.cat.Configured() ||
				!a.cfg.OperatorPolicy().Allows(operatorpolicy.Marketplace) {
				return err
			}
			_, refreshErr := a.pluginsRT.cat.Refresh(ctx)
			return errors.Join(err, refreshErr)
		}})
	}
	if a.personalize != nil {
		tasks = append(tasks, maintenanceTask{"recommendations", 24 * time.Hour, false, a.personalize.TrainScheduled})
	}
	if a.vaultCompact != nil {
		tasks = append(tasks, maintenanceTask{"vault", 24 * time.Hour, false, a.vaultCompact})
	}
	if a.ratings != nil {
		tasks = append(tasks, maintenanceTask{"ratings", 15 * time.Minute, false, a.ratings.RefreshMissing})
	}
	return tasks, nil
}

func (a *App) maintainMediaCache(ctx context.Context) error {
	if err := a.cache.SweepContext(ctx); err != nil {
		return err
	}
	if a.mediaFiles != nil {
		return a.mediaFiles.SweepAllContext(ctx)
	}
	return nil
}

func (a *App) maintainDatabase(ctx context.Context) error {
	a.maybeAutoCompact(ctx)
	err := store.Maintain(ctx, a.db)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var corrupt *store.CorruptionError
	switch {
	case errors.As(err, &corrupt):
		a.recordIntegrity(corrupt.Integrity)
	case store.IsCorrupt(err):
		a.recordIntegrity(store.Integrity{Findings: []string{err.Error()}, Checked: time.Now().UTC()})
	case err == nil && store.DialectOf(a.db) != store.Postgres:
		a.recordIntegrity(store.Integrity{OK: true, Checked: time.Now().UTC()})
	}
	return err
}

func nextMaintenanceOpening(now time.Time, cfg config.Updates) time.Time {
	return updater.NextMaintenanceOpening(now, cfg)
}

func maintenanceDue(now, due time.Time, cfg config.Updates, active, quietest int, allowBusy bool) bool {
	if now.Before(due) || !updater.InMaintenanceWindow(now, cfg) {
		return false
	}
	if active == 0 {
		return true
	}
	if !allowBusy || updater.MaintenanceWindowEnds(due, now, cfg) < 3 {
		return false
	}
	// Prefer the lowest stream count observed this window. Near closing,
	// accept the current load so a brief earlier lull cannot starve retention.
	close := updater.MaintenanceWindowClose(now, cfg)
	return !close.IsZero() && (close.Sub(now) <= time.Minute ||
		(active <= quietest && close.Sub(now) <= 15*time.Minute))
}

func (a *App) maintenanceStreams(ctx context.Context) int {
	n := a.activeSessionCount()
	if a.clustered() && a.playback != nil {
		query, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		for _, session := range a.playback.RemoteSessions(query) {
			if core.SessionActiveStream(session) {
				n++
			}
		}
		if n == 0 {
			// The cluster registry can know about a reservation before its
			// first playback heartbeat. Fail closed if it cannot be read.
			if admitted, err := a.playback.Admitted(query); admitted || err != nil || query.Err() != nil {
				n = 1
			}
		}
	}
	return n
}

func (a *App) maintenanceRows(ctx context.Context, tasks []maintenanceTask, now time.Time) ([]maintenanceRow, error) {
	cfg := a.cfg.Read().Updates
	c := &a.maintenance
	c.mu.Lock()
	running := c.running
	c.mu.Unlock()
	rows := make([]maintenanceRow, 0, len(tasks))
	for _, task := range tasks {
		row := maintenanceRow{ID: task.id, Running: running == task.id}
		var lastRun, due int64
		err := a.db.QueryRowContext(ctx, `SELECT last_run,next_due,failure FROM maintenance_task WHERE id=?`, task.id).Scan(&lastRun, &due, &row.Failure)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if lastRun != 0 {
			value := time.Unix(lastRun, 0)
			row.LastRun = &value
		}
		row.due = time.Unix(due, 0)
		if due == 0 {
			row.due = now
		}
		if task.id == "backup" {
			v, err := a.backups.Settings(ctx)
			if err != nil {
				return nil, err
			}
			if v.LastRun > 0 {
				value := time.Unix(v.LastRun, 0)
				if row.LastRun == nil || value.After(*row.LastRun) {
					row.LastRun = &value
				}
				if row.Failure == "" {
					row.due = value.Add(task.interval)
				} else {
					row.due = maxTime(row.due, value.Add(task.interval))
				}
			}
		}
		if task.interval > 0 && !row.Running {
			next := maxTime(now, row.due)
			if task.needsWindow() {
				next = nextMaintenanceOpening(next, cfg)
			}
			row.NextRun = &next
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (a *App) maintenanceStatus(ctx context.Context) (any, error) {
	tasks, err := a.maintenanceTasks(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := a.maintenanceRows(ctx, tasks, time.Now())
	if err != nil {
		return nil, err
	}
	return map[string]any{"tasks": rows, "canRun": a.cluster.IsLeader()}, nil
}

func (a *App) requestMaintenance(ctx context.Context, id string, confirmed bool) (any, error) {
	tasks, err := a.maintenanceTasks(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(tasks, func(t maintenanceTask) bool { return t.id == id }) {
		return nil, errors.New("unknown maintenance task")
	}
	if !a.cluster.IsLeader() {
		return nil, errors.New("open Maintenance on the cluster leader")
	}
	if !confirmed && a.maintenanceStreams(ctx) > 0 {
		return map[string]bool{"confirmationRequired": true}, nil
	}
	c := &a.maintenance
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.wake == nil || c.request != nil || c.running != "" {
		return nil, errors.New("maintenance is already running or unavailable")
	}
	c.request = &maintenanceRequest{id, confirmed}
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return map[string]bool{"queued": true}, nil
}

func (a *App) saveMaintenance(ctx context.Context, id string, ran, due time.Time, failure string) error {
	last := int64(0)
	if !ran.IsZero() {
		last = ran.Unix()
	}
	_, err := a.db.ExecContext(ctx, `INSERT INTO maintenance_task(id,last_run,next_due,failure) VALUES(?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET last_run=excluded.last_run,next_due=excluded.next_due,failure=excluded.failure`,
		id, last, due.Unix(), failure)
	return err
}

func (a *App) runMaintenance(ctx context.Context) {
	c := &a.maintenance
	wake := make(chan struct{}, 1)
	c.mu.Lock()
	c.wake = wake
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.wake, c.request = nil, nil
		c.mu.Unlock()
	}()
	ticker := time.NewTicker(maintenancePoll)
	defer ticker.Stop()
	quietest := math.MaxInt
	for ctx.Err() == nil {
		if err := a.maintenancePass(ctx, &quietest); err != nil && ctx.Err() == nil {
			a.log.Warn("scheduled maintenance", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-ticker.C:
		}
	}
}

func (a *App) maintenancePass(ctx context.Context, quietest *int) error {
	now := time.Now()
	cfg := a.cfg.Read().Updates
	open := updater.InMaintenanceWindow(now, cfg)
	c := &a.maintenance
	c.mu.Lock()
	req := c.request
	c.mu.Unlock()
	if !open {
		*quietest = math.MaxInt
	}
	var tasks []maintenanceTask
	if !open && req == nil {
		if a.collections == nil {
			return nil
		}
		tasks = []maintenanceTask{a.collectionRefresh()}
	} else {
		var err error
		tasks, err = a.maintenanceTasks(ctx)
		if err != nil {
			return err
		}
	}
	rows, err := a.maintenanceRows(ctx, tasks, now)
	if err != nil {
		return err
	}
	active := 0
	if open || req != nil {
		active = a.maintenanceStreams(ctx)
	}
	if open {
		*quietest = min(*quietest, active)
	}
	for i, task := range tasks {
		row := rows[i]
		manual := req != nil && req.id == task.id
		if req != nil && !manual {
			continue
		}
		if !manual && row.NextRun == nil {
			continue
		}
		if !manual && row.LastRun == nil && !row.due.Before(now) {
			// Record when we first see the task due so skipped windows
			// accumulate even if playback spans a restart.
			if err := a.saveMaintenance(ctx, task.id, time.Time{}, now, ""); err != nil {
				return err
			}
		}
		if manual || task.due(now, row.due, cfg, active, *quietest) {
			return a.performMaintenance(ctx, now, task, row, req, active)
		}
	}
	return nil
}

func (task maintenanceTask) due(now, due time.Time, cfg config.Updates, active, quietest int) bool {
	if task.needsWindow() {
		return maintenanceDue(now, due, cfg, active, quietest, task.allowBusy)
	}
	return !now.Before(due)
}

func (a *App) performMaintenance(ctx context.Context, now time.Time, task maintenanceTask, row maintenanceRow, req *maintenanceRequest, active int) error {
	c := &a.maintenance
	c.mu.Lock()
	if c.request != req {
		c.mu.Unlock()
		return nil
	}
	c.request, c.running = nil, task.id
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.running = ""
		c.mu.Unlock()
	}()

	// The accepted stream count is a ceiling. A new stream during an
	// automatic pass cancels the work at the next cancellation-aware step.
	override := req != nil && req.confirmed
	if req != nil && !override && active != 0 {
		return a.saveMaintenance(ctx, task.id, valueTime(row.LastRun), row.due, "Playback started before the task could run.")
	}
	// Scheduled retention can be admitted in the last minute of the window.
	// Give an admitted run a bounded time to finish while guarding playback.
	finishRetention := req == nil && task.id == "retention"
	guardWindow := req == nil && task.needsWindow()
	if guardWindow && !updater.InMaintenanceWindow(time.Now(), a.cfg.Read().Updates) {
		return nil
	}
	var work context.Context
	var cancel context.CancelFunc
	if finishRetention {
		work, cancel = context.WithTimeout(ctx, retentionRunLimit)
	} else {
		work, cancel = context.WithCancel(ctx)
	}
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for !override && (req != nil || task.needsWindow()) {
			select {
			case <-work.Done():
				return
			case <-tick.C:
				if (guardWindow && !finishRetention && !updater.InMaintenanceWindow(time.Now(), a.cfg.Read().Updates)) || a.maintenanceStreams(work) > active {
					cancel()
					return
				}
			}
		}
	}()
	run := task.run
	if task.id == "catalogue" {
		run = func(ctx context.Context) error {
			return a.catalog.MaintainWithRetry(ctx, now.Add(maintenanceFailureDelay))
		}
	}
	var alerts *backupAlerts
	var retry time.Time
	if task.id == "backup" && req == nil {
		run = func(ctx context.Context) error {
			next, err := a.backups.RunScheduled(ctx, now, &c.backupAttempts)
			retry = next
			return err
		}
		alerts = &a.maintenance.backupAlerts
	}
	runErr := run(work)
	workErr := work.Err()
	cancel()
	<-done
	if finishRetention && ctx.Err() == nil && errors.Is(workErr, context.DeadlineExceeded) {
		runErr = errors.Join(runErr, workErr)
	} else if workErr != nil {
		return nil
	}
	if alerts != nil {
		alerts.log = a.log.With("component", "backup")
		if a.notifications != nil {
			alerts.notify = func(err error) error { return a.notifications.BackupFailed(ctx, err) }
		}
		alerts.observe(runErr)
	}
	next := now.Add(task.interval)
	if task.interval == 24*time.Hour && task.id != "backup" && req == nil {
		// Anchor daily tasks to the next window, even if playback
		// delayed this run until late in the current one.
		if close := updater.MaintenanceWindowClose(now, a.cfg.Read().Updates); !close.IsZero() && close.Before(next) {
			next = close
		}
	}
	failure := ""
	if runErr != nil {
		next = maxTime(now.Add(maintenanceFailureDelay), retry)
		failure = runErr.Error()
		a.log.Warn("maintenance task failed", "task", task.id, "err", runErr)
	} else {
		a.log.Info("maintenance task finished", "task", task.id, "took", time.Since(now))
	}
	if err := a.saveMaintenance(ctx, task.id, now, next, failure); err != nil {
		return fmt.Errorf("record %s: %w", task.id, err)
	}
	return nil
}

func valueTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}
