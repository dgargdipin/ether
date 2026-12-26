package keep

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A dispatch is Keep's own record of one add it authorized: written before
// the request can leave, so a crash, a lost receipt or a new leader still
// knows that this account may hold this content because of Keep. While it
// is open no second add of the same content goes to the same account. It is
// removed when its outcome is settled; the table holds open rows only.
type Dispatch struct {
	ID string // random, assigned by BeginDispatch
	// Unreadable: a page read (DueDispatches, TitleDispatches) met a stored value that does not convert (see
	// errUnreadable); that field is zero, Selected is empty, every other
	// field is as stored. It cannot be settled; DeferDispatch moves it.
	Unreadable bool

	// Where: Keep's account fingerprint, and the account as the debrid
	// claims record names it.
	ProviderID, ProviderKind, AccountFP, CredentialFP string
	// What: the lower-case v1 info hash, and the canonical selection ("" for
	// the default one). One open row per account and content, whatever the
	// selection.
	ContentKey, Selection  string
	ReleaseID, ReleaseName string
	ReleaseSize            int64
	Private                bool
	Target                 string // the file target of an episode add
	Purpose                string // keep-new or restore
	CachedOnly, Backup     bool

	// Who: the job, as plain values (no cascade: the record outlives an
	// Unkeep), and the request's claim on this installation.
	JobID              int64
	KeepID             int64
	TitleKey           core.RatingKey
	ClaimID, InstallID string
	Node               string
	Epoch              int64

	State            string
	Charged          bool // the send was counted in the job's adds
	ItemKind, ItemID string
	QueueID          string
	Selected         []string // the exact file IDs of the last selection
	SelectCount      int

	AuthorizedAt time.Time // database time
	ReadAt       time.Time // when its next account reading is due
	UpdatedAt    time.Time
}

// Dispatch states. Every row is open: closing removes it.
const (
	DispatchAuthorized  = "authorized"   // the add may have left
	DispatchSelecting   = "selecting"    // the item is known; a file selection may have left
	DispatchResumeReady = "resume-ready" // a fresh reading proved a selection is still needed
	DispatchPending     = "pending"      // our item is on the account, not yet usable
)

const (
	// DispatchReadAfter is how long after the latest send an account reading
	// must start before it can show that nothing of the add arrived.
	DispatchReadAfter = 60 * time.Second
	// MaxSelections bounds the file selections one dispatch may send, across
	// restarts.
	MaxSelections = 2
	// DispatchSendBound is the longest an authorized add or file selection
	// can take to leave (the debrid provider timeout): its effect can show
	// in a reading begun DispatchReadAfter after that.
	DispatchSendBound = core.DebridProviderTimeout
)

var (
	// ErrDispatchOpen refuses an add while another is open for the same
	// account and content.
	ErrDispatchOpen = errors.New("keep: an add of this content to this account is open")
	// ErrSendsSpent refuses an add once the job's sends, counted and
	// reserved, reach MaxAdds.
	ErrSendsSpent = errors.New("keep: the job has no add left")
	// ErrSelectionsSpent refuses a selection past MaxSelections.
	ErrSelectionsSpent = errors.New("keep: the dispatch has no file selection left")
	// ErrTitleAddOpen refuses an add while an add of the same title, by this
	// job or an earlier job of the title, is open for other content or on
	// another account: that add is settled first.
	ErrTitleAddOpen = fmt.Errorf("keep: another add for this title is open: %w", ErrDispatchOpen)
	// errNoTime refuses an authorization stamp of zero: such a row would
	// have no earliest deciding reading.
	errNoTime = errors.New("keep: no database time to authorize an add")
)

const dispatchColumns = `dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,selection,release_id,release_name,release_size,private,target,purpose,cached_only,backup,job_id,keep_id,title_key,claim_id,install_id,node,epoch,state,charged,item_kind,item_id,queue_id,selected,select_count,authorized_at,read_at,updated_at`

func scanDispatch(row interface{ Scan(...any) error }) (Dispatch, error) {
	var d Dispatch
	var selected string
	var authorized, read, updated int64
	var bad bool
	err := row.Scan(cell(&d.ID, &bad), cell(&d.ProviderID, &bad), cell(&d.ProviderKind, &bad), cell(&d.AccountFP, &bad), cell(&d.CredentialFP, &bad), cell(&d.ContentKey, &bad),
		cell(&d.Selection, &bad), cell(&d.ReleaseID, &bad), cell(&d.ReleaseName, &bad), cell(&d.ReleaseSize, &bad), cell(&d.Private, &bad), cell(&d.Target, &bad),
		cell(&d.Purpose, &bad), cell(&d.CachedOnly, &bad), cell(&d.Backup, &bad), cell(&d.JobID, &bad), cell(&d.KeepID, &bad), cell(&d.TitleKey, &bad),
		cell(&d.ClaimID, &bad), cell(&d.InstallID, &bad), cell(&d.Node, &bad), cell(&d.Epoch, &bad), cell(&d.State, &bad), cell(&d.Charged, &bad),
		cell(&d.ItemKind, &bad), cell(&d.ItemID, &bad), cell(&d.QueueID, &bad), cell(&selected, &bad), cell(&d.SelectCount, &bad),
		cell(&authorized, &bad), cell(&read, &bad), cell(&updated, &bad))
	if errors.Is(err, sql.ErrNoRows) {
		return Dispatch{}, ErrNotFound
	}
	if err != nil {
		return Dispatch{}, err
	}
	d.AuthorizedAt, d.ReadAt, d.UpdatedAt = fromMS(authorized), fromMS(read), fromMS(updated)
	if !bad && json.Unmarshal([]byte(selected), &d.Selected) != nil {
		bad = true
	}
	if bad {
		d.Selected, d.Unreadable = nil, true
		return d, errUnreadable
	}
	return d, nil
}

// errUnreadable is a dispatch row with a stored value that does not convert
// to its field: a flag other than 0 or 1, a non-integer number column, a
// selection that is not a JSON list of IDs.
var errUnreadable = errors.New("keep: unreadable dispatch row")

// field scans one column of a dispatch row the way database/sql converts it,
// except that a value that does not convert leaves the field zero and marks
// the row instead of failing the scan: no stored value of one row can end a
// page read.
type field[T any] struct {
	v   *T
	bad *bool
}

func cell[T any](v *T, bad *bool) field[T] { return field[T]{v, bad} }

func (f field[T]) Scan(src any) error {
	var n sql.Null[T]
	if err := n.Scan(src); err != nil || !n.Valid {
		*f.bad = true
		return nil
	}
	*f.v = n.V
	return nil
}

// scanPaged is scanDispatch for a page read: an unreadable row comes back
// marked Unreadable instead of ending the page.
func scanPaged(row interface{ Scan(...any) error }) (Dispatch, error) {
	d, err := scanDispatch(row)
	if errors.Is(err, errUnreadable) {
		err = nil
	}
	return d, err
}

// BeginDispatch records d before its add may leave, in one short
// transaction with no provider call, and returns it with its ID. The job
// must be running on d.Node with a live lease, with the settings and choice
// revisions it started with, and must have a send left: MaxAdds counts its
// charged adds and its open uncharged dispatches. A second open add of the
// same content to the same account is refused (ErrDispatchOpen). The lease
// and the leadership are checked again after the insert, which may wait on
// another add of the content, and the row carries that later database
// time. While an add of the job's title is open (TitleDispatches) only the
// same content on the same account gets past to the unique key; anything
// else is refused (ErrTitleAddOpen). Leadership: the epoch of an AsLeader view, else d.Epoch; epoch 0
// only while no node leads (a server without a cluster). It changes no
// job: neither its revision nor its adds.
func (s *Store) BeginDispatch(ctx context.Context, d Dispatch) (Dispatch, error) {
	d.ContentKey = strings.ToLower(d.ContentKey)
	if s.epoch != 0 {
		if s.leader != d.Node || d.Epoch != 0 && d.Epoch != s.epoch {
			return Dispatch{}, ErrNotLeader
		}
		d.Epoch = s.epoch
	}
	if d.Epoch < 0 || !validHash(d.ContentKey) || d.AccountFP == "" || d.CredentialFP == "" || d.ProviderID == "" || d.ProviderKind == "" || d.ClaimID == "" || d.InstallID == "" ||
		d.Node == "" || d.Purpose == "" || d.JobID == 0 || d.ReleaseSize < 0 {
		return Dispatch{}, fmt.Errorf("keep: invalid dispatch")
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return Dispatch{}, err
	}
	d.ID = hex.EncodeToString(id[:])
	d.State, d.Charged, d.ItemKind, d.ItemID, d.QueueID, d.Selected, d.SelectCount = DispatchAuthorized, false, "", "", "", nil, 0
	var out Dispatch
	err := s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		lock := store.ForUpdate(store.DialectOf(s.pool))
		var settings, binding int64
		if err := tx.QueryRowContext(ctx, `SELECT revision FROM keep_titles WHERE id=?`+lock, d.KeepID).Scan(&settings); err != nil {
			return err
		}
		j, err := scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE id=?`+lock, d.JobID))
		if err != nil {
			return err
		}
		if j.KeepID != d.KeepID || j.TitleKey != d.TitleKey {
			return ErrStale
		}
		if err := tx.QueryRowContext(ctx, `SELECT revision FROM keep_bindings WHERE keep_id=? AND title_key=?`+lock, j.KeepID, j.TitleKey).Scan(&binding); err != nil {
			return err
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if j.Status != JobRunning || j.OwnerNode != d.Node || ms(j.LeaseUntil) <= ms(at) || j.KeepRevision != settings || j.BindingRevision != binding {
			return ErrStale
		}
		var reserved int
		if err := tx.QueryRowContext(ctx, reservedSQL, j.ID).Scan(&reserved); err != nil {
			return err
		}
		if j.Adds+reserved >= MaxAdds {
			return ErrSendsSpent
		}
		open, err := st.TitleDispatches(ctx, j.KeepID, j.TitleKey)
		if err != nil {
			return err
		}
		for _, o := range open {
			if o.ContentKey != d.ContentKey || o.AccountFP != d.AccountFP {
				return ErrTitleAddOpen
			}
		}
		var rowID int64
		err = tx.QueryRowContext(ctx, `INSERT INTO keep_dispatches(`+dispatchColumns+`)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'[]',0,?,?,?) ON CONFLICT(content_key,account_fp) DO NOTHING RETURNING id`,
			d.ID, d.ProviderID, d.ProviderKind, d.AccountFP, d.CredentialFP, d.ContentKey, d.Selection, d.ReleaseID, d.ReleaseName, d.ReleaseSize, store.BoolInt(d.Private), d.Target, d.Purpose, store.BoolInt(d.CachedOnly), store.BoolInt(d.Backup),
			d.JobID, d.KeepID, d.TitleKey, d.ClaimID, d.InstallID, d.Node, d.Epoch, d.State, 0, "", "", "", ms(at), ms(at), ms(at)).Scan(&rowID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDispatchOpen
		}
		if err != nil {
			return err
		}
		// The insert may have waited on another add of the content, and the
		// leadership row on another writer. The time that decides the lease
		// and stamps the row is read after the last statement that can
		// wait: the stamp updates only this transaction's own new row and
		// no unique key, so it waits on nothing.
		if err := dispatchLeader(ctx, tx, s.pool, d.Node, d.Epoch); err != nil {
			return err
		}
		if at, err = st.DatabaseTime(ctx); err != nil {
			return err
		}
		if ms(at) <= 0 {
			return errNoTime
		}
		if ms(j.LeaseUntil) <= ms(at) {
			return ErrStale
		}
		out, err = scanDispatch(tx.QueryRowContext(ctx, `UPDATE keep_dispatches SET authorized_at=?,read_at=?,updated_at=? WHERE id=? RETURNING `+dispatchColumns,
			ms(at), ms(at.Add(DispatchReadAfter)), ms(at), rowID))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNotFound) {
		return Dispatch{}, ErrStale
	}
	return out, err
}

// reservedSQL counts a job's open uncharged dispatches, by job ID alone (a
// title re-key changes the job's title key, not the dispatch's copy).
const reservedSQL = `SELECT COUNT(*) FROM keep_dispatches WHERE job_id=? AND charged=0`

// dispatchLeader fences an add: epoch 0 passes only while no node leads.
// On a PostgreSQL cluster each add or settlement briefly locks the
// leadership row, even when checking that epoch 0 may proceed.
func dispatchLeader(ctx context.Context, tx *sql.Tx, pool *sql.DB, node string, epoch int64) error {
	if epoch != 0 {
		return checkLeader(ctx, tx, pool, node, epoch)
	}
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM cluster_leader WHERE id=1`+store.ForUpdate(store.DialectOf(pool))).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err == nil {
		return ErrNotLeader
	}
	return err
}

// BindSelection records, by dispatch ID, the item a file selection is about
// to go to and its exact file IDs. It does not depend on the title still
// being kept. The item cannot change once recorded, a queued dispatch
// has no item to select on, and at most MaxSelections selections are
// recorded across restarts. It is fenced as BeginDispatch is, by the
// leadership of this view (AsLeader), not the epoch the row was begun
// under: epoch 0 only while no node leads. The database time that stamps
// the row is read after the leadership lock. The row's next reading moves,
// never earlier, to DispatchReadAfter after the latest the selection can
// leave (DispatchSendBound). Whether the job's lease and settings still
// allow the selection is the caller's to check.
func (s *Store) BindSelection(ctx context.Context, dispatchID, itemID string, fileIDs []string) (Dispatch, error) {
	if itemID == "" || len(fileIDs) == 0 || slices.Contains(fileIDs, "") {
		return Dispatch{}, fmt.Errorf("keep: invalid selection")
	}
	files, err := json.Marshal(fileIDs)
	if err != nil {
		return Dispatch{}, err
	}
	var out Dispatch
	err = s.tx(ctx, func(tx *sql.Tx) error {
		d, err := scanDispatch(tx.QueryRowContext(ctx, `SELECT `+dispatchColumns+` FROM keep_dispatches WHERE dispatch_id=?`+store.ForUpdate(store.DialectOf(s.pool)), dispatchID))
		if err != nil {
			return err
		}
		if d.ItemID != "" && d.ItemID != itemID || d.QueueID != "" {
			return ErrStale
		}
		if d.SelectCount >= MaxSelections {
			return ErrSelectionsSpent
		}
		if err := dispatchLeader(ctx, tx, s.pool, s.leader, s.epoch); err != nil {
			return err
		}
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		read := max(ms(d.ReadAt), ms(at.Add(DispatchSendBound+DispatchReadAfter)))
		out, err = scanDispatch(tx.QueryRowContext(ctx, `UPDATE keep_dispatches SET item_id=?,selected=?,select_count=select_count+1,state=?,read_at=?,updated_at=? WHERE dispatch_id=? RETURNING `+dispatchColumns,
			itemID, string(files), DispatchSelecting, read, ms(at), dispatchID))
		return err
	})
	return out, err
}

// ItemRef names a provider item as the removal gate knows it
// (debrid.KeepRemoval).
type ItemRef struct {
	// ClaimID is the claim of the add whose own item this is: that add's
	// dispatch does not protect it.
	ClaimID      string
	ProviderID   string
	CredentialFP string // the account as the claims record names it
	InfoHash     string // or empty
	ItemID       string // the provider's item ID, or empty
	QueueID      string // a queue entry ID, or empty: its own namespace
	// OnAccount are the configured providers on the same account;
	// Configured every configured provider, nil when not known. Keep
	// records under a provider that is not configured count for every
	// account.
	OnAccount, Configured []string
	// PossibleAliases are configured providers whose credentials could
	// belong to the item's account. Their matching references also protect it.
	PossibleAliases []string
}

// ProtectAdoption commits the job's reference before the fresh
// debrid.Service.RemovalStarted read. Call once per intended item of the
// same hash, outside the publication transaction. On any error retry
// without publishing. Leaving running ends protection, even on recovery.
func (s *Store) ProtectAdoption(ctx context.Context, j Job, ref ItemRef, removalStarted func(context.Context, string, string, string) (bool, error)) error {
	hash := strings.ToLower(ref.InfoHash)
	if s.db != s.pool || !validHash(hash) || ref.CredentialFP == "" || ref.ItemID == "" || removalStarted == nil {
		return fmt.Errorf("keep: invalid adoption")
	}
	clock, args, err := s.clockSQL(ctx)
	if err != nil {
		return err
	}
	// Renewals can advance the revision while the step runs. Like
	// BeginDispatch, fence on the running lease without changing it.
	if err := changed(s.pool.ExecContext(ctx, `UPDATE keep_jobs SET adopting_hash=?
 WHERE id=? AND status='running' AND owner_node=? AND (adopting_hash='' OR adopting_hash=?) AND lease_until>`+clock,
		append([]any{hash, j.ID, j.OwnerNode, hash}, args...)...)); err != nil {
		return err
	}
	started, err := removalStarted(ctx, ref.CredentialFP, ref.ItemID, hash)
	if err != nil {
		return err
	}
	if started {
		return fmt.Errorf("keep: item removal started")
	}
	return nil
}

// ItemProtected reports whether Keep still needs the item: an open
// dispatch other than the caller's own, or a bound hold's route, names it,
// its queue entry or its content on the account. A running adoption
// protects every copy of the hash, including the caller's own trial.
// Dispatches and routes match by Keep's account fingerprint as read
// through any of its providers, so a removed or renamed alias still counts.
// One indexed read; the caller treats an error as protected.
func (s *Store) ItemProtected(ctx context.Context, ref ItemRef) (bool, error) {
	if ref.ProviderID == "" || slices.Contains(ref.OnAccount, "") || ref.ItemID == "" && ref.QueueID == "" && ref.InfoHash == "" {
		return false, fmt.Errorf("keep: invalid item")
	}
	q, args := itemProtectedSQL(ref)
	var protected bool
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&protected)
	return protected, err
}

// itemProtectedSQL is ItemProtected's statement: each test starts from one
// index (keep_dispatches_item, _queue, the dispatch key,
// keep_routes_by_item, the hold key, keep_jobs_adopting).
func itemProtectedSQL(ref ItemRef) (string, []any) {
	on := append([]string{ref.ProviderID}, ref.OnAccount...)
	possiblyOn := append(slices.Clone(on), ref.PossibleAliases...)
	list := func(ids []string) (string, []any) {
		var args []any
		for _, id := range ids {
			args = append(args, id)
		}
		return `(?` + strings.Repeat(`,?`, len(ids)-1) + `)`, args
	}
	onIn, onArgs := list(on)
	possibleIn, possibleArgs := list(possiblyOn)
	var args []any
	// scope matches a row of table alias t on the account.
	scope := func(t string, credential bool) string {
		q := `(` + t + `.provider_id IN ` + possibleIn + ` OR ` + t + `.account_fp IN (SELECT a.account_fp FROM keep_account_reads a WHERE a.provider_id IN ` + onIn + `)`
		args = append(append(args, possibleArgs...), onArgs...)
		if credential {
			q += ` OR ` + t + `.credential_fp=?`
			args = append(args, ref.CredentialFP)
		}
		switch {
		case ref.Configured == nil:
			q += ` OR 1=1`
		case len(ref.Configured) > 0:
			in, a := list(ref.Configured)
			q += ` OR ` + t + `.provider_id NOT IN ` + in
			args = append(args, a...)
		default:
			q += ` OR 1=1`
		}
		return q + `)`
	}
	bound := ` AND EXISTS(SELECT 1 FROM keep_bindings b WHERE b.hold_id=r.hold_id)`
	var tests []string
	if ref.ItemID != "" {
		args = append(args, ref.ItemID, ref.ClaimID)
		tests = append(tests, `EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.item_id=? AND d.item_id<>'' AND d.claim_id<>? AND `+scope("d", true)+`)`)
		args = append(args, ref.ItemID)
		tests = append(tests, `EXISTS(SELECT 1 FROM keep_routes r WHERE r.item_id=? AND r.item_id<>'' AND `+scope("r", false)+bound+`)`)
	}
	if ref.QueueID != "" {
		args = append(args, ref.QueueID, ref.ClaimID)
		tests = append(tests, `EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.queue_id=? AND d.queue_id<>'' AND d.claim_id<>? AND `+scope("d", true)+`)`)
	}
	key := strings.ToLower(ref.InfoHash)
	if validHash(key) {
		args = append(args, key)
		tests = append(tests, `EXISTS(SELECT 1 FROM keep_jobs WHERE status='running' AND adopting_hash<>'' AND adopting_hash=?)`)
	} else {
		// Without a usable hash the removal cannot rule out an adoption.
		tests = append(tests, `EXISTS(SELECT 1 FROM keep_jobs WHERE status='running' AND adopting_hash<>'')`)
	}
	if ref.InfoHash != "" {
		args = append(args, key, ref.ClaimID)
		tests = append(tests, `EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.content_key=? AND d.claim_id<>? AND `+scope("d", true)+`)`)
		args = append(args, key)
		tests = append(tests, `EXISTS(SELECT 1 FROM keep_holds h JOIN keep_routes r ON r.hold_id=h.id WHERE h.protocol='torrent' AND h.content_key=? AND `+scope("r", false)+bound+`)`)
	}
	return `SELECT ` + strings.Join(tests, "\n OR "), args
}

// DueCursor continues DueDispatches after the last row it returned.
type DueCursor struct {
	At time.Time
	ID int64
}

// The due read follows the index keep_dispatches_read in order,
// with the page size in the statement and no upper bound, as the job due
// walk does (dueFirstSQL in jobs.go).
const (
	dispatchDueFirst = `SELECT id,read_at,` + dispatchColumns + ` FROM keep_dispatches ORDER BY read_at,id`
	dispatchDueNext  = `SELECT id,read_at,` + dispatchColumns + ` FROM keep_dispatches WHERE (read_at,id)>(?,?) ORDER BY read_at,id`
	dispatchDueSame  = `SELECT id,read_at,` + dispatchColumns + ` FROM keep_dispatches INDEXED BY keep_dispatches_read WHERE read_at=? AND id>? ORDER BY id`
	dispatchDueLater = `SELECT id,read_at,` + dispatchColumns + ` FROM keep_dispatches WHERE read_at>? ORDER BY read_at,id`
)

// DueDispatches returns up to n open dispatches whose account reading is
// due at the database time, earliest first, after the cursor (zero: from
// the start), and the cursor to continue from.
func (s *Store) DueDispatches(ctx context.Context, after DueCursor, n int) ([]Dispatch, DueCursor, error) {
	if n <= 0 {
		return nil, after, nil
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, after, err
	}
	var out []Dispatch
	read := func(query string, args ...any) error {
		rows, err := s.db.QueryContext(ctx, query+limit(n-len(out)), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c DueCursor
			var raw any
			d, err := scanPaged(dueRow{rows, &c.ID, &raw})
			if err != nil {
				return err
			}
			due, ok := dueOf(raw)
			if !ok || due > ms(now) {
				return errDueAhead
			}
			c.At = fromMS(due)
			if _, whole := raw.(int64); !whole {
				// A fraction (the row is Unreadable): the next page starts
				// at the next whole millisecond, after this row.
				c.ID = -1
			}
			out, after = append(out, d), c
		}
		return rows.Err()
	}
	switch {
	case after.ID == 0:
		err = read(dispatchDueFirst)
	case store.DialectOf(s.pool) == store.Postgres:
		err = read(dispatchDueNext, ms(after.At), after.ID)
	default:
		err = read(dispatchDueSame, ms(after.At), after.ID)
		if err == nil && len(out) < n {
			err = read(dispatchDueLater, ms(after.At))
		}
	}
	if errors.Is(err, errDueAhead) {
		err = nil
	}
	return out, after, err
}

var errDueAhead = errors.New("keep: not due yet")

// earliestDispatchSQL follows keep_dispatches_read in order, skipping the
// rows of running jobs by the job's primary key.
const earliestDispatchSQL = `SELECT d.read_at FROM keep_dispatches d WHERE NOT EXISTS(SELECT 1 FROM keep_jobs j WHERE j.id=d.job_id AND j.status='running') ORDER BY d.read_at,d.id LIMIT 1`

// EarliestDispatchRead is the earliest reading time of an open dispatch
// that reconciliation may settle, for the runner's deadline: a row of a
// running job is left out (its owner settles it, and the leader's
// settlement refuses it), a row whose job is gone counts. It may be at or
// before the database time; zero for none. A stored time that does not
// convert is read as the due walk reads it (dueOf): never an error.
func (s *Store) EarliestDispatchRead(ctx context.Context) (time.Time, error) {
	var raw any
	err := s.db.QueryRowContext(ctx, earliestDispatchSQL).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, err
	}
	if at, ok := dueOf(raw); ok {
		return fromMS(at), nil
	}
	return time.Time{}, nil
}

// titleDispatchesSQL reads the open adds of every job of a title by the
// jobs' current keep and title key: a re-key moves the job's key, not the
// dispatch's copy. The dispatch's keep, which never changes, leads the index
// keep_dispatches_keep, so the read is bounded by the keep's open adds, not
// its job history.
var titleDispatchesSQL = `SELECT d.` + strings.ReplaceAll(dispatchColumns, ",", ",d.") + ` FROM keep_dispatches d JOIN keep_jobs j ON j.id=d.job_id
WHERE d.keep_id=? AND j.keep_id=d.keep_id AND j.title_key=? ORDER BY d.id`

// TitleDispatches returns the open adds of the title's jobs, the current
// one and every earlier one (superseded, ended), oldest first. An add whose
// job is gone (Unkeep), one under an earlier keep of the same title, and
// one whose stored job or keep does not convert (no job joins it) are
// outside the gate; any other unreadable row is returned marked. The gate fails closed: a title behind an open add that
// never settles (no authorization time, a reading that stays partial) waits
// with no expiry, and an add closing does not wake the title's next job.
func (s *Store) TitleDispatches(ctx context.Context, keepID int64, title core.RatingKey) ([]Dispatch, error) {
	rows, err := s.db.QueryContext(ctx, titleDispatchesSQL, keepID, title)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Dispatch
	for rows.Next() {
		d, err := scanPaged(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// dueRow scans the row ID and deadline in front of a dispatch's columns.
type dueRow struct {
	rows *sql.Rows
	id   *int64
	due  *any
}

// dueOf is a stored reading deadline as the due walk orders it: an integer
// as it is, a fraction (SQLite stores one in an INTEGER column) rounded up
// to the next millisecond. Anything else orders after every number, so no
// row from there on is due.
func dueOf(v any) (int64, bool) {
	switch v := v.(type) {
	case int64:
		return v, true
	case float64:
		if f := math.Ceil(v); f >= math.MinInt64 && f < math.MaxInt64 {
			return int64(f), true
		}
	}
	return 0, false
}

func (r dueRow) Scan(dest ...any) error {
	return r.rows.Scan(append([]any{r.id, r.due}, dest...)...)
}

func validHash(h string) bool {
	if len(h) != 40 {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil && h == strings.ToLower(h)
}

// DeferDispatch moves an open dispatch's next reading later, by its key,
// without decoding the row and reading of its job only the status: the
// leader's way past a row it cannot settle (one it cannot decode, an active
// job whose attempt list it cannot read, evidence it refused). The row waits
// the backoff from its authorization (from its last update without one, the
// longest step with neither; a stamp that does not convert counts as
// none), never earlier than it was; nothing else changes. A running job's row is refused (ErrStale): it waits for its
// owner or lease recovery. Locks: the job, the row, the leadership.
func (s *Store) DeferDispatch(ctx context.Context, by Settler, dispatchID string, jitter float64) (time.Time, error) {
	epoch := by.Epoch
	if s.epoch != 0 {
		if s.leader != by.Node || epoch != 0 && epoch != s.epoch {
			return time.Time{}, ErrNotLeader
		}
		epoch = s.epoch
	}
	if by.Node == "" || epoch < 0 || by.Owner.ID != 0 {
		return time.Time{}, fmt.Errorf("keep: invalid deferral")
	}
	var out time.Time
	err := s.tx(ctx, func(tx *sql.Tx) error {
		lock := store.ForUpdate(store.DialectOf(s.pool))
		// Read as a page read does: a value that does not convert counts as
		// none (no job, no stamp), and the update writes a whole read_at.
		var jobID, authorized, updated, read int64
		var status string
		var bad bool
		if err := tx.QueryRowContext(ctx, `SELECT job_id FROM keep_dispatches WHERE dispatch_id=?`, dispatchID).Scan(cell(&jobID, &bad)); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT status FROM keep_jobs WHERE id=?`+lock, jobID).Scan(&status); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if JobStatus(status) == JobRunning {
			return ErrStale
		}
		err := tx.QueryRowContext(ctx, `SELECT authorized_at,updated_at,read_at FROM keep_dispatches WHERE dispatch_id=?`+lock, dispatchID).Scan(cell(&authorized, &bad), cell(&updated, &bad), cell(&read, &bad))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if err := dispatchLeader(ctx, tx, s.pool, by.Node, epoch); err != nil {
			return err
		}
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		elapsed, from := time.Duration(1<<63-1), max(authorized, 0)
		if from == 0 {
			from = updated
		}
		if from != 0 {
			elapsed = at.Sub(fromMS(from))
		}
		out = fromMS(max(read, ms(at.Add(Backoff(elapsed, jitter)))))
		return changed(tx.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, ms(out), dispatchID))
	})
	return out, err
}
