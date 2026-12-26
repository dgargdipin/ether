package plexwatch

import (
	"context"
	"database/sql"
	"errors"
	"github.com/braedonsaunders/ether/internal/store"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/plexguid"
	"github.com/braedonsaunders/ether/internal/state"
)

// Servers syncs watched state with Plex Media Servers the owner runs,
// over each server's own HTTP API and with the owner's token for it.
//
// The owner adds servers and maps each PMS account to one Ether viewer.
// Nothing is guessed from names. Reads are incremental: PMS watch history
// after a stored cursor, and Ether's watch rows after a stored
// commit sequence on the state_watch_pms_export index. No
// request path lists a whole PMS library or Ether's catalogue.
//
// Echo safety rests on plexwatch_pms_sent, one row per server, viewer and
// title: the watched state the server is known to hold, the local state it
// was last reconciled with, and when Ether itself last wrote it. A write is
// made only when the local watch state changed since that reconciliation
// and the server does not already hold it, so a change imported from server
// A is never sent back to A, while server B (which has no such row) gets it
// once. History rows that are the echo of Ether's own scrobble are ignored.
//
// This path is independent of the per-viewer Plex account sync (Service).
type Servers struct {
	db      *sql.DB
	state   *state.State
	sealer  config.FieldSealer
	guid    GUIDMap
	catalog PMSCatalog
	http    *http.Client
	client  string
	log     *slog.Logger
	now     func() time.Time
	enabled func() bool
	// viewerExists confirms a mapping target is a real Ether viewer.
	viewerExists func(context.Context, int64) (bool, error)
	wake         chan struct{}
	closed       chan struct{}
	closeMu      sync.Mutex

	heldMu      sync.Mutex
	heldRev     atomic.Uint64
	held        atomic.Pointer[HeldSnapshot]
	warmedShows map[core.RatingKey]struct{}
}

// PMSCatalog verifies matched titles and resolves IMDb/TVDB identifiers.
type PMSCatalog interface {
	Get(ctx context.Context, key core.RatingKey) (*core.Title, error)
	ByExternalIDForType(ctx context.Context, source, id string, typ core.MediaType) (*core.Title, error)
}

// ServersOptions configure Servers. HTTP defaults to the direct egress route.
type ServersOptions struct {
	// Enabled reads the live global switch. Nil preserves the legacy enabled behavior.
	Enabled  func() bool
	DB       *sql.DB
	State    *state.State
	Sealer   config.FieldSealer
	GUID     GUIDMap
	Catalog  PMSCatalog
	ClientID string
	HTTP     *http.Client
	Logger   *slog.Logger
	Now      func() time.Time
	// ViewerExists reports whether an Ether viewer id is real. Nil skips the check.
	ViewerExists func(context.Context, int64) (bool, error)
}

const (
	pmsMaxServers   = 8
	pmsMaxAccounts  = 200
	pmsUnmatchedCap = 2000
)

// Direction bits, shared with the account path: 1 Ether → Plex, 2 Plex → Ether.
const (
	pmsSend    = 1
	pmsReceive = 2
)

// Backfill state stored in in_backfill / out_backfill.
const (
	pmsBackfillIdle    = 0
	pmsBackfillRunning = 1
	pmsBackfillQueued  = 2
)

// NewServers starts nothing; call Run under cluster leadership.
func NewServers(o ServersOptions) (*Servers, error) {
	if o.DB == nil || o.State == nil {
		return nil, errors.New("plexwatch: database and state are required")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	hc := o.HTTP
	if hc == nil {
		hc = egress.Client(egress.CapDirect, 20*time.Second)
	}
	clone := *hc
	clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if o.ClientID == "" {
		o.ClientID = plexguid.ClientIdentifier("", "")
	}
	s := &Servers{db: o.DB, state: o.State, sealer: o.Sealer, guid: o.GUID, catalog: o.Catalog,
		http: &clone, client: o.ClientID, log: o.Logger, now: o.Now, viewerExists: o.ViewerExists,
		enabled: o.Enabled, wake: make(chan struct{}, 1), closed: make(chan struct{}),
		warmedShows: map[core.RatingKey]struct{}{}}
	_ = s.reloadHeldSnapshot(context.Background())
	return s, nil
}

func (s *Servers) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Close stops Run.
func (s *Servers) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	select {
	case <-s.closed:
	default:
		close(s.closed)
	}
	return nil
}

// PMSServer is one configured server as the owner console shows it. It never
// carries a token.
type PMSServer struct {
	ID           int64        `json:"id"`
	Name         string       `json:"name"`
	URL          string       `json:"url"`
	MachineID    string       `json:"machineId"`
	Version      string       `json:"version"`
	Owner        string       `json:"owner"`
	StepAside    bool         `json:"stepAside"`
	SharesUplink bool         `json:"sharesUplink"`
	CheckedAt    int64        `json:"checkedAt"`
	Problem      string       `json:"problem"`
	Viewers      []PMSMapping `json:"viewers"`
	// StepAsideStatus explains what the step-aside scan last did, so the
	// console can show whether the held set is complete or still converging.
	// Nil when step-aside is off.
	StepAsideStatus *PMSStepAsideStatus `json:"stepAsideStatus,omitempty"`
}

// Step-aside scan states as the console shows them.
const (
	StepAsideStateNever    = "never"
	StepAsideStateComplete = "complete"
	StepAsideStateMatching = "matching"
	StepAsideStateFailed   = "failed"
)

// PMSStepAsideStatus reports the state of one server's step-aside scan without
// scanning the catalogue: counts come from indexed rows written by the scan.
type PMSStepAsideStatus struct {
	State        string `json:"state"`
	Movies       int    `json:"movies"`
	ShowsFull    int    `json:"showsFull"`
	ShowsPartial int    `json:"showsPartial"`
	Episodes     int    `json:"episodes"`
	Unmatched    int64  `json:"unmatched"`
	LastSynced   int64  `json:"lastSynced"`
	LastScan     int64  `json:"lastScan"`
	Problem      string `json:"problem"`
}

// PMSBackfillStatus reports a background full-history import or export for one mapping.
type PMSBackfillStatus struct {
	Running   bool  `json:"running"`
	Processed int   `json:"processed"`
	Total     int   `json:"total"`
	DoneAt    int64 `json:"doneAt"`
}

// PMSBackfillPreview summarizes cheap counts before starting a full-history sync.
type PMSBackfillPreview struct {
	RemoteViews     int  `json:"remoteViews"`
	RemoteKnown     bool `json:"remoteKnown"`
	LocalWatched    int  `json:"localWatched"`
	LocalInProgress int  `json:"localInProgress"`
}

// PMSMapping is one PMS account mapped to one Ether viewer.
type PMSMapping struct {
	AccountID   int64             `json:"accountId"`
	AccountName string            `json:"accountName"`
	Owner       bool              `json:"owner"`
	UserID      int64             `json:"userId"`
	Direction   int               `json:"direction"`
	Interval    int               `json:"interval"`
	CanSend     bool              `json:"canSend"`
	LastImport  int64             `json:"lastImport"`
	LastSend    int64             `json:"lastSend"`
	NextSync    int64             `json:"nextSync"`
	Problem     string            `json:"problem"`
	Unmatched   int               `json:"unmatched"`
	InBackfill  PMSBackfillStatus `json:"inBackfill"`
	OutBackfill PMSBackfillStatus `json:"outBackfill"`
}

// PMSViewerMapping is one owner-run server mapped to one Ether viewer, without tokens.
type PMSViewerMapping struct {
	ServerID    int64             `json:"serverId"`
	ServerName  string            `json:"serverName"`
	AccountID   int64             `json:"accountId"`
	AccountName string            `json:"accountName"`
	Owner       bool              `json:"owner"`
	Direction   int               `json:"direction"`
	Interval    int               `json:"interval"`
	LastImport  int64             `json:"lastImport"`
	LastSend    int64             `json:"lastSend"`
	NextSync    int64             `json:"nextSync"`
	Problem     string            `json:"problem"`
	Unmatched   int               `json:"unmatched"`
	InBackfill  PMSBackfillStatus `json:"inBackfill"`
	OutBackfill PMSBackfillStatus `json:"outBackfill"`
}

// PMSAccount is a PMS account and, when mapped, its viewer.
type PMSAccount struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Owner  bool   `json:"owner"`
	UserID int64  `json:"userId"`
}

// PMSUnmatched is a title one direction could not match by identifier.
type PMSUnmatched struct {
	Direction string `json:"direction"`
	Ref       string `json:"ref"`
	Title     string `json:"title"`
	Reason    string `json:"reason"`
	SeenAt    int64  `json:"seenAt"`
}

// PMSMappingInput changes one account's mapping. UserID 0 removes it.
// Token nil keeps the stored per-account token; "" clears it.
type PMSMappingInput struct {
	UserID    int64
	Direction int
	Interval  int
	Token     *string
}

var (
	// ErrPMSDuplicate means this server is already configured.
	ErrPMSDuplicate = errors.New("plexwatch: this Plex Media Server is already added")
	// ErrPMSDifferentServer means an edited address answers as another server.
	ErrPMSDifferentServer = errors.New("plexwatch: that address is a different Plex Media Server")
	// ErrPMSLimit means the server or account limit is reached.
	ErrPMSLimit = errors.New("plexwatch: limit reached")
	// ErrPMSNeedsToken means sending to Plex for this account needs its own token.
	ErrPMSNeedsToken = errors.New("plexwatch: sending to Plex for this person needs their token for this server")
	// ErrPMSAddressNeedsToken means a move requires the owner to enter a token.
	ErrPMSAddressNeedsToken = errors.New("plexwatch: re-enter the Plex token when changing the server address")
	// ErrPMSInvalid means the request is malformed.
	ErrPMSInvalid = errors.New("plexwatch: invalid server settings")
)

type pmsServerRow struct {
	id        int64
	name      string
	baseURL   string
	token     string
	machineID string
	stepAside bool
}

func (s *Servers) seal(plain string, ctx ...string) (string, error) {
	return config.SealWith(s.sealer, plain, append([]string{"plexwatch", "pms"}, ctx...)...)
}

func (s *Servers) open(stored string, ctx ...string) (string, error) {
	if stored == "" {
		return "", nil
	}
	plain, _, err := config.OpenWith(s.sealer, stored, append([]string{"plexwatch", "pms"}, ctx...)...)
	return plain, err
}

func (s *Servers) clientFor(baseURL string) (*pmsClient, error) {
	return newPMSClient(baseURL, s.http, s.client, s.now)
}

// validate checks the address answers as a PMS and the token is its owner's.
func (s *Servers) validate(ctx context.Context, baseURL, token string) (machine, version, owner string, err error) {
	c, err := s.clientFor(baseURL)
	if err != nil {
		return "", "", "", err
	}
	machine, version, err = c.identity(ctx, token)
	if err != nil {
		var st *StatusError
		if errors.As(err, &st) && st.Status == http.StatusUnauthorized {
			return "", "", "", ErrPMSToken
		}
		if errors.As(err, &st) {
			return "", "", "", ErrPMSUnreachable
		}
		return "", "", "", err
	}
	owner, err = c.ownerAccount(ctx, token)
	if err != nil {
		var st *StatusError
		if errors.As(err, &st) {
			return "", "", "", ErrPMSUnreachable
		}
		return "", "", "", err
	}
	return machine, version, owner, nil
}

// Add validates and stores a server. The token is sealed and never returned.
func (s *Servers) Add(ctx context.Context, name, baseURL, token string) (PMSServer, error) {
	name, token = strings.TrimSpace(name), strings.TrimSpace(token)
	u, err := parsePMSURL(baseURL)
	if err != nil {
		return PMSServer{}, err
	}
	if token == "" || len(name) > 100 || len(token) > 512 {
		return PMSServer{}, ErrPMSInvalid
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plexwatch_pms`).Scan(&n); err != nil {
		return PMSServer{}, err
	}
	if n >= pmsMaxServers {
		return PMSServer{}, ErrPMSLimit
	}
	machine, version, owner, err := s.validate(ctx, u.String(), token)
	if err != nil {
		return PMSServer{}, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plexwatch_pms WHERE machine_id=?`, machine).Scan(&n); err != nil {
		return PMSServer{}, err
	}
	if n > 0 {
		return PMSServer{}, ErrPMSDuplicate
	}
	if name == "" {
		name = "Plex Media Server"
	}
	sealed, err := s.seal(token, machine)
	if err != nil {
		return PMSServer{}, err
	}
	now := s.now()
	var id int64
	err = s.db.QueryRowContext(ctx, `INSERT INTO plexwatch_pms(name,base_url,token,machine_id,version,owner_name,checked_at,created_at)
		VALUES(?,?,?,?,?,?,?,?) RETURNING id`, name, u.String(), sealed, machine, version, owner, now.Unix(), now.Unix()).Scan(&id)
	if err != nil {
		return PMSServer{}, err
	}
	return s.Server(ctx, id)
}

// Update renames a server, moves it to a new address or replaces its token.
// An empty token keeps the stored one only at the same address. The address
// must still answer as the same server, so cursors and matches stay valid.
func (s *Servers) Update(ctx context.Context, id int64, name, baseURL, token string) (PMSServer, error) {
	row, err := s.loadServer(ctx, id)
	if err != nil {
		return PMSServer{}, err
	}
	name, token = strings.TrimSpace(name), strings.TrimSpace(token)
	if len(name) > 100 || len(token) > 512 {
		return PMSServer{}, ErrPMSInvalid
	}
	if name == "" {
		name = row.name
	}
	u, err := parsePMSURL(baseURL)
	if err != nil {
		return PMSServer{}, err
	}
	sealed := ""
	if token == "" {
		if u.String() != row.baseURL {
			return PMSServer{}, ErrPMSAddressNeedsToken
		}
		if token, err = s.open(row.token, row.machineID); err != nil {
			return PMSServer{}, err
		}
	}
	machine, version, owner, err := s.validate(ctx, u.String(), token)
	if err != nil {
		return PMSServer{}, err
	}
	if machine != row.machineID {
		return PMSServer{}, ErrPMSDifferentServer
	}
	if sealed, err = s.seal(token, machine); err != nil {
		return PMSServer{}, err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE plexwatch_pms SET name=?,base_url=?,token=?,version=?,owner_name=?,checked_at=?,problem='',unreachable_since=0,held_failures=0,held_next_allowed=0 WHERE id=?`,
		name, u.String(), sealed, version, owner, s.now().Unix(), id)
	if err != nil {
		return PMSServer{}, err
	}
	// A fixed token or address clears token and connection problems now
	// rather than at the next scheduled pass.
	if _, err := s.db.ExecContext(ctx, `UPDATE plexwatch_pms_viewer SET problem='',failures=0,next_allowed=0 WHERE server_id=? AND problem IN ('token','unreachable','server')`, id); err != nil {
		return PMSServer{}, err
	}
	return s.Server(ctx, id)
}

// Remove forgets a server, its mappings, cursors, matches, held titles and echo records.
func (s *Servers) Remove(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM plexwatch_pms_viewer WHERE server_id=?`,
		`DELETE FROM plexwatch_pms_item WHERE server_id=?`,
		`DELETE FROM plexwatch_pms_sent WHERE server_id=?`,
		`DELETE FROM plexwatch_pms_unmatched WHERE server_id=?`,
		`DELETE FROM plexwatch_pms_held WHERE server_id=?`,
		`DELETE FROM plexwatch_pms_held_item WHERE server_id=?`,
		`DELETE FROM plexwatch_pms WHERE id=?`,
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.reloadHeldSnapshot(ctx)
}

func (s *Servers) loadServer(ctx context.Context, id int64) (pmsServerRow, error) {
	var r pmsServerRow
	var stepAside int
	err := s.db.QueryRowContext(ctx, `SELECT id,name,base_url,token,machine_id,step_aside FROM plexwatch_pms WHERE id=?`, id).
		Scan(&r.id, &r.name, &r.baseURL, &r.token, &r.machineID, &stepAside)
	if errors.Is(err, sql.ErrNoRows) {
		return r, core.ErrNotFound
	}
	r.stepAside = stepAside != 0
	return r, err
}

// List returns every server with its mappings.
func (s *Servers) List(ctx context.Context) ([]PMSServer, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM plexwatch_pms ORDER BY id LIMIT ?`, pmsMaxServers*2)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]PMSServer, 0, len(ids))
	for _, id := range ids {
		srv, err := s.Server(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, srv)
	}
	return out, nil
}

// LinkedServer carries the read-only connection details for an already-linked
// Plex Media Server (used by internal services such as the upload budget
// coordinator to query /status/sessions without adding another URL/token
// configuration surface).
type LinkedServer struct {
	MachineID    string
	Name         string
	BaseURL      string
	Token        string
	SharesUplink bool
}

// LinkedServers returns configured Plex Media Servers with their decrypted
// owner tokens when server sync is enabled.
func (s *Servers) LinkedServers(ctx context.Context) ([]LinkedServer, error) {
	if s == nil || s.db == nil || !s.syncEnabled() {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name,base_url,token,machine_id,shares_uplink FROM plexwatch_pms ORDER BY id LIMIT ?`, pmsMaxServers*2)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LinkedServer
	for rows.Next() {
		var name, baseURL, sealed, machineID string
		var sharesUplink int
		if err := rows.Scan(&name, &baseURL, &sealed, &machineID, &sharesUplink); err != nil {
			return nil, err
		}
		tok, err := s.open(sealed, machineID)
		if err != nil || tok == "" || baseURL == "" {
			continue
		}
		out = append(out, LinkedServer{
			MachineID:    machineID,
			Name:         name,
			BaseURL:      strings.TrimRight(baseURL, "/"),
			Token:        tok,
			SharesUplink: sharesUplink != 0,
		})
	}
	return out, rows.Err()
}

// SetSharesUplink records the owner's topology declaration for this link.
func (s *Servers) SetSharesUplink(ctx context.Context, id int64, shared bool) (PMSServer, error) {
	flag := 0
	if shared {
		flag = 1
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE plexwatch_pms SET shares_uplink=? WHERE id=?`, flag, id); err != nil {
		return PMSServer{}, err
	}
	return s.Server(ctx, id)
}

// Server returns one server and its mappings.
func (s *Servers) Server(ctx context.Context, id int64) (PMSServer, error) {
	var srv PMSServer
	var stepAside, sharesUplink int
	err := s.db.QueryRowContext(ctx, `SELECT id,name,base_url,machine_id,version,owner_name,step_aside,shares_uplink,checked_at,problem FROM plexwatch_pms WHERE id=?`, id).
		Scan(&srv.ID, &srv.Name, &srv.URL, &srv.MachineID, &srv.Version, &srv.Owner, &stepAside, &sharesUplink, &srv.CheckedAt, &srv.Problem)
	if errors.Is(err, sql.ErrNoRows) {
		return srv, core.ErrNotFound
	}
	if err != nil {
		return srv, err
	}
	srv.StepAside = stepAside != 0
	srv.SharesUplink = sharesUplink != 0
	if srv.StepAside {
		status, err := s.stepAsideStatus(ctx, id)
		if err != nil {
			return srv, err
		}
		srv.StepAsideStatus = &status
	}
	rows, err := s.db.QueryContext(ctx, `SELECT v.account_id,v.account_name,v.owner,v.user_id,v.direction,v.interval_min,v.token,
		v.last_import,v.last_send,v.next_run,v.problem,
		v.in_backfill,v.in_backfill_read,v.in_backfill_total,v.in_backfill_done,
		v.out_backfill,v.out_backfill_sent,v.out_backfill_total,v.out_backfill_done,
		(SELECT COUNT(*) FROM plexwatch_pms_unmatched u WHERE u.server_id=v.server_id AND u.user_id=v.user_id)
		FROM plexwatch_pms_viewer v WHERE v.server_id=? ORDER BY v.account_id`, id)
	if err != nil {
		return srv, err
	}
	defer rows.Close()
	srv.Viewers = []PMSMapping{}
	for rows.Next() {
		var m PMSMapping
		var owner, inState, outState int
		var token string
		if err := rows.Scan(&m.AccountID, &m.AccountName, &owner, &m.UserID, &m.Direction, &m.Interval, &token,
			&m.LastImport, &m.LastSend, &m.NextSync, &m.Problem,
			&inState, &m.InBackfill.Processed, &m.InBackfill.Total, &m.InBackfill.DoneAt,
			&outState, &m.OutBackfill.Processed, &m.OutBackfill.Total, &m.OutBackfill.DoneAt,
			&m.Unmatched); err != nil {
			return srv, err
		}
		m.Owner = owner != 0
		m.CanSend = m.Owner || token != ""
		m.InBackfill.Running = inState != pmsBackfillIdle && m.Direction&pmsReceive != 0
		m.OutBackfill.Running = outState != pmsBackfillIdle && m.Direction&pmsSend != 0
		m.NextSync /= int64(time.Second)
		if m.Direction == 0 {
			m.NextSync = 0
		}
		srv.Viewers = append(srv.Viewers, m)
	}
	return srv, rows.Err()
}

// ViewerServers returns the server mappings for one Ether viewer.
func (s *Servers) ViewerServers(ctx context.Context, userID int64) ([]PMSViewerMapping, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.id,p.name,p.problem,v.account_id,v.account_name,v.owner,v.direction,v.interval_min,
		v.last_import,v.last_send,v.next_run,v.problem,
		v.in_backfill,v.in_backfill_read,v.in_backfill_total,v.in_backfill_done,
		v.out_backfill,v.out_backfill_sent,v.out_backfill_total,v.out_backfill_done,
		(SELECT COUNT(*) FROM plexwatch_pms_unmatched u WHERE u.server_id=v.server_id AND u.user_id=v.user_id)
		FROM plexwatch_pms_viewer v
		JOIN plexwatch_pms p ON p.id=v.server_id
		WHERE v.user_id=? ORDER BY p.id, v.account_id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PMSViewerMapping{}
	for rows.Next() {
		var m PMSViewerMapping
		var srvProblem string
		var owner, inState, outState int
		if err := rows.Scan(&m.ServerID, &m.ServerName, &srvProblem, &m.AccountID, &m.AccountName, &owner,
			&m.Direction, &m.Interval, &m.LastImport, &m.LastSend, &m.NextSync, &m.Problem,
			&inState, &m.InBackfill.Processed, &m.InBackfill.Total, &m.InBackfill.DoneAt,
			&outState, &m.OutBackfill.Processed, &m.OutBackfill.Total, &m.OutBackfill.DoneAt,
			&m.Unmatched); err != nil {
			return nil, err
		}
		m.Owner = owner != 0
		m.InBackfill.Running = inState != pmsBackfillIdle && m.Direction&pmsReceive != 0
		m.OutBackfill.Running = outState != pmsBackfillIdle && m.Direction&pmsSend != 0
		m.NextSync /= int64(time.Second)
		if m.Direction == 0 {
			m.NextSync = 0
		}
		if m.Problem == "" {
			m.Problem = srvProblem
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ForEachServerCredential visits each configured PMS server with its decrypted
// owner token in a single query. Internal server-side use only (e.g. querying
// plex.tv from internal/app); tokens must never reach admin/console layers or logs.
func (s *Servers) ForEachServerCredential(ctx context.Context, fn func(id int64, machineID, owner, token string)) error {
	if s == nil || s.db == nil || fn == nil {
		return nil
	}
	type cred struct {
		id        int64
		machineID string
		owner     string
		token     string
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,machine_id,owner_name,token FROM plexwatch_pms ORDER BY id LIMIT ?`, pmsMaxServers*2)
	if err != nil {
		return err
	}
	var creds []cred
	for rows.Next() {
		var c cred
		var sealed string
		if err := rows.Scan(&c.id, &c.machineID, &c.owner, &sealed); err != nil {
			rows.Close()
			return err
		}
		tok, err := s.open(sealed, c.machineID)
		if err != nil || tok == "" {
			continue
		}
		c.token = tok
		creds = append(creds, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, c := range creds {
		fn(c.id, c.machineID, c.owner, c.token)
	}
	return nil
}

// Accounts lists the server's accounts live, with their current viewer.
func (s *Servers) Accounts(ctx context.Context, id int64) ([]PMSAccount, error) {
	row, err := s.loadServer(ctx, id)
	if err != nil {
		return nil, err
	}
	token, err := s.open(row.token, row.machineID)
	if err != nil {
		return nil, err
	}
	c, err := s.clientFor(row.baseURL)
	if err != nil {
		return nil, err
	}
	list, err := c.accounts(ctx, token)
	if err != nil {
		return nil, mapPMSError(err)
	}
	var ownerName string
	_ = s.db.QueryRowContext(ctx, `SELECT owner_name FROM plexwatch_pms WHERE id=?`, id).Scan(&ownerName)
	mapped := map[int64]int64{}
	rows, err := s.db.QueryContext(ctx, `SELECT account_id,user_id FROM plexwatch_pms_viewer WHERE server_id=?`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var a, u int64
		if err := rows.Scan(&a, &u); err != nil {
			rows.Close()
			return nil, err
		}
		mapped[a] = u
	}
	rows.Close()
	out := make([]PMSAccount, 0, len(list))
	for _, a := range list {
		out = append(out, PMSAccount{ID: a.ID, Name: a.Name, Owner: pmsOwnerAccount(a, ownerName), UserID: mapped[a.ID]})
	}
	return out, nil
}

// pmsOwnerAccount: PMS numbers its admin account 1 locally; the plex.tv
// username from /myplex/account is the fallback.
func pmsOwnerAccount(a pmsAccount, ownerName string) bool {
	return a.ID == 1 || (ownerName != "" && strings.EqualFold(a.Name, ownerName))
}

func validPMSInterval(n int) bool { return n == 5 || n == 10 || n == 30 || n == 60 }

// MapAccount maps a PMS account to a viewer and sets direction and interval.
// Turning a direction on starts it from now: existing history is not copied
// either way. Sending for an account other than the owner's needs that
// account's own token for this server.
func (s *Servers) MapAccount(ctx context.Context, id, accountID int64, in PMSMappingInput) (PMSServer, error) {
	row, err := s.loadServer(ctx, id)
	if err != nil {
		return PMSServer{}, err
	}
	if accountID <= 0 {
		return PMSServer{}, ErrPMSInvalid
	}
	if in.UserID == 0 {
		if err := s.unmap(ctx, id, accountID); err != nil {
			return PMSServer{}, err
		}
		return s.Server(ctx, id)
	}
	if in.UserID < 0 || in.Direction < 0 || in.Direction > 3 || !validPMSInterval(in.Interval) {
		return PMSServer{}, ErrPMSInvalid
	}
	if s.viewerExists != nil {
		ok, err := s.viewerExists(ctx, in.UserID)
		if err != nil {
			return PMSServer{}, err
		}
		if !ok {
			return PMSServer{}, core.ErrNotFound
		}
	}
	// The account must exist on the server; its name is stored for display.
	token, err := s.open(row.token, row.machineID)
	if err != nil {
		return PMSServer{}, err
	}
	c, err := s.clientFor(row.baseURL)
	if err != nil {
		return PMSServer{}, err
	}
	list, err := c.accounts(ctx, token)
	if err != nil {
		return PMSServer{}, mapPMSError(err)
	}
	var ownerName string
	_ = s.db.QueryRowContext(ctx, `SELECT owner_name FROM plexwatch_pms WHERE id=?`, id).Scan(&ownerName)
	var acct pmsAccount
	for _, a := range list {
		if a.ID == accountID {
			acct = a
		}
	}
	if acct.ID == 0 {
		return PMSServer{}, core.ErrNotFound
	}
	owner := pmsOwnerAccount(acct, ownerName)

	var cur struct {
		exists    bool
		direction int
		token     string
	}
	err = s.db.QueryRowContext(ctx, `SELECT direction,token FROM plexwatch_pms_viewer WHERE server_id=? AND account_id=?`, id, accountID).Scan(&cur.direction, &cur.token)
	switch {
	case err == nil:
		cur.exists = true
	case errors.Is(err, sql.ErrNoRows):
	default:
		return PMSServer{}, err
	}
	sealed := cur.token
	if in.Token != nil {
		plain := strings.TrimSpace(*in.Token)
		if len(plain) > 512 {
			return PMSServer{}, ErrPMSInvalid
		}
		sealed = ""
		if plain != "" {
			// /identity answers without a token; the library list does not.
			if _, err := c.sections(ctx, plain); err != nil {
				return PMSServer{}, mapPMSError(err)
			}
			if sealed, err = s.seal(plain, row.machineID, "account", strconv.FormatInt(accountID, 10)); err != nil {
				return PMSServer{}, err
			}
		}
	}
	if in.Direction&pmsSend != 0 && !owner && sealed == "" {
		return PMSServer{}, ErrPMSNeedsToken
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plexwatch_pms_viewer WHERE server_id=? AND user_id=? AND account_id<>?`, id, in.UserID, accountID).Scan(&n); err != nil {
		return PMSServer{}, err
	}
	if n > 0 {
		return PMSServer{}, ErrPMSDuplicate
	}
	if !cur.exists {
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plexwatch_pms_viewer WHERE server_id=?`, id).Scan(&n); err != nil {
			return PMSServer{}, err
		}
		if n >= pmsMaxAccounts {
			return PMSServer{}, ErrPMSLimit
		}
	}
	now := s.now()
	nowNS := now.UnixNano()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PMSServer{}, err
	}
	defer tx.Rollback()
	var prevUser int64
	if cur.exists {
		if err := tx.QueryRowContext(ctx, `SELECT user_id FROM plexwatch_pms_viewer WHERE server_id=? AND account_id=?`, id, accountID).Scan(&prevUser); err != nil {
			return PMSServer{}, err
		}
	}
	if cur.exists && prevUser != in.UserID {
		// A remap is a new pairing: drop the old viewer's echo and unmatched
		// rows on this server and start both cursors over from now.
		if err := s.dropPairTx(ctx, tx, id, prevUser); err != nil {
			return PMSServer{}, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM plexwatch_pms_viewer WHERE server_id=? AND account_id=?`, id, accountID); err != nil {
			return PMSServer{}, err
		}
		cur.exists, cur.direction = false, 0
	}
	if !cur.exists {
		if _, err := tx.ExecContext(ctx, `INSERT INTO plexwatch_pms_viewer(server_id,account_id,account_name,owner,user_id,token,direction,interval_min)
			VALUES(?,?,?,?,?,?,0,?)`, id, accountID, acct.Name, store.BoolInt(owner), in.UserID, sealed, in.Interval); err != nil {
			return PMSServer{}, err
		}
	}
	// A direction switched on starts at the current export sequence;
	// PMS history is read from a few minutes back to absorb clock skew.
	gainSend := in.Direction&pmsSend != 0 && cur.direction&pmsSend == 0
	gainRecv := in.Direction&pmsReceive != 0 && cur.direction&pmsReceive == 0
	keepSend := in.Direction&pmsSend != 0
	keepRecv := in.Direction&pmsReceive != 0
	_, err = tx.ExecContext(ctx, `UPDATE plexwatch_pms_viewer SET account_name=?,owner=?,token=?,direction=?,interval_min=?,
		out_seq=CASE WHEN ?<>0 THEN (SELECT seq FROM plexwatch_pms_export_clock WHERE id=1) ELSE out_seq END,
		out_cursor=CASE WHEN ?<>0 THEN ? ELSE out_cursor END,
		out_key=CASE WHEN ?<>0 THEN 0 ELSE out_key END,
		out_baseline=CASE WHEN ?<>0 THEN ? ELSE out_baseline END,
		in_cursor=CASE WHEN ?<>0 THEN ? ELSE in_cursor END,
		in_skip=CASE WHEN ?<>0 THEN 0 ELSE in_skip END,
		in_boundary=CASE WHEN ?<>0 THEN '' ELSE in_boundary END,
		in_backfill=CASE WHEN ?=0 THEN 0 ELSE in_backfill END,
		out_backfill=CASE WHEN ?=0 THEN 0 ELSE out_backfill END,
		next_run=CASE WHEN ?<>0 THEN ? ELSE next_run END,
		problem=CASE WHEN ?=0 THEN '' ELSE problem END
		WHERE server_id=? AND account_id=?`,
		acct.Name, store.BoolInt(owner), sealed, in.Direction, in.Interval,
		gainSend, gainSend, nowNS, gainSend, gainSend, nowNS,
		gainRecv, now.Add(-5*time.Minute).Unix(), gainRecv, gainRecv,
		keepRecv, keepSend,
		gainSend || gainRecv, nowNS, in.Direction,
		id, accountID)
	if err != nil {
		return PMSServer{}, err
	}
	if err := tx.Commit(); err != nil {
		return PMSServer{}, err
	}
	return s.Server(ctx, id)
}

// BackfillPreview returns cheap counts for the full-history confirm drawer:
// this viewer's own watched and in-progress movie/episode rows in Ether, and
// when receiving is on, the server's reported history size for this account.
func (s *Servers) BackfillPreview(ctx context.Context, id, accountID int64) (PMSBackfillPreview, error) {
	srv, err := s.loadServer(ctx, id)
	if err != nil {
		return PMSBackfillPreview{}, err
	}
	var userID int64
	var direction int
	err = s.db.QueryRowContext(ctx, `SELECT user_id,direction FROM plexwatch_pms_viewer WHERE server_id=? AND account_id=?`, id, accountID).
		Scan(&userID, &direction)
	if errors.Is(err, sql.ErrNoRows) {
		return PMSBackfillPreview{}, core.ErrNotFound
	}
	if err != nil {
		return PMSBackfillPreview{}, err
	}
	var out PMSBackfillPreview
	out.LocalWatched, out.LocalInProgress, err = s.viewerWatchCounts(ctx, userID)
	if err != nil {
		return PMSBackfillPreview{}, err
	}
	if direction&pmsReceive != 0 && s.syncEnabled() {
		if token, terr := s.open(srv.token, srv.machineID); terr == nil {
			if c, cerr := s.clientFor(srv.baseURL); cerr == nil {
				c.enabled = s.syncEnabled
				pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
				items, total, herr := c.history(pctx, token, accountID, 0, 0, 1)
				cancel()
				if herr == nil {
					out.RemoteKnown = true
					out.RemoteViews = max(total, len(items))
				}
			}
		}
	}
	return out, nil
}

// BackfillIn queues a full PMS history walk from the beginning for one mapped
// account. It runs in the background in pages under the mapping's lease and is
// a no-op if a full history read is already queued or running.
func (s *Servers) BackfillIn(ctx context.Context, id, accountID int64) (PMSServer, error) {
	if _, err := s.loadServer(ctx, id); err != nil {
		return PMSServer{}, err
	}
	var direction, state int
	err := s.db.QueryRowContext(ctx, `SELECT direction,in_backfill FROM plexwatch_pms_viewer WHERE server_id=? AND account_id=?`, id, accountID).
		Scan(&direction, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return PMSServer{}, core.ErrNotFound
	}
	if err != nil {
		return PMSServer{}, err
	}
	if direction&pmsReceive == 0 {
		return PMSServer{}, ErrReceivingOff
	}
	nowNS := s.now().UnixNano()
	if state != pmsBackfillIdle {
		if _, err := s.db.ExecContext(ctx, `UPDATE plexwatch_pms_viewer SET next_run=CASE WHEN next_run>? THEN ? ELSE next_run END WHERE server_id=? AND account_id=?`,
			nowNS, nowNS, id, accountID); err != nil {
			return PMSServer{}, err
		}
		s.signal()
		return s.Server(ctx, id)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE plexwatch_pms_viewer SET in_backfill=?,in_backfill_read=0,in_backfill_total=0,next_run=?
		WHERE server_id=? AND account_id=? AND (direction&2)<>0 AND in_backfill=0`,
		pmsBackfillQueued, nowNS, id, accountID); err != nil {
		return PMSServer{}, err
	}
	s.signal()
	return s.Server(ctx, id)
}

// BackfillOut queues a full send of this viewer's watched and in-progress
// movies and episodes to one mapped server account. It runs in the background
// in pages under the mapping's lease and is a no-op if already queued/running.
func (s *Servers) BackfillOut(ctx context.Context, id, accountID int64) (PMSServer, error) {
	if _, err := s.loadServer(ctx, id); err != nil {
		return PMSServer{}, err
	}
	var direction, owner, state int
	var token string
	err := s.db.QueryRowContext(ctx, `SELECT direction,owner,token,out_backfill FROM plexwatch_pms_viewer WHERE server_id=? AND account_id=?`, id, accountID).
		Scan(&direction, &owner, &token, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return PMSServer{}, core.ErrNotFound
	}
	if err != nil {
		return PMSServer{}, err
	}
	if direction&pmsSend == 0 {
		return PMSServer{}, ErrSendingOff
	}
	if owner == 0 && token == "" {
		return PMSServer{}, ErrPMSNeedsToken
	}
	nowNS := s.now().UnixNano()
	if state != pmsBackfillIdle {
		if _, err := s.db.ExecContext(ctx, `UPDATE plexwatch_pms_viewer SET next_run=CASE WHEN next_run>? THEN ? ELSE next_run END WHERE server_id=? AND account_id=?`,
			nowNS, nowNS, id, accountID); err != nil {
			return PMSServer{}, err
		}
		s.signal()
		return s.Server(ctx, id)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE plexwatch_pms_viewer SET out_backfill=?,out_backfill_key=0,out_backfill_sent=0,out_backfill_total=0,next_run=?
		WHERE server_id=? AND account_id=? AND (direction&1)<>0 AND out_backfill=0`,
		pmsBackfillQueued, nowNS, id, accountID); err != nil {
		return PMSServer{}, err
	}
	s.signal()
	return s.Server(ctx, id)
}

func (s *Servers) unmap(ctx context.Context, id, accountID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var user int64
	err = tx.QueryRowContext(ctx, `SELECT user_id FROM plexwatch_pms_viewer WHERE server_id=? AND account_id=?`, id, accountID).Scan(&user)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := s.dropPairTx(ctx, tx, id, user); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM plexwatch_pms_viewer WHERE server_id=? AND account_id=?`, id, accountID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Servers) dropPairTx(ctx context.Context, tx *sql.Tx, id, user int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM plexwatch_pms_sent WHERE server_id=? AND user_id=?`, id, user); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM plexwatch_pms_unmatched WHERE server_id=? AND user_id=?`, id, user)
	return err
}

// Unmatched returns one bounded page of a viewer's unmatched titles.
func (s *Servers) Unmatched(ctx context.Context, id, userID int64, after string) ([]PMSUnmatched, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT dir,ref,title,reason,seen_at FROM plexwatch_pms_unmatched
		WHERE server_id=? AND user_id=? AND (dir || ':' || ref)>? ORDER BY dir, ref LIMIT 100`, id, userID, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PMSUnmatched, 0, 16)
	for rows.Next() {
		var u PMSUnmatched
		if err := rows.Scan(&u.Direction, &u.Ref, &u.Title, &u.Reason, &u.SeenAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// mapPMSError turns transport results into the owner-facing sentinels.
func mapPMSError(err error) error {
	var st *StatusError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &st) && st.Status == http.StatusUnauthorized:
		return ErrPMSToken
	case errors.As(err, &st) && st.Status == http.StatusForbidden:
		return ErrPMSNotOwner
	case errors.As(err, &st):
		return ErrPMSUnreachable
	default:
		return err
	}
}
