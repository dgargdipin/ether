package resolver

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	historyTraceLimit   = 64 << 10
	historyDecodedLimit = 8 << 20
	historyFieldLimit   = 2 << 10
)

func init() {
	store.Register("resolver", 21, "SELECT 1;")
	store.RegisterApply("resolver", 21, compactStoredHistory)
}

// DecodeHistoryTrace reads the same persisted trace for history, support
// captures and ranking replay, including JSON written by older versions.
func DecodeHistoryTrace(raw string, tr *Trace) error {
	data, err := store.UnpackJSONText(raw, historyDecodedLimit)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, tr)
}

func historyField(value string) string {
	if len(value) <= historyFieldLimit {
		return value
	}
	end := historyFieldLimit
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end]
}

func packHistoryTrace(raw []byte, tr Trace) string {
	if packed := store.PackJSONText(raw, historyTraceLimit, historyDecodedLimit); packed != "" {
		return packed
	}
	// Exceptionally large diagnostics still retain the outcome and winning
	// release. Keep the original candidate count for the list and trace UI.
	summary := Trace{
		At: tr.At, TitleKey: tr.TitleKey, TitleName: historyField(tr.TitleName), Profile: historyField(tr.Profile),
		Winner: historyField(tr.Winner), Err: historyField(tr.Err), Omitted: len(tr.Candidates) + tr.Omitted,
		PinStatus: historyField(tr.PinStatus), Pinned: historyField(tr.Pinned), Failover: tr.Failover,
		Played: tr.Played, PlaybackDevice: historyField(tr.PlaybackDevice), PlaybackReason: historyField(tr.PlaybackReason),
		Chooser: historyField(tr.Chooser), ChosenVersion: historyField(tr.ChosenVersion), Unverified: tr.Unverified,
		Limits: tr.Limits, Outcome: tr.Outcome, UserID: tr.UserID, ClientID: historyField(tr.ClientID),
		PluginKind: tr.PluginKind, Speculative: tr.Speculative, TotalDuration: tr.TotalDuration,
		QueriesDropped: len(tr.Queries) + tr.QueriesDropped,
	}
	summary.Outcome.Detail = historyField(summary.Outcome.Detail)
	summary.Outcome.Profile = historyField(summary.Outcome.Profile)
	for _, c := range tr.Candidates {
		if c.ReleaseID != "" && c.ReleaseID == tr.Winner {
			summary.Candidates = []CandidateTrace{{
				ReleaseID: summary.Winner, Name: historyField(c.Name), Indexer: historyField(c.Indexer),
				IndexerID: historyField(c.IndexerID), PackID: historyField(c.PackID), Size: c.Size,
				Height: c.Height, Score: c.Score, Pinned: c.Pinned, Attempted: c.Attempted,
				HealthChecked: c.HealthChecked, Healthy: c.Healthy,
			}}
			summary.Omitted--
			break
		}
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		return ""
	}
	return store.PackJSONText(raw, historyTraceLimit, historyDecodedLimit)
}

func compactStoredHistory(ctx context.Context, tx *sql.Tx) error {
	// Scan only the history table. SQLite can evaluate octet_length from
	// the record header. Batch the qualifying reads, then release the
	// cursor before updating the same pages on the transaction's connection.
	update, err := tx.PrepareContext(ctx, `UPDATE resolver_history SET trace=? WHERE id=?`)
	if err != nil {
		return err
	}
	defer update.Close()

	var after int64 = -1 << 63
	for {
		type traceRow struct {
			id  int64
			raw string
		}
		var batch []traceRow
		rows, err := tx.QueryContext(ctx, `SELECT id, trace FROM resolver_history
			WHERE id>? AND octet_length(trace)>? ORDER BY id LIMIT 16`, after, historyTraceLimit)
		if err != nil {
			return err
		}
		for rows.Next() {
			var row traceRow
			if err := rows.Scan(&row.id, &row.raw); err != nil {
				_ = rows.Close()
				return err
			}
			batch = append(batch, row)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		after = batch[len(batch)-1].id
		for _, row := range batch {
			raw := []byte(row.raw)
			packed := store.PackJSONText(raw, historyTraceLimit, historyDecodedLimit)
			if packed == "" {
				var tr Trace
				if json.Unmarshal(raw, &tr) == nil {
					packed = packHistoryTrace(nil, tr)
				}
			}
			if packed == "" {
				continue
			}
			if _, err := update.ExecContext(ctx, packed, row.id); err != nil {
				return err
			}
		}
	}
}

// HistoryRecord is one persisted resolution outcome.
type HistoryRecord struct {
	Outcome           core.AttemptOutcome `json:"outcome,omitzero"`
	Screen            core.ScreenSize     `json:"screen,omitzero"`
	Played            bool                `json:"played,omitempty"`
	PlaybackDevice    string              `json:"playbackDevice,omitempty"`
	PlaybackReason    string              `json:"playbackReason,omitempty"`
	Kept              bool                `json:"kept"`
	indexerID, packID string
	ID                int64          `json:"id"`
	At                time.Time      `json:"at"`
	TitleKey          core.RatingKey `json:"titleKey,string"`
	TitleName         string         `json:"titleName"`
	Profile           string         `json:"profile,omitempty"`
	// Max-height ceilings behind Profile (configured / client caps /
	// effective). ProfileMaxHeight carries presence: nil on records
	// written before the configured ceiling was tracked (unknown), a
	// pointer to 0 for an explicitly unlimited ("Any") profile.
	ProfileMaxHeight   *int   `json:"profileMaxHeight,omitempty"`
	ClientMaxHeight    int    `json:"clientMaxHeight,omitempty"`
	EffectiveMaxHeight int    `json:"effectiveMaxHeight,omitempty"`
	ReleaseID          string `json:"releaseId,omitempty"`
	ReleaseName        string `json:"releaseName,omitempty"`
	Indexer            string `json:"indexer,omitempty"`
	Size               int64  `json:"size,omitempty"`
	Error              string `json:"error,omitempty"`
	Failover           bool   `json:"failover,omitempty"`
	Pinned             bool   `json:"pinned,omitempty"` // the owner's pin was used
	// Unverified: the release played after every health check timed out.
	Unverified bool `json:"unverified,omitempty"`
	// Chooser is "auto" or "viewer". Empty on decisions recorded before
	// it existed. ChosenVersion is the release name for a viewer pick.
	Chooser       string `json:"chooser,omitempty"`
	ChosenVersion string `json:"chosenVersion,omitempty"`
	Candidates    int    `json:"candidates"`
	// Trace is the full decision (candidates capped at 50); only
	// HistoryEntry fills it.
	Trace *Trace `json:"trace,omitempty"`
}

// HistoryFilter narrows History. Zero values match everything.
type HistoryFilter struct {
	TitleKey core.RatingKey
	Limit    int // default 50, at most 500
	Offset   int
}

// compactTrace bounds a trace for storage: the winner, the pinned release
// and attempted candidates are kept first, followed by local files so a
// remote search cannot hide why a local file was skipped.
func compactTrace(tr Trace) Trace {
	if len(tr.Candidates) <= maxTraceCandidates {
		tr.Candidates = slices.Clone(tr.Candidates)
		return tr
	}
	rank := func(c CandidateTrace) int {
		switch {
		case c.ReleaseID != "" && c.ReleaseID == tr.Winner:
			return 0
		case c.Pinned:
			return 1
		case c.Attempted || c.HealthChecked || c.FetchDuration > 0 || c.HealthDuration > 0:
			return 2
		case c.localFile:
			return 3
		case !c.Rejected:
			return 4
		}
		return 5
	}
	cands := append([]CandidateTrace(nil), tr.Candidates...)
	sort.SliceStable(cands, func(i, j int) bool { return rank(cands[i]) < rank(cands[j]) })
	tr.Omitted += len(cands) - maxTraceCandidates
	tr.Candidates = slices.Clone(cands[:maxTraceCandidates])
	return tr
}

func historyFromTrace(tr Trace) HistoryRecord {
	h := HistoryRecord{Outcome: tr.Outcome, At: tr.At, TitleKey: tr.TitleKey, TitleName: tr.TitleName, Profile: tr.Profile,
		ReleaseID: tr.Winner, Error: tr.Err, Failover: tr.Failover, Pinned: tr.PinStatus == "used",
		Unverified: tr.Unverified, Chooser: tr.Chooser, ChosenVersion: tr.ChosenVersion,
		Candidates: len(tr.Candidates) + tr.Omitted, Played: tr.Played, PlaybackDevice: tr.PlaybackDevice, PlaybackReason: tr.PlaybackReason}
	if tr.Limits != nil {
		h.Screen = tr.Limits.Screen
		h.ProfileMaxHeight, h.ClientMaxHeight, h.EffectiveMaxHeight = tr.Limits.ProfileConfiguredMaxHeight, tr.Limits.ClientMaxHeight, tr.Limits.ProfileMaxHeight
	}
	for _, c := range tr.Candidates {
		if c.ReleaseID != "" && c.ReleaseID == tr.Winner {
			h.indexerID, h.packID = c.IndexerID, c.PackID
			h.ReleaseName, h.Indexer, h.Size = c.Name, c.Indexer, c.Size
			break
		}
	}
	return h
}

// RecordKindDecision persists a plugin playback outcome alongside movie and TV
// resolutions. Optionally redact plugin diagnostic text before persistence.
func (s *Service) RecordKindDecision(ctx context.Context, tr Trace, redact func(context.Context, string) string) {
	if tr.Speculative || core.SpeculativeIndexerWork(ctx) || core.UnattendedIndexerSearch(ctx) {
		return
	}
	tr.At = s.now()
	s.queueHistory(tr, redact)
}

// RecordDeliveredRelease persists the actual source independently of the
// resolver's diagnostic traces, including changes that bypass another Resolve.
func (s *Service) RecordDeliveredRelease(key core.RatingKey, title, profile, device string, rel core.Release, failover bool, reason string) {
	c := CandidateTrace{ReleaseID: rel.ID, Name: rel.Name, Indexer: rel.Indexer, IndexerID: rel.IndexerID, Size: rel.Size}
	if rel.Target != nil {
		c.PackID = rel.Target.PackID
	}
	s.queueHistory(Trace{
		At: s.now(), TitleKey: key, TitleName: title, Profile: profile,
		Winner: rel.ID, Candidates: []CandidateTrace{c},
		Played: true, Failover: failover, PlaybackDevice: logredact.String(device), PlaybackReason: logredact.String(reason),
	}, nil)
}

type historyWork struct {
	trace  Trace
	redact func(context.Context, string) string
}

// History is optional diagnostics. The resolver owns its writes independently
// of client admission and can insert queued outcomes and prune retention together.
func (s *Service) queueHistory(tr Trace, redact func(context.Context, string) string) {
	if tr.Outcome.IsZero() {
		stage := "resolve"
		if tr.Played || tr.PluginKind {
			stage = "playback"
		}
		tr.Outcome = resolveAttemptOutcome(stage, nil, tr, nil)
		recordCandidateOutcomes(&tr)
	}
	work := []historyWork{{trace: compactTrace(tr), redact: redact}}
	if s.db == nil {
		s.writeHistory(s.bgCtx, work)
		return
	}
	s.queueBookkeeping(bookkeepingJob{history: work})
}

func (s *Service) writeHistory(ctx context.Context, work []historyWork) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var values []string
	var args []any
	for _, item := range work {
		tr := item.trace
		if s.db == nil && item.redact == nil {
			s.recordMemoryHistory(tr, historyFromTrace(tr))
			continue
		}
		raw, err := json.Marshal(tr)
		if err != nil {
			continue
		}
		if item.redact != nil {
			raw = []byte(item.redact(ctx, string(raw)))
			var clean Trace
			if json.Unmarshal(raw, &clean) != nil {
				continue
			}
			tr = clean
		}
		h := historyFromTrace(tr)
		if s.db == nil {
			s.recordMemoryHistory(tr, h)
			continue
		}
		values = append(values, "(?,?,?,?,?,?,?,?,?,?,?,?,?)")
		args = append(args, h.At.Unix(), int64(h.TitleKey), historyField(h.TitleName), historyField(h.Profile),
			historyField(h.ReleaseID), historyField(h.ReleaseName), historyField(h.Indexer), h.Size,
			historyField(h.Error), store.BoolInt(h.Failover), store.BoolInt(h.Pinned), h.Candidates, packHistoryTrace(raw, tr))
	}
	if len(values) == 0 {
		return nil
	}
	done, err := store.BackgroundWrite(ctx, s.db)
	if err != nil {
		return err
	}
	defer done()
	id, err := s.insertHistory(ctx, strings.Join(values, ","), args)
	if err != nil {
		return err
	}
	// Both retention bounds use indexes. Prune once per inserted batch.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM resolver_history WHERE id IN (
		SELECT id FROM resolver_history WHERE id<=? OR resolved_at<? LIMIT 32)`,
		id-int64(s.con.historyMax), s.now().Add(-s.con.historyAge).Unix()); err != nil {
		s.log.Debug("resolver history not pruned", "err", err)
	}
	return nil
}

func (s *Service) insertHistory(ctx context.Context, values string, args []any) (int64, error) {
	rows, err := s.db.QueryContext(ctx, `INSERT INTO resolver_history(resolved_at, rating_key, title_name, profile, release_id, release_name, indexer, size, error, failover, pinned, candidates, trace)
		VALUES `+values+` RETURNING id`, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var newest int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		newest = max(newest, id)
	}
	return newest, rows.Err()
}

func (s *Service) recordMemoryHistory(tr Trace, h HistoryRecord) {
	s.con.mu.Lock()
	s.con.historySeq++
	h.ID = s.con.historySeq
	h.Trace = &tr
	s.con.history = append(s.con.history, h)
	cutoff := s.now().Add(-s.con.historyAge)
	keep := s.con.history[:0]
	for _, x := range s.con.history {
		if !x.At.Before(cutoff) {
			keep = append(keep, x)
		}
	}
	if over := len(keep) - s.con.historyMax; over > 0 {
		keep = keep[over:]
	}
	s.con.history = append([]HistoryRecord(nil), keep...)
	s.con.mu.Unlock()
}

const historyColumns = `id, resolved_at, rating_key, title_name, profile, release_id, release_name, indexer, size, error, failover, pinned, candidates`

func scanHistory(r rowScanner, withTrace bool) (HistoryRecord, error) {
	var h HistoryRecord
	var at, key int64
	var failover, pinned int
	dest := []any{&h.ID, &at, &key, &h.TitleName, &h.Profile, &h.ReleaseID, &h.ReleaseName, &h.Indexer, &h.Size, &h.Error, &failover, &pinned, &h.Candidates}
	var raw string
	if withTrace {
		dest = append(dest, &raw)
	}
	if err := r.Scan(dest...); err != nil {
		return HistoryRecord{}, err
	}
	h.At = time.Unix(at, 0)
	h.TitleKey = core.RatingKey(key)
	h.Failover, h.Pinned = failover == 1, pinned == 1
	if withTrace && raw != "" {
		var tr Trace
		if err := DecodeHistoryTrace(raw, &tr); err == nil {
			h.Trace = &tr
			detail := historyFromTrace(tr)
			h.indexerID, h.packID = detail.indexerID, detail.packID
			// The ceilings live only in the trace JSON (no new columns);
			// surface them on the record HistoryEntry returns.
			if tr.Limits != nil {
				h.Screen = tr.Limits.Screen
				h.ProfileMaxHeight, h.ClientMaxHeight, h.EffectiveMaxHeight = tr.Limits.ProfileConfiguredMaxHeight, tr.Limits.ClientMaxHeight, tr.Limits.ProfileMaxHeight
			}
			h.Outcome = detail.Outcome
			h.Played, h.PlaybackDevice, h.PlaybackReason = tr.Played, tr.PlaybackDevice, tr.PlaybackReason
			h.Unverified = tr.Unverified
			h.Chooser = tr.Chooser
			h.ChosenVersion = tr.ChosenVersion
		}
	}
	return h, nil
}

// History lists persisted resolution outcomes, newest first, without
// their traces (the stored trace JSON is read only to surface its
// max-height ceilings on each record), plus the total matching count.
func (s *Service) History(ctx context.Context, f HistoryFilter) ([]HistoryRecord, int, error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Limit > 500 {
		f.Limit = 500
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	if s.db == nil {
		s.con.mu.Lock()
		var all []HistoryRecord
		for i := len(s.con.history) - 1; i >= 0; i-- {
			h := s.con.history[i]
			if f.TitleKey != 0 && h.TitleKey != f.TitleKey {
				continue
			}
			h.Trace = nil
			all = append(all, h)
		}
		s.con.mu.Unlock()
		total := len(all)
		if f.Offset >= len(all) {
			return []HistoryRecord{}, total, nil
		}
		all = all[f.Offset:]
		if len(all) > f.Limit {
			all = all[:f.Limit]
		}
		s.markKept(ctx, all)
		return all, total, nil
	}
	cond, args := "", []any{}
	if f.TitleKey != 0 {
		cond, args = " WHERE rating_key=?", append(args, int64(f.TitleKey))
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM resolver_history`+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	// The ceilings live only in the stored trace JSON (no columns of
	// their own), so scan it in and drop the trace itself: the listing
	// stays trace-free, as documented.
	rows, err := s.db.QueryContext(ctx, `SELECT `+historyColumns+`, trace FROM resolver_history`+cond+
		` ORDER BY resolved_at DESC, id DESC LIMIT ? OFFSET ?`, append(args, f.Limit, f.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []HistoryRecord{}
	for rows.Next() {
		h, err := scanHistory(rows, true)
		if err != nil {
			return nil, 0, err
		}
		h.Trace = nil
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	s.markKept(ctx, out)
	return out, total, nil
}

// HistoryEntry returns one history record with its full trace, or
// core.ErrNotFound.
func (s *Service) HistoryEntry(ctx context.Context, id int64) (HistoryRecord, error) {
	if s.db == nil {
		s.con.mu.Lock()
		for _, h := range s.con.history {
			if h.ID == id {
				s.con.mu.Unlock()
				page := []HistoryRecord{h}
				s.markKept(ctx, page)
				return page[0], nil
			}
		}
		s.con.mu.Unlock()
		return HistoryRecord{}, core.ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `SELECT `+historyColumns+`, trace FROM resolver_history WHERE id=?`, id)
	h, err := scanHistory(row, true)
	if errors.Is(err, sql.ErrNoRows) {
		return HistoryRecord{}, core.ErrNotFound
	}
	if err == nil {
		page := []HistoryRecord{h}
		s.markKept(ctx, page)
		h = page[0]
	}
	return h, err
}

func resolveAttemptOutcome(stage string, title *core.Title, tr Trace, err error) core.AttemptOutcome {
	out := events.ClassifyAttempt(stage, err, title, cmp.Or(tr.Err, tr.PlaybackReason))
	count := len(tr.Candidates) + tr.Omitted
	out.Candidates = &count
	out.Profile = cmp.Or(out.Profile, tr.Profile)
	if err == nil && tr.Winner == "" {
		if tr.Err == "" {
			out.State, out.Code = core.AttemptEmpty, "no_release"
		} else {
			out.State, out.Detail = core.AttemptFailed, logredact.Source(tr.Err)
		}
	}
	return out
}

func recordCandidateOutcomes(trace *Trace) {
	for i := range trace.Candidates {
		c := &trace.Candidates[i]
		if c.err != nil {
			stage := "check"
			if c.FetchDuration > 0 && !c.HealthChecked {
				stage = "grab"
			}
			c.Outcome = events.ClassifyAttempt(stage, c.err, nil, c.Reason)
		} else if c.Rejected {
			state := core.AttemptRejected
			stage := "ranking"
			if c.Attempted {
				state, stage = core.AttemptFailed, "check"
			}
			c.Outcome = core.AttemptOutcome{State: state, Stage: stage, Detail: logredact.Source(c.Reason)}
		} else if c.Attempted {
			c.Outcome = core.AttemptOutcome{State: core.AttemptSucceeded, Stage: "check"}
			if !c.HealthChecked && c.FetchDuration > 0 {
				c.Outcome.Stage = "grab"
			}
		}
	}
}
