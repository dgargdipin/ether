package keep

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Evidence contains preloaded facts outside the Keep tables. Payload must
// confirm the stored descriptor and, for Usenet, fresh member health.
type Evidence struct {
	Accounts map[string]string
	Pins     map[core.RatingKey]Pin
	Payload  func(Hold, Binding) bool
}

type Page struct {
	Keeps   []Entry
	Counts  map[State]int
	Batches map[string]Progress
}

type Entry struct {
	Keep
	Reasons []Reason
	Rows    []TitleRow
}

type TitleRow struct {
	Binding
	Hold   Hold
	Routes []Route
	Active *Job
	State  State
}

// List returns up to limit keeps after the given keep ID. Counts are by
// title row on this page. Batch progress includes history across pages.
func (s Service) List(ctx context.Context, p Principal, after int64, limit int, e Evidence) (Page, error) {
	if !p.allows("sources.view") {
		return Page{}, ErrForbidden
	}
	return s.Store.Page(ctx, after, limit, e)
}

// Page reads a single snapshot in a bounded number of statements even for
// large shows. A caller supplying a transaction controls its isolation.
// At read committed, retry ErrStale if a new ID appears between reads.
func (s *Store) Page(ctx context.Context, after int64, limit int, e Evidence) (Page, error) {
	if limit <= 0 {
		return Page{}, nil
	}
	if _, ok := s.db.(*sql.Tx); !ok {
		opts := &sql.TxOptions{ReadOnly: true}
		if store.DialectOf(s.pool) == store.Postgres {
			opts.Isolation = sql.LevelRepeatableRead
		}
		tx, err := s.pool.BeginTx(ctx, opts)
		if err != nil {
			return Page{}, err
		}
		defer tx.Rollback()
		s = s.WithTx(tx)
	}
	var page Page
	err := s.readPage(ctx, &page, after, limit, e)
	if err != nil {
		return Page{}, err
	}
	return page, nil
}

func (s *Store) readPage(ctx context.Context, p *Page, after int64, limit int, e Evidence) error {
	each := func(query string, scan func(*sql.Rows) error, args ...any) error {
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	err := each(`SELECT `+keepColumns+` FROM keep_titles WHERE id>? ORDER BY id LIMIT ?`, func(rows *sql.Rows) error {
		k, err := scanKeep(rows)
		if err == nil {
			p.Keeps = append(p.Keeps, Entry{Keep: k})
		}
		return err
	}, after, limit)
	if err != nil || len(p.Keeps) == 0 {
		return err
	}
	first, last := p.Keeps[0].ID, p.Keeps[len(p.Keeps)-1].ID
	entries := map[int64]*Entry{}
	for i := range p.Keeps {
		entries[p.Keeps[i].ID] = &p.Keeps[i]
	}
	err = each(`SELECT keep_id,reason,source FROM keep_reasons WHERE keep_id BETWEEN ? AND ? ORDER BY keep_id,reason,source`, func(rows *sql.Rows) error {
		var id int64
		var r Reason
		if err := rows.Scan(&id, &r.Reason, &r.Source); err != nil {
			return err
		}
		entry := entries[id]
		if entry == nil {
			return ErrStale
		}
		entry.Reasons = append(entry.Reasons, r)
		return nil
	}, first, last)
	if err != nil {
		return err
	}
	bindings, err := s.bindings(ctx, bindingQuery+` WHERE b.keep_id BETWEEN ? AND ? ORDER BY b.keep_id,b.title_key`, first, last)
	if err != nil {
		return err
	}
	const heldIDs = `(SELECT hold_id FROM keep_bindings WHERE keep_id BETWEEN ? AND ?)`
	holds := map[int64]Hold{}
	err = each(`SELECT `+holdColumns+` FROM keep_holds WHERE id IN `+heldIDs, func(rows *sql.Rows) error {
		h, err := scanHold(rows)
		holds[h.ID] = h
		return err
	}, first, last)
	if err != nil {
		return err
	}
	routes := map[int64][]Route{}
	err = each(`SELECT hold_id,provider_id,account_fp,selection,item_id,origin,status,misses,seen_generation,seen_at,updated_at FROM keep_routes WHERE hold_id IN `+heldIDs+` ORDER BY hold_id,provider_id,item_id`, func(rows *sql.Rows) error {
		r, err := scanRoute(rows)
		if err == nil && r.AccountFP != "" && e.Accounts[r.ProviderID] == r.AccountFP {
			routes[r.HoldID] = append(routes[r.HoldID], r)
		}
		return err
	}, first, last)
	if err != nil {
		return err
	}
	jobs, err := s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE id IN
 (SELECT COALESCE(MAX(CASE WHEN status IN ('queued','running','waiting') THEN id END),MAX(id)) FROM keep_jobs WHERE keep_id BETWEEN ? AND ? GROUP BY keep_id,title_key)`, first, last)
	if err != nil {
		return err
	}
	type key struct {
		id    int64
		title core.RatingKey
	}
	latest := map[key]*Job{}
	for i, j := range jobs {
		latest[key{j.KeepID, j.TitleKey}] = &jobs[i]
	}
	p.Batches = map[string]Progress{}
	err = each(`SELECT batch,COUNT(*),SUM(CASE WHEN status IN ('done','failed','cancelled') THEN 1 ELSE 0 END),SUM(adds)
 FROM keep_jobs WHERE batch<>'' AND batch IN (SELECT batch FROM keep_jobs WHERE keep_id BETWEEN ? AND ? AND batch<>'') GROUP BY batch`, func(rows *sql.Rows) error {
		var batch string
		var counts Progress
		if err := rows.Scan(&batch, &counts.Total, &counts.Finished, &counts.Adds); err != nil {
			return err
		}
		p.Batches[batch] = counts
		return nil
	}, first, last)
	if err != nil {
		return err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	p.Counts = map[State]int{}
	for _, b := range bindings {
		entry := entries[b.KeepID]
		if entry == nil {
			return ErrStale
		}
		row := TitleRow{Binding: b, Hold: holds[b.HoldID], Routes: routes[b.HoldID]}
		in := Input{Bound: b.HoldID != 0, Pin: e.Pins[b.TitleKey], Losses: LossesWithin(b.RecentLosses, now)}
		in.Payload = row.Hold.VaultKey != "" && e.Payload != nil && e.Payload(row.Hold, b)
		for _, r := range row.Routes {
			in.Routes = append(in.Routes, FileRoute{Status: r.Status, Covers: r.Selection.Covers(b.FilePath)})
		}
		if j := latest[key{b.KeepID, b.TitleKey}]; j != nil {
			if j.active() {
				row.Active = j
				in.Job = j.Outcome
				if in.Job == JobNone {
					in.Job = JobLooking
				}
			} else if j.Status == JobFailed {
				in.Job = j.Outcome
			}
		}
		row.State = StateOf(in)
		p.Counts[row.State]++
		entry.Rows = append(entry.Rows, row)
	}
	return nil
}
