package arrdownload

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("arr_download", 3, `
DROP INDEX arr_download_history;
CREATE INDEX arr_download_history ON arr_download_jobs(connection_id, protocol, removed, created DESC, id);
CREATE INDEX arr_download_category_history ON arr_download_jobs(connection_id, protocol, removed, category, created DESC, id);
CREATE INDEX arr_download_completed_history ON arr_download_jobs(connection_id, protocol, removed, created DESC, id) WHERE failure='';
CREATE INDEX arr_download_completed_category_history ON arr_download_jobs(connection_id, protocol, removed, category, created DESC, id) WHERE failure='';
`)
}

const maxHistoryPage = 2000

var errDownloadHistory = errors.New("Ether could not read the download history")

type HistoryFilter struct {
	Category      string
	IDs           []string
	Offset, Limit int
	CompletedOnly bool
}

func historyPage(offset, limit string) HistoryFilter {
	start, _ := strconv.Atoi(offset)
	count, _ := strconv.Atoi(limit)
	return HistoryFilter{Offset: start, Limit: count}
}

func (job Job) byteSize() int64 {
	var total int64
	for _, file := range job.Files {
		total += file.Size
	}
	return total
}

func (s *Service) History(ctx context.Context, c Connection, protocol string, filter HistoryFilter) ([]Job, error) {
	query := jobSelect + ` AND protocol=? AND removed=0`
	args := []any{c.ID, protocol}
	if filter.CompletedOnly {
		query += ` AND failure=''`
	}
	if filter.Category != "" {
		query += ` AND category=?`
		args = append(args, filter.Category)
	}
	switch len(filter.IDs) {
	case 0:
	case 1:
		query += ` AND id=?`
		args = append(args, filter.IDs[0])
	default:
		set := `SELECT value FROM json_each(?)`
		if store.DialectOf(s.DB) == store.Postgres {
			set = `SELECT jsonb_array_elements_text(CAST(? AS jsonb))`
		}
		ids, err := json.Marshal(filter.IDs)
		if err != nil {
			return nil, err
		}
		query += ` AND id IN (` + set + `)`
		args = append(args, string(ids))
	}
	limit := filter.Limit
	if limit <= 0 || limit > maxHistoryPage {
		limit = maxHistoryPage
	}
	query += ` ORDER BY created DESC,id LIMIT ? OFFSET ?`
	args = append(args, limit, max(filter.Offset, 0))
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []Job
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}
