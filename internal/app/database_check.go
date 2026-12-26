package app

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// checkRun is a database check that gives way to maintenance. It has set
// integrityChecking.
type checkRun struct {
	app    *App
	ctx    context.Context
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// startCheckRun claims integrityChecking for a check under ctx that maintenance
// may end, or returns nil while another check or the maintenance task has it.
func (a *App) startCheckRun(ctx context.Context) *checkRun {
	if !a.integrityChecking.CompareAndSwap(false, true) {
		return nil
	}
	run := &checkRun{app: a, done: make(chan struct{})}
	run.ctx, run.cancel = context.WithCancelCause(ctx)
	a.checkRun.Store(run)
	return run
}

func (r *checkRun) end() {
	r.cancel(nil)
	r.app.checkRun.Store(nil)
	r.app.integrityChecking.Store(false)
	close(r.done)
}

// errCheckGaveWay is why a check ended that another one takes the place of.
var errCheckGaveWay = errors.New("the check gave way to maintenance")

// endCheckRun ends a check that gives way, waits for it and reports whether
// there was one. The caller checks in its place, from the first page.
func (a *App) endCheckRun(ctx context.Context) bool {
	run := a.checkRun.Load()
	if run == nil {
		return false
	}
	run.cancel(errCheckGaveWay)
	select {
	case <-run.done:
	case <-ctx.Done():
	}
	return true
}

const (
	// checkTries is how many nights in a row the automatic check may fail to
	// finish before it rests until the owner asks for one.
	checkTries = 3
	// checkRetry keeps an unfinished check to one try a night.
	checkRetry = 12 * time.Hour

	checkRecord  = "database-check" // its row in maintenance_task
	checkDamaged = "damaged"
)

// checkCounts is how long a check cut off from outside must have run to count as
// a try: a short one simply begins again.
var checkCounts = 10 * time.Minute

type ownerAskedKey struct{}

// checkHistory is what the last checks left behind, also after a restart:
// tries in a row that did not finish, the time of the last, and whether the last
// that finished found damage.
type checkHistory struct {
	tries   int
	last    time.Time
	damaged bool
}

// The tries before an upgrade do not count for the check that it asks for.
func (a *App) checkHistory(ctx context.Context) (h checkHistory) {
	var last, tries int64
	var found string
	if err := a.db.QueryRowContext(context.WithoutCancel(ctx), `SELECT last_run,next_due,failure FROM maintenance_task WHERE id=?`, checkRecord).Scan(&last, &tries, &found); err == nil {
		h = checkHistory{tries: int(tries), last: time.Unix(last, 0), damaged: found == checkDamaged}
	}
	if store.MigrationScanSince(a.databasePath()).After(h.last) {
		h.tries = 0
	}
	return h
}

func (a *App) saveCheckHistory(ctx context.Context, h checkHistory) {
	found := ""
	if h.damaged {
		found = checkDamaged
	}
	if err := a.saveMaintenance(context.WithoutCancel(ctx), checkRecord, h.last, time.Unix(int64(h.tries), 0), found, nil); err != nil {
		a.log.Warn("database check: could not store its outcome", "err", err)
	}
}

// checkDue reports whether the automatic check may try again.
func (a *App) checkDue(ctx context.Context, now time.Time) bool {
	h := a.checkHistory(ctx)
	return h.tries == 0 || h.tries < checkTries && now.Sub(h.last) >= checkRetry
}

// runCheck reads the whole database and keeps the outcome. The last result
// stays when the check does not finish.
func (a *App) runCheck(ctx context.Context, busy func() bool) (store.Integrity, error) {
	limits := a.checkLimits
	if limits.Time == 0 && limits.WALGrowth == 0 {
		limits = store.DefaultCheckLimits
	}
	limits.Busy = busy
	start := time.Now()
	res, err := store.CheckDatabase(ctx, store.BackgroundDB(a.db), limits)
	if store.IsCorrupt(err) {
		res, err = store.Integrity{Findings: []string{err.Error()}, Checked: time.Now().UTC()}, nil
	}
	h := a.checkHistory(ctx)
	switch {
	case err == nil && res.Skipped:
	case err == nil:
		a.recordIntegrity(res)
		if h.tries != 0 || h.damaged == res.OK {
			a.saveCheckHistory(ctx, checkHistory{last: time.Now(), damaged: !res.OK})
		}
	case context.Cause(ctx) == errCheckGaveWay:
	case errors.Is(err, store.ErrCheckNotBegun):
		a.integrityCheckFailed.Store(new(string))
		a.log.Info("database check did not begin; the last result stays", "reason", err)
		a.publishDashboard()
	case errors.Is(err, store.ErrCheckUnfinished) || ctx.Err() != nil && time.Since(start) >= checkCounts:
		h.tries, h.last = h.tries+1, time.Now()
		a.saveCheckHistory(ctx, h)
		a.integrityCheckFailed.Store(new(string))
		a.log.Info("database check did not finish; the last result stays", "reason", err, "took", time.Since(start).Round(time.Second), "tries", h.tries)
		a.publishDashboard()
	}
	return res, err
}

// retireUncheckedCopy gives back the space of the copy from before an upgrade
// when the check that would settle it rests, unless a check found damage.
func (a *App) retireUncheckedCopy(ctx context.Context) {
	if h := a.checkHistory(ctx); h.tries < checkTries || h.damaged {
		return
	}
	store.RetireUncheckedPreMigrate(ctx, a.db, a.databasePath(), time.Now())
}

func (a *App) databasePath() string { return filepath.Join(a.opts.DataDir, "ether.db") }
