package prerolls

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/braedonsaunders/ether/internal/store"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Default storage caps.
const (
	DefaultMaxFileBytes  int64 = 500 << 20
	DefaultMaxTotalBytes int64 = 5 << 30
)

// Activity reads the viewer's latest eligible viewing activity in a time window.
type Activity interface {
	LatestActivity(ctx context.Context, userID int64, since, at time.Time) (time.Time, error)
}

// Options are the service dependencies.
type Options struct {
	DB *sql.DB
	// Dir holds converted clips and thumbnails (<data>/prerolls).
	Dir string
	// NodeID identifies the node that can read its source paths across restarts.
	NodeID string
	// MaxFileBytes caps one source file; MaxTotalBytes caps the folder.
	MaxFileBytes, MaxTotalBytes int64
	// Converter probes and converts clips. A nil converter disables attachments.
	Converter Converter
	// Activity feeds the binge rule; nil disables it.
	Activity Activity
	// Title loads one title (an episode's show for its genres, rating and
	// collections; a simulated feature). Nil skips the show lookup.
	Title func(ctx context.Context, key core.RatingKey) (*core.Title, error)
	// InCollection reports whether key is a member of owner collection id.
	// Nil makes collection rules never match.
	InCollection func(ctx context.Context, id string, key core.RatingKey) bool
	// Viewer loads a viewer for the simulator.
	Viewer func(ctx context.Context, id int64) (*core.User, error)
	Logger *slog.Logger
	Now    func() time.Time
	// Rand returns a number in [0,n); nil uses math/rand.
	Rand func(n int) int
}

// Service implements the owner API and core.Prerolls.
type Service struct {
	db       *sql.DB
	dir      string
	maxFile  int64
	maxTotal int64
	conv     Converter
	activity Activity
	title    func(context.Context, core.RatingKey) (*core.Title, error)
	inColl   func(context.Context, string, core.RatingKey) bool
	viewer   func(context.Context, int64) (*core.User, error)
	log      *slog.Logger
	now      func() time.Time
	rand     func(int) int

	owner string
	wake  chan struct{}

	mediaMu sync.Mutex // serializes local storage admission, publication and deletion

	mu       sync.Mutex
	cache    []Preroll
	cacheSel string
	cacheAt  time.Time
	cacheGen uint64
}

var _ core.Prerolls = (*Service)(nil)

// New returns the service. It creates Dir.
func New(o Options) (*Service, error) {
	if o.DB == nil || o.Dir == "" {
		return nil, errors.New("prerolls: DB and Dir are required")
	}
	if err := os.MkdirAll(o.Dir, 0o750); err != nil {
		return nil, err
	}
	dir, err := filepath.Abs(o.Dir)
	if err != nil {
		return nil, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	owner := o.NodeID
	if owner == "" {
		host, err := os.Hostname()
		if err != nil {
			return nil, err
		}
		owner = host + ":" + dir
	}
	s := &Service{
		db: o.DB, dir: dir, maxFile: o.MaxFileBytes, maxTotal: o.MaxTotalBytes, conv: o.Converter,
		activity: o.Activity, title: o.Title, inColl: o.InCollection, viewer: o.Viewer,
		log: o.Logger, now: o.Now, rand: o.Rand, owner: owner, wake: make(chan struct{}, 1),
	}
	if s.maxFile <= 0 {
		s.maxFile = DefaultMaxFileBytes
	}
	if s.maxTotal <= 0 {
		s.maxTotal = DefaultMaxTotalBytes
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.rand == nil {
		s.rand = rand.IntN
	}
	return s, nil
}

// cacheTTL bounds how stale another cluster node's edits can look.
const cacheTTL = 10 * time.Second

func (s *Service) invalidate() {
	s.mu.Lock()
	s.cache, s.cacheAt = nil, time.Time{}
	s.cacheGen++
	s.mu.Unlock()
}

// cached returns every pre-roll, re-read at most every cacheTTL.
func (s *Service) cached(ctx context.Context) ([]Preroll, error) {
	all, _, err := s.cachedWithSelection(ctx)
	return all, err
}

// cachedWithSelection is cached plus the selection mode.
func (s *Service) cachedWithSelection(ctx context.Context) ([]Preroll, string, error) {
	s.mu.Lock()
	if s.cache != nil && s.now().Sub(s.cacheAt) < cacheTTL {
		out, sel := s.cache, s.cacheSel
		s.mu.Unlock()
		return out, sel, nil
	}
	gen := s.cacheGen
	s.mu.Unlock()
	all, err := s.loadAll(ctx)
	if err != nil {
		return nil, "", err
	}
	if all == nil {
		all = []Preroll{}
	}
	sel := s.Selection(ctx)
	s.mu.Lock()
	if gen == s.cacheGen {
		s.cache, s.cacheSel, s.cacheAt = all, sel, s.now()
	}
	s.mu.Unlock()
	return all, sel, nil
}

// List returns every pre-roll with its 30-day play count and the selection
// mode.
func (s *Service) List(ctx context.Context) ([]Preroll, string, error) {
	all, err := s.loadAll(ctx)
	if err != nil {
		return nil, "", err
	}
	counts, err := s.plays30d(ctx)
	if err != nil {
		return nil, "", err
	}
	if all == nil {
		all = []Preroll{}
	}
	for i := range all {
		all[i].Plays30d = counts[all[i].seq]
	}
	return all, s.Selection(ctx), nil
}

// Get returns one pre-roll.
func (s *Service) Get(ctx context.Context, id string) (Preroll, error) {
	p, err := s.byID(ctx, id)
	if err != nil {
		return Preroll{}, err
	}
	counts, err := s.plays30d(ctx)
	if err == nil {
		p.Plays30d = counts[p.seq]
	}
	return p, nil
}

// Selection is "priority" (default) or "shuffle".
func (s *Service) Selection(ctx context.Context) string {
	if s.setting(ctx, "selection") == SelectShuffle {
		return SelectShuffle
	}
	return SelectPriority
}

// SetSelection stores the selection mode.
func (s *Service) SetSelection(ctx context.Context, mode string) error {
	if mode != SelectPriority && mode != SelectShuffle {
		return invalid("selection", "use priority or shuffle")
	}
	if err := s.putSetting(ctx, "selection", mode); err != nil {
		return err
	}
	s.invalidate()
	return nil
}

// Create stores a new pre-roll (without a video yet).
func (s *Service) Create(ctx context.Context, in Input) (Preroll, error) {
	created, err := s.createBatch(ctx, []prerollDraft{{input: in}})
	if err != nil {
		return Preroll{}, err
	}
	return created[0], nil
}

type prerollDraft struct {
	input Input
	path  string // validated server file to attach, if supplied
}

// createBatch commits definitions and any pending path attachments together.
func (s *Service) createBatch(ctx context.Context, drafts []prerollDraft) ([]Preroll, error) {
	for i := range drafts {
		if err := normalize(&drafts[i].input); err != nil {
			return nil, err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "prerolls:create"); err != nil {
		return nil, err
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM prerolls`).Scan(&n); err != nil {
		return nil, err
	}
	if n+len(drafts) > maxPrerolls {
		return nil, invalid("name", "Ether keeps at most %d pre-rolls", maxPrerolls)
	}

	created := make([]Preroll, 0, len(drafts))
	for _, draft := range drafts {
		in := draft.input
		rules, _ := json.Marshal(in.Rules)
		freq, _ := json.Marshal(in.Frequency)
		enabled := in.Enabled == nil || *in.Enabled
		state, source, generation, owner := "", "", "", ""
		if draft.path != "" {
			state, source, generation, owner = StateProcessing, SourcePath, newPublicID(), s.owner
		}
		now := s.now().UnixNano()
		row := tx.QueryRowContext(ctx, `INSERT INTO prerolls
			(id,name,enabled,rules_json,frequency_json,priority,play_order,video_state,video_source,video_generation,video_owner,source_path,created_at,updated_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING `+prerollCols,
			newPublicID(), in.Name, store.BoolInt(enabled), string(rules), string(freq), in.Priority, in.Order,
			state, source, generation, owner, draft.path, now, now)
		p, err := scanPreroll(row)
		if err != nil {
			return nil, err
		}
		if p.seq > core.MaxPrerollID {
			return nil, errors.New("prerolls: id space exhausted")
		}
		created = append(created, p)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.invalidate()
	return created, nil
}

// Update replaces a pre-roll's settings. An omitted enabled keeps the
// current value.
func (s *Service) Update(ctx context.Context, id string, in Input) (Preroll, error) {
	cur, err := s.byID(ctx, id)
	if err != nil {
		return Preroll{}, err
	}
	if err := normalize(&in); err != nil {
		return Preroll{}, err
	}
	enabled := cur.Enabled
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	rules, _ := json.Marshal(in.Rules)
	freq, _ := json.Marshal(in.Frequency)
	if _, err := s.db.ExecContext(ctx, `UPDATE prerolls SET name=?,enabled=?,rules_json=?,frequency_json=?,priority=?,play_order=?,updated_at=? WHERE seq=?`,
		in.Name, store.BoolInt(enabled), string(rules), string(freq), in.Priority, in.Order, s.now().UnixNano(), cur.seq); err != nil {
		return Preroll{}, err
	}
	s.invalidate()
	return s.Get(ctx, id)
}

// Delete removes a pre-roll, its files and its plays.
func (s *Service) Delete(ctx context.Context, id string) error {
	s.mediaMu.Lock()
	defer s.mediaMu.Unlock()

	seq, err := s.deleteDefinition(ctx, id)
	if err != nil {
		return err
	}
	s.invalidate()
	if err := s.removeFiles(seq); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM prerolls_cleanup WHERE id=?`, id)
	return err
}

// PlayRow is one entry of a pre-roll's play log.
type PlayRow struct {
	ViewerID   int64     `json:"viewerId"`
	ViewerName string    `json:"viewerName"`
	Title      string    `json:"title"`
	RatingKey  string    `json:"ratingKey"`
	At         time.Time `json:"at"`
	Client     string    `json:"client"`
}

// Plays returns a pre-roll's most recent plays (limit 1..500).
func (s *Service) Plays(ctx context.Context, id string, limit int) ([]PlayRow, error) {
	cur, err := s.byID(ctx, id)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT viewer_id,viewer_name,rating_key,title,client,at FROM prerolls_plays
		WHERE preroll_seq=? ORDER BY at DESC LIMIT ?`, cur.seq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PlayRow{}
	for rows.Next() {
		var r PlayRow
		var key, at int64
		if err := rows.Scan(&r.ViewerID, &r.ViewerName, &key, &r.Title, &r.Client, &at); err != nil {
			return nil, err
		}
		if key != 0 {
			r.RatingKey = strconv.FormatInt(key, 10)
		}
		r.At = time.Unix(0, at).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// retention is how long the play log keeps rows: the longest frequency
// window, at least the 30-day statistics window, at most MaxRetention.
func retention(all []Preroll) time.Duration {
	keep := statsWindow
	for _, p := range all {
		if w := p.Frequency.window(); w > keep {
			keep = w
		}
	}
	return min(keep, MaxRetention)
}

// Prune deletes plays older than the retention window.
func (s *Service) Prune(ctx context.Context) error {
	all, err := s.cached(ctx)
	if err != nil {
		return err
	}
	if err := s.prunePlays(ctx, s.now().Add(-retention(all))); err != nil {
		return err
	}
	return s.pruneAttempts(ctx)
}

func (s *Service) path(seq int64, ext string) string {
	return filepath.Join(s.dir, strconv.FormatInt(seq, 10)+ext)
}

func (s *Service) removeFiles(seq int64) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	prefix := strconv.FormatInt(seq, 10) + "."
	var paths []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			paths = append(paths, filepath.Join(s.dir, entry.Name()))
		}
	}
	var cleanupErr error
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	return cleanupErr
}
