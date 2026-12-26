package problems

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("problems", 1, `
CREATE TABLE problems (
	id TEXT PRIMARY KEY,
	type TEXT NOT NULL,
	subject_kind TEXT NOT NULL DEFAULT '',
	subject_id TEXT NOT NULL DEFAULT '',
	subject_name TEXT NOT NULL DEFAULT '',
	severity TEXT NOT NULL,
	status TEXT NOT NULL,
	headline TEXT NOT NULL DEFAULT '',
	occurrences INTEGER NOT NULL DEFAULT 0,
	first_seen INTEGER NOT NULL,
	last_seen INTEGER NOT NULL,
	resolved_at INTEGER NOT NULL DEFAULT 0,
	resolved_by TEXT NOT NULL DEFAULT '',
	affected TEXT NOT NULL DEFAULT '{}',
	facts TEXT NOT NULL DEFAULT '{}',
	log_lines INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX problems_status_seen ON problems(status, last_seen);
CREATE INDEX problems_subject ON problems(type, subject_id, status);
CREATE TABLE problem_timeline (
	problem_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	at INTEGER NOT NULL,
	kind TEXT NOT NULL,
	text TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT '',
	logs TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (problem_id, seq)
);
CREATE TABLE problem_mutes (
	type TEXT NOT NULL,
	subject_id TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (type, subject_id)
);
`)
	store.Register("problems", 2, `
CREATE TABLE problem_playback_attempts (id TEXT PRIMARY KEY, at INTEGER NOT NULL);
CREATE INDEX problem_playback_attempts_at ON problem_playback_attempts(at);`)
	// ref numbers problems for the console ("P-12"); came_back counts how
	// often a resolved problem recurred; problem_scopes indexes the titles
	// and releases a problem touched, for related problems.
	store.Register("problems", 3, `
ALTER TABLE problems ADD COLUMN ref INTEGER NOT NULL DEFAULT 0;
ALTER TABLE problems ADD COLUMN came_back INTEGER NOT NULL DEFAULT 0;
UPDATE problems SET ref = r.n FROM (SELECT id, ROW_NUMBER() OVER (ORDER BY first_seen, id) AS n FROM problems) AS r WHERE r.id = problems.id;
CREATE UNIQUE INDEX problems_ref ON problems(ref);
CREATE TABLE problem_scopes (
	scope TEXT NOT NULL,
	problem_id TEXT NOT NULL,
	PRIMARY KEY (scope, problem_id)
);
CREATE INDEX problem_scopes_problem ON problem_scopes(problem_id);
`)
	store.Register("problems", 4, `
WITH duplicates AS (
 SELECT root.id AS root_id, symptom.id AS symptom_id
 FROM problems root JOIN problems symptom ON symptom.subject_id=root.subject_id
 WHERE root.status='open' AND symptom.status='open' AND
 ((root.type='indexer.outage' AND symptom.type='indexer.failing') OR
  (root.type='plugin.health' AND symptom.type='plugin.job'))
), steps AS (
 SELECT d.root_id, t.at, t.kind, t.text, t.detail, t.logs,
 ROW_NUMBER() OVER (PARTITION BY d.root_id ORDER BY t.at DESC, t.problem_id, t.seq DESC) AS rn
 FROM duplicates d JOIN problem_timeline t ON t.problem_id=d.symptom_id
)
INSERT INTO problem_timeline(problem_id,seq,at,kind,text,detail,logs)
SELECT root_id, (SELECT COALESCE(MAX(seq),0) FROM problem_timeline WHERE problem_id=root_id)+21-rn,
 at,kind,text,detail,logs FROM steps WHERE rn<=20;
UPDATE problems AS root SET last_seen=COALESCE((SELECT MAX(symptom.last_seen) FROM problems symptom
 WHERE symptom.subject_id=root.subject_id AND symptom.status='open' AND symptom.last_seen>root.last_seen
 AND ((root.type='indexer.outage' AND symptom.type='indexer.failing') OR
      (root.type='plugin.health' AND symptom.type='plugin.job'))), root.last_seen)
WHERE root.status='open' AND root.type IN ('indexer.outage','plugin.health');
UPDATE problems SET status='resolved', resolved_by='consolidated', resolved_at=last_seen
WHERE status='open' AND type IN (
 'playback.never_started', 'playback.failed', 'playback.releases_rejected', 'playback.failover',
 'playback.admission_denied', 'provider.saturated', 'provider.throttled', 'indexer.failing',
 'indexer.rate_limited', 'plugin.job', 'library.metadata', 'livetv.source_degraded', 'cache.full', 'server.error'
);
UPDATE problems SET status='resolved', resolved_by='consolidated', resolved_at=last_seen
WHERE status='open' AND type='provider.debrid_failed' AND subject_kind='provider' AND subject_id='A provider';
UPDATE problems SET status='resolved', resolved_by='consolidated', resolved_at=last_seen
WHERE status='open' AND type='server.crashed' AND facts NOT LIKE '%watchdog%'
AND EXISTS (SELECT 1 FROM problem_timeline WHERE problem_id=problems.id AND detail LIKE '%the previous run ended without a clean stop%')
AND NOT EXISTS (SELECT 1 FROM problem_timeline WHERE problem_id=problems.id AND kind='occurrence' AND detail NOT LIKE '%the previous run ended without a clean stop%');
CREATE INDEX problems_open_cause ON problems(type, status, last_seen);
CREATE INDEX problems_subject_recent ON problems(type, subject_id, status, last_seen);
CREATE INDEX problems_listing ON problems(status, last_seen, id);
CREATE INDEX problems_resolved_listing ON problems(last_seen, id) WHERE status IN ('resolved','muted');
CREATE TABLE problem_counts (id INTEGER PRIMARY KEY, open_count BIGINT NOT NULL, resolved_count BIGINT NOT NULL);
INSERT INTO problem_counts(id,open_count,resolved_count)
SELECT 1, COUNT(CASE WHEN status='open' THEN 1 END), COUNT(CASE WHEN status<>'open' THEN 1 END) FROM problems;
`)
	// Move legacy one-off pauses to history while retaining their reference
	// and timeline: after the server listens, a range of problems at a time.
	store.Register("problems", 6, store.BackfillPending(legacyPausesBackfill))
	store.RegisterBackfill(legacyPausesBackfill, "problems", 6, resolveLegacyPauses, resolveLegacyPauses)
	store.Register("problems", 7, `
CREATE INDEX problems_type_listing ON problems(status, type, last_seen, id);
CREATE INDEX problems_severity_listing ON problems(status, severity, last_seen, id);
CREATE INDEX problems_area_listing ON problems(status, `+areaExpression+`, last_seen, id);
CREATE INDEX problems_resolved_area_listing ON problems(`+areaExpression+`, last_seen, id) WHERE status IN ('resolved','muted');
`)
}

// ErrNotFound is returned for an unknown problem id.
var ErrNotFound = errors.New("problem not found")

// record is one stored problem.
type record struct {
	ID                string
	Ref               int64
	CameBack          int
	Type              string
	Subject           Subject
	Severity          string
	Status            string
	storedStatus      string
	storedLast        int64
	storedOccurrences int
	Headline          string
	Occurrences       int
	FirstSeen         time.Time
	LastSeen          time.Time
	ResolvedAt        time.Time
	ResolvedBy        string
	Affected          stored
	Facts             map[string]string
	LogLines          int
}

// stored is the affected column.
type stored struct {
	Viewers []Ref      `json:"viewers,omitempty"`
	Devices []Ref      `json:"devices,omitempty"`
	Titles  []TitleRef `json:"titles,omitempty"`
	// Releases are the release ids the problem touched (capped).
	Releases []string `json:"releases,omitempty"`
	Plays    int      `json:"plays,omitempty"`
}

func (r *record) summary() Summary {
	out := Summary{
		ID: r.ID, Ref: refLabel(r.Ref), CameBack: r.CameBack, Type: r.Type, Severity: r.Severity, Status: r.Status,
		Subject: r.Subject, Occurrences: r.Occurrences, FirstSeen: r.FirstSeen.UTC(), LastSeen: r.LastSeen.UTC(),
		Affected: Affected{Viewers: len(r.Affected.Viewers), Devices: len(r.Affected.Devices), Plays: r.Affected.Plays},
	}
	if report := r.Facts["clientReport"]; r.Type == TypeRecorded && report != "" {
		out.Client = &diagnostics.ClientCaptureInfo{
			ReportID: report, Viewer: r.Facts["clientViewer"], Device: r.Facts["clientDevice"],
			AppVersion: r.Facts["clientVersion"],
		}
	}

	h := problemHeadline(r)
	out.Headline = clip(h.english, 300)
	out.HeadlineKey, out.HeadlineParams = h.key, h.params
	if !r.ResolvedAt.IsZero() && r.Status != StatusOpen {
		at := r.ResolvedAt.UTC()
		out.ResolvedAt = &at
	}
	return out
}

// resolveLibrarySyncSubject repairs older library sync labels for display.
// Call it after closing query rows because the resolver can read the library store.
func (s *Service) resolveLibrarySyncSubject(ctx context.Context, r *record) {
	if r.Type != TypeLibrarySync || r.Subject.Kind != "library" || !strings.HasPrefix(strings.TrimSpace(r.Subject.Name), "$t:") {
		return
	}
	name := ""
	if resolve := s.opts.ResolveLibrarySyncName; resolve != nil {
		name = resolve(ctx, r.Subject.ID, r.Subject.Name)
	}
	r.Subject.Name = cmp.Or(name, "A library")
}

func (s *Service) resolveLibrarySyncSubjects(ctx context.Context, records []*record) {
	resolve := s.opts.ResolveLibrarySyncNames
	if resolve == nil {
		for _, r := range records {
			s.resolveLibrarySyncSubject(ctx, r)
		}
		return
	}
	var subjects []Subject
	for _, r := range records {
		if r.Type == TypeLibrarySync && r.Subject.Kind == "library" && strings.HasPrefix(strings.TrimSpace(r.Subject.Name), "$t:") {
			subjects = append(subjects, r.Subject)
		}
	}
	if len(subjects) == 0 {
		return
	}
	names := resolve(ctx, subjects)
	for _, r := range records {
		if r.Type == TypeLibrarySync && r.Subject.Kind == "library" && strings.HasPrefix(strings.TrimSpace(r.Subject.Name), "$t:") {
			r.Subject.Name = cmp.Or(names[r.Subject.ID][r.Subject.Name], "A library")
		}
	}
}

const recordColumns = `id,ref,came_back,type,subject_kind,subject_id,subject_name,severity,status,headline,occurrences,first_seen,last_seen,resolved_at,resolved_by,affected,facts,log_lines`

type scanner interface{ Scan(...any) error }

func scanRecord(row scanner) (*record, error) {
	var r record
	var first, last, resolved int64
	var affected, facts string
	if err := row.Scan(&r.ID, &r.Ref, &r.CameBack, &r.Type, &r.Subject.Kind, &r.Subject.ID, &r.Subject.Name, &r.Severity, &r.Status, &r.Headline,
		&r.Occurrences, &first, &last, &resolved, &r.ResolvedBy, &affected, &facts, &r.LogLines); err != nil {
		return nil, err
	}
	if r.Subject.Kind == "provider" {
		r.Subject.Name = providerDisplayName(r.Subject.ID, "", r.Subject.Name)
	}
	r.FirstSeen, r.LastSeen = time.UnixMilli(first).UTC(), time.UnixMilli(last).UTC()
	r.storedStatus = r.Status
	r.storedLast = last
	r.storedOccurrences = r.Occurrences
	if resolved > 0 {
		r.ResolvedAt = time.UnixMilli(resolved).UTC()
	}
	_ = json.Unmarshal([]byte(affected), &r.Affected)
	_ = json.Unmarshal([]byte(facts), &r.Facts)
	if r.Facts == nil {
		r.Facts = map[string]string{}
	}
	return &r, nil
}

func (s *Service) get(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (*record, error) {
	r, err := scanRecord(q.QueryRowContext(ctx, `SELECT `+recordColumns+` FROM problems WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// latest returns the newest problem for type and subject that is open, or
// was resolved, however long ago: a problem that comes back reopens and
// counts the return. Muted problems are never recorded into.
// OpenWith reports whether a problem of typ for subjectID is open and already
// records every one of facts. A condition checked at each start (an optional
// feature that is still unavailable for the same reason) is then unchanged,
// and reporting it again would only rewrite the open problem.
func (s *Service) OpenWith(ctx context.Context, typ, subjectID string, facts map[string]string) (bool, error) {
	if s == nil || s.db == nil {
		return false, nil
	}
	r, err := scanRecord(s.db.QueryRowContext(ctx, `SELECT `+recordColumns+` FROM problems WHERE type=? AND subject_id=? AND status=? ORDER BY last_seen DESC LIMIT 1`, typ, subjectID, StatusOpen))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for k, v := range facts {
		if r.Facts[k] != v {
			return false, nil
		}
	}
	return true, nil
}

func (s *Service) latest(ctx context.Context, tx *sql.Tx, typ, subjectID string) (*record, error) {
	r, err := scanRecord(tx.QueryRowContext(ctx, `SELECT `+recordColumns+` FROM problems WHERE type=? AND subject_id=? AND status=? ORDER BY last_seen DESC LIMIT 1`, typ, subjectID, StatusOpen))
	if err == nil {
		return r, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	r, err = scanRecord(tx.QueryRowContext(ctx, `SELECT `+recordColumns+` FROM problems WHERE type=? AND subject_id=? AND status=? AND resolved_by<>'consolidated' ORDER BY last_seen DESC LIMIT 1`,
		typ, subjectID, StatusResolved))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// insert stores a new problem under the next short reference. Two cluster
// nodes may race for the same number; the unique index refuses the second
// and Report retries it.
func (s *Service) insert(ctx context.Context, tx *sql.Tx, r *record) error {
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(ref),0)+1 FROM problems`).Scan(&r.Ref); err != nil {
		return err
	}
	affected, _ := json.Marshal(r.Affected)
	facts, _ := json.Marshal(r.Facts)
	_, err := tx.ExecContext(ctx, `INSERT INTO problems(`+recordColumns+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.Ref, r.CameBack, r.Type, r.Subject.Kind, r.Subject.ID, r.Subject.Name, r.Severity, r.Status, r.Headline, r.Occurrences,
		r.FirstSeen.UnixMilli(), r.LastSeen.UnixMilli(), unixMilli(r.ResolvedAt), r.ResolvedBy, string(affected), string(facts), r.LogLines)
	if err != nil {
		return err
	}
	return changeProblemCounts(ctx, tx, "", r.Status)
}

func (s *Service) update(ctx context.Context, tx *sql.Tx, r *record) error {
	affected, _ := json.Marshal(r.Affected)
	facts, _ := json.Marshal(r.Facts)
	result, err := tx.ExecContext(ctx, `UPDATE problems SET type=?,came_back=?,subject_name=?,severity=?,status=?,headline=?,occurrences=?,first_seen=?,last_seen=?,resolved_at=?,resolved_by=?,affected=?,facts=?,log_lines=? WHERE id=? AND status=? AND last_seen=? AND occurrences=?`,
		r.Type, r.CameBack, r.Subject.Name, r.Severity, r.Status, r.Headline, r.Occurrences, r.FirstSeen.UnixMilli(), r.LastSeen.UnixMilli(), unixMilli(r.ResolvedAt), r.ResolvedBy,
		string(affected), string(facts), r.LogLines, r.ID, r.storedStatus, r.storedLast, r.storedOccurrences)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, ErrNotFound)
	}
	return changeProblemCounts(ctx, tx, r.storedStatus, r.Status)
}

func changeProblemCounts(ctx context.Context, tx *sql.Tx, before, after string) error {
	if before == after || (before != "" && after != "" && before != StatusOpen && after != StatusOpen) {
		return nil
	}
	var open, resolved int
	if before == StatusOpen {
		open--
	} else if before != "" {
		resolved--
	}
	if after == StatusOpen {
		open++
	} else if after != "" {
		resolved++
	}
	_, err := tx.ExecContext(ctx, `UPDATE problem_counts SET open_count=open_count+?,resolved_count=resolved_count+? WHERE id=1`, open, resolved)
	return err
}

func unixMilli(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

type execQuerier interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// addStep appends a timeline row and returns its sequence number. The
// oldest rows beyond the timeline budget are dropped, always keeping the first.
func (s *Service) addStep(ctx context.Context, q execQuerier, problemID string, e TimelineEntry) (int64, error) {
	return s.addSteps(ctx, q, problemID, []TimelineEntry{e})
}

func (s *Service) addSteps(ctx context.Context, q execQuerier, problemID string, entries []TimelineEntry) (int64, error) {
	if len(entries) == 0 {
		return 0, nil
	}
	limit := MaxTimeline
	if strings.HasPrefix(problemID, recordedProblemPrefix) {
		limit += maxRecordedEarlierSteps
	}
	var seq int64
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0)+1 FROM problem_timeline WHERE problem_id=?`, problemID).Scan(&seq); err != nil {
		return 0, err
	}
	values := make([]string, 0, len(entries))
	args := make([]any, 0, 7*len(entries))
	for _, e := range entries {
		detail := ""
		if len(e.Detail) > 0 {
			raw, _ := json.Marshal(e.Detail)
			detail = string(raw)
		}
		logs := ""
		if len(e.Logs) > 0 {
			raw, _ := json.Marshal(e.Logs)
			logs = string(raw)
		}
		values = append(values, "(?,?,?,?,?,?,?)")
		args = append(args, problemID, seq, e.At.UnixMilli(), e.Kind, clip(e.Text, 500), detail, logs)
		seq++
	}
	if _, err := q.ExecContext(ctx, `INSERT INTO problem_timeline(problem_id,seq,at,kind,text,detail,logs) VALUES`+strings.Join(values, ","), args...); err != nil {
		return 0, err
	}
	seq--
	if seq > int64(limit) {
		if _, err := q.ExecContext(ctx, `DELETE FROM problem_timeline WHERE problem_id=? AND seq>1 AND seq<=?`, problemID, seq-int64(limit)+1); err != nil {
			return 0, err
		}
	}
	return seq, nil
}

func (s *Service) timeline(ctx context.Context, problemID string) ([]TimelineEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at,kind,text,detail,logs FROM problem_timeline WHERE problem_id=? ORDER BY seq`, problemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TimelineEntry{}
	for rows.Next() {
		var at int64
		var e TimelineEntry
		var detail, logs string
		if err := rows.Scan(&at, &e.Kind, &e.Text, &detail, &logs); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(at).UTC()
		if detail != "" {
			_ = json.Unmarshal([]byte(detail), &e.Detail)
		}
		if logs != "" {
			_ = json.Unmarshal([]byte(logs), &e.Logs)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// maxRelated caps the related problems shown in the drawer.
const maxRelated = 10

// related lists other problems that share a title or release scope with
// id, newest first. Both lookups use the scope index.
func (s *Service) related(ctx context.Context, id string) ([]Summary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT b.problem_id FROM problem_scopes a JOIN problem_scopes b ON b.scope=a.scope AND b.problem_id<>a.problem_id WHERE a.problem_id=? LIMIT 200`, id)
	if err != nil {
		return nil, err
	}
	var ids []any
	for rows.Next() {
		var other string
		if err := rows.Scan(&other); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, other)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []Summary{}
	if len(ids) == 0 {
		return out, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	found, err := s.db.QueryContext(ctx, `SELECT `+recordColumns+` FROM problems WHERE id IN (`+marks+`) ORDER BY last_seen DESC, id DESC LIMIT ?`, append(ids, maxRelated)...)
	if err != nil {
		return nil, err
	}
	defer found.Close()
	var records []*record
	for found.Next() {
		r, err := scanRecord(found)
		if err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	if err := errors.Join(found.Close(), found.Err()); err != nil {
		return nil, err
	}
	s.resolveLibrarySyncSubjects(ctx, records)
	for _, r := range records {
		out = append(out, r.summary())
	}
	return out, nil
}

// The first part of the problem type determines its console area. Keep the
// expression shared by filtering and facets so they classify every row alike.
var areaExpression = func() string {
	groups := []struct {
		area     string
		prefixes []string
	}{
		{"recorded", []string{"recorded"}},
		{"playback", []string{"playback", "experience", "play"}},
		{"indexers", []string{"indexer"}},
		{"providers", []string{"provider", "usenet", "debrid"}},
		{"livetv", []string{"livetv"}},
		{"libraries", []string{"library", "metadata"}},
		{"plugins", []string{"plugin"}},
	}
	const normalized = "LOWER(REPLACE(REPLACE(REPLACE(type, '_', '.'), ':', '.'), '-', '.'))"
	var sql strings.Builder
	sql.WriteString("(CASE")
	for _, group := range groups {
		var conditions []string
		for _, prefix := range group.prefixes {
			conditions = append(conditions, normalized+"='"+prefix+"'", normalized+" LIKE '"+prefix+".%'")
		}
		sql.WriteString(" WHEN " + strings.Join(conditions, " OR ") + " THEN '" + group.area + "'")
	}
	sql.WriteString(" ELSE 'server' END)")
	return sql.String()
}()

var errProblemStatus = errors.New("unknown problem status")
var errProblemCursor = errors.New("bad cursor")

// Query filters the list.
type Query struct {
	Status   string
	Q        string
	Type     string
	Severity string
	Area     string
	Limit    int
	Cursor   string
	// IDs, when not nil, limits a bulk resolve to these problems. An empty
	// list matches nothing, so a selection that lost its rows never widens
	// to every open problem.
	IDs []string
}

// MaxResolveIDs bounds the problems one selected resolve names.
const MaxResolveIDs = 1000

// List returns one page, newest activity first.
func (s *Service) List(ctx context.Context, q Query) (Page, error) {
	page := Page{Items: []Summary{}, Areas: []string{}}
	limit := q.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	where := []string{}
	args := []any{}
	switch q.Status {
	case "", StatusOpen:
		where = append(where, "status=?")
		args = append(args, StatusOpen)
	case StatusResolved:
		where = append(where, "status IN ('resolved','muted')")
	case StatusMuted:
		where = append(where, "status=?")
		args = append(args, StatusMuted)
	default:
		return page, errProblemStatus
	}
	where, args = problemSearch(q, where, args)
	source := s.sourceProblems()
	matchingSource := filterSourceProblems(source, q, false)
	// Facets describe the search across all pages, so the filter remains
	// usable for switching to another area.
	if q.Cursor == "" {
		var err error
		page.Areas, err = s.listAreas(ctx, where, args)
		if err != nil {
			return page, err
		}
		if len(filterSourceProblems(source, q, true)) != 0 && !slices.Contains(page.Areas, "plugins") {
			page.Areas = append(page.Areas, "plugins")
			slices.Sort(page.Areas)
		}
	}
	where, args = problemFilters(q, where, args)
	if q.Cursor != "" {
		ms, id, ok := strings.Cut(q.Cursor, ":")
		at, err := strconv.ParseInt(ms, 10, 64)
		if !ok || err != nil {
			return page, errProblemCursor
		}
		where = append(where, "(last_seen,id)<(?,?)")
		args = append(args, at, id)
		matchingSource = slices.DeleteFunc(matchingSource, func(r *record) bool {
			return r.LastSeen.UnixMilli() > at || r.LastSeen.UnixMilli() == at && r.ID >= id
		})
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+recordColumns+` FROM problems WHERE `+strings.Join(where, " AND ")+
		` ORDER BY last_seen DESC, id DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	records := make([]*record, 0, limit+1+len(matchingSource))
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return page, err
		}
		records = append(records, r)
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return page, err
	}
	if len(matchingSource) > 0 {
		records = append(records, matchingSource...)
		slices.SortFunc(records, func(a, b *record) int {
			if n := b.LastSeen.Compare(a.LastSeen); n != 0 {
				return n
			}
			return strings.Compare(b.ID, a.ID)
		})
	}
	if len(records) > limit {
		records = records[:limit]
		last := records[len(records)-1]
		page.NextCursor = fmt.Sprintf("%d:%s", last.LastSeen.UnixMilli(), last.ID)
	}
	s.resolveLibrarySyncSubjects(ctx, records)
	for _, r := range records {
		page.Items = append(page.Items, r.summary())
	}
	page.Counts, err = s.counts(ctx)
	for _, r := range source {
		if r.Status == StatusOpen {
			page.Counts.Open++
		} else {
			page.Counts.Resolved++
		}
	}
	return page, err
}

func problemSearch(q Query, where []string, args []any) ([]string, []any) {
	if t := strings.TrimSpace(q.Type); t != "" {
		where = append(where, "type=?")
		args = append(args, t)
	}
	if ref, ok := ParseRef(q.Q); ok {
		where = append(where, "ref=?")
		args = append(args, ref)
	} else if text := strings.ToLower(strings.TrimSpace(q.Q)); text != "" {
		like := "%" + escapeLike(text) + "%"
		where = append(where, `(LOWER(headline) LIKE ? ESCAPE '\' OR LOWER(subject_name) LIKE ? ESCAPE '\' OR LOWER(type) LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like)
	}
	return where, args
}

func problemFilters(q Query, where []string, args []any) ([]string, []any) {
	if severity := strings.TrimSpace(q.Severity); severity != "" {
		where = append(where, "severity=?")
		args = append(args, severity)
	}
	if area := strings.TrimSpace(q.Area); area != "" {
		where = append(where, areaExpression+"=?")
		args = append(args, area)
	}
	return where, args
}

// resolveOpen updates only rows that are still open and uses the returned
// IDs for the timeline writes. The JSON set keeps the number of parameters
// fixed even when the console resolves thousands of problems.
func (s *Service) resolveOpen(ctx context.Context, q Query, at time.Time) ([]*record, error) {
	if q.IDs != nil && len(q.IDs) == 0 {
		return nil, nil
	}
	idRows := "SELECT value FROM json_each(?)"
	if store.DialectOf(s.db) == store.Postgres {
		idRows = "SELECT jsonb_array_elements_text(CAST(? AS jsonb))"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	where, args := problemSearch(q, []string{"status=?"}, []any{StatusOpen})
	where, args = problemFilters(q, where, args)
	if q.IDs != nil {
		selected, err := json.Marshal(q.IDs)
		if err != nil {
			return nil, err
		}
		where = append(where, "id IN ("+idRows+")")
		args = append(args, string(selected))
	}
	rows, err := tx.QueryContext(ctx, `UPDATE problems SET status=?, resolved_at=?, resolved_by=?
		WHERE `+strings.Join(where, " AND ")+`
		RETURNING id,type,severity,headline,subject_kind,subject_id,subject_name,occurrences`,
		append([]any{StatusResolved, at.UnixMilli(), "owner"}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []*record
	var ids []string
	for rows.Next() {
		r := &record{}
		if err := rows.Scan(&r.ID, &r.Type, &r.Severity, &r.Headline, &r.Subject.Kind, &r.Subject.ID, &r.Subject.Name, &r.Occurrences); err != nil {
			return nil, err
		}
		records = append(records, r)
		ids = append(ids, r.ID)
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, tx.Commit()
	}

	idJSON, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	resolvedIDs := "WITH resolved_ids(id) AS (" + idRows + ") "
	if _, err := tx.ExecContext(ctx, resolvedIDs+`
		INSERT INTO problem_timeline(problem_id,seq,at,kind,text)
		SELECT p.id, (SELECT COALESCE(MAX(seq),0)+1 FROM problem_timeline WHERE problem_id=p.id),
			?, ?, CASE WHEN p.type=? THEN 'Report dismissed' ELSE 'Marked fixed' END
		FROM resolved_ids r JOIN problems p ON p.id=r.id`,
		string(idJSON), at.UnixMilli(), KindAction, TypeViewerRelease); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, resolvedIDs+`
		DELETE FROM problem_timeline
		WHERE problem_id IN (SELECT id FROM resolved_ids) AND seq>1
		AND seq <= (SELECT MAX(latest.seq) FROM problem_timeline latest WHERE latest.problem_id=problem_timeline.problem_id)
			- ? + 1 - CASE WHEN substr(problem_id,1,?)=? THEN ? ELSE 0 END`,
		string(idJSON), MaxTimeline, len(recordedProblemPrefix), recordedProblemPrefix, maxRecordedEarlierSteps); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE problem_counts SET open_count=open_count-?,resolved_count=resolved_count+? WHERE id=1`, len(ids), len(ids)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return records, nil
}

func (s *Service) listAreas(ctx context.Context, where []string, args []any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT `+areaExpression+
		` FROM problems WHERE `+strings.Join(where, " AND ")+` ORDER BY 1`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	areas := []string{}
	for rows.Next() {
		var area string
		if err := rows.Scan(&area); err != nil {
			return nil, err
		}
		areas = append(areas, area)
	}
	return areas, rows.Err()
}

func (s *Service) counts(ctx context.Context) (Counts, error) {
	var c Counts
	err := s.db.QueryRowContext(ctx, `SELECT open_count,resolved_count FROM problem_counts WHERE id=1`).Scan(&c.Open, &c.Resolved)
	return c, err
}

// refreshBadge recounts open problems for the top bar (indexed by status).
func (s *Service) refreshBadge(ctx context.Context) {
	if s.db == nil {
		return
	}
	var b Badge
	rows, err := s.db.QueryContext(ctx, `SELECT severity, COUNT(*) FROM problems WHERE status=? GROUP BY severity`, StatusOpen)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var sev string
		var n int
		if rows.Scan(&sev, &n) == nil {
			b.Open += n
			if sev == Critical {
				b.Critical += n
			}
		}
	}
	if rows.Err() == nil {
		s.badge.Store(&b)
		s.badgeAt.Store(s.now().UnixMilli())
	}
}

// prune drops resolved problems past Retention and the oldest resolved ones
// beyond MaxProblems.
func (s *Service) prune(ctx context.Context) error {
	if err := s.pruneClientCaptures(ctx); err != nil {
		return err
	}
	cutoff := s.now().Add(-Retention).UnixMilli()
	if _, err := store.ExecIfAny(ctx, s.db, `SELECT 1 FROM problem_playback_attempts WHERE at<?`, []any{cutoff},
		`DELETE FROM problem_playback_attempts WHERE at<?`, cutoff); err != nil {
		return err
	}
	if err := s.dropResolvedBefore(ctx, cutoff); err != nil {
		return err
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM problems`).Scan(&n); err != nil || n <= MaxProblems {
		return err
	}
	var edge int64
	err := s.db.QueryRowContext(ctx, `SELECT last_seen FROM problems WHERE status<>? ORDER BY last_seen ASC LIMIT 1 OFFSET ?`, StatusOpen, n-MaxProblems).Scan(&edge)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.dropResolvedBefore(ctx, edge)
}

// dropResolvedBefore deletes problems that are not open and were last seen
// before cutoff, with their timelines and scopes. With none, the idle case,
// it takes no writer turn; otherwise it runs as a background turn.
func (s *Service) dropResolvedBefore(ctx context.Context, cutoff int64) error {
	if found, err := store.HasWork(ctx, s.db, `SELECT 1 FROM problems WHERE status<>? AND last_seen<?`, StatusOpen, cutoff); err != nil || !found {
		return err
	}
	ctx = store.MaintenanceWrite(ctx)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range []string{"problem_timeline", "problem_scopes", "problem_viewer_reports"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE problem_id IN (SELECT id FROM problems WHERE status<>? AND last_seen<?)`, StatusOpen, cutoff); err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM problems WHERE status<>? AND last_seen<?`, StatusOpen, cutoff)
	if err != nil {
		return err
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if removed > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE problem_counts SET resolved_count=resolved_count-? WHERE id=1`, removed); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// refLabel is the console's short reference for a problem number.
func refLabel(n int64) string {
	if n <= 0 {
		return ""
	}
	return "P-" + strconv.FormatInt(n, 10)
}

// ParseRef reads a short reference ("P-12", "p12") typed into search.
func ParseRef(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if len(s) < 2 || (s[0] != 'P' && s[0] != 'p') {
		return 0, false
	}
	s = strings.TrimPrefix(s[1:], "-")
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || strings.HasPrefix(s, "+") {
		return 0, false
	}
	return n, true
}

// uniqueViolation reports a duplicate key on insert (two nodes took the
// same reference at once).
func uniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique") || strings.Contains(msg, "duplicate key")
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "prb_" + hex.EncodeToString(b[:])
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

const legacyPausesBackfill = "problems_legacy_pauses_backfill"

// resolveLegacyPauses resolves the legacy one-off pauses of the next range
// of problems and moves them from the open count to the resolved one, as a
// resolution does.
func resolveLegacyPauses(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	r, err := store.NextKeyRange(ctx, tx, "problems", "", "id", cursor, 2000)
	if err != nil {
		return "", false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE problems SET status='resolved', resolved_by='observed', resolved_at=last_seen
WHERE status='open' AND type IN ('provider.throttled', 'indexer.rate_limited')
AND occurrences=1 AND affected NOT LIKE '%"plays"%' AND `+r.Where, r.Args...)
	if err != nil {
		return "", false, err
	}
	resolved, err := result.RowsAffected()
	if err != nil {
		return "", false, err
	}
	if resolved != 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE problem_counts SET open_count=open_count-?,resolved_count=resolved_count+? WHERE id=1`, resolved, resolved); err != nil {
			return "", false, err
		}
	}
	return r.Next, r.Last, nil
}
