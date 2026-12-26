package resolver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/klauspost/compress/zstd"
)

// Every candidate of a recorded search is kept beside its history row, with
// what became of it. The history trace itself stays compact (at most
// maxTraceCandidates) for its existing readers.
func init() {
	store.Register("resolver", 26, `
ALTER TABLE resolver_history ADD COLUMN show_key INTEGER NOT NULL DEFAULT 0;
ALTER TABLE resolver_history ADD COLUMN background INTEGER NOT NULL DEFAULT 0;
CREATE INDEX resolver_history_show ON resolver_history(show_key, resolved_at);
CREATE INDEX resolver_history_kind ON resolver_history(background, id);
CREATE INDEX resolver_history_kind_at ON resolver_history(background, resolved_at, id);
CREATE TABLE resolver_history_candidates (
  history_id INTEGER PRIMARY KEY REFERENCES resolver_history(id) ON DELETE CASCADE,
  stored INTEGER NOT NULL,
  complete INTEGER NOT NULL DEFAULT 0,
  dropped INTEGER NOT NULL DEFAULT 0,
  data BLOB NOT NULL
);`)
}

const (
	// historySearchLimit bounds the candidates stored for one search and
	// historySearchBytes their encoded size before compression. A larger
	// search keeps its first rows and records how many it holds.
	historySearchLimit = 20000
	historySearchBytes = 32 << 20
	// backgroundHistoryMax bounds background searches (one row per title).
	backgroundHistoryMax = 5000
	historyReasonLimit   = 240
	// historySearchUnit candidates weigh one unit in the bookkeeping queue.
	historySearchUnit = 256
	searchBlobVersion = 1
)

// What became of one candidate. Only observed decisions are named; a row
// whose fate was not recorded is "not_tried" or "not_picked".
const (
	DispositionPicked           = "picked"
	DispositionRejectedPolicy   = "rejected_policy"
	DispositionKnownBad         = "known_bad"
	DispositionFailedGrab       = "failed_grab"
	DispositionFailedHealth     = "failed_health"
	DispositionLowerRanked      = "lower_ranked"
	DispositionDuplicate        = "duplicate"
	DispositionSkippedBudget    = "skipped_budget"
	DispositionExcludedFailover = "excluded_failover"
	DispositionSuperseded       = "superseded" // its check was cancelled when another won
	DispositionNotPicked        = "not_picked"
	DispositionNotTried         = "not_tried"
)

// SearchCandidate is one stored row of a search. No download link is kept:
// a release is fetched again through its indexer by GUID, or by info hash.
type SearchCandidate struct {
	ReleaseID string `json:"releaseId"`
	Name      string `json:"name"`
	Indexer   string `json:"indexer,omitempty"`
	IndexerID string `json:"indexerId,omitempty"`
	// origin is the indexer behind an aggregator, as the feed named it; nil
	// when it named none. Like the trace's, it is kept out of ordinary JSON:
	// only private storage and the owner console project it
	// (searchWithOrigins).
	origin        *core.ReleaseOrigin
	PackID        string        `json:"packId,omitempty"`
	Protocol      string        `json:"protocol,omitempty"`
	InfoHash      string        `json:"infoHash,omitempty"`
	GUID          string        `json:"guid,omitempty"`
	Size          int64         `json:"size,omitempty"`
	Height        int           `json:"height,omitempty"`
	Score         float64       `json:"score,omitempty"`
	CustomFormats []FormatMatch `json:"customFormats,omitempty"`
	Rank          int           `json:"rank,omitempty"`
	Disposition   string        `json:"disposition"`
	Code          string        `json:"code,omitempty"`
	Reason        string        `json:"reason,omitempty"`
	// DuplicateOf is the 1-based row this one was grouped under as the same
	// release (another indexer's copy, or a repost).
	DuplicateOf   int   `json:"duplicateOf,omitempty"`
	Pinned        bool  `json:"pinned,omitempty"`
	Attempted     bool  `json:"attempted,omitempty"`
	HealthChecked bool  `json:"healthChecked,omitempty"`
	Healthy       bool  `json:"healthy,omitempty"`
	FetchMillis   int64 `json:"fetchMs,omitempty"`
	HealthMillis  int64 `json:"healthMs,omitempty"`
}

// searchCandidateWithOrigin is a stored row with its origin, the form used
// for private storage, diagnostic redaction and owner console responses.
type searchCandidateWithOrigin struct {
	SearchCandidate
	Origin *core.ReleaseOrigin `json:"origin,omitempty"`
}

func searchWithOrigins(rows []SearchCandidate) []searchCandidateWithOrigin {
	if rows == nil {
		return nil
	}
	out := make([]searchCandidateWithOrigin, len(rows))
	for i, r := range rows {
		out[i] = searchCandidateWithOrigin{SearchCandidate: r, Origin: r.origin}
	}
	return out
}

func searchFromStored(stored []searchCandidateWithOrigin) []SearchCandidate {
	if stored == nil {
		return nil
	}
	out := make([]SearchCandidate, len(stored))
	for i, r := range stored {
		out[i] = r.SearchCandidate
		out[i].origin = r.Origin
	}
	return out
}

// candidateSource keeps the source facts a stored search needs. It copies
// headers only; the stored row is built later on the history worker.
type candidateSource struct {
	protocol, infoHash, guid string
}

func sourceOf(rel core.Release) candidateSource {
	// The release's own protocol, Usenet being its zero value. A preview
	// with no protocol fact stores none, as does a row with no release.
	protocol := rel.Protocol
	switch protocol {
	case core.ProtocolUsenet:
		protocol = "usenet"
	case core.ProtocolUnstated:
		protocol = ""
	}
	// The refetch id comes only from GUIDAttr, which the indexer client that
	// produced the release vetted (no link, no configured secret); GUID may
	// be a link or the raw attribute and is never read.
	return candidateSource{protocol: protocol, infoHash: rel.InfoHash, guid: rel.GUIDAttr}
}

// traceRanks gives each candidate the 1-based place validation was offered
// it in (0 when it was not in the ranked order) and, for a copy grouped under
// another candidate as the same release (another indexer's copy or a
// repost), that candidate's 1-based row. Play hands over its ranked slice as
// is; this runs on the history worker.
func traceRanks(tr Trace) (ranks, sameAs []int) {
	ranks, sameAs = make([]int, len(tr.Candidates)), make([]int, len(tr.Candidates))
	valid := func(i int) bool { return i >= 0 && i < len(ranks) }
	for i, c := range tr.ranked {
		if i == 0 && tr.rankedLead != nil {
			c = *tr.rankedLead
		}
		row := c.trace + tr.rankedOffset
		if !valid(row) {
			continue
		}
		if ranks[row] == 0 {
			ranks[row] = i + 1
		}
		for _, m := range c.fallbacks {
			if same := m.trace + tr.rankedOffset; valid(same) && same != row && sameAs[same] == 0 {
				sameAs[same] = row + 1
			}
		}
	}
	return ranks, sameAs
}

func knownBadReason(reason string) bool {
	return reason == "marked bad" || strings.HasPrefix(reason, "marked bad: ") ||
		reason == "Blocked for this title by the owner" ||
		reason == "source recently failed health check; retrying later" ||
		reason == "source cannot serve this title"
}

func disposition(tr Trace, c CandidateTrace, rank, winnerRank int, duplicate bool) string {
	failed := c.Rejected || c.HealthChecked && !c.Healthy || c.Outcome.State == core.AttemptFailed
	switch {
	case tr.Winner != "" && c.ReleaseID == tr.Winner:
		return DispositionPicked
	case c.Reason == "excluded (already tried)":
		return DispositionExcludedFailover
	case c.Outcome.Code == "more_candidates":
		return DispositionSkippedBudget
	case errors.Is(c.err, context.Canceled) && tr.Winner != "":
		return DispositionSuperseded
	case errors.Is(c.err, context.Canceled):
		return DispositionNotPicked
	case c.Attempted && failed && c.Outcome.Stage == "grab":
		return DispositionFailedGrab
	case c.Attempted && failed:
		return DispositionFailedHealth
	case c.Rejected && knownBadReason(c.Reason):
		return DispositionKnownBad
	case c.Rejected:
		return DispositionRejectedPolicy
	case duplicate:
		return DispositionDuplicate
	case tr.Winner != "" && winnerRank > 0 && rank > winnerRank:
		return DispositionLowerRanked
	case tr.Winner != "" || c.Attempted:
		return DispositionNotPicked
	case tr.Outcome.Code == "more_candidates" || tr.Outcome.Code == "timeout":
		return DispositionSkippedBudget
	}
	return DispositionNotTried
}

// historyReason keeps a short, redacted reason: no URLs or credentials and
// nothing from a response body.
func historyReason(s string) string {
	s = logredact.Source(s)
	if i := strings.IndexAny(s, "<{"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return truncateUTF8(s, historyReasonLimit)
}

// searchCandidates builds the stored rows on the history worker, one per
// candidate in trace order. A copy grouped under another candidate as the
// same release keeps its own row, marked as a duplicate of that row.
func searchCandidates(tr Trace) []SearchCandidate {
	ranks, sameAs := traceRanks(tr)
	winnerRank := 0
	for i, c := range tr.Candidates {
		if tr.Winner != "" && c.ReleaseID == tr.Winner {
			// A grouped copy that played ranks where its group did.
			winnerRank = ranks[i]
			if winnerRank == 0 && sameAs[i] > 0 {
				winnerRank = ranks[sameAs[i]-1]
			}
			break
		}
	}
	out := make([]SearchCandidate, 0, len(tr.Candidates))
	for i, c := range tr.Candidates {
		row := SearchCandidate{
			ReleaseID: historyField(c.ReleaseID), Name: historyField(c.Name), Indexer: historyField(c.Indexer),
			IndexerID: historyField(c.IndexerID), PackID: historyField(c.PackID), Protocol: historyField(c.src.protocol),
			InfoHash: strings.ToLower(historyField(c.src.infoHash)), GUID: c.src.guid, Size: c.Size, Height: c.Height,
			Score: c.Score, CustomFormats: c.CustomFormats, Rank: ranks[i], DuplicateOf: sameAs[i],
			Disposition: disposition(tr, c, ranks[i], winnerRank, sameAs[i] > 0),
			Code:        c.Outcome.Code, Reason: historyReason(c.Reason), Pinned: c.Pinned, Attempted: c.Attempted,
			HealthChecked: c.HealthChecked, Healthy: c.Healthy,
			FetchMillis: c.FetchDuration.Milliseconds(), HealthMillis: c.HealthDuration.Milliseconds(),
		}
		if c.origin != nil {
			origin := *c.origin
			row.origin = &origin
		}
		if row.Disposition == DispositionDuplicate && row.Reason == "" {
			row.Reason = "same release as another row"
		}
		out = append(out, row)
	}
	return out
}

var (
	searchEncoder = sync.OnceValues(func() (*zstd.Encoder, error) {
		return zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedDefault))
	})
	searchDecoder = sync.OnceValues(func() (*zstd.Decoder, error) {
		return zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(historySearchBytes))
	})
)

// encodeSearch returns the compressed rows and how many it holds.
func encodeSearch(rows []SearchCandidate) ([]byte, int, error) {
	rows = rows[:min(len(rows), historySearchLimit)]
	raw, err := json.Marshal(searchWithOrigins(rows))
	for err == nil && len(raw) > historySearchBytes && len(rows) > 0 {
		rows = rows[:searchPrefix(len(rows), int64(len(raw)))]
		raw, err = json.Marshal(searchWithOrigins(rows))
	}
	if err != nil {
		return nil, 0, err
	}
	enc, err := searchEncoder()
	if err != nil {
		return nil, 0, err
	}
	return enc.EncodeAll(raw, []byte{searchBlobVersion}), len(rows), nil
}

// searchPrefix is how many of rows to keep when they encode to size bytes,
// over historySearchBytes: a tenth under the proportional share. 64-bit
// arithmetic, so 32-bit builds do not overflow (64 rows at 32 MiB already
// pass 2^31).
func searchPrefix(rows int, size int64) int {
	return int(int64(rows) * historySearchBytes / size * 9 / 10)
}

var errSearchBlob = errors.New("resolver: unreadable stored search")

func decodeSearch(blob []byte) ([]SearchCandidate, error) {
	if len(blob) == 0 || blob[0] != searchBlobVersion {
		return nil, errSearchBlob
	}
	dec, err := searchDecoder()
	if err != nil {
		return nil, err
	}
	raw, err := dec.DecodeAll(blob[1:], nil)
	if err != nil || len(raw) > historySearchBytes {
		return nil, errors.Join(errSearchBlob, err)
	}
	var rows []searchCandidateWithOrigin
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, errors.Join(errSearchBlob, err)
	}
	return searchFromStored(rows), nil
}

// redactSearch applies a caller's diagnostic redaction to stored rows. ok is
// false unless the redacted text is an array of exactly as many rows: a
// search is never stored half redacted, shortened or as null.
func redactSearch(ctx context.Context, rows []SearchCandidate, redact func(context.Context, string) string) ([]SearchCandidate, bool) {
	raw, err := json.Marshal(searchWithOrigins(rows))
	if err != nil {
		return nil, false
	}
	var clean []searchCandidateWithOrigin
	if json.Unmarshal([]byte(redact(ctx, string(raw))), &clean) != nil || clean == nil || len(clean) != len(rows) {
		return nil, false
	}
	return searchFromStored(clean), true
}

// loadSearch reads one stored search, or nil when the row has none (rows
// written before full search history, or a write that did not finish).
func loadSearch(ctx context.Context, db *sql.DB, id int64) ([]SearchCandidate, error) {
	var blob []byte
	err := db.QueryRowContext(ctx, `SELECT data FROM resolver_history_candidates WHERE history_id=?`, id).Scan(&blob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeSearch(blob)
}
