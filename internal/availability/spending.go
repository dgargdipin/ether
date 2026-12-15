package availability

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/store"
)

const spendingRetention = 30 * 24 * time.Hour

func init() {
	store.Register("availability_spending", 1, `
CREATE TABLE availability_spending (
 id TEXT PRIMARY KEY, rating_key BIGINT NOT NULL, show_key BIGINT NOT NULL,
 started BIGINT NOT NULL, detail TEXT NOT NULL
);
CREATE INDEX availability_spending_title ON availability_spending(rating_key,started DESC,id DESC);
CREATE INDEX availability_spending_show ON availability_spending(show_key,started DESC,id DESC);
CREATE INDEX availability_spending_age ON availability_spending(started);`)
}

type spendingTarget struct {
	title       core.Title
	releaseName string
}

type titleSpendingCost struct {
	Resource string `json:"resource"`
	Source   string `json:"source,omitempty"`
	Amount   int64  `json:"amount"`
}

type titleSpendingEntry struct {
	ID       string              `json:"id"`
	Started  int64               `json:"started"`
	Kind     string              `json:"kind"`
	Title    string              `json:"title,omitempty"`
	Release  string              `json:"release,omitempty"`
	Source   string              `json:"source,omitempty"`
	Result   string              `json:"result"`
	Releases []spendingRelease   `json:"releases,omitempty"`
	Shared   int                 `json:"shared,omitempty"`
	Costs    []titleSpendingCost `json:"costs"`
}

type spendingRelease struct {
	Name   string `json:"name"`
	Result string `json:"result"`
}

type titleSpendingOperation struct {
	mu      sync.Mutex
	started int64
	kind    string
	source  string
	costs   map[[2]string]int64
}

func (s *Service) startSpending(ctx context.Context, kind, source string) (context.Context, *titleSpendingOperation) {
	op := &titleSpendingOperation{
		started: s.now().Unix(), kind: kind, source: logredact.Source(source),
		costs: make(map[[2]string]int64),
	}
	return core.WithBackgroundSpendObserver(ctx, op.add), op
}

func (op *titleSpendingOperation) add(resource, source string, n int64) {
	if op == nil {
		return
	}
	op.mu.Lock()
	op.costs[[2]string{resource, logredact.Source(source)}] += n
	op.mu.Unlock()
}

func (op *titleSpendingOperation) snapshot() []titleSpendingCost {
	op.mu.Lock()
	defer op.mu.Unlock()
	costs := make([]titleSpendingCost, 0, len(op.costs))
	for key, n := range op.costs {
		if n > 0 {
			costs = append(costs, titleSpendingCost{Resource: key[0], Source: key[1], Amount: n})
		}
	}
	slices.SortFunc(costs, func(a, b titleSpendingCost) int {
		return cmp.Or(cmp.Compare(a.Resource, b.Resource), cmp.Compare(a.Source, b.Source))
	})
	return costs
}

// A cache request may answer for many releases at once. Record the shared
// cost on each affected title, once per title, with the individual answers.
type spendingAnswer struct {
	target spendingTarget
	result string
}

func (s *Service) finishSpending(ctx context.Context, op *titleSpendingOperation, answers []spendingAnswer) {
	if len(answers) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	costs := op.snapshot()
	grouped := make(map[core.RatingKey][]spendingAnswer)
	for _, answer := range answers {
		if key := answer.target.title.Key; key != 0 {
			grouped[key] = append(grouped[key], answer)
		}
	}
	operationID := rand.Text()
	for key, group := range grouped {
		first := group[0]
		entry := titleSpendingEntry{
			ID: operationID + "-" + key.String(), Started: op.started, Kind: op.kind,
			Source: op.source, Result: first.result, Costs: costs,
			Title: logredact.Source(first.target.title.Title), Release: logredact.Source(first.target.releaseName),
		}
		if len(answers) > 1 {
			entry.Shared = len(answers)
		}
		if len(group) > 1 {
			entry.Release = ""
			for _, answer := range group {
				entry.Releases = append(entry.Releases, spendingRelease{Name: logredact.Source(answer.target.releaseName), Result: answer.result})
				if answer.result != entry.Result {
					entry.Result = "mixed"
				}
			}
		}
		raw, err := json.Marshal(entry)
		if err == nil {
			_, err = s.db.ExecContext(ctx, `INSERT INTO availability_spending(id,rating_key,show_key,started,detail)
 VALUES(?,?,?,?,?)`, entry.ID, key, first.target.title.ShowKey, op.started, string(raw))
		}
		if err != nil {
			s.log.Debug("availability spending not recorded", "error", err)
		}
	}
}

type titleSpendingPage struct {
	Entries []titleSpendingEntry `json:"entries"`
	More    bool                 `json:"more"`
}

func (s *Service) titleSpending(ctx context.Context, key core.RatingKey, before int64, beforeID string) (titleSpendingPage, error) {
	const pageSize = 50
	out := titleSpendingPage{Entries: []titleSpendingEntry{}}
	params := []any{key, key, s.now().Add(-spendingRetention).Unix()}
	cursor := ""
	if before > 0 {
		cursor = " AND (started,id)<(?,?)"
		params = append(params, before, beforeID)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT detail FROM availability_spending
 WHERE (rating_key=? OR show_key=?) AND started>=?`+cursor+` ORDER BY started DESC,id DESC LIMIT ?`, append(params, pageSize+1)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(out.Entries) == pageSize {
			out.More = true
			break
		}
		var raw string
		var entry titleSpendingEntry
		if err := rows.Scan(&raw); err != nil {
			return out, err
		}
		if err := json.Unmarshal([]byte(raw), &entry); err != nil {
			return out, err
		}
		out.Entries = append(out.Entries, entry)
	}
	return out, rows.Err()
}

func cacheSpendingResult(cached, definitive bool) string {
	switch {
	case cached:
		return "cached"
	case definitive:
		return "uncached"
	default:
		return "unknown"
	}
}

func spendingResult(err error) string {
	switch {
	case err == nil:
		return "verified"
	case errors.Is(err, core.ErrBudgetExhausted):
		return "budget"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, core.ErrArticleMissing), errors.Is(err, core.ErrNotCached), errors.Is(err, core.ErrReleaseRejected):
		return "unavailable"
	default:
		return "failed"
	}
}

func searchSpendingResult(releases []core.Release, err error) string {
	switch {
	case err != nil && len(releases) > 0:
		return "partial"
	case err != nil:
		return spendingResult(err)
	case len(releases) == 0:
		return "empty"
	default:
		return "found"
	}
}
