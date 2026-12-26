package keep

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

var (
	// ErrNotFound is a keep, job or account read that does not exist.
	ErrNotFound = errors.New("keep: not found")
	// ErrStale is a write based on a revision another writer replaced.
	ErrStale = errors.New("keep: changed since it was read")
	// ErrAlreadyKept is an Add with settings that differ from the saved keep.
	ErrAlreadyKept = errors.New("keep: title is already kept with different settings")
	// ErrSlotConflict is an Update to a slot already used by this title and scope.
	ErrSlotConflict = errors.New("keep: title is already kept in that slot")
	// ErrInvalidJob is a job no write may store. Met on a stored job, no
	// claim can ever succeed: for example a job a late publication took
	// over the add cap.
	ErrInvalidJob = errors.New("keep: invalid job")
	// ErrNotLeader is a runner write refused because another node has led
	// since this one took its leadership epoch.
	ErrNotLeader = fmt.Errorf("keep: no longer the cluster leader: %w", ErrStale)
)

// Scope is what a keep covers.
type Scope string

const (
	ScopeTitle Scope = "title" // one film or episode
	ScopeShow  Scope = "show"  // a whole show
)

// AutoSlot is the version slot a Keep press keeps: the automatic version.
const AutoSlot = "auto"

// Keep is one kept title in one slot.
type Keep struct {
	ID              int64
	TitleKey        core.RatingKey
	Scope           Scope
	Slot            string
	Profile         string
	Monitor         json.RawMessage
	TargetProviders []string
	Revision        int64
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Reason is why a title is kept.
type Reason struct {
	Reason string // e.g. "owner"
	Source string // who or what asked, when it matters
}

// Hold is one release Ether chose, shared by every keep it fills.
type Hold struct {
	ID         int64
	ReleaseID  string
	Protocol   string
	ContentKey string
	Size       int64
	Selections []Selection
	VaultKey   string
	Name       string
	CreatedAt  time.Time
	VerifiedAt time.Time
}

// BoundBy is what made a hold a keep's current choice.
type BoundBy string

const (
	BoundByAdd      BoundBy = "add"      // a verified add at keep time
	BoundByPick     BoundBy = "pick"     // an interactive choice, distinct from a strict pin
	BoundByMatch    BoundBy = "match"    // an item already on an account
	BoundByDelivery BoundBy = "delivery" // it played
)

// Binding is a keep's current hold for one title: the kept title, or an
// episode of a kept show.
type Binding struct {
	KeepID          int64
	TitleKey        core.RatingKey
	HoldID          int64 // zero while unbound
	KeepRevision    int64
	Revision        int64
	HistoryRevision int64
	RecentLosses    []time.Time
	PutBacks        int
	FilePath        string
	FileSize        int64
	BoundBy         BoundBy
	BoundAt         time.Time
}

// Origin is how a route came to hold a release.
type Origin string

const (
	OriginAdded   Origin = "added"   // Ether added it
	OriginMatched Origin = "matched" // it was already on the account: never removed
	OriginServed  Origin = "served"  // a service without account items serves it
)

// Route is one provider account holding or serving a hold.
// Provider aliases with the same AccountFP count as one place holding a file.
type Route struct {
	HoldID         int64
	ProviderID     string
	AccountFP      string
	Selection      Selection
	ItemID         string
	Origin         Origin
	Status         RouteStatus
	Misses         int
	SeenGeneration int64
	SeenAt         time.Time
	UpdatedAt      time.Time
}

// AccountRead is the last complete reads of one account's list.
type AccountRead struct {
	ProviderID         string
	AccountFP          string
	Generation         int64
	CompleteAt         time.Time
	PreviousCompleteAt time.Time
	AttemptedAt        time.Time
	Items              int
	UpdatedAt          time.Time
}

// JobKind is what a job does.
type JobKind string

const (
	JobAdd     JobKind = "add"
	JobRetry   JobKind = "retry"
	JobPutBack JobKind = "put-back"
)

// JobStatus is where a job is in its run.
type JobStatus string

const (
	JobQueued    JobStatus = "queued"
	JobRunning   JobStatus = "running"
	JobParked    JobStatus = "waiting" // until WaitUntil
	JobDone      JobStatus = "done"
	JobFailed    JobStatus = "failed"
	JobCancelled JobStatus = "cancelled"
)

// Job is the work for a keep, with its persisted progress.
type Job struct {
	ID              int64
	KeepID          int64
	TitleKey        core.RatingKey
	KeepRevision    int64
	BindingRevision int64
	Batch           string // presses made together, for the progress count
	Kind            JobKind
	Status          JobStatus
	Outcome         JobOutcome
	Reason          string
	Adds            int // adds sent, against the per-job cap
	Tried           int // releases tried
	Attempts        []Attempt
	RetryAt         time.Time
	OwnerNode       string
	LeaseUntil      time.Time
	ResumeRelease   string
	WaitUntil       time.Time
	WaitingSince    time.Time
	// Park says why a passive wait (WaitUntil == Passive) waits: ParkEvidence
	// or ParkPermanent. It is empty for every other job.
	Park string
	// Coverage names the Keep source refusals the last verdict was reached
	// under (core.ValidKeepCoverage); empty when the search missed none.
	Coverage  string
	Revision  int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Progress is a batch's persisted counts.
type Progress struct {
	Total, Finished, Adds int
}

// Store reads and writes the keep tables.
type Store struct {
	pool    *sql.DB
	db      querier
	now     func() time.Time
	changes *changeHook
	// quiet marks the runner's own view inside Advance: its claims,
	// renewals and results announce no change.
	quiet bool
	// clock, when set, replaces the database clock (SetDatabaseClock).
	clock func(context.Context) (time.Time, error)
	// stepAt is the clock Advance gave the runner's step. A deadline the
	// step set after it but that the write's own clock has reached (the
	// fencing and publication took that long) is stored just after the
	// write instead, so a cooldown is never stored already due.
	stepAt time.Time
	// leader and epoch fence the runner's recoveries and the dispatch
	// gates (AsLeader).
	leader string
	epoch  int64
}

// changeHook is shared by a store and its transaction views.
type changeHook struct {
	mu    sync.Mutex
	local []*func(context.Context)
	inTx  []*func(context.Context, *sql.Tx) error
}

// NewStore is a Store on db. now may be nil (time.Now).
func NewStore(db *sql.DB, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{pool: db, db: db, now: now, changes: &changeHook{}}
}

// A change is a committed write that creates, replaces, invalidates or
// reschedules work: a keep, Unkeep, settings, a job added, superseded or
// updated, a binding, a rekey or a publication outside the runner. The
// runner's own claims, renewals and results are not changes.

// OnChange adds fn to the functions called after a committed change, on the
// writer's goroutine; it must not block. The returned function removes it.
func (s *Store) OnChange(fn func(context.Context)) (remove func()) {
	return subscribe(&s.changes.mu, &s.changes.local, fn)
}

// OnChangeTx adds fn to the functions called inside the transaction of
// every change, before it commits. An error from fn fails the write, so
// whatever fn queues on the transaction commits with the change or not at
// all. The returned function removes it.
func (s *Store) OnChangeTx(fn func(context.Context, *sql.Tx) error) (remove func()) {
	return subscribe(&s.changes.mu, &s.changes.inTx, fn)
}

func subscribe[F any](mu *sync.Mutex, list *[]*F, fn F) func() {
	p := &fn
	mu.Lock()
	*list = append(slices.Clone(*list), p)
	mu.Unlock()
	return func() {
		mu.Lock()
		*list = slices.DeleteFunc(slices.Clone(*list), func(q *F) bool { return q == p })
		mu.Unlock()
	}
}

func (h *changeHook) snapshot() ([]*func(context.Context), []*func(context.Context, *sql.Tx) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.local, h.inTx
}

// Changed reports a committed change to the OnChange functions. Callers
// that wrote through WithTx call it after their own commit; the store's
// methods call it themselves.
func (s *Store) Changed(ctx context.Context) {
	local, _ := s.changes.snapshot()
	for _, fn := range local {
		(*fn)(ctx)
	}
}

// notify runs the OnChangeTx functions inside a change's transaction. In a
// caller's transaction (WithTx) it runs on that transaction, which then
// carries the notification to its commit.
func (s *Store) notify(ctx context.Context, tx *sql.Tx) error {
	if s.quiet {
		return nil
	}
	_, inTx := s.changes.snapshot()
	for _, fn := range inTx {
		if err := (*fn)(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}

// wake calls Changed after a method's own commit. Inside a caller's
// transaction nothing is committed yet, so the caller reports it.
func (s *Store) wake(ctx context.Context) {
	if _, inTx := s.db.(*sql.Tx); !inTx && !s.quiet {
		s.Changed(ctx)
	}
}

// DatabaseTime is the shared clock for lease deadlines and inventory reads.
// Every comparison with the database clock goes through it.
func (s *Store) DatabaseTime(ctx context.Context) (time.Time, error) {
	if s.clock != nil {
		return s.clock(ctx)
	}
	n, err := store.ClockMillis(ctx, store.DialectOf(s.pool), s.db)
	return fromMS(n), err
}

// clockSQL is the database time for one statement: the database's own
// clock as an SQL expression, or the clock SetDatabaseClock set as an
// argument.
func (s *Store) clockSQL(ctx context.Context) (string, []any, error) {
	if s.clock == nil {
		return store.ClockMillisSQL(store.DialectOf(s.pool)), nil, nil
	}
	at, err := s.clock(ctx)
	if err != nil {
		return "", nil, err
	}
	return `CAST(? AS BIGINT)`, []any{ms(at)}, nil
}

// SetDatabaseClock replaces the database clock of s and of every view made
// from it later, for tests. Production reads the database.
func (s *Store) SetDatabaseClock(clock func(context.Context) (time.Time, error)) {
	s.clock = clock
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v)
}

type querier interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const keepColumns = `id,title_key,scope,slot,profile,monitor,target_providers,revision,created_at,updated_at`

func scanKeep(row interface{ Scan(...any) error }) (Keep, error) {
	var k Keep
	var monitor, targets string
	var created, updated int64
	err := row.Scan(&k.ID, &k.TitleKey, &k.Scope, &k.Slot, &k.Profile, &monitor, &targets, &k.Revision, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Keep{}, ErrNotFound
	}
	if err != nil {
		return Keep{}, err
	}
	k.Monitor = json.RawMessage(monitor)
	if err := json.Unmarshal([]byte(targets), &k.TargetProviders); err != nil {
		return Keep{}, fmt.Errorf("keep %d: target providers: %w", k.ID, err)
	}
	k.CreatedAt, k.UpdatedAt = fromMS(created), fromMS(updated)
	return k, nil
}

func encodeKeep(k Keep) (monitor, targets string, err error) {
	monitor = "{}"
	if len(k.Monitor) > 0 {
		if !json.Valid(k.Monitor) {
			return "", "", fmt.Errorf("keep: monitor is not JSON")
		}
		monitor = string(k.Monitor)
	}
	t, err := json.Marshal(nonNil(k.TargetProviders))
	if err != nil {
		return "", "", err
	}
	return monitor, string(t), nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Add takes the parent lock even on conflict. A concurrent last removal
// either waits or finishes first, in which case this inserts a new keep.
// ErrAlreadyKept is returned before adding a reason if the settings differ.
func (s *Store) Add(ctx context.Context, k Keep, r Reason) (Keep, error) {
	return s.add(ctx, k, r, "")
}

// A nonempty batch is a Keep press. Its settings are defaults for creation,
// and it schedules work only when we create the title row.
func (s *Store) add(ctx context.Context, k Keep, r Reason, batch string) (Keep, error) {
	if k.TitleKey == 0 || !validReason(r.Reason) {
		return Keep{}, fmt.Errorf("keep: missing title or invalid reason")
	}
	if k.Scope == "" {
		k.Scope = ScopeTitle
	}
	switch kind := k.TitleKey.Kind(); k.Scope {
	case ScopeTitle:
		if kind != core.KindMovie && kind != core.KindEpisode {
			return Keep{}, fmt.Errorf("keep: expected a film or episode")
		}
	case ScopeShow:
		if kind != core.KindShow {
			return Keep{}, fmt.Errorf("keep: expected a show")
		}
	default:
		return Keep{}, fmt.Errorf("keep: invalid scope")
	}
	if k.Slot == "" {
		k.Slot = AutoSlot
	}
	monitor, targets, err := encodeKeep(k)
	if err != nil {
		return Keep{}, err
	}
	now := ms(s.now())
	var out Keep
	err = s.tx(ctx, func(tx *sql.Tx) error {
		got, err := scanKeep(tx.QueryRowContext(ctx, `INSERT INTO keep_titles(title_key,scope,slot,profile,monitor,target_providers,revision,created_at,updated_at)
VALUES(?,?,?,?,?,?,1,?,?) ON CONFLICT(title_key,scope,slot) DO UPDATE SET slot=excluded.slot RETURNING `+keepColumns,
			int64(k.TitleKey), k.Scope, k.Slot, k.Profile, monitor, targets, now, now))
		if err != nil {
			return err
		}
		if batch == "" && (got.Profile != k.Profile || !sameMonitor(got.Monitor, monitor) || !slices.Equal(got.TargetProviders, k.TargetProviders)) {
			return ErrAlreadyKept
		}
		if got.Scope == ScopeTitle {
			res, err := tx.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) VALUES(?,?) ON CONFLICT DO NOTHING`, got.ID, got.TitleKey)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n > 0 && batch != "" {
				// The press is one change: its notification is sent once, below.
				in := s.WithTx(tx)
				in.quiet = true
				if _, err := in.AddJob(ctx, Job{KeepID: got.ID, Kind: JobAdd, Batch: batch}); err != nil {
					return err
				}
			}
		}
		out = got
		if err := insertReason(ctx, tx, got.ID, r, now); err != nil {
			return err
		}
		return s.notify(ctx, tx)
	})
	if err == nil {
		s.wake(ctx)
	}
	return out, err
}

func sameMonitor(saved json.RawMessage, requested string) bool {
	var savedJSON, requestedJSON bytes.Buffer
	if json.Compact(&savedJSON, saved) != nil || json.Compact(&requestedJSON, []byte(requested)) != nil {
		return false
	}
	return bytes.Equal(savedJSON.Bytes(), requestedJSON.Bytes())
}

// A second principal needs no profile lookup. Lock the same parent as
// RemoveReason, so a concurrent last removal cannot strand this reason.
func (s *Store) addExisting(ctx context.Context, k Keep, r Reason) (Keep, error) {
	var existing Keep
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		existing, err = scanKeep(tx.QueryRowContext(ctx, `UPDATE keep_titles SET revision=revision
 WHERE title_key=? AND scope=? AND slot=? RETURNING `+keepColumns, k.TitleKey, k.Scope, k.Slot))
		if err != nil {
			return err
		}
		return insertReason(ctx, tx, existing.ID, r, ms(s.now()))
	})
	return existing, err
}

func insertReason(ctx context.Context, tx *sql.Tx, id int64, r Reason, now int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, id, r.Reason, r.Source, now)
	return err
}

func (k Keep) covers(title core.RatingKey) bool {
	if k.Scope == ScopeShow {
		// Allocated keys do not encode ancestry. The caller must verify
		// those relationships against the catalogue.
		return k.TitleKey.Kind() == core.KindShow && title.Kind() == core.KindEpisode &&
			(title.Allocated() || k.TitleKey.Allocated() || title.TMDB() == k.TitleKey.TMDB())
	}
	return title != 0 && title == k.TitleKey
}

func validReason(reason string) bool {
	return reason == "owner" || reason == "list" || reason == "monitor" || reason == "request"
}

// RemoveReason drops the keep with its last reason. Only its former
// holds are candidates for cleanup. Provider items are never touched.
func (s *Store) RemoveReason(ctx context.Context, id int64, r Reason) (bool, error) {
	if !validReason(r.Reason) {
		return false, fmt.Errorf("keep: unknown reason")
	}
	removed := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE keep_titles SET revision=revision WHERE id=?`, id); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM keep_reasons WHERE keep_id=? AND reason=? AND source=?`, id, r.Reason, r.Source)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		var left int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_reasons WHERE keep_id=?`, id).Scan(&left); err != nil {
			return err
		}
		if left > 0 {
			return nil
		}
		// Lock the rows the cascade will visit before locking any hold.
		if store.DialectOf(s.pool) == store.Postgres {
			if _, err := s.WithTx(tx).lockIDs(ctx, `SELECT id FROM keep_jobs WHERE keep_id=?`, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `SELECT title_key FROM keep_bindings WHERE keep_id=? ORDER BY title_key FOR UPDATE`, id); err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT hold_id FROM keep_bindings WHERE keep_id=? AND hold_id IS NOT NULL ORDER BY hold_id`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		var ids []int64
		for rows.Next() {
			var h int64
			if err := rows.Scan(&h); err != nil {
				return err
			}
			ids = append(ids, h)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, h := range ids {
			if _, err := tx.ExecContext(ctx, `UPDATE keep_holds SET name=name WHERE id=?`, h); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM keep_titles WHERE id=?`, id); err != nil {
			return err
		}
		for _, h := range ids {
			if err := removeUnused(ctx, tx, h); err != nil {
				return err
			}
		}
		removed = true
		return s.notify(ctx, tx)
	})
	if removed && err == nil {
		s.wake(ctx)
	}
	return removed && err == nil, err
}

// Get returns keep id.
func (s *Store) Get(ctx context.Context, id int64) (Keep, error) {
	return scanKeep(s.db.QueryRowContext(ctx, `SELECT `+keepColumns+` FROM keep_titles WHERE id=?`, id))
}

// Find returns the keep for a title, scope and slot.
func (s *Store) Find(ctx context.Context, title core.RatingKey, scope Scope, slot string) (Keep, error) {
	return scanKeep(s.db.QueryRowContext(ctx, `SELECT `+keepColumns+` FROM keep_titles WHERE title_key=? AND scope=? AND slot=?`,
		int64(title), string(scope), slot))
}

// List returns every keep, oldest first.
func (s *Store) List(ctx context.Context) ([]Keep, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+keepColumns+` FROM keep_titles ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Keep
	for rows.Next() {
		k, err := scanKeep(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// Reasons returns why keep id is kept.
func (s *Store) Reasons(ctx context.Context, id int64) ([]Reason, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT reason,source FROM keep_reasons WHERE keep_id=? ORDER BY reason,source`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Reason
	for rows.Next() {
		var r Reason
		if err := rows.Scan(&r.Reason, &r.Source); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Update writes k's settings if k.Revision is
// still current, and returns k with its new revision. A writer holding an
// older revision gets ErrStale.
func (s *Store) Update(ctx context.Context, k Keep) (Keep, error) {
	if k.Slot == "" {
		return Keep{}, fmt.Errorf("keep: empty slot")
	}
	monitor, targets, err := encodeKeep(k)
	if err != nil {
		return Keep{}, err
	}
	now := s.now()
	err = s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		res, err := tx.ExecContext(ctx, `UPDATE keep_titles SET slot=?,profile=?,monitor=?,target_providers=?,revision=revision+1,updated_at=?
WHERE id=? AND revision=?`, k.Slot, k.Profile, monitor, targets, ms(now), k.ID, k.Revision)
		if err != nil {
			var pgErr *pgconn.PgError
			var sqliteErr *sqlite.Error
			// Slot is the only part of a unique key this statement can change.
			if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "keep_titles_title_key_scope_slot_key" ||
				errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
				return ErrSlotConflict
			}
			return err
		}
		if err := st.revisionCheck(ctx, res, `SELECT 1 FROM keep_titles WHERE id=?`, k.ID); err != nil {
			return err
		}
		// Settings come first in the lock order; then the parks they free.
		ids, err := st.lockParked(ctx, releaseKeep, k.ID)
		if err != nil {
			return err
		}
		if _, err := st.byIDs(ctx, releaseSQL, ids); err != nil {
			return err
		}
		return s.notify(ctx, tx)
	})
	if err != nil {
		return Keep{}, err
	}
	k.Revision++
	k.UpdatedAt = fromMS(ms(now))
	s.wake(ctx)
	return k, nil
}

// revisionCheck turns an update that matched no row into ErrStale (the row
// exists) or ErrNotFound.
func (s *Store) revisionCheck(ctx context.Context, res sql.Result, exists string, id int64) error {
	n, err := res.RowsAffected()
	if err != nil || n > 0 {
		return err
	}
	var one int
	switch err := s.db.QueryRowContext(ctx, exists, id).Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return err
	}
	return ErrStale
}

// Routes returns only the current accounts' routes for deriving title state.
func (s *Store) Routes(ctx context.Context, holdID int64, accounts map[string]string) ([]Route, error) {
	all, err := s.AllRoutes(ctx, holdID)
	if err != nil {
		return nil, err
	}
	current := all[:0]
	for _, r := range all {
		if accounts[r.ProviderID] == r.AccountFP {
			current = append(current, r)
		}
	}
	return current, nil
}

// AllRoutes includes former accounts for inventory and backup.
func (s *Store) AllRoutes(ctx context.Context, holdID int64) ([]Route, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT hold_id,provider_id,account_fp,selection,item_id,origin,status,misses,seen_generation,seen_at,updated_at FROM keep_routes WHERE hold_id=? ORDER BY provider_id,account_fp,item_id`, holdID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Route
	for rows.Next() {
		r, err := scanRoute(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func scanRoute(row interface{ Scan(...any) error }) (Route, error) {
	var r Route
	var seen, updated int64
	var selection string
	err := row.Scan(&r.HoldID, &r.ProviderID, &r.AccountFP, &selection, &r.ItemID, &r.Origin, &r.Status, &r.Misses, &r.SeenGeneration, &seen, &updated)
	if err == nil {
		err = json.Unmarshal([]byte(selection), &r.Selection)
	}
	r.SeenAt, r.UpdatedAt = fromMS(seen), fromMS(updated)
	return r, err
}

// AccountRead returns an account's read bookkeeping.
func (s *Store) AccountRead(ctx context.Context, provider, fp string) (AccountRead, error) {
	var a AccountRead
	var complete, previous, attempted, updated int64
	err := s.db.QueryRowContext(ctx, `SELECT provider_id,account_fp,generation,complete_at,previous_complete_at,attempted_at,items,updated_at FROM keep_account_reads WHERE provider_id=? AND account_fp=?`, provider, fp).
		Scan(&a.ProviderID, &a.AccountFP, &a.Generation, &complete, &previous, &attempted, &a.Items, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return AccountRead{}, ErrNotFound
	}
	a.CompleteAt, a.PreviousCompleteAt, a.AttemptedAt, a.UpdatedAt = fromMS(complete), fromMS(previous), fromMS(attempted), fromMS(updated)
	return a, err
}

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	if tx, ok := s.db.(*sql.Tx); ok {
		return fn(tx)
	}
	tx, err := s.pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// WithTx uses the caller's transaction for all reads and writes. The caller
// must roll back on error except for a spent add refused by Publish.
func (s *Store) WithTx(tx *sql.Tx) *Store {
	v := *s
	v.db = tx
	return &v
}

func lockKeep(ctx context.Context, tx *sql.Tx, id int64) (Keep, error) {
	return scanKeep(tx.QueryRowContext(ctx, `UPDATE keep_titles SET revision=revision WHERE id=? RETURNING `+keepColumns, id))
}
