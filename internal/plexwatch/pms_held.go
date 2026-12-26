package plexwatch

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Step aside reads whole Plex Media Server libraries: owners hold tens of
// thousands of movies and hundreds of thousands of episodes. The caps bound
// memory against a runaway server, never a real library; only lookups that
// may leave the machine (a title missing from the local catalogue) are
// rationed per pass.
const (
	pmsHeldPage            = 500
	pmsHeldCap             = 2_000_000
	pmsHeldItemCacheCap    = 2_000_000
	pmsHeldUncachedLookups = 500
	pmsHeldCatchUp         = time.Minute
	pmsHeldJitterSlots     = 53
)

// HeldShow summarizes the seasons and episodes held across step-aside PMS
// servers for one matched TV show.
type HeldShow struct {
	Matched  bool
	Seasons  map[int][]int
	Episodes int
}

// HeldSnapshot is an immutable, in-memory index of matched titles held by Plex
// Media Servers with "Step aside for titles on this server" enabled. Request
// paths consult this snapshot in O(1) without touching the database or PMS.
type HeldSnapshot struct {
	Rev               uint64
	Movies            map[core.RatingKey]struct{}
	Episodes          map[core.RatingKey]struct{}
	Shows             map[core.RatingKey]HeldShow
	EpisodeShows      map[core.RatingKey]core.RatingKey
	ShowCopies        map[core.RatingKey]map[int64]core.StepAsideShowCopy
	ShowKeys          []core.RatingKey
	activeInventories map[int64]int64
}

// Empty reports whether no step-aside server currently holds any matched title.
func (h *HeldSnapshot) Empty() bool {
	return h == nil || (len(h.Movies) == 0 && len(h.Episodes) == 0 && len(h.Shows) == 0)
}

// HasMovie reports whether any step-aside server holds key.
func (h *HeldSnapshot) HasMovie(key core.RatingKey) bool {
	if h == nil {
		return false
	}
	_, ok := h.Movies[key]
	return ok
}

// HasEpisode reports whether any step-aside server holds key.
func (h *HeldSnapshot) HasEpisode(key core.RatingKey) bool {
	if h == nil {
		return false
	}
	_, ok := h.Episodes[key]
	return ok
}

// HasShowEpisodes reports whether any step-aside server holds at least one
// episode of showKey.
func (h *HeldSnapshot) HasShowEpisodes(showKey core.RatingKey) bool {
	if h == nil {
		return false
	}
	return h.Shows[showKey].Episodes > 0
}

// Held returns the current in-memory step-aside snapshot.
func (s *Servers) Held() *HeldSnapshot {
	if s == nil {
		return nil
	}
	return s.held.Load()
}

// SetStepAside turns "Step aside for titles on this server" on or off. Turning
// it off immediately drops the server's held set from memory and storage;
// turning it on runs an initial bounded sync when sync is enabled.
func (s *Servers) SetStepAside(ctx context.Context, id int64, stepAside bool) (PMSServer, error) {
	if _, err := s.loadServer(ctx, id); err != nil {
		return PMSServer{}, err
	}
	if !stepAside {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return PMSServer{}, err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `UPDATE plexwatch_pms SET step_aside=0,held_next_run=0,held_lease=0,held_failures=0,held_capped=0,held_synced_at=0 WHERE id=?`, id); err != nil {
			return PMSServer{}, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM plexwatch_pms_held WHERE server_id=?`, id); err != nil {
			return PMSServer{}, err
		}
		if err := tx.Commit(); err != nil {
			return PMSServer{}, err
		}
		if err := s.reloadHeldSnapshot(ctx); err != nil {
			return PMSServer{}, err
		}
		return s.Server(ctx, id)
	}
	nowNS := s.now().UnixNano()
	if _, err := s.db.ExecContext(ctx, `UPDATE plexwatch_pms SET step_aside=1,held_next_run=?,held_failures=0 WHERE id=?`, nowNS, id); err != nil {
		return PMSServer{}, err
	}
	if err := s.reloadHeldSnapshot(ctx); err != nil {
		return PMSServer{}, err
	}
	if s.syncEnabled() {
		if err := s.syncHeld(ctx, id); err != nil && ctx.Err() != nil {
			return PMSServer{}, err
		}
	}
	return s.Server(ctx, id)
}

func (s *Servers) runDueHeld(ctx context.Context) {
	now := s.now().UnixNano()
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM plexwatch_pms
		WHERE step_aside<>0 AND held_next_run<=? AND held_next_allowed<=? AND held_lease<=?
		ORDER BY held_next_run LIMIT ?`, now, now, now, pmsDuePerTick)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if err := s.syncHeld(ctx, id); err != nil && ctx.Err() == nil {
			s.log.Info("plex media server step-aside sync paused", "server", id, "err", err.Error())
		}
	}
}

type pmsHeldRow struct {
	ratingKey core.RatingKey
	showKey   core.RatingKey
	season    int
	episode   int
}

func (s *Servers) syncHeld(ctx context.Context, serverID int64) error {
	if !s.syncEnabled() {
		return nil
	}
	now := s.now()
	lease := now.Add(10 * time.Minute).UnixNano()
	res, err := s.db.ExecContext(ctx, `UPDATE plexwatch_pms SET held_lease=? WHERE id=? AND step_aside<>0 AND held_lease<=? AND held_next_allowed<=?`,
		lease, serverID, now.UnixNano(), now.UnixNano())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	var failures int
	_ = s.db.QueryRowContext(ctx, `SELECT held_failures FROM plexwatch_pms WHERE id=?`, serverID).Scan(&failures)
	interval := s.serverSyncInterval(ctx, serverID)

	pctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	capped, runErr := s.runHeldPass(pctx, serverID)
	cancel()

	if ctx.Err() != nil || !s.syncEnabled() {
		cleanup, ccancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer ccancel()
		_, _ = s.db.ExecContext(cleanup, `UPDATE plexwatch_pms SET held_lease=0 WHERE id=? AND held_lease=?`, serverID, lease)
		return ctx.Err()
	}
	if ferr := s.finishHeld(ctx, serverID, lease, interval, failures, capped, runErr); ferr != nil {
		return ferr
	}
	return runErr
}

func (s *Servers) serverSyncInterval(ctx context.Context, serverID int64) int {
	var interval int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(interval_min), 10) FROM plexwatch_pms_viewer WHERE server_id=? AND direction<>0`, serverID).Scan(&interval)
	if err != nil || !validPMSInterval(interval) {
		return 10
	}
	return interval
}

func (s *Servers) runHeldPass(ctx context.Context, serverID int64) (bool, error) {
	return s.runHeldPassWithCap(ctx, serverID, pmsHeldCap)
}

func (s *Servers) runHeldPassWithCap(ctx context.Context, serverID int64, limit int) (bool, error) {
	srv, err := s.loadServer(ctx, serverID)
	if err != nil {
		return false, err
	}
	if !srv.stepAside {
		return false, nil
	}
	client, err := s.clientFor(srv.baseURL)
	if err != nil {
		return false, err
	}
	client.enabled = s.syncEnabled
	token, err := s.open(srv.token, srv.machineID)
	if err != nil {
		return false, err
	}
	cached, err := s.loadHeldItems(ctx, serverID)
	if err != nil {
		return false, err
	}
	p := &pmsPair{
		serverID:             serverID,
		owner:                true,
		client:               client,
		serverToken:          token,
		items:                cached,
		heldLookupsRemaining: pmsHeldUncachedLookups,
		heldShows:            make(map[int64]core.RatingKey),
	}
	sections, err := client.sections(ctx, token)
	if err != nil {
		return false, err
	}
	// A successful library request restores the kept inventory even if
	// matching takes several more passes.
	now := s.now().Unix()
	contact, err := s.db.ExecContext(ctx, `UPDATE plexwatch_pms
		SET unreachable_since=0, checked_at=?, problem=''
		WHERE id=? AND token=? AND base_url=? AND unreachable_since<>0`, now, serverID, srv.token, srv.baseURL)
	if err != nil {
		return false, err
	}
	if n, err := contact.RowsAffected(); err == nil && n != 0 {
		s.RefreshHeldReachability(ctx)
	}
	held := make(map[core.RatingKey]pmsHeldRow)
	matchedShows := make(map[core.RatingKey]struct{})
	capped := false

	add := func(row pmsHeldRow) error {
		if _, exists := held[row.ratingKey]; !exists && len(held) >= limit {
			return errHeldInventoryLimit
		}
		held[row.ratingKey] = row
		return nil
	}
	scanSection := func(secKey string, libType int) error {
		var total *flexInt
		seen := make(map[flexInt]struct{})
		for start := 0; ; {
			page, err := client.sectionPage(ctx, token, secKey, libType, start, pmsHeldPage)
			if err != nil {
				return err
			}
			next := start + len(page.items)
			if page.total != nil {
				if total != nil && *total != *page.total {
					return errors.New("Plex library changed during the scan")
				}
				total = page.total
			}
			if total != nil && (flexInt(next) > *total || (next == start && flexInt(next) < *total)) {
				return errors.New("Plex returned an incomplete library page")
			}
			for _, md := range page.items {
				if _, duplicate := seen[md.RatingKey]; duplicate || md.RatingKey <= 0 {
					return errors.New("Plex returned an invalid or repeated library item")
				}
				seen[md.RatingKey] = struct{}{}
				key, err := s.matchHeldMetadata(ctx, p, md)
				if errors.Is(err, errHeldLookupDeferred) {
					capped = true
					continue
				}
				if err != nil {
					return err
				}
				if md.Type == "show" {
					p.heldShows[int64(md.RatingKey)] = key
				}
				switch key.Kind() {
				case core.KindMovie:
					if err := add(pmsHeldRow{ratingKey: key}); err != nil {
						return err
					}
				case core.KindShow:
					if err := add(pmsHeldRow{ratingKey: key, showKey: key}); err != nil {
						return err
					}
					matchedShows[key] = struct{}{}
				case core.KindEpisode:
					showKey, parent, season, episode, err := store.ChildCoordinates(ctx, s.db, key)
					if err != nil {
						return err
					}
					if showKey == 0 {
						continue
					}
					if err := add(pmsHeldRow{ratingKey: key, showKey: showKey, season: season, episode: episode}); err != nil {
						return err
					}
					if err := add(pmsHeldRow{ratingKey: showKey, showKey: showKey}); err != nil {
						return err
					}
					// A combined file can hold more than one episode.
					for _, ep := range spannedEpisodes(md, season, episode) {
						extra, err := episodeAt(ctx, s.db, showKey, parent, season, ep, key.Allocated())
						if err != nil {
							return err
						}
						if extra != 0 {
							if err := add(pmsHeldRow{ratingKey: extra, showKey: showKey, season: season, episode: ep}); err != nil {
								return err
							}
						}
					}
					matchedShows[showKey] = struct{}{}
				}
				movie, err := s.heldSpecialMovie(ctx, md)
				if err != nil {
					return err
				}
				if movie != 0 {
					if err := add(pmsHeldRow{ratingKey: movie}); err != nil {
						return err
					}
				}
			}
			if err := s.flushHeldItems(ctx, p); err != nil {
				return err
			}
			if (total != nil && flexInt(next) == *total) || (total == nil && len(page.items) < pmsHeldPage) {
				return nil
			}
			start = next
		}
	}

	for _, sec := range sections {
		switch sec.Type {
		case "movie":
			if err := scanSection(sec.Key, 1); err != nil {
				return errors.Is(err, errHeldInventoryLimit), err
			}
		case "show":
			// Match shows first so episode resolution hits the per-server cache
			// in memory without per-show /library/metadata round-trips.
			if err := scanSection(sec.Key, 2); err != nil {
				return errors.Is(err, errHeldInventoryLimit), err
			}
			if err := scanSection(sec.Key, 4); err != nil {
				return errors.Is(err, errHeldInventoryLimit), err
			}
		}
	}

	// The item cache retains work between capped passes. Keep publishing the
	// last full inventory until every item in the new one has been considered.
	if capped {
		return true, nil
	}

	// Re-check step_aside inside the write transaction so a concurrent toggle-off
	// cannot be overwritten by an in-flight sync pass.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var active int
	if err := tx.QueryRowContext(ctx, `SELECT step_aside FROM plexwatch_pms WHERE id=?`, serverID).Scan(&active); err != nil {
		return false, err
	}
	if active == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM plexwatch_pms_held WHERE server_id=?`, serverID); err != nil {
		return false, err
	}
	batch := make([]pmsHeldRow, 0, len(held))
	for _, r := range held {
		batch = append(batch, r)
	}
	sort.Slice(batch, func(i, j int) bool { return batch[i].ratingKey < batch[j].ratingKey })
	const insertChunk = 100
	for start := 0; start < len(batch); start += insertChunk {
		part := batch[start:min(start+insertChunk, len(batch))]
		var sb strings.Builder
		sb.WriteString(`INSERT INTO plexwatch_pms_held(server_id,rating_key,show_key,season,episode) VALUES `)
		args := make([]any, 0, len(part)*5)
		for i, r := range part {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(`(?,?,?,?,?)`)
			args = append(args, serverID, int64(r.ratingKey), int64(r.showKey), r.season, r.episode)
		}
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE plexwatch_pms SET held_inventory_rev=held_inventory_rev+1 WHERE id=?`, serverID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if err := s.reloadHeldSnapshot(ctx); err != nil {
		return false, err
	}
	return false, nil
}

func (s *Servers) loadHeldItems(ctx context.Context, serverID int64) (map[int64]pmsCachedItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT pms_key,rating_key,checked_at,identity FROM plexwatch_pms_held_item WHERE server_id=? LIMIT ?`,
		serverID, pmsHeldItemCacheCap)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]pmsCachedItem, 256)
	for rows.Next() {
		var pmsKey, rk, checked int64
		var identity []byte
		if err := rows.Scan(&pmsKey, &rk, &checked, &identity); err != nil {
			return nil, err
		}
		out[pmsKey] = pmsCachedItem{ratingKey: core.RatingKey(rk), checkedAt: checked, identity: string(identity)}
	}
	return out, rows.Err()
}

var errHeldInventoryLimit = errors.New("Plex library exceeds the inventory limit")

var errHeldLookupDeferred = errors.New("plexwatch: held lookup budget exhausted")

type heldProviderIndex interface {
	KeysByProviderID(ctx context.Context, source, id string, types []core.MediaType) ([]core.RatingKey, error)
}

// Some season-zero specials also have a standalone movie entry. An exact
// IMDb ID on the PMS episode can verify that both entries are the same work.
// Use the local movie index and keep the alias out of the watch-sync cache.
func (s *Servers) heldSpecialMovie(ctx context.Context, md pmsMetadata) (core.RatingKey, error) {
	index, ok := s.catalog.(heldProviderIndex)
	if !ok || md.Type != "episode" || md.RatingKey <= 0 || !episodeNumbersFit(int(md.ParentIndex), int(md.Index)) || md.ParentIndex != 0 {
		return 0, nil
	}
	var imdb string
	for _, id := range pmsIDs(md) {
		if id.source != "imdb" {
			continue
		}
		if imdb != "" && imdb != id.value {
			return 0, nil
		}
		imdb = id.value
	}
	if imdb == "" {
		return 0, nil
	}
	year := int(md.Year)
	if year == 0 {
		aired, err := time.Parse(time.DateOnly, md.OriginallyAvailableAt)
		if err != nil {
			return 0, nil
		}
		year = aired.Year()
	}
	keys, err := index.KeysByProviderID(ctx, "imdb", imdb, []core.MediaType{core.TypeMovie})
	if err != nil {
		return 0, err
	}
	if len(keys) == 1 && keys[0].Kind() == core.KindMovie && s.heldTitleYearAgrees(ctx, keys[0], core.TypeMovie, year) {
		return keys[0], nil
	}
	return 0, nil
}

// matchHeldMetadata uses the watch-sync identifier matcher with a separate,
// year-validated eligibility cache for step-aside.
func (s *Servers) matchHeldMetadata(ctx context.Context, p *pmsPair, md pmsMetadata) (core.RatingKey, error) {
	pmsKey := int64(md.RatingKey)
	if pmsKey <= 0 {
		return 0, nil
	}
	var parent core.RatingKey
	var parentIdentity string
	if md.Type == "episode" && md.showKey() > 0 && episodeNumbersFit(int(md.ParentIndex), int(md.Index)) {
		var err error
		parent, err = s.showKey(ctx, p, md.showKey())
		if err != nil {
			return 0, err
		}
		parentIdentity = p.items[md.showKey()].identity
	}
	identity := heldIdentity(md, parent, parentIdentity)
	item, cached := p.items[pmsKey]
	if key := pmsEpisodeKey(parent, int(md.ParentIndex), int(md.Index)); key != 0 {
		// Recompute coordinates from the current parent mapping before using
		// cached external-ID matches. The cache still seeds watch sync.
		if item.identity != identity || item.ratingKey != key {
			s.cacheHeldItem(p, pmsKey, key, identity)
		}
		return key, nil
	}
	current := cached && item.identity == identity
	if current && item.ratingKey > 0 && s.heldYearAgrees(ctx, md, item.ratingKey) {
		return item.ratingKey, nil
	}
	recentMiss := current && item.ratingKey == 0 && s.now().Sub(time.Unix(item.checkedAt, 0)) < pmsNoMatchRetry
	if recentMiss && md.Type != "movie" {
		return 0, nil
	}
	// Catalogue IDs can arrive after a local folder import. Recheck local
	// identities independently of the backoff for remote lookups.
	key, err := s.localHeldKey(ctx, md)
	if err != nil {
		return 0, err
	}
	if key != 0 {
		s.cacheHeldItem(p, pmsKey, key, identity)
		return key, nil
	}
	// A PMS item may expose only its primary Plex GUID.
	if s.guid != nil && (md.Type == "movie" || md.Type == "show") {
		if key, err := s.guid.ExactKey(ctx, md.GUID); err == nil && s.heldYearAgrees(ctx, md, key) {
			s.cacheHeldItem(p, pmsKey, key, identity)
			return key, nil
		}
	}
	if recentMiss {
		return 0, nil
	}
	if md.Type == "movie" && len(pmsIDs(md)) == 0 && strings.HasPrefix(md.GUID, "plex://movie/") && p.client != nil {
		// Some PMS list responses omit the external GUIDs even when its
		// item detail has them. Charge that lookup to the scan budget.
		if p.heldLookupsRemaining == 0 {
			return 0, errHeldLookupDeferred
		}
		p.heldLookupsRemaining--
		detail, err := p.client.metadata(ctx, p.serverToken, pmsKey)
		if err != nil && !isNotFound(err) {
			return 0, err
		}
		if err == nil && int64(detail.RatingKey) == pmsKey && detail.Type == md.Type && detail.GUID == md.GUID {
			md.GUIDs = detail.GUIDs
			if md.Year == 0 {
				md.Year = detail.Year
			}
		}
		key, err = s.localHeldKey(ctx, md)
		if err != nil {
			return 0, err
		}
	}
	if key == 0 && (md.Type != "movie" || len(pmsIDs(md)) > 0) {
		key, _, err = s.keyFromMetadataIDs(ctx, p, md)
		if err != nil {
			return 0, err
		}
	}
	if key != 0 && !s.heldYearAgrees(ctx, md, key) {
		key = 0
	}
	s.cacheHeldItem(p, pmsKey, key, identity)
	return key, nil
}

// heldIdentity fingerprints inputs in matching order, including the resolved
// parent and its current remote identity for episodes.
func heldIdentity(md pmsMetadata, parent core.RatingKey, parentIdentity string) string {
	hash := sha256.New()
	fmt.Fprintf(hash, "%q/%d/%q", md.Type, md.Year, md.GUID)
	if md.Type == "movie" {
		fmt.Fprint(hash, "/movie-provider-ids-v2")
	}
	for _, id := range pmsIDs(md) {
		fmt.Fprintf(hash, "/%q/%q", id.source, id.value)
	}
	if md.Type == "episode" {
		fmt.Fprintf(hash, "/%d/%d/%d/%d/%q", md.showKey(), md.ParentIndex, md.Index, parent, parentIdentity)
	}
	return string(hash.Sum(nil))
}

// localHeldKey matches stored provider IDs without using the external lookup budget.
func (s *Servers) localHeldKey(ctx context.Context, md pmsMetadata) (core.RatingKey, error) {
	if md.Type != "movie" && md.Type != "show" {
		return 0, nil
	}
	typ := core.MediaType(md.Type)
	index, indexed := s.catalog.(heldProviderIndex)
	for _, id := range pmsIDs(md) {
		if id.source == "tmdb" {
			n, err := strconv.ParseInt(id.value, 10, 64)
			if err != nil || n <= 0 {
				continue
			}
			key := core.MovieKey(n)
			if typ == core.TypeShow {
				key = core.ShowKey(n)
			}
			if key.TMDB() == n && s.heldYearAgrees(ctx, md, key) {
				return key, nil
			}
		}
		if !indexed || typ != core.TypeMovie {
			continue
		}
		keys, err := index.KeysByProviderID(ctx, id.source, id.value, []core.MediaType{typ})
		if err != nil {
			return 0, err
		}
		if len(keys) == 1 && s.heldYearAgrees(ctx, md, keys[0]) {
			return keys[0], nil
		}
	}
	return 0, nil
}

// cacheHeldItem records a match in memory and queues its plexwatch_pms_held_item
// row; flushHeldItems writes queued rows in one transaction per page.
func (s *Servers) cacheHeldItem(p *pmsPair, pmsKey int64, key core.RatingKey, identity string) {
	checked := s.now().Unix()
	p.items[pmsKey] = pmsCachedItem{ratingKey: key, checkedAt: checked, identity: identity}
	p.heldPending = append(p.heldPending, pmsHeldItemRow{pmsKey: pmsKey, ratingKey: int64(key), checkedAt: checked, identity: identity})
}

type pmsHeldItemRow struct {
	pmsKey, ratingKey, checkedAt int64
	identity                     string
}

func (s *Servers) flushHeldItems(ctx context.Context, p *pmsPair) error {
	if len(p.heldPending) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const chunk = 200
	for start := 0; start < len(p.heldPending); start += chunk {
		part := p.heldPending[start:min(start+chunk, len(p.heldPending))]
		var sb strings.Builder
		sb.WriteString(`INSERT INTO plexwatch_pms_held_item(server_id,pms_key,rating_key,checked_at,identity) VALUES `)
		args := make([]any, 0, len(part)*5)
		matchArgs := []any{p.serverID}
		for i, r := range part {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(`(?,?,?,?,?)`)
			args = append(args, p.serverID, r.pmsKey, r.ratingKey, r.checkedAt, []byte(r.identity))
			if r.ratingKey > 0 {
				matchArgs = append(matchArgs, r.pmsKey)
			}
		}
		sb.WriteString(` ON CONFLICT(server_id,pms_key) DO UPDATE SET rating_key=excluded.rating_key,checked_at=excluded.checked_at,identity=excluded.identity`)
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
		if len(matchArgs) > 1 {
			// Positive identities still seed sync for legacy-agent and Plex-only
			// GUIDs. A held rejection stays private and existing matches win.
			marks := strings.TrimSuffix(strings.Repeat("?,", len(matchArgs)-1), ",")
			if _, err := tx.ExecContext(ctx, `INSERT INTO plexwatch_pms_item(server_id,pms_key,rating_key,checked_at)
				SELECT server_id,pms_key,rating_key,checked_at FROM plexwatch_pms_held_item WHERE server_id=? AND rating_key>0 AND pms_key IN (`+marks+`)
				ON CONFLICT(server_id,pms_key) DO UPDATE SET rating_key=excluded.rating_key,checked_at=excluded.checked_at
				WHERE plexwatch_pms_item.rating_key=0`, matchArgs...); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	p.heldPending = p.heldPending[:0]
	return nil
}

func (s *Servers) finishHeld(ctx context.Context, serverID, lease int64, interval, prevFailures int, capped bool, err error) error {
	now := s.now()
	if !validPMSInterval(interval) {
		interval = 10
	}
	delay := time.Duration(interval) * time.Minute
	if capped && err == nil {
		delay = pmsHeldCatchUp
	}
	failures, nextAllowed := 0, int64(0)
	serverProblem := ""
	var st *StatusError
	isStatus := errors.As(err, &st)
	if err != nil && !errors.Is(err, errHeldInventoryLimit) {
		failures = prevFailures + 1
		delay = time.Minute << min(failures-1, 8)
		switch {
		case errors.Is(err, ErrPMSToken) || (isStatus && st.Status == http.StatusUnauthorized):
			serverProblem = "token"
		case isStatus && st.Status >= 500:
			serverProblem = "server"
		case errors.Is(err, ErrPMSUnreachable):
			serverProblem = "unreachable"
		}
		if isStatus && st.RetryAfter > delay {
			delay = min(st.RetryAfter, 24*time.Hour)
		}
		nextAllowed = now.Add(delay).UnixNano()
	}
	jitter := time.Duration((serverID*17)%pmsHeldJitterSlots) * time.Second
	next := now.Add(delay + jitter).UnixNano()
	syncedAt := int64(0)
	if err == nil {
		syncedAt = now.Unix()
	}
	if _, e := s.db.ExecContext(ctx, `UPDATE plexwatch_pms SET held_lease=0,held_failures=?,held_next_allowed=?,held_next_run=?,
		held_capped=CASE WHEN ?<>0 THEN ? ELSE held_capped END,
		held_synced_at=CASE WHEN ?>0 THEN ? ELSE held_synced_at END
		WHERE id=? AND held_lease=?`,
		failures, nextAllowed, next, err == nil || errors.Is(err, errHeldInventoryLimit), store.BoolInt(capped), syncedAt, syncedAt, serverID, lease); e != nil {
		return e
	}
	if isStatus && st.Status == http.StatusTooManyRequests {
		if _, e := s.db.ExecContext(ctx, `UPDATE plexwatch_pms_viewer SET next_allowed=CASE WHEN next_allowed<? THEN ? ELSE next_allowed END WHERE server_id=?`,
			nextAllowed, nextAllowed, serverID); e != nil {
			return e
		}
	}
	if err == nil || errors.Is(err, errHeldInventoryLimit) || serverProblem != "" {
		return s.recordPMSContact(ctx, serverID, serverProblem, now.Unix())
	}
	return nil
}

func (s *Servers) recordPMSContact(ctx context.Context, id int64, problem string, now int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE plexwatch_pms SET problem=?,
		checked_at=CASE WHEN ?='' THEN ? ELSE checked_at END,
		unreachable_since=CASE
			WHEN ?='' THEN 0
			WHEN ? IN ('unreachable','server') AND unreachable_since=0 THEN ?
			ELSE unreachable_since END
		WHERE id=?`, problem, problem, now, problem, problem, now, id)
	return err
}

// RefreshHeldReachability is called on the existing local index poll. It
// reads only server rows unless eligible inventories change.
func (s *Servers) RefreshHeldReachability(ctx context.Context) {
	if err := s.loadHeldSnapshot(ctx, false); err != nil && ctx.Err() == nil {
		s.log.Warn("read Plex step-aside reachability", "error", err)
	}
}

func (s *Servers) reloadHeldSnapshot(ctx context.Context) error {
	return s.loadHeldSnapshot(ctx, true)
}

func (s *Servers) loadHeldSnapshot(ctx context.Context, force bool) error {
	rev := s.heldRev.Add(1)
	active, err := s.activeHeldInventories(ctx)
	if err != nil {
		return err
	}
	if current := s.held.Load(); !force && current != nil && maps.Equal(current.activeInventories, active) {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT h.server_id,h.rating_key,COALESCE(a.show_key,h.show_key),COALESCE(a.season,h.season),COALESCE(a.episode,h.episode)
		FROM plexwatch_pms_held h
		LEFT JOIN catalog_allocated_child a ON a.key=h.rating_key
		JOIN plexwatch_pms p ON p.id=h.server_id
		WHERE p.step_aside<>0
		LIMIT ?`, pmsMaxServers*pmsHeldCap)
	if err != nil {
		return err
	}
	defer rows.Close()

	movies := map[core.RatingKey]struct{}{}
	episodes := map[core.RatingKey]struct{}{}
	shows := map[core.RatingKey]HeldShow{}
	episodeShows := map[core.RatingKey]core.RatingKey{}
	copies := map[core.RatingKey]map[int64]core.StepAsideShowCopy{}
	seasonEps := map[core.RatingKey]map[int]map[int]struct{}{}

	for rows.Next() {
		var server, rk, sk int64
		var season, episode int
		if err := rows.Scan(&server, &rk, &sk, &season, &episode); err != nil {
			return err
		}
		if _, eligible := active[server]; !eligible {
			continue
		}
		key := core.RatingKey(rk)
		switch key.Kind() {
		case core.KindMovie:
			movies[key] = struct{}{}
		case core.KindShow:
			if key == core.ShowKey(0) {
				continue
			}
			hs := shows[key]
			hs.Matched = true
			shows[key] = hs
		case core.KindEpisode:
			showKey := core.RatingKey(sk)
			if key.Allocated() && (showKey == 0 || showKey == core.ShowKey(0)) {
				continue
			}
			if showKey == 0 && !key.Allocated() {
				showKey = core.ShowKey(key.TMDB())
			}
			episodeShows[key] = showKey
			core.AddStepAsideEpisode(copies, server, showKey, key)
			if _, dup := episodes[key]; !dup {
				episodes[key] = struct{}{}
				hs := shows[showKey]
				hs.Matched = true
				hs.Episodes++
				shows[showKey] = hs
			}
			bySeason := seasonEps[showKey]
			if bySeason == nil {
				bySeason = map[int]map[int]struct{}{}
				seasonEps[showKey] = bySeason
			}
			eps := bySeason[season]
			if eps == nil {
				eps = map[int]struct{}{}
				bySeason[season] = eps
			}
			eps[episode] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for showKey, bySeason := range seasonEps {
		hs := shows[showKey]
		hs.Seasons = make(map[int][]int, len(bySeason))
		for season, eps := range bySeason {
			list := make([]int, 0, len(eps))
			for ep := range eps {
				list = append(list, ep)
			}
			sort.Ints(list)
			hs.Seasons[season] = list
		}
		shows[showKey] = hs
	}
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	if current := s.held.Load(); current != nil && current.Rev >= rev {
		return nil
	}
	if len(movies) == 0 && len(episodes) == 0 && len(shows) == 0 {
		s.held.Store(&HeldSnapshot{Rev: rev, activeInventories: active})
		return nil
	}
	showKeys := make([]core.RatingKey, 0, len(copies))
	for show := range copies {
		showKeys = append(showKeys, show)
	}
	s.held.Store(&HeldSnapshot{
		ShowKeys:          showKeys,
		activeInventories: active,
		Rev:               rev,
		Movies:            movies,
		Episodes:          episodes,
		Shows:             shows,
		EpisodeShows:      episodeShows,
		ShowCopies:        copies,
	})
	return nil
}

func (s *Servers) activeHeldInventories(ctx context.Context) (map[int64]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,held_inventory_rev FROM plexwatch_pms
		WHERE step_aside<>0 AND (unreachable_since=0 OR unreachable_since>?)`, core.StepAsideOfflineCutoff(s.now()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	active := make(map[int64]int64)
	for rows.Next() {
		var id, revision int64
		if err := rows.Scan(&id, &revision); err != nil {
			return nil, err
		}
		active[id] = revision
	}
	return active, rows.Err()
}

var (
	episodeTag      = regexp.MustCompile(`(?i)s(\d{1,3})e(\d{1,4})`)
	episodeSuffix   = regexp.MustCompile(`(?i)^(-e?|[_ ]?e)(\d{1,4})`)
	episodeBoundary = regexp.MustCompile(`(?i)^(?:e[0-9]|[^[:alnum:]]|$)`)
)

// spannedEpisodes unions the episodes declared by each part's filename.
// Hyphens mark ranges, while adjacent E tags name individual episodes.
func spannedEpisodes(md pmsMetadata, season, first int) []int {
	const maxExtra = 10
	var found [maxExtra + 1]bool
	for _, media := range md.Media {
		for _, part := range media.Part {
			name := part.File[strings.LastIndexAny(part.File, `/\`)+1:]
			for _, tag := range episodeTag.FindAllStringSubmatchIndex(name, -1) {
				s, _ := strconv.Atoi(name[tag[2]:tag[3]])
				start, _ := strconv.Atoi(name[tag[4]:tag[5]])
				rest := name[tag[1]:]
				if s != season || start != first || !episodeBoundary.MatchString(rest) {
					continue
				}
				last := start
				for {
					suffix := episodeSuffix.FindStringSubmatch(rest)
					if suffix == nil || !episodeBoundary.MatchString(rest[len(suffix[0]):]) {
						break
					}
					next, _ := strconv.Atoi(suffix[2])
					if next <= first || next > first+maxExtra {
						break
					}
					if suffix[1][0] == '-' && next > last {
						for ep := last + 1; ep < next; ep++ {
							found[ep-first] = true
						}
					}
					found[next-first] = true
					last = next
					rest = rest[len(suffix[0]):]
				}
			}
		}
	}
	var out []int
	for offset, held := range found {
		if held {
			out = append(out, first+offset)
		}
	}
	return out
}

// heldYearAgrees prevents cached or external-ID matches from hiding a namesake.
func (s *Servers) heldYearAgrees(ctx context.Context, md pmsMetadata, key core.RatingKey) bool {
	switch md.Type {
	case "episode":
		return key.Kind() == core.KindEpisode
	case "movie":
		if key.Kind() != core.KindMovie {
			return false
		}
	case "show":
		if key.Kind() != core.KindShow {
			return false
		}
	default:
		return false
	}
	return s.heldTitleYearAgrees(ctx, key, core.MediaType(md.Type), int(md.Year))
}

func (s *Servers) heldTitleYearAgrees(ctx context.Context, key core.RatingKey, typ core.MediaType, year int) bool {
	stored, ok := s.catalog.(storedTitleCatalog)
	if !ok || year <= 0 {
		return false
	}
	t, err := stored.StoredTitle(ctx, key)
	return err == nil && t != nil && !t.Adult && t.Key == key && t.Type == typ && t.Year > 0 && year >= t.Year-1 && year <= t.Year+1
}
