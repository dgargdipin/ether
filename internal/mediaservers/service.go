// Package mediaservers maintains protocol-specific ownership snapshots for
// the media servers an owner connects to Ether.
package mediaservers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("media_servers", 1, `
CREATE TABLE media_servers (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 protocol TEXT NOT NULL,
 name TEXT NOT NULL,
 url TEXT NOT NULL,
 secret TEXT NOT NULL,
 step_aside INTEGER NOT NULL DEFAULT 0,
 settings_rev INTEGER NOT NULL DEFAULT 1,
 snapshot_rev INTEGER NOT NULL DEFAULT 0,
 snapshot TEXT NOT NULL DEFAULT '{}',
 next_run INTEGER NOT NULL DEFAULT 0,
 checked_at INTEGER NOT NULL DEFAULT 0,
 problem TEXT NOT NULL DEFAULT '',
 UNIQUE(protocol,url)
);
CREATE TABLE media_server_hidden(protocol TEXT NOT NULL, key INTEGER NOT NULL, PRIMARY KEY(protocol,key));
CREATE TABLE media_server_index (id INTEGER PRIMARY KEY, revision INTEGER NOT NULL);
INSERT INTO media_server_index(id,revision) VALUES(1,0);`)
	store.Register("media_servers", 2, `DELETE FROM media_server_hidden; UPDATE media_server_index SET revision=0; CREATE INDEX media_server_hidden_key ON media_server_hidden(key);`)
	store.Register("media_servers", 3, `ALTER TABLE media_servers ADD COLUMN force_rematch INTEGER NOT NULL DEFAULT 0;`)
	store.Register("media_servers", 4, `
ALTER TABLE media_servers ADD COLUMN unreachable_since INTEGER NOT NULL DEFAULT 0;
`)
}

var (
	ErrInvalid    = errors.New("invalid media server settings")
	ErrConnection = errors.New("could not connect to media server")
	ErrCredential = errors.New("media server refused the credential")
)

const columns = "id, protocol, name, url, step_aside, checked_at, problem, unreachable_since"

type Server struct {
	ID               int64         `json:"id"`
	Protocol         core.Protocol `json:"protocol"`
	Name             string        `json:"name"`
	URL              string        `json:"url"`
	StepAside        bool          `json:"stepAside"`
	CheckedAt        int64         `json:"checkedAt"`
	Problem          string        `json:"problem"`
	unreachableSince int64
}

type Settings struct {
	Protocol core.Protocol `json:"protocol"`
	Name     string        `json:"name"`
	URL      string        `json:"url"`
	Token    string        `json:"token"`
	Username string        `json:"username"`
}

type Catalog interface {
	KeysByProviderID(context.Context, string, string, []core.MediaType) ([]core.RatingKey, error)
	EpisodeKeys(context.Context, core.RatingKey) (map[[2]int]core.RatingKey, error)
	core.StepAsideCatalogue
}

type snapshot struct {
	rev              int64
	protocol         core.Protocol
	items            map[string]matched
	unreachableSince int64
	offline          bool
}

type Service struct {
	db        *sql.DB
	sealer    config.FieldSealer
	cat       Catalog
	client    *http.Client
	log       *slog.Logger
	wake      chan struct{}
	tvIndex   atomic.Pointer[indexedShows]
	held      atomic.Pointer[map[core.Protocol]core.StepAsideHeld]
	mu        sync.Mutex
	snapshots map[int64]snapshot
	revision  uint64
}

func New(db *sql.DB, sealer config.FieldSealer, cat Catalog, log *slog.Logger) *Service {
	client := *egress.Client(egress.CapDirect, 20*time.Second)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Service{db: db, sealer: sealer, cat: cat, client: &client, log: log, wake: make(chan struct{}, 1)}
}

func Supported(protocol core.Protocol) bool {
	return protocol == "jellyfin" || protocol == "emby" || protocol == "silo"
}

func (s *Service) Held(protocol core.Protocol) core.StepAsideHeld {
	if s != nil {
		if held := s.held.Load(); held != nil {
			return (*held)[protocol]
		}
	}
	return core.StepAsideHeld{}
}

type scanner interface{ Scan(...any) error }

func scanServer(row scanner, extra ...any) (Server, error) {
	var v Server
	err := row.Scan(append([]any{&v.ID, &v.Protocol, &v.Name, &v.URL, &v.StepAside, &v.CheckedAt, &v.Problem, &v.unreachableSince}, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		err = core.ErrNotFound
	}
	return v, err
}

func (s *Service) List(ctx context.Context) ([]Server, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+columns+" FROM media_servers ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Server{}
	for rows.Next() {
		v, err := scanServer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Service) get(ctx context.Context, id int64) (Server, error) {
	return scanServer(s.db.QueryRowContext(ctx, "SELECT "+columns+" FROM media_servers WHERE id=?", id))
}

func (s *Service) Save(ctx context.Context, id int64, in Settings) (Server, error) {
	in.Name, in.Username = strings.TrimSpace(in.Name), strings.TrimSpace(in.Username)
	if in.Protocol != "silo" || in.Username == "" {
		in.Token = strings.TrimSpace(in.Token)
	}
	base, err := serverURL(in.URL)
	if err != nil || !Supported(in.Protocol) {
		return Server{}, ErrInvalid
	}
	in.URL = base.String()
	if in.Name == "" {
		in.Name = base.Host
	}
	var old Server
	var sealed string
	var settingsRev int64
	if id != 0 {
		old, err = scanServer(s.db.QueryRowContext(ctx, "SELECT "+columns+", secret, settings_rev FROM media_servers WHERE id=?", id), &sealed, &settingsRev)
		if err != nil {
			return Server{}, err
		}
		if old.Protocol != in.Protocol {
			return Server{}, ErrInvalid
		}
	}
	changed := id == 0 || old.URL != in.URL || in.Token != ""
	if changed {
		var raw []byte
		if in.Token == "" {
			if id == 0 {
				return Server{}, ErrInvalid
			}
			plain, _, err := config.OpenWith(s.sealer, sealed, "media_servers", string(in.Protocol), old.URL)
			if err != nil {
				return Server{}, err
			}
			raw = []byte(plain)
		} else {
			secret := credential{Token: in.Token}
			if in.Protocol == "silo" {
				secret.Username = in.Username
			}
			raw, err = json.Marshal(secret)
			if err != nil {
				return Server{}, err
			}
		}
		if err := s.withCredential(ctx, in.Protocol, in.URL, string(raw), func(access serverAccess) error {
			_, err := s.page(ctx, in.Protocol, in.URL, access, "movie", 0, "", 1)
			return err
		}); err != nil {
			return Server{}, err
		}
		sealed, err = config.SealWith(s.sealer, string(raw), "media_servers", string(in.Protocol), in.URL)
		if err != nil {
			return Server{}, err
		}
	}
	switch {
	case id == 0:
		err = s.db.QueryRowContext(ctx, `INSERT INTO media_servers(protocol,name,url,secret) VALUES(?,?,?,?) ON CONFLICT DO NOTHING RETURNING id`, in.Protocol, in.Name, in.URL, sealed).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return Server{}, ErrInvalid
		}
	case changed:
		err = s.mutate(ctx, `UPDATE media_servers SET name=?,url=?,secret=?,settings_rev=settings_rev+1,snapshot_rev=snapshot_rev+1,snapshot='{}',next_run=0,checked_at=0,problem='',unreachable_since=0 WHERE id=? AND settings_rev=?`, in.Name, in.URL, sealed, id, settingsRev)
	default:
		err = s.mutate(ctx, `UPDATE media_servers SET name=? WHERE id=? AND settings_rev=?`, in.Name, id, settingsRev)
	}
	if err != nil {
		return Server{}, err
	}
	s.signal()
	return s.get(ctx, id)
}

func (s *Service) mutate(ctx context.Context, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return core.ErrNotFound
	}
	return nil
}

func (s *Service) Remove(ctx context.Context, id int64) error {
	return s.mutate(ctx, "DELETE FROM media_servers WHERE id=?", id)
}

func (s *Service) SetStepAside(ctx context.Context, id int64, next bool) (Server, error) {
	if err := s.mutate(ctx, "UPDATE media_servers SET step_aside=? WHERE id=?", store.BoolInt(next), id); err != nil {
		return Server{}, err
	}
	return s.get(ctx, id)
}

func (s *Service) Refresh(ctx context.Context, id int64) (Server, error) {
	// A revision change ensures a refresh during a scan queues another pass.
	if err := s.mutate(ctx, "UPDATE media_servers SET next_run=0,settings_rev=settings_rev+1,force_rematch=1 WHERE id=?", id); err != nil {
		return Server{}, err
	}
	s.signal()
	return s.get(ctx, id)
}

func (s *Service) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Poll keeps read snapshots current on every node. Library data is only read
// when the active server set or a snapshot revision changes.
func (s *Service) Poll(ctx context.Context, refreshPlex func(context.Context)) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		if refreshPlex != nil {
			refreshPlex(ctx)
		}
		if err := s.Reload(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("read media server snapshot", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Service) Reload(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadIndex(ctx); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT id,protocol,snapshot_rev,unreachable_since FROM media_servers WHERE step_aside=1 AND snapshot_rev>0")
	if err != nil {
		return err
	}
	defer rows.Close()
	next := make(map[int64]snapshot)
	cutoff := core.StepAsideOfflineCutoff(time.Now())
	changed := false
	for rows.Next() {
		var id int64
		var v snapshot
		if err := rows.Scan(&id, &v.protocol, &v.rev, &v.unreachableSince); err != nil {
			return err
		}
		v.offline = v.unreachableSince > 0 && v.unreachableSince <= cutoff
		if old, ok := s.snapshots[id]; ok && old.rev == v.rev {
			v.items = old.items
			changed = changed || old.offline != v.offline
		}
		next[id] = v
	}
	if err := rows.Err(); err != nil {
		return err
	}
	changed = changed || len(next) != len(s.snapshots)
	for id, v := range next {
		if v.items != nil {
			continue
		}
		var raw string
		if err := s.db.QueryRowContext(ctx, "SELECT snapshot FROM media_servers WHERE id=? AND snapshot_rev=?", id, v.rev).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			} // The writer will reload, or the next poll will.
			return err
		}
		if err := json.Unmarshal([]byte(raw), &v.items); err != nil {
			return err
		}
		next[id] = v
		changed = true
	}
	s.snapshots = next
	if !changed {
		return nil
	}

	s.revision++
	views := make(map[core.Protocol]core.StepAsideHeld)
	shows := make(map[core.Protocol]map[core.RatingKey]struct{})
	for id, v := range next {
		if v.offline {
			continue
		}
		h, ok := views[v.protocol]
		if !ok {
			h = core.StepAsideHeld{Rev: s.revision, Movies: map[core.RatingKey]struct{}{}, Episodes: map[core.RatingKey]struct{}{}, EpisodeShows: map[core.RatingKey]core.RatingKey{}, ShowCopies: map[core.RatingKey]map[int64]core.StepAsideShowCopy{}}
			views[v.protocol] = h
			shows[v.protocol] = map[core.RatingKey]struct{}{}
		}
		for _, m := range v.items {
			for _, key := range m.Keys {
				switch key.Kind() {
				case core.KindMovie:
					h.Movies[key] = struct{}{}
				case core.KindEpisode:
					h.Episodes[key] = struct{}{}
					parent := m.Show
					if parent == 0 {
						parent = key.Parent().Parent()
					}
					if parent != 0 {
						h.EpisodeShows[key] = parent
						core.AddStepAsideEpisode(h.ShowCopies, id, parent, key)
						shows[v.protocol][parent] = struct{}{}
					}
				}
			}
		}
	}
	for protocol, h := range views {
		for show := range maps.Keys(shows[protocol]) {
			h.Shows = append(h.Shows, show)
		}
		views[protocol] = h
	}
	s.held.Store(&views)
	return nil
}

func (s *Service) Run(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		if err := s.runDue(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("sync media servers", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.wake:
		}
	}
}

func (s *Service) runDue(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM media_servers WHERE next_run<=? ORDER BY next_run,id", time.Now().Unix())
	if err != nil {
		return err
	}
	defer rows.Close()
	var due []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		due = append(due, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range due {
		if err := s.sync(ctx, id); err != nil && ctx.Err() == nil {
			s.log.Warn("sync media server", "id", id, "error", err)
		}
	}
	return ctx.Err()
}

func (s *Service) sync(ctx context.Context, id int64) error {
	var secret, raw string
	var rev int64
	var forceRematch int
	v, err := scanServer(s.db.QueryRowContext(ctx, "SELECT "+columns+", secret, snapshot, settings_rev, force_rematch FROM media_servers WHERE id=?", id), &secret, &raw, &rev, &forceRematch)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	token, _, err := config.OpenWith(s.sealer, secret, "media_servers", string(v.Protocol), v.URL)
	var previous map[string]matched
	if err == nil {
		err = json.Unmarshal([]byte(raw), &previous)
	}
	var next map[string]matched
	if err == nil {
		run, cancel := context.WithTimeout(ctx, 30*time.Minute)
		err = s.withCredential(run, v.Protocol, v.URL, token, func(access serverAccess) error {
			var scanErr error
			next, scanErr = s.scan(run, v, access, previous, forceRematch != 0, func() error {
				if v.unreachableSince == 0 {
					return nil
				}
				if _, err := s.db.ExecContext(run, `UPDATE media_servers SET unreachable_since=0,checked_at=?,problem=''
					WHERE id=? AND settings_rev=?`, time.Now().Unix(), id, rev); err != nil {
					return err
				}
				return s.Reload(run)
			})
			return scanErr
		})
		cancel()
	}
	now := time.Now()
	if err != nil {
		var rejection *Rejection
		offline := v.Protocol != "silo" && (errors.Is(err, errUnreachable) || (errors.As(err, &rejection) && rejection.Status >= 500))
		_, saveErr := s.db.ExecContext(ctx, `UPDATE media_servers SET problem='sync_failed',next_run=?,
			unreachable_since=CASE
				WHEN ?<>0 AND unreachable_since=0 THEN ?
				ELSE unreachable_since END
			WHERE id=? AND settings_rev=?`, now.Add(5*time.Minute).Unix(), offline, now.Unix(), id, rev)
		return errors.Join(err, saveErr)
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if string(encoded) == raw {
		_, err = s.db.ExecContext(ctx, "UPDATE media_servers SET checked_at=?,problem='',unreachable_since=0,next_run=?,force_rematch=0 WHERE id=? AND settings_rev=?", now.Unix(), now.Add(30*time.Minute).Unix(), id, rev)
		return err
	}
	_, err = s.db.ExecContext(ctx, "UPDATE media_servers SET snapshot=?,snapshot_rev=snapshot_rev+1,checked_at=?,problem='',unreachable_since=0,next_run=?,force_rematch=0 WHERE id=? AND settings_rev=?", string(encoded), now.Unix(), now.Add(30*time.Minute).Unix(), id, rev)
	if err != nil {
		return err
	}
	return s.Reload(ctx)
}

func serverURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, ErrInvalid
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = strings.TrimRight(u.RawPath, "/")
	return u, nil
}

func number(v int) string { return strconv.Itoa(v) }
