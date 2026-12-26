package newznab

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// newznab_fetches records every NZB download that reached an indexer: what
// was asked for, for which title, and how it ended. It never holds a GUID,
// a link, a header or an error body, which can carry credentials.
func init() {
	store.RegisterAfter("newznab_fetches", "newznab")
	store.Register("newznab_fetches", 1, `
CREATE TABLE newznab_fetches (
  id TEXT PRIMARY KEY,
  fetched_at BIGINT NOT NULL,
  duration_ms BIGINT NOT NULL,
  indexer_id TEXT NOT NULL,
  release_id TEXT NOT NULL,
  link_alias TEXT NOT NULL,
  name TEXT NOT NULL,
  size BIGINT NOT NULL,
  title_key BIGINT NOT NULL,
  show_key BIGINT NOT NULL,
  purpose TEXT NOT NULL,
  requests INTEGER NOT NULL,
  outcome TEXT NOT NULL,
  status INTEGER NOT NULL,
  vault_key TEXT NOT NULL
);
CREATE INDEX newznab_fetches_time ON newznab_fetches(fetched_at, id);
CREATE INDEX newznab_fetches_indexer ON newznab_fetches(indexer_id, fetched_at, id);
CREATE INDEX newznab_fetches_title ON newznab_fetches(title_key, fetched_at);
CREATE INDEX newznab_fetches_show ON newznab_fetches(show_key, fetched_at);
CREATE INDEX newznab_fetches_vault ON newznab_fetches(vault_key);`)
	// A download of an NZB the vault had kept until its size cap dropped it.
	store.Register("newznab_fetches", 2, `ALTER TABLE newznab_fetches ADD COLUMN after_eviction INTEGER NOT NULL DEFAULT 0;`)
}

const (
	fetchLogQueueLimit = 256
	fetchLogBatch      = 32
	fetchRetention     = 365 * 24 * time.Hour
)

// fetchRetainedRows caps the record at its newest rows (a variable for tests).
var fetchRetainedRows = 100_000

// Fetch outcomes. The vault's verdict replaces "downloaded" once it is known.
const (
	FetchDownloaded  = "downloaded"
	FetchNotNZB      = "not_nzb"
	FetchHTTPError   = "http_error"
	FetchAuthRefused = "auth_refused"
	FetchIndexerErr  = "indexer_error" // a Newznab error document
	FetchRateLimited = "rate_limited"
	FetchTimeout     = "timeout"
	FetchFailed      = "failed"
	FetchNotMedia    = "not_media"
	fetchRejected    = "rejected_" // + vault.Reject* reason
)

type fetchRecord struct {
	id                                    string
	at, started                           time.Time
	duration                              time.Duration
	indexerID, releaseID, linkAlias, name string
	size                                  int64
	withheld                              bool // the name was not recorded
	title, show                           core.RatingKey
	purpose                               string
	requests                              int
	status                                int
	afterEviction                         bool // downloaded again: the size cap evicted the stored copy

	mu       sync.Mutex
	outcome  string
	vaultKey string
	written  bool
}

type fetchRecordKey struct{}

func withFetchRecord(ctx context.Context, rec *fetchRecord) context.Context {
	if rec == nil {
		return ctx
	}
	return context.WithValue(ctx, fetchRecordKey{}, rec)
}

func fetchRecordFrom(ctx context.Context) *fetchRecord {
	rec, _ := ctx.Value(fetchRecordKey{}).(*fetchRecord)
	return rec
}

// downloaded ends the download time; storing the NZB is not counted.
func (r *fetchRecord) downloaded() {
	if r != nil && r.duration == 0 {
		r.duration = time.Since(r.started)
	}
}

// sent counts one request that left for the indexer (or a backend grab).
func (r *fetchRecord) sent() {
	if r != nil {
		r.requests++
	}
}

func (r *fetchRecord) setOutcome(outcome string) {
	if r != nil {
		r.mu.Lock()
		r.outcome = outcome
		r.mu.Unlock()
	}
}

// startFetchRecord prepares the record of one download. Nothing is written
// unless a request is sent.
func (c *Client) startFetchRecord(ctx context.Context, r core.Release) *fetchRecord {
	if c.cacheWriter == nil {
		return nil
	}
	var id [12]byte
	_, _ = rand.Read(id[:])
	title, show := core.FetchTitle(ctx)
	name, withheld := r.Name, credentialLike.MatchString(r.Name)
	if withheld {
		name = ""
	}
	return &fetchRecord{
		id: hex.EncodeToString(id[:]), at: c.now(), started: time.Now(), indexerID: c.indexerID(), releaseID: recordedReleaseID(c.indexerID(), r),
		linkAlias: c.nzbLinkAlias(r.NZBURL), name: name, size: r.Size, title: title, show: show,
		purpose: usagePurpose(ctx), outcome: FetchDownloaded, withheld: withheld, afterEviction: evictedRefetch(ctx),
	}
}

// credentialLike matches a name that is a link or carries a query or
// credential parameter: such a name is never recorded.
var credentialLike = regexp.MustCompile(`(?i)://|\?\S*=|(^|[\s&;?])(api_?key|passkey|pass(word)?|token|auth(key)?|sig(nature)?|key|uid|user|r|i)=`)

// recordedReleaseID keeps the id this client derives from the release's
// GUID, and stores any other id hashed (unsalted, so the same id always
// gives the same value): a caller's id may be a GUID or a link.
func recordedReleaseID(indexer string, r core.Release) string {
	if r.ID == "" || r.GUID != "" && r.ID == releaseID(indexer, r.GUID, "") {
		return r.ID
	}
	return "h:" + releaseID(indexer, r.ID, "")
}

// finishFetchRecord queues the record after the caller has its bytes. It
// never waits: a full queue drops the record and counts the gap.
func (c *Client) finishFetchRecord(rec *fetchRecord, err error) {
	if rec == nil || rec.requests == 0 {
		return
	}
	if rec.withheld {
		c.cacheWriter.fetches.withheld.Add(1)
	}
	rec.downloaded()
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		rec.status = apiErr.HTTPStatus
	}
	var limited *RateLimitError
	var rejected *vault.RejectedError
	rec.mu.Lock()
	switch {
	case err == nil, strings.HasPrefix(rec.outcome, fetchRejected): // downloaded, or the vault's verdict
	case errors.As(err, &rejected):
		rec.outcome = fetchRejected + rejected.Reason
	case errors.Is(err, core.ErrNotMediaFile):
		rec.outcome = FetchNotMedia
	case errors.As(err, &limited) || errors.Is(err, core.ErrBudgetExhausted):
		rec.outcome = FetchRateLimited
	case errors.Is(err, core.ErrSourceAuth):
		rec.outcome = FetchAuthRefused
	case apiErr != nil && apiErr.DocumentCode != 0:
		rec.outcome = FetchIndexerErr
	case rec.outcome != FetchDownloaded: // not an NZB
	case errors.Is(err, context.DeadlineExceeded):
		rec.outcome = FetchTimeout
	case rec.status != 0:
		rec.outcome = FetchHTTPError
	default:
		rec.outcome = FetchFailed
	}
	rec.mu.Unlock()
	c.cacheWriter.fetches.add(c.cacheWriter.db, fetchLogItem{rec: rec})
}

// settleFetchRecord notes the vault's answer to storing the download, at
// once or later from the payload writer.
func (c *Client) settleFetchRecord(ctx context.Context, key vault.Key, err error) {
	rec := fetchRecordFrom(ctx)
	if rec == nil || c.cacheWriter == nil {
		return
	}
	var rejected *vault.RejectedError
	rec.mu.Lock()
	switch {
	case errors.As(err, &rejected):
		rec.vaultKey, rec.outcome = string(rejected.Key), fetchRejected+rejected.Reason
	case errors.Is(err, core.ErrNotMediaFile):
		// The verdict holds whether or not the rejected copy is kept; the key
		// follows once it is.
		rec.outcome = fetchRejected + vault.RejectExecutable
	case errors.Is(err, nzb.ErrTooManyMissingPieces):
		rec.outcome = fetchRejected + vault.RejectSparse
	case err == nil:
		rec.vaultKey = string(key)
	}
	update := rec.written
	rec.mu.Unlock()
	if update {
		c.cacheWriter.fetches.add(c.cacheWriter.db, fetchLogItem{rec: rec, update: true})
	}
}

type fetchLogItem struct {
	rec    *fetchRecord
	update bool // the row exists: write the vault's late answer
}

// fetchLog writes fetch records in the background, in order.
type fetchLog struct {
	mu       sync.Mutex
	queue    []fetchLogItem
	idle     chan struct{} // open while the writer runs
	ctx      context.Context
	cancel   context.CancelFunc // stops the writer when closing runs out of time
	closed   bool
	dropped  atomic.Int64
	withheld atomic.Int64 // names not recorded because they looked like links or credentials
	// write is writeFetches; tests replace it.
	write func(context.Context, *sql.DB, []fetchLogItem) error
}

// fetchLogCancelWait bounds the wait for a cancelled write at shutdown.
const fetchLogCancelWait = 2 * time.Second

func (l *fetchLog) add(db *sql.DB, item fetchLogItem) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || len(l.queue) >= fetchLogQueueLimit {
		l.dropped.Add(1)
		return
	}
	l.queue = append(l.queue, item)
	if l.ctx == nil {
		l.ctx, l.cancel = context.WithCancel(context.Background())
	}
	if l.idle == nil {
		l.idle = make(chan struct{})
		go l.run(l.ctx, db, l.idle)
	}
}

func (l *fetchLog) run(ctx context.Context, db *sql.DB, idle chan struct{}) {
	for {
		l.mu.Lock()
		if ctx.Err() != nil { // closing ran out of time: what is left is dropped
			l.dropped.Add(int64(len(l.queue)))
			l.queue = nil
		}
		if len(l.queue) == 0 {
			l.queue = nil // release the drained array
			l.idle = nil
			close(idle)
			l.mu.Unlock()
			return
		}
		batch := l.queue[:min(len(l.queue), fetchLogBatch):min(len(l.queue), fetchLogBatch)]
		l.queue = l.queue[len(batch):]
		write := l.write
		l.mu.Unlock()
		if write == nil {
			write = writeFetches
		}
		wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := store.RetryWrite(wctx, 5*time.Second, func(ctx context.Context) error { return write(ctx, db, batch) })
		cancel()
		if err != nil {
			l.dropped.Add(int64(len(batch)))
			slog.Warn("newznab fetch record write unfinished", "records", len(batch))
		}
		clear(batch) // the queue no longer holds these records
	}
}

// close waits until the queue is written or the deadline passes; then it
// cancels the write in progress, drops what is left and waits at most
// fetchLogCancelWait for the writer to stop.
func (l *fetchLog) close(deadline <-chan time.Time) {
	l.mu.Lock()
	l.closed = true
	idle, cancel := l.idle, l.cancel
	l.mu.Unlock()
	if idle == nil {
		return
	}
	select {
	case <-idle:
	case <-deadline:
		cancel()
		select {
		case <-idle:
		case <-time.After(fetchLogCancelWait):
		}
	}
}

func writeFetches(ctx context.Context, db *sql.DB, batch []fetchLogItem) error {
	done, err := store.BackgroundWrite(ctx, db)
	if err != nil {
		return err
	}
	defer done()
	tx, finish, err := store.BeginJoinedTx(ctx, db)
	if err != nil {
		return err
	}
	defer finish()
	for _, item := range batch {
		r := item.rec
		r.mu.Lock()
		outcome, key := r.outcome, r.vaultKey
		r.written = true
		r.mu.Unlock()
		if item.update {
			_, err = tx.ExecContext(ctx, `UPDATE newznab_fetches SET outcome=?,vault_key=? WHERE id=?`, outcome, key, r.id)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO newznab_fetches(id,fetched_at,duration_ms,indexer_id,release_id,link_alias,name,size,title_key,show_key,purpose,requests,outcome,status,vault_key,after_eviction)
				VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`,
				r.id, r.at.UnixMilli(), r.duration.Milliseconds(), r.indexerID, r.releaseID, r.linkAlias, r.name, r.size,
				int64(r.title), int64(r.show), r.purpose, r.requests, outcome, r.status, key, flag(r.afterEviction))
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// FetchRecord is one NZB download from an indexer.
type FetchRecord struct {
	ID         string         `json:"id"`
	At         time.Time      `json:"at"`
	DurationMS int64          `json:"durationMs"`
	IndexerID  string         `json:"indexerId"`
	ReleaseID  string         `json:"releaseId"`
	LinkAlias  string         `json:"linkAlias,omitempty"`
	Name       string         `json:"name"`
	Size       int64          `json:"size"`
	TitleKey   core.RatingKey `json:"titleKey,omitempty"`
	ShowKey    core.RatingKey `json:"showKey,omitempty"`
	Purpose    string         `json:"purpose"`
	Requests   int            `json:"requests"`
	Outcome    string         `json:"outcome"`
	Status     int            `json:"status,omitempty"`
	VaultKey   string         `json:"vaultKey,omitempty"`
	// AfterEviction marks a download made again because the vault's size
	// cap had evicted the stored copy.
	AfterEviction bool `json:"afterEviction,omitempty"`
}

// FetchQuery selects fetch records, newest first.
type FetchQuery struct {
	Limit     int
	Cursor    string // from the previous page
	IndexerID string
	Title     core.RatingKey // the title or its show
	VaultKey  string
}

// FetchPage is one page of fetch records. Dropped counts records this
// process could not write (a gap in the record), since it started.
type FetchPage struct {
	Fetches []FetchRecord `json:"fetches"`
	Next    string        `json:"next,omitempty"`
	Dropped int64         `json:"dropped"`
	// Withheld counts names this process did not record because they
	// looked like links or carried credentials.
	Withheld int64 `json:"withheld"`
}

// ErrFetchCursor reports a cursor this server did not issue.
var ErrFetchCursor = errors.New("newznab: invalid fetch cursor")

// Fetches reads the fetch record.
func (m *Manager) Fetches(ctx context.Context, q FetchQuery) (FetchPage, error) {
	page := FetchPage{Fetches: []FetchRecord{}}
	if m.opts.cacheWriter != nil {
		page.Dropped = m.opts.cacheWriter.fetches.dropped.Load()
		page.Withheld = m.opts.cacheWriter.fetches.withheld.Load()
	}
	if m.db == nil {
		return page, nil
	}
	limit := min(max(q.Limit, 1), 500)
	where, args := []string{"1=1"}, []any{}
	if q.Cursor != "" {
		at, id, ok := strings.Cut(q.Cursor, ":")
		ms, err := strconv.ParseInt(at, 10, 64)
		if !ok || err != nil || id == "" {
			return page, ErrFetchCursor
		}
		where, args = append(where, "(fetched_at<? OR (fetched_at=? AND id<?))"), append(args, ms, ms, id)
	}
	if q.IndexerID != "" {
		where, args = append(where, "indexer_id=?"), append(args, q.IndexerID)
	}
	if q.Title != 0 {
		where, args = append(where, "(title_key=? OR show_key=?)"), append(args, int64(q.Title), int64(q.Title))
	}
	if q.VaultKey != "" {
		where, args = append(where, "vault_key=?"), append(args, q.VaultKey)
	}
	rows, err := m.db.QueryContext(ctx, `SELECT id,fetched_at,duration_ms,indexer_id,release_id,link_alias,name,size,title_key,show_key,purpose,requests,outcome,status,vault_key,after_eviction
		FROM newznab_fetches WHERE `+strings.Join(where, " AND ")+` ORDER BY fetched_at DESC, id DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var f FetchRecord
		var at int64
		if err := rows.Scan(&f.ID, &at, &f.DurationMS, &f.IndexerID, &f.ReleaseID, &f.LinkAlias, &f.Name, &f.Size, &f.TitleKey, &f.ShowKey, &f.Purpose, &f.Requests, &f.Outcome, &f.Status, &f.VaultKey, &f.AfterEviction); err != nil {
			return page, err
		}
		f.At = time.UnixMilli(at).UTC()
		page.Fetches = append(page.Fetches, f)
	}
	if len(page.Fetches) > limit {
		page.Fetches = page.Fetches[:limit]
		last := page.Fetches[limit-1]
		page.Next = strconv.FormatInt(last.At.UnixMilli(), 10) + ":" + last.ID
	}
	return page, rows.Err()
}

// pruneFetches keeps a year of fetch records, and at most the newest rows.
func pruneFetches(ctx context.Context, db *sql.DB, now time.Time) (int64, error) {
	n, err := store.PruneBatched(ctx, db, `DELETE FROM newznab_fetches WHERE id IN
		(SELECT id FROM newznab_fetches WHERE fetched_at<? ORDER BY fetched_at LIMIT ?)`, now.Add(-fetchRetention).UnixMilli())
	if err != nil {
		return n, err
	}
	// The newest row past the cap, by (time, id): it and everything older go.
	var at int64
	var id string
	err = db.QueryRowContext(ctx, `SELECT fetched_at,id FROM newznab_fetches ORDER BY fetched_at DESC, id DESC LIMIT 1 OFFSET ?`, fetchRetainedRows).Scan(&at, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return n, nil
	}
	if err != nil {
		return n, err
	}
	more, err := store.PruneBatched(ctx, db, `DELETE FROM newznab_fetches WHERE id IN
		(SELECT id FROM newznab_fetches WHERE fetched_at<? OR (fetched_at=? AND id<=?) ORDER BY fetched_at,id LIMIT ?)`, at, at, id)
	return n + more, err
}

func flag(b bool) int {
	if b {
		return 1
	}
	return 0
}
