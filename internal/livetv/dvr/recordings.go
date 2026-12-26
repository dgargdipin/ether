package dvr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Recording is a file a job produced. Status is JobRecording while the job
// runs, then JobCompleted or JobPartial.
type Recording struct {
	ID         string           `json:"id"`
	UserID     int64            `json:"userId"`
	JobID      string           `json:"jobId"`
	RuleID     string           `json:"ruleId,omitempty"`
	MatchKey   string           `json:"matchKey"`
	Path       string           `json:"path"`
	Status     JobStatus        `json:"status"`
	SizeBytes  int64            `json:"sizeBytes"`
	DurationMS int64            `json:"durationMs"`
	Protect    bool             `json:"protect,omitempty"`
	Programme  Programme        `json:"programme"`
	Capture    *CaptureProgress `json:"capture,omitempty"`
	// Gaps counts interruptions during capture.
	Gaps int `json:"gaps,omitempty"`
	// MediaPrefix identifies the first bytes committed to this file across
	// mounts where filesystem device and inode numbers may differ.
	MediaPrefix *MediaPrefix `json:"mediaPrefix,omitempty"`
	Created     time.Time    `json:"created"`
	Updated     time.Time    `json:"updated"`
}

type MediaPrefix struct {
	Size int    `json:"size"`
	Hash string `json:"hash"`
}

// CaptureProgress is the source clock and programme coverage at SizeBytes
// for a recording in progress.
type CaptureProgress struct {
	End      time.Time     `json:"end"`
	Coverage time.Duration `json:"coverage"`
	Target   time.Duration `json:"target"`
}

// SaveRecording inserts or replaces a recording.
func (s *Store) SaveRecording(ctx context.Context, r *Recording) error {
	return saveRecording(ctx, s.db, s.now(), r)
}

func saveRecording(ctx context.Context, db execer, now time.Time, r *Recording) error {
	now = now.UTC()
	if r.ID == "" {
		r.ID = newID()
	}
	if r.Created.IsZero() {
		r.Created = now
	}
	r.Updated = now
	if !r.Programme.Start.IsZero() {
		r.MatchKey = EpisodeKey(r.Programme)
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO livetv_dvr_recordings(id,user_id,job_id,rule_id,match_key,path,status,size_bytes,duration_ms,protect,data,created_ms,updated_ms) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET match_key=excluded.match_key,path=excluded.path,status=excluded.status,size_bytes=excluded.size_bytes,duration_ms=excluded.duration_ms,data=excluded.data,updated_ms=excluded.updated_ms`,
		r.ID, r.UserID, r.JobID, r.RuleID, r.MatchKey, r.Path, string(r.Status), r.SizeBytes, r.DurationMS, boolInt(r.Protect), string(data), r.Created.UnixMilli(), now.UnixMilli())
	return err
}

func (s *Store) Recording(ctx context.Context, id string) (Recording, error) {
	var data string
	var protect int
	err := s.db.QueryRowContext(ctx, `SELECT data,protect FROM livetv_dvr_recordings WHERE id=?`, id).Scan(&data, &protect)
	if errors.Is(err, sql.ErrNoRows) {
		return Recording{}, core.ErrNotFound
	}
	if err != nil {
		return Recording{}, err
	}
	var r Recording
	err = json.Unmarshal([]byte(data), &r)
	r.Protect = protect != 0
	return r, err
}

// Recordings lists a user's recordings (all users for 0), newest first.
func (s *Store) Recordings(ctx context.Context, userID int64) ([]Recording, error) {
	q := `SELECT data FROM livetv_dvr_recordings`
	var args []any
	if userID != 0 {
		q += ` WHERE user_id=?`
		args = append(args, userID)
	}
	q += ` ORDER BY created_ms DESC, id`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Recording{}
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var r Recording
		if err := json.Unmarshal([]byte(data), &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecordingPageMax caps one page of recordings.
const RecordingPageMax = 200

// RecordingPage is one page of recordings, newest first. Next is the
// cursor for the following page, empty on the last one.
type RecordingPage struct {
	Items []Recording `json:"items"`
	Next  string      `json:"next,omitempty"`
}

// RuleRecordings are the recordings one rule made, newest first, read by
// the (rule_id, created_ms) index. Retention applies a rule's keep policy to
// these alone, so a large recordings folder is never read in full for it.
func (s *Store) RuleRecordings(ctx context.Context, ruleID string) ([]Recording, error) {
	if ruleID == "" {
		return []Recording{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM livetv_dvr_recordings WHERE rule_id=? ORDER BY created_ms DESC, id`, ruleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Recording{}
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var r Recording
		if err := json.Unmarshal([]byte(data), &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecordingsPage lists a page of a user's recordings (all users for 0),
// newest first, after cursor (from a previous page's Next). It reads only
// the rows of that page, using the (created_ms, id) index.
func (s *Store) RecordingsPage(ctx context.Context, userID int64, limit int, cursor string) (RecordingPage, error) {
	if limit <= 0 || limit > RecordingPageMax {
		limit = RecordingPageMax
	}
	q := `SELECT data, created_ms, id, protect FROM livetv_dvr_recordings WHERE 1=1`
	var args []any
	if userID != 0 {
		q += ` AND user_id=?`
		args = append(args, userID)
	}
	if cursor != "" {
		ms, id, ok := parseRecordingCursor(cursor)
		if !ok {
			return RecordingPage{}, fmt.Errorf("dvr: bad cursor")
		}
		q += ` AND (created_ms,id)<(?,?)`
		args = append(args, ms, id)
	}
	q += ` ORDER BY created_ms DESC, id DESC LIMIT ?`
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return RecordingPage{}, err
	}
	defer rows.Close()
	page := RecordingPage{Items: []Recording{}}
	var lastMS int64
	var lastID string
	for rows.Next() {
		var data, id string
		var ms int64
		var protect int
		if err := rows.Scan(&data, &ms, &id, &protect); err != nil {
			return RecordingPage{}, err
		}
		if len(page.Items) == limit {
			page.Next = fmt.Sprintf("%d:%s", lastMS, lastID)
			break
		}
		var r Recording
		if err := json.Unmarshal([]byte(data), &r); err != nil {
			return RecordingPage{}, err
		}
		r.Protect = protect != 0
		page.Items = append(page.Items, r)
		lastMS, lastID = ms, id
	}
	return page, rows.Err()
}

func parseRecordingCursor(c string) (int64, string, bool) {
	ms, id, ok := strings.Cut(c, ":")
	if !ok || id == "" {
		return 0, "", false
	}
	n, err := strconv.ParseInt(ms, 10, 64)
	return n, id, err == nil
}

// RecordingTotals is the count and size of stored recordings.
type RecordingTotals struct {
	Count int64 `json:"count"`
	Bytes int64 `json:"bytes"`
}

// Totals reads the SQL-maintained aggregate (all users for 0).
func (s *Store) Totals(ctx context.Context, userID int64) (RecordingTotals, error) {
	var t RecordingTotals
	err := s.db.QueryRowContext(ctx, `SELECT count,bytes FROM livetv_dvr_totals WHERE user_id=?`, userID).Scan(&t.Count, &t.Bytes)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return t, err
}

// DeleteRecording removes the row. The caller deletes the file.
func (s *Store) DeleteRecording(ctx context.Context, id string) error {
	return deleteRecording(ctx, s.db, id)
}

func deleteRecording(ctx context.Context, db execer, id string) error {
	res, err := db.ExecContext(ctx, `DELETE FROM livetv_dvr_recordings WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return core.ErrNotFound
	}
	return nil
}

// AcquireLease claims a job for one node until the lease runs out, or
// extends a lease the holder already has. Nodes sharing a database never
// record the same job twice.
func (s *Store) AcquireLease(ctx context.Context, jobID, holder string, until time.Time) (bool, error) {
	duration := until.Sub(s.now())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := s.lockJobLease(ctx, tx, jobID); err != nil {
		return false, err
	}
	now, err := store.ClockMillis(ctx, store.DialectOf(s.db), tx)
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO livetv_dvr_leases(job_id,holder,until_ms) VALUES(?,?,?)
ON CONFLICT(job_id) DO UPDATE SET holder=excluded.holder,until_ms=excluded.until_ms,generation='' WHERE (livetv_dvr_leases.holder=excluded.holder AND livetv_dvr_leases.generation='') OR livetv_dvr_leases.until_ms<=?`, jobID, holder, now+duration.Milliseconds(), now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, tx.Commit()
}

func (s *Store) ReleaseLease(ctx context.Context, jobID, holder string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM livetv_dvr_leases WHERE job_id=? AND holder=? AND generation=''`, jobID, holder)
	return err
}

func (s *Store) ProtectRecording(ctx context.Context, id string, protect bool) (Recording, error) {
	if _, err := s.db.ExecContext(ctx, `UPDATE livetv_dvr_recordings SET protect=? WHERE id=?`, boolInt(protect), id); err != nil {
		return Recording{}, err
	}
	return s.Recording(ctx, id)
}

// HasProgrammeRecording checks successful copies of content identified by the guide.
func (s *Store) HasProgrammeRecording(ctx context.Context, userID int64, p Programme) (bool, error) {
	key := EpisodeKey(p)
	if isAiringKey(key) {
		return false, nil
	}
	return s.HasRecording(ctx, userID, key)
}

func (s *Store) HasRecording(ctx context.Context, userID int64, key string) (bool, error) {
	ready, err := store.Applied(ctx, s.db, recordingIdentityBackfill, 1)
	if err != nil {
		return false, err
	}
	if ready {
		return hasRecording(ctx, s.db, userID, key)
	}
	find, err := recordingMatcher(ctx, s.db, userID)
	if err != nil {
		return false, err
	}
	return find(key)
}

func hasRecording(ctx context.Context, db store.Querier, userID int64, key string) (bool, error) {
	var found int
	err := db.QueryRowContext(ctx, `SELECT 1 FROM livetv_dvr_recordings WHERE user_id=? AND match_key=? AND status='completed' AND size_bytes>0 LIMIT 1`, userID, key).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return found != 0, err
}

// While the upgrade is filling the index, derive this viewer's recording
// keys from the programme data once per plan. A stale key must not stop
// the planner recording a different programme.
func recordingMatcher(ctx context.Context, db store.Querier, userID int64) (func(string) (bool, error), error) {
	var pending bool
	if err := db.QueryRowContext(ctx, recordingIdentityPending).Scan(&pending); err != nil {
		return nil, err
	}
	if !pending {
		return func(key string) (bool, error) {
			return hasRecording(ctx, db, userID, key)
		}, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT match_key,data FROM livetv_dvr_recordings WHERE user_id=? AND status='completed' AND size_bytes>0`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make(map[string]bool)
	for rows.Next() {
		var key string
		var data []byte
		if err := rows.Scan(&key, &data); err != nil {
			return nil, err
		}
		var rec Recording
		if err := json.Unmarshal(data, &rec); err != nil {
			return nil, err
		}
		if !rec.Programme.Start.IsZero() {
			key = EpisodeKey(rec.Programme)
		}
		keys[key] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return func(key string) (bool, error) { return keys[key], nil }, nil
}

func (s *Store) RecordingForJob(ctx context.Context, id string) (Recording, error) {
	var recID string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM livetv_dvr_recordings WHERE job_id=? ORDER BY created_ms DESC LIMIT 1`, id).Scan(&recID)
	if errors.Is(err, sql.ErrNoRows) {
		return Recording{}, core.ErrNotFound
	}
	if err != nil {
		return Recording{}, err
	}
	return s.Recording(ctx, recID)
}

// RetentionBatch reads at most one batch of eligible recordings. A cursor
// is only needed for watched retention, which tests watch state externally.
func (s *Store) RetentionBatch(ctx context.Context, rule Rule, policy RetentionPolicy, cursor Recording) ([]Recording, error) {
	q := `SELECT data FROM livetv_dvr_recordings WHERE rule_id=? AND protect=0 AND status IN ('completed','partial')`
	args := []any{rule.ID}
	if policy.Keep.Mode == KeepDays {
		q += ` AND created_ms<?`
		args = append(args, policy.DayCutoff().UnixMilli())
	}
	if cursor.ID != "" {
		q += ` AND (created_ms,id)>(?,?)`
		args = append(args, cursor.Created.UnixMilli(), cursor.ID)
	}
	if policy.Keep.Mode == KeepLatest {
		return s.retentionRows(ctx, q+` ORDER BY `+retentionNewestSQL+` LIMIT ? OFFSET ?`, append(args, RetentionBatchSize, policy.Keep.N)...)
	}
	return s.retentionRows(ctx, q+` ORDER BY `+retentionOldestSQL+` LIMIT ?`, append(args, RetentionBatchSize)...)
}

// EvictionBatch reads the next page in global oldest-first order. Watch state
// is supplied separately, so callers walk the keyset once per watch tier.
func (s *Store) EvictionBatch(ctx context.Context, cursor Recording) ([]Recording, error) {
	mode := keepModeSQL(s.db, "rule.data")
	q := `SELECT r.data FROM livetv_dvr_recordings r LEFT JOIN (SELECT id AS rule_id, data FROM livetv_dvr_rules) rule ON rule.rule_id=r.rule_id
WHERE r.protect=0 AND r.status IN ('completed','partial') AND COALESCE(` + mode + `,'')<>?`
	args := []any{KeepAll}
	if cursor.ID != "" {
		q += ` AND (r.created_ms,r.id)>(?,?)`
		args = append(args, cursor.Created.UnixMilli(), cursor.ID)
	}
	return s.retentionRows(ctx, q+` ORDER BY `+retentionOldestSQL+` LIMIT ?`, append(args, RetentionBatchSize)...)
}

func (s *Store) retentionRows(ctx context.Context, query string, args ...any) ([]Recording, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Recording
	for rows.Next() {
		var data string
		var rec Recording
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &rec); err != nil {
			return nil, err
		}
		rec.Protect = false
		out = append(out, rec)
	}
	return out, rows.Err()
}

// TimedRules returns just the policies that need periodic evaluation.
func (s *Store) TimedRules(ctx context.Context) ([]Rule, error) {
	mode := keepModeSQL(s.db, "data")
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM livetv_dvr_rules WHERE `+mode+` IN (?,?)`, KeepDays, KeepUntilWatched)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rules []Rule
	for rows.Next() {
		var raw string
		var rule Rule
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &rule); err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	return rules, rows.Err()
}

func keepModeSQL(db *sql.DB, column string) string {
	if store.DialectOf(db) == store.Postgres {
		return "(" + column + "::jsonb->'keep'->>'mode')"
	}
	return store.JSONText(store.SQLite, column, "keep.mode")
}
