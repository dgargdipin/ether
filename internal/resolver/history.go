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
	// Compaction reads every trace, so it runs after the server listens;
	// DecodeHistoryTrace reads both forms meanwhile.
	store.Register("resolver", 21, store.BackfillPending(historyCompactBackfill))
	store.RegisterBackfill(historyCompactBackfill, "resolver", 21, compactHistoryChunk, compactHistoryChunk)
}

const historyCompactBackfill = "resolver_history_compact_backfill"

func compactHistoryChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	r, err := store.NextKeyRange(ctx, tx, "resolver_history", "resolver_history", "id", cursor, 256)
	if err != nil {
		return "", false, err
	}
	if err := compactHistoryRange(ctx, tx, r.Where, r.Args); err != nil {
		return "", false, err
	}
	return r.Next, r.Last, nil
}

// DecodeHistoryTrace reads the same persisted trace for history, support
// captures and ranking replay, including JSON written by older versions.
func DecodeHistoryTrace(raw string, tr *Trace) error {
	data, err := store.UnpackJSONText(raw, historyDecodedLimit)
	if err != nil {
		return err
	}
	return unmarshalHistoryTrace(data, tr)
}

// traceWithOrigins is used for private history storage and owner console
// responses. The general trace type can still be shared without feed labels.
type traceWithOrigins struct {
	*Trace
	Candidates []candidateWithOrigin `json:"candidates"`
}

type candidateWithOrigin struct {
	CandidateTrace
	Origin *core.ReleaseOrigin `json:"origin,omitempty"`
}

func projectTraceOrigins(tr *Trace) traceWithOrigins {
	out := traceWithOrigins{Trace: tr}
	if tr.Candidates != nil {
		out.Candidates = make([]candidateWithOrigin, len(tr.Candidates))
		for i, c := range tr.Candidates {
			out.Candidates[i] = candidateWithOrigin{CandidateTrace: c, Origin: c.origin}
		}
	}
	return out
}

// ConsoleTraces exposes provenance to the owner diagnostics endpoint.
func (s *Service) ConsoleTraces() any {
	traces := s.Traces()
	out := make([]traceWithOrigins, len(traces))
	for i := range traces {
		out[i] = projectTraceOrigins(&traces[i])
	}
	return out
}

func unmarshalHistoryTrace(data []byte, tr *Trace) error {
	stored := traceWithOrigins{Trace: tr}
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	tr.Candidates = nil
	if stored.Candidates != nil {
		tr.Candidates = make([]CandidateTrace, len(stored.Candidates))
		for i, c := range stored.Candidates {
			tr.Candidates[i] = c.CandidateTrace
			tr.Candidates[i].origin = c.Origin
		}
	}
	return nil
}

func historyField(value string) string {
	return truncateUTF8(value, historyFieldLimit)
}

// truncateUTF8 cuts value to at most limit bytes without splitting a
// character.
func truncateUTF8(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	end := limit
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
				ReleaseID: summary.Winner, Name: historyField(c.Name), Indexer: historyField(c.Indexer), origin: c.origin,
				IndexerID: historyField(c.IndexerID), PackID: historyField(c.PackID), Size: c.Size,
				Height: c.Height, Score: c.Score, Pinned: c.Pinned, Attempted: c.Attempted,
				HealthChecked: c.HealthChecked, Healthy: c.Healthy, CachePromoted: c.CachePromoted,
			}}
			summary.Omitted--
			break
		}
	}
	raw, err := json.Marshal(projectTraceOrigins(&summary))
	if err != nil {
		return ""
	}
	return store.PackJSONText(raw, historyTraceLimit, historyDecodedLimit)
}

// compactHistoryRange packs the oversized traces of the history rows that
// match where.
func compactHistoryRange(ctx context.Context, tx *sql.Tx, where string, args []any) error {
	// SQLite can evaluate octet_length from the record header. Read the
	// qualifying rows, then release the cursor before updating the same
	// pages on the transaction's connection.
	type traceRow struct {
		id  int64
		raw string
	}
	var batch []traceRow
	rows, err := tx.QueryContext(ctx, `SELECT id, trace FROM resolver_history
		WHERE `+where+` AND octet_length(trace)>? ORDER BY id`, append(append([]any(nil), args...), historyTraceLimit)...)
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
	for _, row := range batch {
		raw := []byte(row.raw)
		packed := store.PackJSONText(raw, historyTraceLimit, historyDecodedLimit)
		if packed == "" {
			var tr Trace
			if unmarshalHistoryTrace(raw, &tr) == nil {
				packed = packHistoryTrace(nil, tr)
			}
		}
		if packed == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE resolver_history SET trace=? WHERE id=?`, packed, row.id); err != nil {
			return err
		}
	}
	return nil
}

// HistoryRecord is one persisted resolution outcome.
type HistoryRecord struct {
	Outcome           core.AttemptOutcome `json:"outcome,omitzero"`
	Played            bool                `json:"played,omitempty"`
	PlaybackDevice    string              `json:"playbackDevice,omitempty"`
	PlaybackReason    string              `json:"playbackReason,omitempty"`
	Kept              bool                `json:"kept"`
	indexerID, packID string
	origin            *core.ReleaseOrigin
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
	// ShowKey is an episode's show. Background marks the latest unattended
	// search for the title (warm-ups and checks), replaced by the next one.
	ShowKey    core.RatingKey `json:"showKey,omitempty,string"`
	Background bool           `json:"background,omitempty"`
	// SearchStored says every candidate of the search was stored with what
	// became of it (false on older rows, and when that write was lost).
	// StoredCandidates counts them; Search lists them when asked for.
	SearchStored     bool              `json:"searchStored"`
	StoredCandidates int               `json:"storedCandidates,omitempty"`
	Search           []SearchCandidate `json:"search,omitempty"`
	// UnrecordedBefore counts history writes lost just before this one.
	UnrecordedBefore int    `json:"unrecordedBefore,omitempty"`
	full             *Trace // memory-only mode: rows are built on request
}

// HistoryFilter narrows History. Zero values match everything.
type HistoryFilter struct {
	TitleKey core.RatingKey
	ShowKey  core.RatingKey
	// Background includes the latest background search of each title.
	Background bool
	Limit      int // default 50, at most 500
	Offset     int
}

// compactTrace bounds a trace for storage: the winner, the pinned release
// and attempted candidates are kept first, followed by local files so a
// remote search cannot hide why a local file was skipped.
func compactTrace(tr Trace) Trace {
	tr.ranked, tr.rankedLead = nil, nil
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
		case c.CacheBlock != "":
			return 4
		case !c.Rejected:
			return 5
		}
		return 6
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
		Candidates: len(tr.Candidates) + tr.Omitted, Played: tr.Played, PlaybackDevice: tr.PlaybackDevice, PlaybackReason: tr.PlaybackReason,
		ShowKey: tr.ShowKey, Background: tr.Speculative}
	if tr.Limits != nil {
		h.ProfileMaxHeight, h.ClientMaxHeight, h.EffectiveMaxHeight = tr.Limits.ProfileConfiguredMaxHeight, tr.Limits.ClientMaxHeight, tr.Limits.effectiveSourceMaxHeight()
	}
	for _, c := range tr.Candidates {
		if c.ReleaseID != "" && c.ReleaseID == tr.Winner {
			h.indexerID, h.packID, h.origin = c.IndexerID, c.PackID, c.origin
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
	s.queueResolveHistory(ctx, tr, redact)
}

func (s *Service) queueResolveHistory(ctx context.Context, tr Trace, redact func(context.Context, string) string) {
	if !core.RetainPlexDecisionHistory(ctx, func() { s.queueHistory(tr, redact) }) {
		s.queueHistory(tr, redact)
	}
}

// RecordDeliveredRelease persists the actual source independently of the
// resolver's diagnostic traces, including changes that bypass another Resolve.
func (s *Service) RecordDeliveredRelease(key core.RatingKey, title, profile, device string, rel core.Release, failover bool, reason string) {
	c := CandidateTrace{origin: rel.Origin, src: sourceOf(rel), ReleaseID: rel.ID, Name: rel.Name, Indexer: rel.Indexer, IndexerID: rel.IndexerID, Size: rel.Size}
	if rel.Target != nil {
		c.PackID = rel.Target.PackID
	}
	s.queueHistory(Trace{
		At: s.now(), TitleKey: key, TitleName: title, Profile: profile,
		Winner: rel.ID, Candidates: []CandidateTrace{c},
		Played: true, Failover: failover, PlaybackDevice: logredact.String(device), PlaybackReason: logredact.String(reason),
	}, nil)
}

// historyWork holds the caller's whole trace by reference; the history
// worker compacts it and builds the stored search, so Play copies nothing.
type historyWork struct {
	trace      Trace
	redact     func(context.Context, string) string
	skipSearch bool // the queue had no room for the search: history row only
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
	// A background row is replaced only by a later search: a resolve that
	// searched nothing (a cool-off answer) leaves the stored one alone.
	if tr.Speculative && (s.db == nil || len(tr.Discovery) == 0 && len(tr.Candidates) == 0) {
		return
	}
	work := []historyWork{{trace: tr, redact: redact}}
	if s.db == nil {
		s.writeHistory(s.bgCtx, work)
		return
	}
	s.queueBookkeeping(bookkeepingJob{history: work})
}

func (s *Service) writeHistory(ctx context.Context, work []historyWork) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var rows []historyRow
	for _, item := range work {
		full := item.trace
		tr := compactTrace(full)
		if s.db == nil && item.redact == nil {
			h := historyFromTrace(tr)
			h.full, h.StoredCandidates, h.SearchStored = &full, len(full.Candidates), true
			s.recordMemoryHistory(tr, h)
			continue
		}
		raw, err := json.Marshal(projectTraceOrigins(&tr))
		if err != nil {
			continue
		}
		if item.redact != nil {
			raw = []byte(item.redact(ctx, string(raw)))
			var clean Trace
			if unmarshalHistoryTrace(raw, &clean) != nil {
				continue
			}
			tr = clean
		}
		h := historyFromTrace(tr)
		if s.db == nil {
			s.recordMemoryHistory(tr, h)
			continue
		}
		row := historyRow{background: tr.Speculative, key: int64(h.TitleKey), args: []any{h.At.Unix(), int64(h.TitleKey), historyField(h.TitleName), historyField(h.Profile),
			historyField(h.ReleaseID), historyField(h.ReleaseName), historyField(h.Indexer), h.Size,
			historyField(h.Error), store.BoolInt(h.Failover), store.BoolInt(h.Pinned), h.Candidates, packHistoryTrace(raw, tr),
			int64(h.ShowKey), store.BoolInt(h.Background)}}
		if item.skipSearch {
			rows = append(rows, row)
			continue
		}
		search, ok := searchCandidates(full), true
		if item.redact != nil {
			search, ok = redactSearch(ctx, search, item.redact)
		}
		if !ok {
			// The redacted history row is kept without its search.
			rows = append(rows, row)
			continue
		}
		if blob, stored, err := encodeSearch(search); err == nil {
			row.search, row.stored, row.complete = blob, stored, stored == len(full.Candidates)
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil
	}
	done, err := store.BackgroundWrite(ctx, s.db)
	if err != nil {
		return err
	}
	defer done()
	// Lost writes are counted on the first foreground row that stores a
	// search: a row without one cannot show the count, and a background row
	// is replaced by the title's next one. With no such row it stays pending.
	target := slices.IndexFunc(rows, func(r historyRow) bool { return !r.background && r.search != nil })
	var dropped int64
	if target >= 0 {
		dropped = s.historyDropped.Swap(0)
	}
	if err := s.insertHistory(ctx, rows, target, dropped); err != nil {
		s.historyDropped.Add(dropped)
		return err
	}
	// Retention bounds use indexes. Prune once per inserted batch: the
	// foreground by age every time (background activity alone still expires
	// old rows), and each count bound only when the batch added that kind.
	var foreground, background bool
	for _, row := range rows {
		foreground, background = foreground || !row.background, background || row.background
	}
	for _, q := range []struct {
		where string
		args  []any
		run   bool
	}{
		{`background=0 AND resolved_at<?`, []any{s.now().Add(-s.con.historyAge).Unix()}, true},
		{`background=0 AND id<=(SELECT id FROM resolver_history WHERE background=0 ORDER BY id DESC LIMIT 1 OFFSET ?)`, []any{s.con.historyMax}, foreground},
		{`background=1 AND id<=(SELECT id FROM resolver_history WHERE background=1 ORDER BY id DESC LIMIT 1 OFFSET ?)`, []any{backgroundHistoryMax}, background},
	} {
		if !q.run {
			continue
		}
		// Below the retention limits there is no writer work. Keep the
		// predicate on the delete too, since another node may prune between
		// this check and the write.
		found, err := store.HasWork(ctx, s.db, `SELECT 1 FROM resolver_history WHERE `+q.where, q.args...)
		if err == nil && !found {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM resolver_history WHERE id IN (
			SELECT id FROM resolver_history WHERE `+q.where+` LIMIT 32)`, q.args...); err != nil {
			s.log.Debug("resolver history not pruned", "err", err)
		}
	}
	return nil
}

type historyRow struct {
	args       []any
	background bool
	key        int64
	search     []byte
	stored     int
	complete   bool // every row, duplicates included, is in search
}

// insertHistory writes rows with their stored searches in one transaction.
// A background search replaces the title's previous one. Row target records
// the dropped count.
func (s *Service) insertHistory(ctx context.Context, rows []historyRow, target int, dropped int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	for i, row := range rows {
		if row.background {
			if _, err := tx.ExecContext(ctx, `DELETE FROM resolver_history WHERE rating_key=? AND background=1`, row.key); err != nil {
				return err
			}
		}
		var id int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO resolver_history(resolved_at, rating_key, title_name, profile, release_id, release_name, indexer, size, error, failover, pinned, candidates, trace, show_key, background)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id`, row.args...).Scan(&id); err != nil {
			return err
		}
		if row.search != nil {
			lost := int64(0)
			if i == target {
				lost = dropped
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO resolver_history_candidates(history_id, stored, complete, dropped, data) VALUES (?,?,?,?,?)`,
				id, row.stored, store.BoolInt(row.complete), lost, row.search); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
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

// The stored search's counts come from its own row; its data is read only
// for one entry, on request.
const historyColumns = `h.id, h.resolved_at, h.rating_key, h.title_name, h.profile, h.release_id, h.release_name, h.indexer, h.size, h.error, h.failover, h.pinned, h.candidates,
	h.show_key, h.background, COALESCE(c.stored, 0), COALESCE(c.complete, 0), COALESCE(c.dropped, 0)`

const historyFrom = ` FROM resolver_history h LEFT JOIN resolver_history_candidates c ON c.history_id=h.id`

func scanHistory(r rowScanner, withTrace bool) (HistoryRecord, error) {
	var h HistoryRecord
	var at, key, show int64
	var failover, pinned, background, complete int
	dest := []any{&h.ID, &at, &key, &h.TitleName, &h.Profile, &h.ReleaseID, &h.ReleaseName, &h.Indexer, &h.Size, &h.Error, &failover, &pinned, &h.Candidates,
		&show, &background, &h.StoredCandidates, &complete, &h.UnrecordedBefore}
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
	h.ShowKey, h.Background = core.RatingKey(show), background == 1
	h.SearchStored = complete == 1
	if withTrace && raw != "" {
		var tr Trace
		if err := DecodeHistoryTrace(raw, &tr); err == nil {
			h.Trace = &tr
			detail := historyFromTrace(tr)
			h.indexerID, h.packID, h.origin = detail.indexerID, detail.packID, detail.origin
			// The ceilings live only in the trace JSON (no new columns);
			// surface them on the record HistoryEntry returns.
			if tr.Limits != nil {
				h.ProfileMaxHeight, h.ClientMaxHeight, h.EffectiveMaxHeight = tr.Limits.ProfileConfiguredMaxHeight, tr.Limits.ClientMaxHeight, tr.Limits.effectiveSourceMaxHeight()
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
			if f.TitleKey != 0 && h.TitleKey != f.TitleKey || f.ShowKey != 0 && h.ShowKey != f.ShowKey {
				continue
			}
			h.Trace, h.full = nil, nil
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
		s.projectHistoryPayloadSizes(ctx, all)
		s.markKept(ctx, all)
		return all, total, nil
	}
	// Background rows are left out unless asked for; asked for, no
	// predicate on the column at all. Count and page share the filters.
	var where []string
	var args []any
	if !f.Background {
		where = append(where, "h.background=0")
	}
	if f.TitleKey != 0 {
		where, args = append(where, "h.rating_key=?"), append(args, int64(f.TitleKey))
	}
	if f.ShowKey != 0 {
		where, args = append(where, "h.show_key=?"), append(args, int64(f.ShowKey))
	}
	cond := ""
	if len(where) > 0 {
		cond = " WHERE " + strings.Join(where, " AND ")
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM resolver_history h`+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	// The ceilings live only in the stored trace JSON (no columns of
	// their own), so scan it in and drop the trace itself: the listing
	// stays trace-free, as documented.
	rows, err := s.db.QueryContext(ctx, `SELECT `+historyColumns+`, h.trace`+historyFrom+cond+
		` ORDER BY h.resolved_at DESC, h.id DESC LIMIT ? OFFSET ?`, append(args, f.Limit, f.Offset)...)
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
	s.projectHistoryPayloadSizes(ctx, out)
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
				h.full = nil
				page := []HistoryRecord{h}
				if h.Trace != nil {
					trace := *h.Trace
					trace.Candidates = slices.Clone(trace.Candidates)
					page[0].Trace = &trace
				}
				s.projectHistoryPayloadSizes(ctx, page)
				s.markKept(ctx, page)
				return page[0], nil
			}
		}
		s.con.mu.Unlock()
		return HistoryRecord{}, core.ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `SELECT `+historyColumns+`, h.trace`+historyFrom+` WHERE h.id=?`, id)
	h, err := scanHistory(row, true)
	if errors.Is(err, sql.ErrNoRows) {
		return HistoryRecord{}, core.ErrNotFound
	}
	if err == nil {
		page := []HistoryRecord{h}
		s.projectHistoryPayloadSizes(ctx, page)
		s.markKept(ctx, page)
		h = page[0]
	}
	return h, err
}

// HistorySearch returns every stored candidate of one history record, or
// nil when the record has none (older rows, or a write that was lost).
func (s *Service) HistorySearch(ctx context.Context, id int64) ([]SearchCandidate, error) {
	if s.db != nil {
		return loadSearch(ctx, s.db, id)
	}
	s.con.mu.Lock()
	defer s.con.mu.Unlock()
	for _, h := range s.con.history {
		if h.ID == id && h.full != nil {
			return searchCandidates(*h.full), nil
		}
	}
	return nil, nil
}

// projectHistoryPayloadSizes refreshes the displayed bytes of existing history
// rows with matching probe facts. Repeated rows for the same release share a lookup.
func (s *Service) projectHistoryPayloadSizes(ctx context.Context, page []HistoryRecord) {
	type releaseKey struct {
		title core.RatingKey
		id    string
	}
	sizes := make(map[releaseKey]int64)
	for i := range page {
		row := &page[i]
		if row.ReleaseID == "" {
			continue
		}
		key := releaseKey{row.TitleKey, row.ReleaseID}
		size, cached := sizes[key]
		if !cached {
			rel, title, ok := s.LookupReleaseMeta(row.ReleaseID)
			if !ok || title != row.TitleKey {
				// A bare ID is sufficient for a movie. Episode probes can be
				// file-scoped, so require the matching descriptor.
				rel = core.Release{}
				if row.TitleKey.Kind() == core.KindMovie {
					rel.ID = row.ReleaseID
				}
			}
			if rel.ID != "" {
				if info, ok := s.probedMediaIn(ctx, rel); ok {
					size = core.VersionPayloadSize(0, info)
				}
			}
			sizes[key] = size
		}
		if size > 0 {
			row.Size = size
			if row.Trace != nil {
				for j := range row.Trace.Candidates {
					if row.Trace.Candidates[j].ReleaseID == row.ReleaseID {
						row.Trace.Candidates[j].Size = size
					}
				}
			}
		}
	}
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
			// A grab can finish within one clock tick.
			if c.grabAttempted && !c.HealthChecked {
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
			if c.grabAttempted && !c.HealthChecked {
				c.Outcome.Stage = "grab"
			}
		}
	}
}
