package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	ddl := `
ALTER TABLE state_history ADD COLUMN view_type INTEGER NOT NULL DEFAULT 1;
ALTER TABLE state_history ADD COLUMN device_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE state_history ADD COLUMN snapshot TEXT NOT NULL DEFAULT '';
CREATE INDEX state_history_seconds ON state_history(user_id,view_type,(viewed_at/1000000000),id);
CREATE INDEX state_history_global_seconds ON state_history(view_type,(viewed_at/1000000000),id);
CREATE INDEX state_history_kind ON state_history(user_id, view_type, viewed_at, id);
CREATE INDEX state_history_item ON state_history(rating_key, user_id, view_type, viewed_at, id);
CREATE INDEX state_history_section ON state_history((rating_key/1000000000000000),user_id,view_type,(viewed_at/1000000000),id);
CREATE INDEX state_history_device ON state_history(device_id, user_id, view_type, viewed_at, id);
`
	store.Register("state", 8, ddl)
	// Some prerelease databases recorded these columns in a separate component.
	// Inspect the table shape so moving to the ordered state migration is safe.
	store.RegisterApply("state", 8, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT * FROM state_history WHERE 1=0")
		if err != nil {
			return err
		}
		columns, err := rows.Columns()
		rows.Close()
		if err != nil {
			return err
		}
		have := map[string]bool{}
		for _, c := range columns {
			have[c] = true
		}
		for _, column := range []struct{ name, definition string }{{"view_type", "INTEGER NOT NULL DEFAULT 1"}, {"device_id", "INTEGER NOT NULL DEFAULT 0"}, {"snapshot", "TEXT NOT NULL DEFAULT ''"}} {
			if !have[column.name] {
				if _, err := tx.ExecContext(ctx, "ALTER TABLE state_history ADD COLUMN "+column.name+" "+column.definition); err != nil {
					return err
				}
			}
		}
		indexes := ddl[strings.Index(ddl, "CREATE INDEX"):]
		_, err = tx.ExecContext(ctx, strings.ReplaceAll(indexes, "CREATE INDEX ", "CREATE INDEX IF NOT EXISTS "))
		return err
	})
	store.Register("state", 19, `
CREATE INDEX state_history_user_asc ON state_history(user_id,(viewed_at/1000000000),id);
CREATE INDEX state_history_all_asc ON state_history((viewed_at/1000000000),id);
CREATE INDEX state_history_user_desc ON state_history(user_id,(viewed_at/1000000000) DESC,id);
CREATE INDEX state_history_all_desc ON state_history((viewed_at/1000000000) DESC,id);
CREATE INDEX state_history_user_type_desc ON state_history(user_id,view_type,(viewed_at/1000000000) DESC,id);
CREATE INDEX state_history_all_type_desc ON state_history(view_type,(viewed_at/1000000000) DESC,id);
`)
}

type historyScrobbleKey struct{}

func historyViewType(ctx context.Context) int {
	if yes, _ := ctx.Value(historyScrobbleKey{}).(bool); yes {
		return 1
	}
	return 0
}

func scanHistory(row interface{ Scan(...any) error }, extra ...any) (core.HistoryEntry, error) {
	var h core.HistoryEntry
	var at int64
	var snapshot string
	err := row.Scan(append([]any{&h.ID, &h.UserID, &h.Key, &at, &h.Completed, &h.ViewType, &h.DeviceID, &snapshot}, extra...)...)
	h.ViewedAt = time.Unix(0, at).UTC()
	if snapshot != "" {
		var title core.Title
		if json.Unmarshal([]byte(snapshot), &title) == nil {
			h.Snapshot = &title
		}
	}
	return h, err
}

const historyColumns = `id,user_id,rating_key,viewed_at,completed,view_type,device_id,snapshot`

// LatestActivity returns the newest viewing event or resumable position
// in the inclusive window. Applying the bounds before LIMIT lets an older
// qualifying event win even if the viewer has newer activity.
func (s *State) LatestActivity(ctx context.Context, userID int64, since, at time.Time) (time.Time, error) {
	var latest int64
	err := s.db.QueryRowContext(ctx, `SELECT viewed_at FROM state_history
		WHERE user_id=? AND viewed_at>=? AND viewed_at<=?
		ORDER BY viewed_at DESC LIMIT 1`, userID, since.UnixNano(), at.UnixNano()).Scan(&latest)
	if err != nil && err != sql.ErrNoRows {
		return time.Time{}, err
	}
	progress, err := s.inProgress(ctx, userID, 1, since, at)
	if err != nil {
		return time.Time{}, err
	}
	var last time.Time
	if latest != 0 {
		last = time.Unix(0, latest)
	}
	if len(progress) > 0 && progress[0].LastViewedAt.After(last) {
		last = progress[0].LastViewedAt
	}
	return last, nil
}

func (s *State) QueryHistory(ctx context.Context, q core.HistoryQuery) ([]core.HistoryEntry, error) {
	return s.queryHistory(ctx, q, core.HistoryCursor{})
}

func (s *State) QueryHistoryAfter(ctx context.Context, q core.HistoryQuery, cursor core.HistoryCursor) ([]core.HistoryEntry, error) {
	q.Offset = 0
	return s.queryHistory(ctx, q, cursor)
}

func (s *State) queryHistory(ctx context.Context, q core.HistoryQuery, cursor core.HistoryCursor) ([]core.HistoryEntry, error) {
	where := []string{"1=1"}
	args := []any{}
	add := func(clause string, value any) { where = append(where, clause); args = append(args, value) }
	if q.UserID != 0 {
		add("user_id=?", q.UserID)
	}
	if q.Kind != 0 {
		if q.Kind == core.KindEpisode || q.Kind == core.KindLocal {
			physical := "rating_key/1000000000000000=?"
			allocated := "(rating_key>? AND rating_key<?)"
			if q.Kind == core.KindEpisode {
				where = append(where, "("+physical+" OR "+allocated+")")
			} else {
				where = append(where, "("+physical+" AND NOT "+allocated+")")
			}
			args = append(args, int(q.Kind), core.AllocatedEpisodeBase, core.AllocatedEpisodeBase+core.AllocatedKeyMaxSeq)
		} else {
			add("rating_key/1000000000000000=?", int(q.Kind))
		}
	}
	if q.Key != 0 {
		add("rating_key=?", int64(q.Key))
	}
	if q.ViewType >= 0 {
		add("view_type=?", q.ViewType)
	}
	if q.DeviceID != nil {
		add("device_id=?", *q.DeviceID)
	}
	// Integer division compares seconds without overflowing a nanosecond conversion.
	if q.Since != nil {
		add("viewed_at/1000000000>=?", *q.Since)
	}
	if q.Until != nil {
		add("viewed_at/1000000000<=?", *q.Until)
	}
	if q.At != nil {
		add("viewed_at/1000000000=?", *q.At)
	}
	order := "DESC"
	if q.Asc {
		order = "ASC"
	}
	if q.Limit <= 0 {
		q.Limit = 100
	}
	q.Limit = min(q.Limit, 500)
	read := func(extra string, extraArgs []any, limit, offset int) ([]core.HistoryEntry, error) {
		params := append(append([]any{}, args...), extraArgs...)
		params = append(params, limit, offset)
		rows, err := store.WorkDB(ctx, s.db).QueryContext(ctx, "SELECT "+historyColumns+" FROM state_history WHERE "+strings.Join(where, " AND ")+extra+" ORDER BY viewed_at/1000000000 "+order+", id ASC LIMIT ? OFFSET ?", params...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []core.HistoryEntry
		for rows.Next() {
			h, err := scanHistory(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, h)
		}
		return out, rows.Err()
	}

	if cursor.ID == 0 {
		return read("", nil, q.Limit, max(q.Offset, 0))
	}
	// Separate the tie and the following seconds so both reads can seek
	// directly in the ordered index, even with a large timestamp tie.
	ties, err := read(" AND viewed_at/1000000000=? AND id>?", []any{cursor.Second, cursor.ID}, q.Limit, 0)
	if err != nil || len(ties) == q.Limit {
		return ties, err
	}
	op := "<"
	if q.Asc {
		op = ">"
	}
	rest, err := read(" AND viewed_at/1000000000"+op+"?", []any{cursor.Second}, q.Limit-len(ties), 0)
	return append(ties, rest...), err
}

func (s *State) HistoryByID(ctx context.Context, userID, id int64) (core.HistoryEntry, error) {
	return scanHistory(s.db.QueryRowContext(ctx, "SELECT "+historyColumns+" FROM state_history WHERE id=? AND (user_id=? OR ?=0)", id, userID, userID))
}
func (s *State) DeleteHistory(ctx context.Context, userID, id int64) error {
	result, err := s.db.ExecContext(ctx, "DELETE FROM state_history WHERE id=? AND (user_id=? OR ?=0)", id, userID, userID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil {
		if n == 0 {
			return sql.ErrNoRows
		}
		s.gen.Add(1)
	}
	return err
}

// WithHistoryTitle retains the display identity if the catalog item is later removed.
func WithHistoryTitle(ctx context.Context, t *core.Title) context.Context {
	return frontend.WithHistoryTitle(ctx, t)
}
func historySnapshot(ctx context.Context) string {
	title := originFrom(ctx).HistoryTitle
	if title == nil {
		return ""
	}
	raw, _ := json.Marshal(title)
	return string(raw)
}
