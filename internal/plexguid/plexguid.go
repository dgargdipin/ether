// Package plexguid maps verified external identities through Plex's metadata
// provider. It never invents plex:// IDs or grants Plex account entitlements.
package plexguid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/plexprovider"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("plexguid", 1, `CREATE TABLE plexguid_mappings(rating_key INTEGER PRIMARY KEY,guid TEXT NOT NULL,checked_at INTEGER NOT NULL);`)
	store.Register("plexguid", 3, `CREATE TABLE plexguid_verified(rating_key INTEGER PRIMARY KEY, guid TEXT NOT NULL);`)
	// Older child mappings did not retain their parent identity. Keep serving
	// them while the repair worker checks their ancestry.
	store.Register("plexguid", 4, `CREATE TABLE plexguid_parentage(rating_key INTEGER PRIMARY KEY, parent_key INTEGER NOT NULL, parent_guid TEXT NOT NULL);`)
	store.Register("plexguid", 5, `CREATE INDEX plexguid_parentage_parent ON plexguid_parentage(parent_key);`)
	store.Register("plexguid", 2, `CREATE INDEX plexguid_mappings_guid ON plexguid_mappings(guid);`)
	// A newly written mapping records the canonical Plex record's external id
	// (TMDB) and, for a movie or show, its title and year, and is served only
	// while that record matches its guid. Rows written before this table
	// existed have no record: they keep serving as legacy while the repair
	// worker re-verifies each under the stricter rule.
	store.Register("plexguid", 6, `CREATE TABLE plexguid_identity(rating_key INTEGER PRIMARY KEY, guid TEXT NOT NULL, tmdb INTEGER NOT NULL DEFAULT 0, title TEXT NOT NULL DEFAULT '', year INTEGER NOT NULL DEFAULT 0);`)
	// credits_rule marks an identity record proved under the credit check
	// (canonical directors / top-billed cast must not positively disagree with
	// the catalogue). Records written before this column existed default to 0
	// and keep serving while the repair worker re-verifies them, so an
	// already-mapped title whose Plex record carries merged credits is
	// corrected without blanking the whole library.
	store.Register("plexguid", 7, `ALTER TABLE plexguid_identity ADD COLUMN credits_rule INTEGER NOT NULL DEFAULT 0;`)
	// The credit check now also compares a movie's cast when its directors
	// agree; records proved under the director-only check are re-verified.
	store.Register("plexguid", 8, `UPDATE plexguid_identity SET credits_rule=0 WHERE credits_rule=1;`)
	// Per-title Plex provider credits (real 24-hex person tagKeys, fallback
	// portraits, slug and age rating), invalidated when the title's verified
	// plex:// guid or catalogue refresh stamp changes.
	store.Register("plexguid", 9, `CREATE TABLE plexguid_title_credits(rating_key INTEGER PRIMARY KEY, guid TEXT NOT NULL, catalog_stamp INTEGER NOT NULL DEFAULT 0, fetched_at INTEGER NOT NULL, payload TEXT NOT NULL);`)
	// Reverse index from real 24-hex Plex person tagKeys to TMDB person IDs
	// so /library/people/{tagKey} and /library/people/{tagKey}/media resolve
	// directly in O(1) without scanning titles.
	store.Register("plexguid", 10, `CREATE TABLE plexguid_person_map(tag_key TEXT PRIMARY KEY, person_tmdb INTEGER NOT NULL, name TEXT NOT NULL DEFAULT '', thumb TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL DEFAULT 0);
CREATE INDEX plexguid_person_map_tmdb ON plexguid_person_map(person_tmdb);`)
}

const (
	cacheTTL         = 30 * 24 * time.Hour
	recheckInterval  = 24 * time.Hour
	bgWorkers        = 2
	bgQueueSize      = 256
	bgLookupTimeout  = 10 * time.Second
	childrenPageSize = 50
	maxChildrenItems = 2500
)

type Options struct {
	HTTP *http.Client
	// ClientIdentifier is the per-install X-Plex-Client-Identifier.
	ClientIdentifier func() string
	BaseURL          string
	Token            func() string
	Background       bool
	// Namesakes reports whether the catalogue holds another title of the same
	// type that shares this key's normalized name and a near year. A legacy
	// mapping (stored before identity records existed) on a title with a
	// namesake cannot be trusted: the guid may name the other work. It is an
	// optional dependency, injected by the app so this package never imports
	// the catalogue. Nil disables the check.
	Namesakes func(context.Context, core.RatingKey) (bool, error)
	// EnsureTitle warms the local catalogue row for a rating key discovered
	// via reverse GUID lookup so identity verification has the local title and
	// release year even when the title has never been opened before.
	EnsureTitle func(context.Context, core.RatingKey) error
}

type Service struct {
	db *sql.DB
	o  Options

	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	closeOne sync.Once

	mu      sync.Mutex
	idle    *sync.Cond
	pending map[core.RatingKey]bool
	// idleSignal is open while a key is pending (Idle).
	idleSignal chan struct{}
	// force marks queued keys whose stored mapping must be re-verified rather
	// than served from the hot-path cache (see requestRepair).
	force         map[core.RatingKey]bool
	jobs          chan core.RatingKey
	flights       map[core.RatingKey]*resolveFlight
	creditFlights map[creditRevision]*creditFlight
	creditFails   map[core.RatingKey]creditFailure
}

type resolveFlight struct {
	done chan struct{}
	guid string
}

const maxBoundedResolveFlights = 8

func New(db *sql.DB, o Options) *Service {
	if o.HTTP == nil {
		o.HTTP = egress.Client(egress.CapDirect, 5*time.Second)
	}
	if o.BaseURL == "" {
		o.BaseURL = "https://metadata.provider.plex.tv"
	}
	if o.ClientIdentifier == nil {
		// Unconfigured fixtures still get an id of their own, fixed for
		// this Service, never one shared across installs.
		fixed := ClientIdentifier("", "")
		o.ClientIdentifier = func() string { return fixed }
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		db:      db,
		o:       o,
		ctx:     ctx,
		cancel:  cancel,
		pending: map[core.RatingKey]bool{},
		force:   map[core.RatingKey]bool{},
	}
	s.idle = sync.NewCond(&s.mu)
	if o.Background {
		s.jobs = make(chan core.RatingKey, bgQueueSize)
		for i := 0; i < bgWorkers; i++ {
			s.wg.Add(1)
			go s.worker()
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			<-ctx.Done()
			s.mu.Lock()
			s.idle.Broadcast()
			s.mu.Unlock()
		}()
	}
	return s
}

// ClientIdentifier returns the per-install X-Plex-Client-Identifier used by s.
func (s *Service) ClientIdentifier() string {
	if s == nil {
		return ""
	}
	return s.clientIdentifier()
}

func (s *Service) Close() {
	s.closeOne.Do(func() {
		// Synchronize with request-driven lookups adding themselves to wg.
		s.mu.Lock()
		s.cancel()
		s.mu.Unlock()
		s.wg.Wait()
	})
}

// Wait blocks until all queued background GUID resolutions finish.
func (s *Service) Wait() {
	if s.jobs == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.pending) > 0 && s.ctx.Err() == nil {
		s.idle.Wait()
	}
}

// Schedule queues keys for asynchronous plex:// GUID resolution when
// Background is enabled. Callers pass only titles a client actually opened;
// listing or browsing a title never resolves it.
func (s *Service) Schedule(keys ...core.RatingKey) {
	if s == nil || s.jobs == nil || s.ctx.Err() != nil {
		return
	}
	if s.o.Token == nil || s.o.Token() == "" {
		return
	}
	for _, k := range keys {
		if !resolvableKey(k) {
			continue
		}
		s.mu.Lock()
		if s.pending[k] {
			s.mu.Unlock()
			continue
		}
		s.pending[k] = true
		s.busyLocked()
		s.mu.Unlock()
		select {
		case s.jobs <- k:
		default:
			s.done(k)
		}
	}
}

func (s *Service) worker() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case k := <-s.jobs:
			func() {
				defer s.done(k)
				rctx, cancel := context.WithTimeout(perftrace.WithOrigin(s.ctx, "plexguid resolve"), bgLookupTimeout)
				defer cancel()
				s.mu.Lock()
				forced := s.force[k]
				delete(s.force, k)
				s.mu.Unlock()
				if forced {
					_, _ = s.reverify(rctx, k)
				} else {
					_, _ = s.Resolve(rctx, k)
				}
			}()
		}
	}
}

func (s *Service) done(k core.RatingKey) {
	s.mu.Lock()
	delete(s.pending, k)
	delete(s.force, k)
	if len(s.pending) == 0 {
		s.idle.Broadcast()
		if s.idleSignal != nil {
			close(s.idleSignal)
			s.idleSignal = nil
		}
	}
	s.mu.Unlock()
}

// busyLocked opens the idle signal for a newly pending key; s.mu is held.
func (s *Service) busyLocked() {
	if s.idleSignal == nil {
		s.idleSignal = make(chan struct{})
	}
}

// Idle returns nil when no GUID resolution is queued or running, or a
// signal closed when the last one finishes.
func (s *Service) Idle() <-chan struct{} {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.idleSignal
}

var validGUID = regexp.MustCompile(`^plex://(movie|show|season|episode)/[a-f0-9]{24}$`)

func resolvableKey(k core.RatingKey) bool {
	if k.Allocated() {
		return true
	}
	switch k.Kind() {
	case core.KindMovie, core.KindShow:
		return k.TMDB() > 0
	case core.KindSeason:
		return k.TMDB() > 0 && k.Season() >= 0 && k.Season() < 9000
	case core.KindEpisode:
		return k.TMDB() > 0 && k.Season() >= 0 && k.Season() < 9000 && k.Episode() > 0
	default:
		return false
	}
}

// identityVerified is the condition under which a stored mapping may be
// served. A mapping written under this rule carries an identity record for the
// same guid. A mapping stored before identity records existed (a legacy row)
// has no record; the read paths withhold it (withheldLegacy) until a use of
// the title re-verifies it. Once a record exists it must match, so a re-verification that disproves the guid
// withholds it. Every mapping must still be verified.
const identityVerified = `(NOT EXISTS (SELECT 1 FROM plexguid_verified v WHERE v.rating_key=m.rating_key LIMIT 1 OFFSET 0) OR EXISTS (SELECT 1 FROM plexguid_verified v WHERE v.rating_key=m.rating_key AND v.guid=m.guid LIMIT 1 OFFSET 0)) AND (NOT EXISTS (SELECT 1 FROM plexguid_identity i WHERE i.rating_key=m.rating_key LIMIT 1 OFFSET 0) OR EXISTS (SELECT 1 FROM plexguid_identity i WHERE i.rating_key=m.rating_key AND i.guid=m.guid LIMIT 1 OFFSET 0))`

// identityExists is true when the mapping row for m carries an identity record
// matching its guid. A false value on a row with a guid is what makes it a
// legacy row: one that identityVerified serves only because no record exists.
const identityExists = `EXISTS (SELECT 1 FROM plexguid_identity i WHERE i.rating_key=m.rating_key AND i.guid=m.guid)`

// staleCreditsRule marks proofs predating mandatory year verification (rule 2).
const staleCreditsRule = `EXISTS (SELECT 1 FROM plexguid_identity i WHERE i.rating_key=m.rating_key AND i.guid=m.guid AND i.credits_rule<>2)`

// childGUIDCollision uses the reverse GUID index. If the reverse route
// cannot identify a unique child, the forward route must fall back to its
// local GUID as well. Reverify both claimants through their parent trees.
var childGUIDCollision = `(` + verifiedKeyKind + ` IN (3,4) AND m.guid<>'' AND EXISTS
 (SELECT 1 FROM plexguid_mappings peer WHERE peer.guid=m.guid AND peer.rating_key<>m.rating_key))`

// identityCurrent is true when the mapping row carries a current rule-2 proof.
const identityCurrent = `EXISTS (SELECT 1 FROM plexguid_identity i WHERE i.rating_key=m.rating_key AND i.guid=m.guid AND i.credits_rule=2 LIMIT 1 OFFSET 0)`

// VerifiedMappingSQL matches the same current proof required by Cached. Its
// only parameter is the cache freshness cutoff in Unix seconds.
func VerifiedMappingSQL(keyColumn, guidColumn string) (string, int64) {
	return `EXISTS (SELECT 1 FROM plexguid_mappings m WHERE m.rating_key=` + keyColumn + ` AND m.guid=` + guidColumn +
		` AND m.checked_at>? AND ` + identityVerified + ` AND ` + identityCurrent + ` LIMIT 1 OFFSET 0)`, time.Now().Add(-cacheTTL).Unix()
}

// unprovenMapping reports whether k currently has a stored guid not proved
// under the current rule: a legacy row (no identity record) or one whose
// identity predates the credit check. One indexed primary-key read.
func (s *Service) unprovenMapping(ctx context.Context, k core.RatingKey) bool {
	var unproven bool
	_ = s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM plexguid_mappings m WHERE m.rating_key=? AND m.guid<>'' AND (NOT (`+identityExists+`) OR `+staleCreditsRule+`))`, int64(k)).Scan(&unproven)
	return unproven
}

// withheldLegacy reports whether k's stored guid is not proved under the
// current rule. A caller that is acting on this one title (a client sent its
// guid) asks for its re-verification; the row is withheld until then.
func (s *Service) withheldLegacy(ctx context.Context, k core.RatingKey) bool {
	if s == nil {
		return false
	}
	if !s.unprovenMapping(ctx, k) {
		return false
	}
	s.requestRepair(k)
	return true
}

// requestRepair re-verifies k's stored mapping in the background. Only a use
// of that one title asks for it: a client that sent its guid or opened it.
// Reads that list titles never do, and nothing walks the stored mappings; a
// mapping that is not proved under the current rule is withheld until a use
// re-verifies it. A full queue drops the request; the next use asks again.
func (s *Service) requestRepair(k core.RatingKey) {
	if s == nil || s.jobs == nil || s.ctx.Err() != nil {
		return
	}
	if s.o.Token == nil || s.o.Token() == "" {
		return
	}
	s.queueRepair(k)
}

// queueRepair marks k for forced re-verification and sends it to a worker. It
// returns false when the key is already pending or the worker queue is full.
func (s *Service) queueRepair(k core.RatingKey) bool {
	if !resolvableKey(k) {
		return false
	}
	s.mu.Lock()
	if s.pending[k] {
		s.mu.Unlock()
		return false
	}
	s.pending[k] = true
	s.busyLocked()
	s.force[k] = true
	s.mu.Unlock()
	select {
	case s.jobs <- k:
		return true
	default:
		s.done(k)
		return false
	}
}

// Cached returns k's current proof, or "" without network I/O. It is a read:
// an older or unproved mapping is withheld, never queued for repair.
func (s *Service) Cached(ctx context.Context, k core.RatingKey) string {
	var guid string
	var hasIdentity, staleCredits, collision bool
	_ = s.db.QueryRowContext(ctx, `SELECT m.guid, `+identityExists+`, `+staleCreditsRule+`, `+childGUIDCollision+` FROM plexguid_mappings m WHERE m.rating_key=? AND m.checked_at>? AND `+identityVerified, int64(k), time.Now().Add(-cacheTTL).Unix()).Scan(&guid, &hasIdentity, &staleCredits, &collision)
	if guid == "" {
		return ""
	}
	if !hasIdentity || staleCredits || collision {
		return ""
	}
	return guid
}

// CachedMany batch-loads the current proofs Cached returns, in one read,
// without network activity or queued work.
func (s *Service) CachedMany(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]string {
	if s == nil || s.db == nil || len(keys) == 0 {
		return nil
	}
	uniq := make([]core.RatingKey, 0, len(keys))
	seen := make(map[core.RatingKey]struct{}, len(keys))
	for _, k := range keys {
		if k == 0 {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		uniq = append(uniq, k)
	}
	if len(uniq) == 0 {
		return nil
	}
	cutoff := time.Now().Add(-cacheTTL).Unix()
	out := make(map[core.RatingKey]string, len(uniq))
	dialect := store.DialectOf(s.db)
	source, arg := store.IntegerKeyRows(dialect, uniq)
	from := `plexguid_mappings m JOIN plexguid_identity i ON i.rating_key=m.rating_key`
	keyFilter := `m.rating_key IN (` + source + `) AND `
	if dialect == store.SQLite {
		// Walk the distinct input keys and probe both primary keys in order.
		from = `(` + source + `) keys
			CROSS JOIN plexguid_mappings m ON m.rating_key=keys.value
			CROSS JOIN plexguid_identity i ON i.rating_key=m.rating_key`
		keyFilter = ""
	}
	// A current matching proof is required either way, so use its one row
	// for both identity and credit checks. An older verification row may
	// be absent, but when present it must still agree with the proof.
	query := `SELECT m.rating_key,m.guid FROM ` + from + `
		LEFT JOIN plexguid_verified v ON v.rating_key=m.rating_key
		WHERE ` + keyFilter + `m.checked_at>? AND m.guid<>''
			AND i.guid=m.guid AND i.credits_rule=2
			AND (v.rating_key IS NULL OR v.guid=m.guid)
			AND NOT ` + childGUIDCollision
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), query, arg, cutoff)
	if err != nil {
		return out
	}
	for rows.Next() {
		var key core.RatingKey
		var guid string
		if err := rows.Scan(&key, &guid); err == nil {
			out[key] = guid
		}
	}
	if err := rows.Err(); err != nil {
		slog.Default().Warn("plexguid: cached mappings not fully loaded", "err", err)
	}
	_ = rows.Close()
	return out
}

func (s *Service) freshCached(ctx context.Context, k core.RatingKey) (string, bool) {
	var cached string
	var at int64
	var hasIdentity, staleCredits bool
	if e := s.db.QueryRowContext(ctx, `SELECT m.guid,m.checked_at, `+identityExists+`, `+staleCreditsRule+` FROM plexguid_mappings m WHERE m.rating_key=? AND (m.guid='' OR (`+identityVerified+` AND NOT `+childGUIDCollision+`)) AND (`+verifiedKeyKind+` NOT IN (3,4) OR m.guid='' OR EXISTS (SELECT 1 FROM plexguid_parentage p WHERE p.rating_key=m.rating_key))`, int64(k)).Scan(&cached, &at, &hasIdentity, &staleCredits); e == nil && time.Since(time.Unix(at, 0)) < recheckInterval {
		// An unproven row is not fresh: the caller resolves it now, which
		// either proves the guid or drops it.
		if cached != "" && (!hasIdentity || staleCredits) {
			return "", false
		}
		return cached, true
	}
	return "", false
}

// identityRecord is the evidence that a plex:// guid belongs to one local
// title: the canonical Plex record's TMDB id and, for movies and shows, its
// title and year. An empty GUID (no verified identity) stores no record.
type identityRecord struct {
	GUID      string
	TMDB      int64
	Title     string
	Year      int
	Allocated bool
}

// storeMapping records a title's own identity. A guid is stored with the
// evidence its resolution proved; storeMapping's callers each supply it.
func (s *Service) storeMapping(ctx context.Context, k core.RatingKey, id identityRecord, now int64) error {
	return s.storeMappingIdentity(ctx, k, id, now, 0, "", false)
}

func (s *Service) storeMappingUnder(ctx context.Context, k core.RatingKey, id identityRecord, now int64, parent core.RatingKey, parentGUID string) error {
	return s.storeMappingIdentity(ctx, k, id, now, parent, parentGUID, false)
}

func (s *Service) storeMappingIdentity(ctx context.Context, k core.RatingKey, id identityRecord, now int64, parent core.RatingKey, parentGUID string, reverse bool) error {
	guid := id.GUID
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "plexguid:"+k.String()); err != nil {
		return err
	}
	if reverse {
		var conflict int
		query := `SELECT 1 FROM plexguid_mappings m WHERE m.rating_key=? AND m.guid<>? AND ` + identityVerified + ` AND ` + identityCurrent
		err := tx.QueryRowContext(ctx, query, int64(k), guid).Scan(&conflict)
		if err == nil {
			return ErrAmbiguous
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if parent != 0 {
		var current string
		err = tx.QueryRowContext(ctx, `SELECT m.guid FROM plexguid_mappings m JOIN plexguid_verified v ON v.rating_key=m.rating_key AND v.guid=m.guid WHERE m.rating_key=?`, int64(parent)).Scan(&current)
		if err != nil || current != parentGUID {
			return fmt.Errorf("Plex parent identity changed")
		}
	}
	var old string
	if err = tx.QueryRowContext(ctx, `SELECT guid FROM plexguid_mappings WHERE rating_key=?`, int64(k)).Scan(&old); err != nil && err != sql.ErrNoRows {
		return err
	}
	if old != guid {
		if _, err := tx.ExecContext(ctx, `DELETE FROM plexguid_title_credits WHERE rating_key=? AND guid<>?`, int64(k), guid); err != nil {
			return err
		}
		// Delete only children whose recorded parentage proves they belong
		// to the old tree. Unknown legacy children stay available.
		remove := func(query string, args ...any) error {
			for _, table := range []string{"plexguid_verified", "plexguid_identity", "plexguid_mappings", "plexguid_title_credits", "plexguid_parentage"} {
				if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE rating_key IN (`+query+`)`, args...); err != nil {
					return err
				}
			}
			return nil
		}
		if k.Kind() == core.KindShow {
			q := `SELECT ep.rating_key FROM plexguid_parentage ep JOIN plexguid_parentage sea ON ep.parent_key=sea.rating_key WHERE sea.parent_key=? AND sea.parent_guid<>?`
			if err = remove(q, int64(k), guid); err != nil {
				return err
			}
		}
		if k.Kind() == core.KindShow || k.Kind() == core.KindSeason {
			q := `SELECT rating_key FROM plexguid_parentage WHERE parent_key=? AND parent_guid<>?`
			if err = remove(q, int64(k), guid); err != nil {
				return err
			}
		}
		// A child's proof is tied to its parent's identity. Drop those proofs
		// when a parent changes so they are resolved through the new tree.
		var ranges [][2]core.RatingKey
		switch k.Kind() {
		case core.KindShow:
			ranges = append(ranges, [2]core.RatingKey{core.SeasonKey(k.TMDB(), 0), core.SeasonKey(k.TMDB()+1, 0)}, [2]core.RatingKey{core.EpisodeKey(k.TMDB(), 0, 0), core.EpisodeKey(k.TMDB()+1, 0, 0)})
		case core.KindSeason:
			ranges = append(ranges, [2]core.RatingKey{core.EpisodeKey(k.TMDB(), k.Season(), 0), core.EpisodeKey(k.TMDB(), k.Season()+1, 0)})
		}
		if k.Allocated() {
			ranges = nil // recorded parentage is authoritative for allocated keys
		}
		for _, bounds := range ranges {
			for _, table := range []string{"plexguid_verified", "plexguid_identity"} {
				if _, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE rating_key>=? AND rating_key<?`, int64(bounds[0]), int64(bounds[1])); err != nil {
					return err
				}
			}
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO plexguid_mappings(rating_key,guid,checked_at) VALUES(?,?,?) ON CONFLICT(rating_key) DO UPDATE SET guid=excluded.guid,checked_at=excluded.checked_at`, int64(k), guid, now); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO plexguid_verified(rating_key,guid) VALUES(?,?) ON CONFLICT(rating_key) DO UPDATE SET guid=excluded.guid`, int64(k), guid); err != nil {
		return err
	}
	// Only a verified, externally identified record may be served; any other
	// mapping is stored without proof so no client sees an unverified guid.
	verified := id.TMDB > 0 || (k.Allocated() && id.Allocated)
	if _, err = tx.ExecContext(ctx, `DELETE FROM plexguid_identity WHERE rating_key=?`, int64(k)); err != nil {
		return err
	}
	if verified {
		if _, err = tx.ExecContext(ctx, `INSERT INTO plexguid_identity(rating_key,guid,tmdb,title,year,credits_rule) VALUES(?,?,?,?,?,2) ON CONFLICT(rating_key) DO UPDATE SET guid=excluded.guid,tmdb=excluded.tmdb,title=excluded.title,year=excluded.year,credits_rule=2`, int64(k), guid, id.TMDB, id.Title, id.Year); err != nil {
			return err
		}
	}
	if parent != 0 {
		if _, err = tx.ExecContext(ctx, `INSERT INTO plexguid_parentage(rating_key,parent_key,parent_guid) VALUES(?,?,?) ON CONFLICT(rating_key) DO UPDATE SET parent_key=excluded.parent_key,parent_guid=excluded.parent_guid`, int64(k), int64(parent), parentGUID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Service) Resolve(ctx context.Context, k core.RatingKey) (string, error) {
	return s.resolve(ctx, k, true)
}

// ResolveBounded returns a cached verified plex:// GUID immediately, or waits
// at most wait for one deduplicated detached resolution to finish. With a
// zero or expired wait, the lookup continues in the background within the service
// lifecycle so subsequent opens hit the durable cache without blocking this
// response beyond wait.
func (s *Service) ResolveBounded(ctx context.Context, k core.RatingKey, wait time.Duration) string {
	if s == nil || !resolvableKey(k) || s.ctx.Err() != nil {
		return ""
	}
	if g := s.Cached(ctx, k); g != "" {
		return g
	}
	if s.o.Token == nil || s.o.Token() == "" {
		return ""
	}
	if !s.unprovenMapping(ctx, k) {
		if cached, ok := s.freshCached(ctx, k); ok {
			return cached
		}
	}
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return ""
	}
	f := s.flights[k]
	if f == nil && len(s.flights) < maxBoundedResolveFlights {
		if s.flights == nil {
			s.flights = map[core.RatingKey]*resolveFlight{}
		}
		f = &resolveFlight{done: make(chan struct{})}
		s.flights[k] = f
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			bg, cancel := context.WithTimeout(s.ctx, bgLookupTimeout)
			defer cancel()
			g, _ := s.Resolve(bg, k)
			f.guid = g
			s.mu.Lock()
			delete(s.flights, k)
			s.mu.Unlock()
			close(f.done)
		}()
	}
	s.mu.Unlock()
	if f == nil || wait <= 0 {
		return ""
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-f.done:
		return f.guid
	case <-timer.C:
		return ""
	case <-ctx.Done():
		return ""
	}
}

// reverify is the repair worker's entry point. For a stored movie or show it
// re-checks the existing guid against its canonical record: a pass grants the
// identity record so the row keeps serving, a fail falls back to a fresh
// search (which may find the right guid) and otherwise drops the mapping. Any
// other key (season, episode, or an empty-guid negative cache) resolves
// through the normal path without the hot-cache shortcut.
func (s *Service) reverify(ctx context.Context, k core.RatingKey) (string, error) {
	if !resolvableKey(k) || (k.Kind() != core.KindMovie && k.Kind() != core.KindShow) {
		return s.resolve(ctx, k, false)
	}
	if s.o.Token == nil || s.o.Token() == "" {
		return "", core.ErrUnauthorized
	}
	kind := "movie"
	if k.Kind() == core.KindShow {
		kind = "show"
	}
	var stored string
	if err := s.db.QueryRowContext(ctx, `SELECT guid FROM plexguid_mappings WHERE rating_key=?`, int64(k)).Scan(&stored); err != nil {
		stored = ""
	}
	if validKindGUID(stored, kind) {
		id, ok, err := s.verifyTitle(ctx, k, kind, stored, s.localIdentity(ctx, k))
		if err != nil {
			return "", err
		}
		if ok {
			// Keep the exact stored guid and record its proof.
			if _, err := s.db.ExecContext(ctx, `INSERT INTO plexguid_verified(rating_key,guid) VALUES(?,?) ON CONFLICT(rating_key) DO UPDATE SET guid=excluded.guid`, int64(k), stored); err != nil {
				return "", err
			}
			return stored, s.storeMappingIdentity(ctx, k, id, time.Now().Unix(), 0, "", false)
		}
	}
	return s.resolve(ctx, k, false)
}

// resolve is Resolve with an explicit fresh-cache gate. The repair worker
// calls it with useCache=false so a legacy row (which serves on the hot path
// without proof) is still re-verified under the stricter rule.
func (s *Service) resolve(ctx context.Context, k core.RatingKey, useCache bool) (string, error) {
	if !resolvableKey(k) {
		return "", nil
	}
	if useCache {
		if s.unprovenMapping(ctx, k) {
			return s.reverify(ctx, k)
		}
		if cached, ok := s.freshCached(ctx, k); ok {
			return cached, nil
		}
	}
	if s.o.Token == nil || s.o.Token() == "" {
		return "", core.ErrUnauthorized
	}
	switch k.Kind() {
	case core.KindMovie, core.KindShow:
		kind, typ := "movie", "1"
		if k.Kind() == core.KindShow {
			kind, typ = "show", "2"
		}
		guid, err := s.resolveMovieOrShow(ctx, k, kind, typ)
		if err == nil && guid == "" {
			// A namesake from another year or an unverified title no longer
			// proves a mapping; drop it so Plex apps stop loading its cast
			// and metadata instead of retaining a wrong plex:// identity.
			_, _ = s.db.ExecContext(ctx, `DELETE FROM plexguid_mappings WHERE rating_key=? AND guid<>'' AND NOT EXISTS (SELECT 1 FROM plexguid_identity i WHERE i.rating_key=plexguid_mappings.rating_key AND i.guid=plexguid_mappings.guid)`, int64(k))
		}
		return guid, err
	case core.KindSeason, core.KindEpisode:
		if k.Allocated() {
			return s.resolveAllocatedChild(ctx, k)
		}
		if k.Kind() == core.KindSeason {
			return s.resolveSeason(ctx, k)
		}
		return s.resolveEpisode(ctx, k)
	default:
		return "", nil
	}
}

type providerItem struct {
	GUID             string `json:"guid"`
	RatingKey        string `json:"ratingKey"`
	Slug             string `json:"slug"`
	Type             string `json:"type"`
	Year             int    `json:"year"`
	Index            *int   `json:"index"`
	ParentIndex      *int   `json:"parentIndex"`
	ParentGUID       string `json:"parentGuid"`
	GrandparentGUID  string `json:"grandparentGuid"`
	Title            string `json:"title"`
	ContentRatingAge int    `json:"contentRatingAge"`
	IDs              []struct {
		ID string `json:"id"`
	} `json:"Guid"`
	// The canonical Plex record's credits, as the metadata provider returns
	// them on the same /library/metadata/{hex} request that yields the
	// identity: Director is the film/show's directors and Role its billed
	// cast in billing order. A merged Plex record can carry the right TMDB
	// id, title and year while its credits belong to another work (Plex
	// merged two "Runner"s); these are compared against the catalogue's own
	// credits so such an identity is refused.
	Director         []providerPerson `json:"Director"`
	Writer           []providerPerson `json:"Writer"`
	Role             []providerPerson `json:"Role"`
	Producer         []providerPerson `json:"Producer"`
	CommonSenseMedia []struct {
		AgeRating []struct {
			Age  int    `json:"age"`
			Type string `json:"type"`
		} `json:"AgeRating"`
	} `json:"CommonSenseMedia"`
}

type providerPerson struct {
	ID     string `json:"id"`
	Tag    string `json:"tag"`
	TagKey string `json:"tagKey"`
	Role   string `json:"role"`
	Thumb  string `json:"thumb"`
	Key    string `json:"key"`
	GUID   string `json:"guid"`
	IDs    []struct {
		ID string `json:"id"`
	} `json:"Guid"`
}

func (s *Service) getPage(ctx context.Context, path string, q url.Values) ([]providerItem, int, error) {
	u := strings.TrimRight(s.o.BaseURL, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if e != nil {
		return nil, 0, fmt.Errorf("Plex metadata request invalid")
	}
	req.Header.Set("X-Plex-Token", s.o.Token())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Product", "Ether")
	req.Header.Set("X-Plex-Client-Identifier", s.clientIdentifier())
	// Never forward account credentials to a redirect target.
	client := *s.o.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, e := client.Do(req)
	if e != nil {
		return nil, 0, fmt.Errorf("Plex metadata unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, 0, core.ErrNotFound
	}
	if resp.StatusCode != 200 {
		return nil, 0, fmt.Errorf("Plex metadata HTTP %d", resp.StatusCode)
	}
	return plexprovider.ReadPage[providerItem](resp.Body)
}

func (s *Service) getItems(ctx context.Context, path string, q url.Values) ([]providerItem, error) {
	items, _, err := s.getPage(ctx, path, q)
	return items, err
}

func (s *Service) getChildren(ctx context.Context, hex string, parent core.RatingKey, parentGUID string) ([]providerItem, error) {
	path := "/library/metadata/" + url.PathEscape(hex) + "/children"
	childKind := "season"
	if parent.Kind() == core.KindSeason {
		childKind = "episode"
	}
	var all []providerItem
	var grandparentGUID string
	var expectedTotal int
	seen := make(map[string]struct{})
	for start := 0; start < maxChildrenItems; {
		q := url.Values{
			"X-Plex-Container-Start": {strconv.Itoa(start)},
			"includeGuids":           {"1"},
			"X-Plex-Container-Size":  {strconv.Itoa(childrenPageSize)},
		}
		page, totalSize, err := s.getPage(ctx, path, q)
		if err != nil {
			return nil, err
		}
		if totalSize > 0 {
			if expectedTotal != 0 && totalSize != expectedTotal {
				return nil, fmt.Errorf("Plex child count changed")
			}
			expectedTotal = totalSize
		}
		end := start + len(page)
		if end > maxChildrenItems || expectedTotal > maxChildrenItems ||
			(expectedTotal > 0 && (end > expectedTotal || (end < expectedTotal && len(page) == 0))) {
			return nil, fmt.Errorf("Plex child list incomplete")
		}
		for _, item := range page {
			if item.GUID != "" {
				if _, duplicate := seen[item.GUID]; duplicate {
					return nil, fmt.Errorf("Plex child list repeated a row")
				}
				seen[item.GUID] = struct{}{}
			}
			if item.Type != childKind {
				continue
			}
			if item.ParentGUID != "" && item.ParentGUID != parentGUID {
				return nil, fmt.Errorf("Plex child parent does not match")
			}
			if childKind == "episode" && item.GrandparentGUID != "" {
				if grandparentGUID == "" {
					err := s.db.QueryRowContext(ctx, `SELECT p.parent_guid FROM plexguid_parentage p
						JOIN plexguid_mappings m ON m.rating_key=p.rating_key AND m.guid=?
						JOIN plexguid_mappings g ON g.rating_key=p.parent_key AND g.guid=p.parent_guid
						WHERE p.rating_key=?`, parentGUID, int64(parent)).Scan(&grandparentGUID)
					if err != nil {
						return nil, fmt.Errorf("Plex child ancestry unavailable")
					}
				}
				if item.GrandparentGUID != grandparentGUID {
					return nil, fmt.Errorf("Plex child grandparent does not match")
				}
			}
		}
		all = append(all, page...)
		if (expectedTotal > 0 && end == expectedTotal) || (expectedTotal == 0 && len(page) < childrenPageSize) {
			return all, nil
		}
		start = end
	}
	return nil, fmt.Errorf("Plex child list incomplete")
}

func (s *Service) clientIdentifier() string {
	if s.o.ClientIdentifier != nil {
		if id := strings.TrimSpace(s.o.ClientIdentifier()); id != "" {
			return id
		}
	}
	return ""
}

func validKindGUID(guid, kind string) bool {
	return validGUID.MatchString(guid) && strings.HasPrefix(guid, "plex://"+kind+"/")
}

func guidHex(guid, kind string) string {
	prefix := "plex://" + kind + "/"
	if !validKindGUID(guid, kind) {
		return ""
	}
	return strings.TrimPrefix(guid, prefix)
}

func hasExternalID(item providerItem, want ...string) bool {
	for _, id := range item.IDs {
		for _, w := range want {
			if w != "" && id.ID == w {
				return true
			}
		}
	}
	return false
}

func conflictingTMDB(item providerItem, tmdbID string) bool {
	for _, id := range item.IDs {
		if strings.HasPrefix(id.ID, "tmdb://") && id.ID != tmdbID {
			return true
		}
	}
	return false
}

// localIdentity is what Ether knows about a local title, read once per
// resolution so verification can compare identity rather than title text.
type localIdentity struct {
	title     string
	year      int
	imdb      string
	directors []string // catalogue directors, TMDB order
	cast      []string // top-billed cast, TMDB billing order
}

func (s *Service) localIdentity(ctx context.Context, k core.RatingKey) localIdentity {
	var li localIdentity
	_ = s.db.QueryRowContext(ctx, `SELECT title, year, imdb FROM catalog_titles WHERE key=?`, int64(k)).Scan(&li.title, &li.year, &li.imdb)
	li.directors = s.localCreditNames(ctx, k, "director", 0)
	li.cast = s.localCreditNames(ctx, k, "cast", topBilledCast)
	return li
}

// localCreditNames reads a title's credits of one kind in their catalogue
// order (director creds are unordered, cast creds by billing ord), capped at
// limit when limit>0. It is a single indexed primary-key read and never
// touches the network.
func (s *Service) localCreditNames(ctx context.Context, k core.RatingKey, kind string, limit int) []string {
	q := `SELECT name FROM catalog_credits WHERE key=? AND kind=? AND name<>'' ORDER BY ord`
	if limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", limit)
	}
	rows, err := s.db.QueryContext(ctx, q, int64(k), kind)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return out
		}
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// verifyTitle checks the canonical metadata record, not just a search hit, and
// returns the identity it established. A guid verifies only when the record
// carries the local title's TMDB id and a year that cannot be a namesake: the
// title and year must agree within the release-year tolerance. Without a
// title/year match the external ids alone are not proof for a movie or show.
func (s *Service) verifyTitle(ctx context.Context, k core.RatingKey, kind, guid string, li localIdentity, wantIDs ...string) (identityRecord, bool, error) {
	items, err := s.getItems(ctx, "/library/metadata/"+guidHex(guid, kind), url.Values{"includeGuids": {"1"}})
	if errors.Is(err, core.ErrNotFound) {
		return identityRecord{}, false, nil // no canonical record: not verified
	}
	if err != nil {
		return identityRecord{}, false, err
	}
	if id := s.verifyItemsWithProof(ctx, k, kind, guid, items, li, wantIDs...); id.GUID != "" {
		return id, true, nil
	}
	return identityRecord{}, false, nil
}

// verifyItems is verifyTitle over a canonical record already fetched.
func (s *Service) verifyItems(ctx context.Context, k core.RatingKey, kind, guid string, items []providerItem, li localIdentity) identityRecord {
	return s.verifyItemsWithProof(ctx, k, kind, guid, items, li, fmt.Sprintf("tmdb://%d", k.TMDB()))
}

func (s *Service) verifyItemsWithProof(ctx context.Context, k core.RatingKey, kind, guid string, items []providerItem, li localIdentity, wantIDs ...string) identityRecord {
	tmdbID := fmt.Sprintf("tmdb://%d", k.TMDB())
	if k.Allocated() {
		tmdbID = ""
		if len(wantIDs) == 0 {
			wantIDs = s.allocatedExternalIDs(ctx, k, li.imdb)
		}
		if len(wantIDs) == 0 {
			return identityRecord{}
		}
	} else if len(wantIDs) == 0 {
		wantIDs = []string{tmdbID}
		if validIMDBID(li.imdb) {
			wantIDs = append(wantIDs, "imdb://"+li.imdb)
		}
	}
	titleWanted := kind == "movie" || kind == "show"
	localTitle := li.title
	if titleWanted && localTitle == "" {
		localTitle, _ = s.localTitle(ctx, k)
	}
	for _, item := range items {
		if item.GUID != guid || item.Type != kind {
			continue
		}
		if tmdbID != "" && conflictingTMDB(item, tmdbID) {
			continue
		}
		if len(wantIDs) > 0 && !hasExternalID(item, wantIDs...) {
			continue
		}
		// TMDB and Plex years can differ by one (festival vs release); a
		// namesake from another year cannot. Where Ether has the local year,
		// it is the discriminator; the title must also agree.
		if li.year <= 0 || item.Year <= 0 || item.Year < li.year-1 || item.Year > li.year+1 {
			continue
		}
		// When the canonical record and the local catalogue both name the
		// work, those titles must be the same work. Without both, the exact
		// external id is the only identity available.
		if !hasExternalID(item, tmdbID) && (localTitle == "" || item.Title == "") {
			continue
		}
		if titleWanted && localTitle != "" && item.Title != "" && !titlesAgree(localTitle, item.Title) {
			continue
		}
		// A merged Plex record can carry the right TMDB id, title and year
		// while its credits belong to a different work. Directors are the
		// most reliable discriminator; where neither side has one (common
		// for films Plex files without director tags), the top-billed cast
		// stands in. Only a positive disagreement withholds the identity:
		// when either side has no credits this is today's rule.
		if !creditsAgree(kind, item, li) {
			slog.Default().Debug("plexguid: canonical record credits disagree with catalogue; identity withheld",
				"rating_key", int64(k), "guid", guid, "kind", kind)
			continue
		}
		return identityRecord{GUID: guid, TMDB: k.TMDB(), Title: item.Title, Year: item.Year, Allocated: k.Allocated()}
	}
	return identityRecord{}
}

// A merged Plex record's credits are only evidence when both sides list some.
// Where the canonical record and the catalogue both name at least one
// director, they must share one (a merged record names a wholly different
// director). A movie's cast is checked too whenever both sides list one: a
// merged record can keep the right director and carry another film's cast
// (Runner 2026 directed by Scott Waugh with the 1962 Runner's cast), and the
// TV and mobile apps show that cast by the plex:// guid.
const topBilledCast = 10

// creditsAgree reports whether the canonical record's credits are consistent
// with the catalogue title's. It withholds only on positive disagreement:
// where both sides name directors those names must share one, and where both
// sides list a movie's cast the record must include one of the catalogue's
// top-billed names. If either side has no credits of a kind, that kind is
// not evidence.
func creditsAgree(kind string, item providerItem, li localIdentity) bool {
	dirs, localDirs := personNames(item.Director), li.directors
	if len(dirs) > 0 && len(localDirs) > 0 && !namesOverlap(dirs, localDirs) {
		return false
	}
	if kind == "movie" {
		if cast := personNames(item.Role); len(cast) > 0 && len(li.cast) > 0 && !namesOverlap(cast, li.cast) {
			return false
		}
	}
	return true
}

func personNames(in []providerPerson) []string {
	out := make([]string, 0, len(in))
	for _, p := range in {
		if name := strings.TrimSpace(p.Tag); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// namesOverlap reports whether any name in a matches one in b, comparing case-
// and diacritics-insensitively (a "Zoë North" matches a "Zoe North").
func namesOverlap(a, b []string) bool {
	for _, x := range a {
		x = foldName(x)
		if x == "" {
			continue
		}
		for _, y := range b {
			if x == foldName(y) {
				return true
			}
		}
	}
	return false
}

// foldName lowercases a person name and folds Latin diacritics to their base
// ASCII letters, so identity comparison ignores accent and case differences.
func foldName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || isASCII(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r) || unicode.Is(unicode.Me, r) {
			continue
		}
		switch r {
		case 'æ':
			b.WriteString("ae")
			continue
		case 'œ':
			b.WriteString("oe")
			continue
		case 'ß':
			b.WriteString("ss")
			continue
		case 'ø':
			b.WriteByte('o')
			continue
		case 'ł':
			b.WriteByte('l')
			continue
		case 'đ', 'ð':
			b.WriteByte('d')
			continue
		case 'þ':
			b.WriteString("th")
			continue
		}
		if unicode.Is(unicode.Latin, r) && r >= 0x80 {
			for _, dr := range norm.NFD.String(string(r)) {
				if unicode.Is(unicode.Mn, dr) || unicode.Is(unicode.Mc, dr) || unicode.Is(unicode.Me, dr) {
					continue
				}
				b.WriteRune(dr)
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func (s *Service) localTitle(ctx context.Context, k core.RatingKey) (string, bool) {
	var title string
	if err := s.db.QueryRowContext(ctx, `SELECT title FROM catalog_titles WHERE key=?`, int64(k)).Scan(&title); err != nil {
		return "", false
	}
	return title, true
}

// titlesAgree reports whether a canonical Plex title names the same work as
// the local title. It normalises case, whitespace and a trailing release year
// ("Runner (2026)") and requires equality: a different title that merely shares
// a leading word is a namesake, never the same work.
func titlesAgree(local, canonical string) bool {
	return normalizeTitle(local) == normalizeTitle(canonical)
}

// normalizeTitle folds a title for identity comparison: case, surrounding and
// repeated whitespace, and trailing release years ("Runner (2026)").
func normalizeTitle(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = trailingYear.ReplaceAllString(s, "")
	return strings.Join(strings.Fields(s), " ")
}

var trailingYear = regexp.MustCompile(`\s*\(?(19|20)\d{2}\)?$`)

func validIMDBID(id string) bool {
	if !strings.HasPrefix(id, "tt") || len(id) < 3 {
		return false
	}
	for _, c := range id[2:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func (s *Service) resolveMovieOrShow(ctx context.Context, k core.RatingKey, kind, typ string) (string, error) {
	tmdbID := fmt.Sprintf("tmdb://%d", k.TMDB())
	li := s.localIdentity(ctx, k)
	if k.Allocated() {
		found, guid, err := s.resolveAllocatedTitle(ctx, k, kind, typ, li)
		if err != nil {
			return "", err
		}
		return guid, s.storeMapping(ctx, k, found, time.Now().Unix())
	}
	found, foundGUID, err := s.matchMovieOrShow(ctx, k, kind, li, url.Values{"type": {typ}, "guid": {tmdbID}, "includeGuids": {"1"}}, tmdbID)
	if err != nil {
		return "", err
	}
	if foundGUID == "" && validIMDBID(li.imdb) {
		imdbID := "imdb://" + li.imdb
		found, foundGUID, err = s.matchMovieOrShow(ctx, k, kind, li, url.Values{"type": {typ}, "guid": {imdbID}, "includeGuids": {"1"}}, tmdbID, imdbID)
		if err != nil {
			return "", err
		}
	}
	now := time.Now().Unix()
	err = s.storeMapping(ctx, k, found, now)
	return foundGUID, err
}

func (s *Service) matchMovieOrShow(ctx context.Context, k core.RatingKey, kind string, li localIdentity, q url.Values, wantIDs ...string) (identityRecord, string, error) {
	items, err := s.getItems(ctx, "/library/metadata/matches", q)
	if errors.Is(err, core.ErrNotFound) {
		// No match is an answer: the caller stores it, so the title is not
		// looked up again until the recheck interval passes.
		return identityRecord{}, "", nil
	}
	if err != nil {
		return identityRecord{}, "", err
	}
	var found identityRecord
	foundGUID := ""
	for _, item := range items {
		if item.Type != kind || !validKindGUID(item.GUID, kind) {
			continue
		}
		if len(wantIDs) > 0 && !hasExternalID(item, wantIDs...) {
			continue
		}
		id, ok, err := s.verifyTitle(ctx, k, kind, item.GUID, li, wantIDs...)
		if err != nil {
			return identityRecord{}, "", err
		}
		if !ok {
			continue
		}
		if foundGUID != "" && foundGUID != item.GUID {
			return identityRecord{}, "", fmt.Errorf("ambiguous Plex identity")
		}
		found, foundGUID = id, item.GUID
	}
	return found, foundGUID, nil
}

func (s *Service) resolveSeason(ctx context.Context, k core.RatingKey) (string, error) {
	showID := k.TMDB()
	seasonNum := k.Season()
	showKey := core.ShowKey(showID)
	// Resolve only through a verified show and its actual children. Match
	// results alone do not establish which show owns a season.
	showGUID, err := s.Resolve(ctx, showKey)
	if err != nil {
		return "", err
	}
	showHex := guidHex(showGUID, "show")
	if showHex == "" {
		_ = s.storeMapping(ctx, k, identityRecord{}, time.Now().Unix())
		return "", nil
	}
	children, err := s.getChildren(ctx, showHex, showKey, showGUID)
	if err != nil {
		return "", err
	}
	now := time.Now().Unix()
	found := ""
	seen := make(map[int]string)
	coordinates := make(map[string]int)
	for _, item := range children {
		if item.Type != "season" || !validKindGUID(item.GUID, "season") || item.Index == nil || *item.Index < 0 || *item.Index >= 9000 {
			continue
		}
		if err := noteChildGUID(seen, coordinates, *item.Index, item.GUID); err != nil {
			return "", err
		}
	}
	for n, guid := range seen {
		sk := core.SeasonKey(showID, n)
		if err := s.storeMappingIdentity(ctx, sk, identityRecord{GUID: guid, TMDB: showID}, now, showKey, showGUID, false); err != nil {
			return "", err
		}
		if n == seasonNum {
			found = guid
		}
	}
	if found == "" {
		if err := s.storeMappingIdentity(ctx, k, identityRecord{}, now, showKey, showGUID, false); err != nil {
			return "", err
		}
	}
	return found, nil
}

func (s *Service) resolveEpisode(ctx context.Context, k core.RatingKey) (string, error) {
	showID := k.TMDB()
	seasonNum := k.Season()
	epNum := k.Episode()
	seasonKey := core.SeasonKey(showID, seasonNum)
	// A verified season is obtained through its verified show; fetch its
	// children rather than trusting an independent episode search hit.
	seasonGUID, err := s.Resolve(ctx, seasonKey)
	if err != nil {
		return "", err
	}
	seasonHex := guidHex(seasonGUID, "season")
	if seasonHex == "" {
		_ = s.storeMapping(ctx, k, identityRecord{}, time.Now().Unix())
		return "", nil
	}
	children, err := s.getChildren(ctx, seasonHex, seasonKey, seasonGUID)
	if err != nil {
		return "", err
	}
	now := time.Now().Unix()
	found := ""
	seen := make(map[int]string)
	coordinates := make(map[string]int)
	for _, item := range children {
		if item.Type != "episode" || !validKindGUID(item.GUID, "episode") || item.Index == nil || *item.Index <= 0 || *item.Index >= 10000 || (item.ParentIndex != nil && *item.ParentIndex != seasonNum) {
			continue
		}
		if err := noteChildGUID(seen, coordinates, *item.Index, item.GUID); err != nil {
			return "", err
		}
	}
	for n, guid := range seen {
		ek := core.EpisodeKey(showID, seasonNum, n)
		if err := s.storeMappingIdentity(ctx, ek, identityRecord{GUID: guid, TMDB: showID}, now, seasonKey, seasonGUID, false); err != nil {
			return "", err
		}
		if n == epNum {
			found = guid
		}
	}
	if found == "" {
		if err := s.storeMappingIdentity(ctx, k, identityRecord{}, now, seasonKey, seasonGUID, false); err != nil {
			return "", err
		}
	}
	return found, nil
}

// A hierarchy proof requires a one-to-one correspondence between GUIDs and
// positions.
func noteChildGUID(seen map[int]string, coordinates map[string]int, index int, guid string) error {
	if prior := seen[index]; prior != "" && prior != guid {
		return ErrAmbiguous
	}
	if prior, exists := coordinates[guid]; exists && prior != index {
		return ErrAmbiguous
	}
	seen[index], coordinates[guid] = guid, index
	return nil
}
