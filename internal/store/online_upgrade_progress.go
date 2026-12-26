package store

import (
	"context"
	"database/sql"
	"math"
	"time"
)

// UpgradeStepProgress describes committed work in the current phase. An
// estimate can be unavailable, including when the copy began before startup.
type UpgradeStepProgress struct {
	Chunks        int        `json:"chunks,omitempty"`
	RowsDone      int64      `json:"rowsDone,omitempty"`
	EstimatedRows int64      `json:"estimatedRows,omitempty"`
	SinceOpen     bool       `json:"sinceOpen,omitempty"`
	ETASeconds    int64      `json:"etaSeconds,omitempty"`
	LastCommit    *time.Time `json:"lastCommit,omitempty"`
}

type upgradeTurnKey struct{}

// A turn owns these measurements until its transaction returns successfully.
type upgradeTurn struct {
	backfill bool
	changed  int64
	rank     upgradeRowSample
}

type upgradeRowSample struct {
	rows, estimated int64
	measured        bool
	fromStart       bool
	complete        bool
}

// ReportUpgradeRows reports the number of source rows visited by a backfill's
// bounded chunk. It is a no-op offline and does not count rolled-back work.
func ReportUpgradeRows(ctx context.Context, tx *sql.Tx, table string, rows int64, fromStart bool) {
	if turn, _ := ctx.Value(upgradeTurnKey{}).(*upgradeTurn); turn != nil {
		turn.rank.measure(ctx, tx, table, rows, fromStart)
	}
}

func (s *upgradeRowSample) measure(ctx context.Context, tx *sql.Tx, table string, rows int64, fromStart bool) {
	*s = upgradeRowSample{rows: rows, measured: true, fromStart: fromStart}
	if !fromStart {
		return
	}
	// Planner statistics can be stale. Only a full index, or a statistic for
	// the table itself, estimates all source rows. Read metadata once; counting
	// the table would create the extra read load this status is meant to explain.
	var estimate sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT MAX(CAST(stat AS INTEGER)) FROM main.sqlite_stat1
		WHERE tbl=? AND (idx IS NULL OR idx IN (SELECT name FROM pragma_index_list(?,'main') WHERE partial=0))`,
		table, table).Scan(&estimate)
	if err == nil {
		s.estimated = estimate.Int64
	}
}

type upgradeRowProgress struct {
	chunks                 int
	rows, estimated, first int64
	fromStart              bool
	complete               bool
	began, last            time.Time
}

func (p *upgradeRowProgress) commit(sample upgradeRowSample, now time.Time) {
	if sample.fromStart {
		*p = upgradeRowProgress{}
	}
	if p.chunks == 0 {
		p.began, p.first = now, sample.rows
		p.fromStart, p.estimated = sample.fromStart, sample.estimated
	}
	p.chunks++
	p.rows += sample.rows
	p.complete = sample.complete
	p.last = now
}

func (p *upgradeRowProgress) view(now time.Time) *UpgradeStepProgress {
	if p.chunks == 0 {
		return nil
	}
	last := p.last
	progress := &UpgradeStepProgress{Chunks: p.chunks, RowsDone: p.rows, LastCommit: &last}
	progress.SinceOpen = p.rows > 0 && !p.fromStart
	if !p.complete && p.estimated > p.rows {
		progress.EstimatedRows = p.estimated
	}
	span := p.last.Sub(p.began)
	if p.chunks >= 3 && span >= 30*time.Second && now.Sub(p.last) < time.Minute &&
		progress.EstimatedRows > 0 && p.rows > p.first {
		seconds := span.Seconds() * float64(p.estimated-p.rows) / float64(p.rows-p.first)
		progress.ETASeconds = int64(math.Ceil(seconds))
	}
	return progress
}

func (p *onlineUpgrade) longestEstimate(db *sql.DB, now time.Time) UpgradeStep {
	if p.gate.walHolding.Load() {
		return UpgradeStep{}
	}
	p.mu.Lock()
	var candidates []UpgradeStep
	for _, s := range p.steps {
		if s.runnable() && (s.swap != "" || s.kind == onlineBackfill && s.want == nil) {
			candidates = append(candidates, s.status(now))
		}
	}
	p.mu.Unlock()
	var longest UpgradeStep
	var eta int64
	for _, step := range candidates {
		if step.Activity == UpgradeTableRebuild {
			step.Progress = p.gate.swapCopyProgress(step.Table)
		}
		if step.Progress != nil && step.Progress.ETASeconds > eta &&
			onlineFailure(db, onlineUpgradeWork+" "+step.Migration) == nil {
			longest, eta = step, step.Progress.ETASeconds
		}
	}
	if p.gate.walHolding.Load() {
		return UpgradeStep{}
	}
	return longest
}
