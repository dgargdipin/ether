package resolver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Owner pins
//
// A pin selects the source for Auto playback ahead of discovery, ranking and
// failure memory. Explicit version picks and offline downloads keep their own
// source selection. Fallback applies after a failure in the current play.
// Resolve validates only that release;
func init() {
	store.Register("resolver", 12, `ALTER TABLE resolver_pins ADD COLUMN fallback INTEGER NOT NULL DEFAULT 0;`)
}

// PinStatus is the outcome of the last time a pin was tried or checked.
type PinStatus string

const (
	PinHealthy     PinStatus = "healthy"     // selected for playback; LastReason notes unverified starts
	PinUnhealthy   PinStatus = "unhealthy"   // failed a health check or the NZB is gone
	PinRejected    PinStatus = "rejected"    // a hard gate excluded it for a client
	PinUnavailable PinStatus = "unavailable" // a transient failure (provider outage)
)

// Pin is an owner's release pin for a title.
type Pin struct {
	Origin        *core.ReleaseOrigin `json:"origin,omitempty"`
	TitleKey      core.RatingKey      `json:"titleKey,string"`
	TitleName     string              `json:"titleName"`
	Release       core.Release        `json:"release"`
	Note          string              `json:"note,omitempty"`
	PinnedAt      time.Time           `json:"pinnedAt"`
	LastStatus    PinStatus           `json:"lastStatus,omitempty"`
	LastReason    string              `json:"lastReason,omitempty"`
	LastCheckedAt time.Time           `json:"lastCheckedAt"`
	// Fallback makes the pin a preference: normal ranking takes over when the
	// release cannot be used. False (strict) for every older pin.
	Fallback         bool `json:"fallback"`
	BlocklistRemoved bool `json:"blocklistRemoved,omitempty"`
}

func pinnableKey(k core.RatingKey) bool {
	return k.Valid() && (k.Kind() == core.KindMovie || k.Kind() == core.KindEpisode)
}

// infoHashRelease builds a torrent release from a normalized 40-char hex or
// 32-char base32 BitTorrent v1 info hash without making any network call. No
// URL, magnet or tracker is ever read from caller input; Ether constructs a
// bare magnet from the hash alone.
func (s *Service) infoHashRelease(ctx context.Context, key core.RatingKey, t *core.Title, rawHash, rawName string) (core.Release, bool) {
	hash := pinInfoHash(rawHash)
	if hash == "" {
		return core.Release{}, false
	}
	name := strings.TrimSpace(rawName)
	var size int64
	if name == "" && s != nil && s.vault != nil {
		if e, err := s.vault.Entry(ctx, vault.TorrentKey(hash)); err == nil && e.Name != "" && newznab.NormalizeInfoHash(e.Name) == "" {
			name = e.Name
			if key.Kind() != core.KindEpisode {
				size = e.Size
			}
		}
	}
	var info core.ReleaseInfo
	if name != "" && newznab.NormalizeInfoHash(name) == "" {
		info = releaseparse.Parse(name)
	} else {
		name = hash
	}
	baseID := "btih:" + hash
	rel := core.Release{
		ID:        baseID,
		GUID:      "urn:btih:" + hash,
		Indexer:   "Info hash",
		Protocol:  core.ProtocolTorrent,
		InfoHash:  hash,
		MagnetURL: newznab.BareMagnet(hash),
		Name:      name,
		Size:      size,
		Info:      info,
	}
	targetTitle := t
	if targetTitle == nil && key.Kind() == core.KindEpisode {
		targetTitle = &core.Title{
			Key:     key,
			Type:    core.TypeEpisode,
			Season:  key.Season(),
			Episode: key.Episode(),
		}
	}
	if targetTitle != nil && s != nil {
		sreq := s.cachedSearchRequest(targetTitle)
		rel = withTarget(rel, sreq)
		if key.Kind() == core.KindEpisode {
			var target core.ReleaseTarget
			if rel.Target != nil {
				target = *rel.Target
			} else {
				target = core.ReleaseTarget{Season: sreq.Season, Episode: sreq.Episode}
			}
			target.PackID = baseID
			rel.Target = &target
			rel.ID = core.TargetReleaseID(baseID, target)
		}
	}
	return rel, true
}

// learnPinnedReleaseFile fills size, file name, and (when the pin only had a
// bare info hash) the release name and parsed info once a debrid payload is
// resolved during playback or an on-demand health check.
func (s *Service) learnPinnedReleaseFile(ctx context.Context, key core.RatingKey, rel core.Release, payload []byte) core.Release {
	p, err := debrid.DecodePayload(payload)
	if err != nil {
		return rel
	}
	if rel.Size <= 0 && p.Size > 0 {
		rel.Size = p.Size
	}
	fileName := p.Name()
	if fileName == "." || fileName == "/" {
		fileName = ""
	}
	if rel.FileName == "" && fileName != "" {
		rel.FileName = fileName
	}
	if newznab.NormalizeInfoHash(rel.Name) != "" && fileName != "" {
		stem := strings.TrimSuffix(fileName, path.Ext(fileName))
		if stem != "" && newznab.NormalizeInfoHash(stem) == "" {
			rel.Name = stem
			rel.Info = releaseparse.Parse(stem)
		}
	}
	if s == nil || key == 0 || rel.ID == "" {
		return rel
	}
	s.con.mu.Lock()
	pin, ok := s.con.pins[key]
	if !ok || pin.Release.ID != rel.ID {
		s.con.mu.Unlock()
		return rel
	}
	changed := false
	if pin.Release.Size <= 0 && rel.Size > 0 {
		pin.Release.Size = rel.Size
		changed = true
	}
	if pin.Release.FileName == "" && rel.FileName != "" {
		pin.Release.FileName = rel.FileName
		changed = true
	}
	if newznab.NormalizeInfoHash(pin.Release.Name) != "" && newznab.NormalizeInfoHash(rel.Name) == "" {
		pin.Release.Name = rel.Name
		pin.Release.Info = rel.Info
		changed = true
	}
	if changed {
		s.con.pins[key] = pin
		s.con.pinWrites++
	}
	s.con.mu.Unlock()
	if changed && s.db != nil && ctx.Value(speculativeHealthKey{}) == nil {
		s.persistWrite(ctx, func(ctx context.Context) error {
			raw, err := marshalPinRelease(pin.Release)
			if err != nil {
				return err
			}
			if _, err := s.db.ExecContext(ctx,
				`UPDATE resolver_pins SET release_json=? WHERE rating_key=? AND release_id=? AND pinned_at=?`,
				string(raw), int64(key), pin.Release.ID, pin.PinnedAt.Unix()); err != nil {
				return err
			}
			s.notifyPin(key)
			return nil
		})
	}
	return rel
}

// Pin pins rel to a movie or episode, replacing any earlier pin. The full
// release is stored, so the pin works after the release drops out of
// cached search results. The pin is strict; see PinWithFallback.
func (s *Service) Pin(ctx context.Context, key core.RatingKey, titleName string, rel core.Release, note string) (Pin, error) {
	return s.PinWithFallback(ctx, key, titleName, rel, note, false)
}

// PinWithFallback is Pin with the mode: fallback stores a preferred release
// that normal ranking replaces when it cannot be used.
func (s *Service) PinWithFallback(ctx context.Context, key core.RatingKey, titleName string, rel core.Release, note string, fallback bool) (Pin, error) {
	if !pinnableKey(key) {
		return Pin{}, ErrNotPinnable
	}
	if rel.ID == "" {
		return Pin{}, fmt.Errorf("resolver: empty release id")
	}
	if s.ExecutableRelease(rel) {
		return Pin{}, core.ErrNotMediaFile
	}
	s.con.pinActions.Lock()
	defer s.con.pinActions.Unlock()
	block, err := s.unblock(ctx, rel.ID, s.releaseContentKeys(rel), key)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return Pin{}, err
	}
	if err := s.clearPinRejections(ctx, key, rel); err != nil {
		return Pin{}, err
	}
	s.forgetFailedGrabs(ctx, []string{versionSourceKey(key, rel.ID)})
	if titleName == "" {
		s.con.mu.Lock()
		titleName = s.con.recent[rel.ID].titleName
		s.con.mu.Unlock()
	}
	note = strings.TrimSpace(note)
	p := Pin{TitleKey: key, TitleName: titleName, Release: rel, Note: note, PinnedAt: s.now(), Fallback: fallback, BlocklistRemoved: block.Source == BlockOwner}
	if s.db != nil {
		raw, err := marshalPinRelease(rel)
		if err != nil {
			return Pin{}, err
		}
		_, err = s.db.ExecContext(ctx,
			`INSERT INTO resolver_pins(rating_key, release_id, release_json, title_name, note, pinned_at, last_status, last_reason, last_checked_at, fallback)
			 VALUES (?,?,?,?,?,?,'','',0,?)
			 ON CONFLICT(rating_key) DO UPDATE SET release_id=excluded.release_id, release_json=excluded.release_json,
			   title_name=excluded.title_name, note=excluded.note, pinned_at=excluded.pinned_at,
			   last_status='', last_reason='', last_checked_at=0, fallback=excluded.fallback`,
			int64(key), rel.ID, string(raw), titleName, note, p.PinnedAt.Unix(), store.BoolInt(fallback))
		if err != nil {
			return Pin{}, err
		}
	}
	s.con.mu.Lock()
	prev, had := s.con.pins[key]
	stored := p
	stored.BlocklistRemoved = false
	s.con.setPinLocked(stored)
	s.con.pinWrites++
	upkeep := s.con.upkeepChangedLocked(UpkeepHash(prev), UpkeepHash(stored))
	s.con.mu.Unlock()
	if !had {
		s.invalidatePinVisibility()
	}
	s.InvalidateDetailVariants()
	s.notifyPin(key)
	if upkeep {
		s.notePinsChanged()
	}
	s.emitPinCreated(p, "owner")
	return p, nil
}

// Unpin removes a title's pin; it reports whether there was one. The
// cached pin goes only once the stored one is deleted, as PinWithFallback
// changes it only once the new one is stored: a failed delete keeps it, and
// a retry still sees what it removes.
func (s *Service) Unpin(ctx context.Context, key core.RatingKey) (bool, error) {
	var n int64
	if s.db != nil {
		res, err := s.db.ExecContext(ctx, `DELETE FROM resolver_pins WHERE rating_key=?`, int64(key))
		if err != nil {
			s.con.mu.Lock()
			_, had := s.con.pins[key]
			s.con.mu.Unlock()
			return had, err
		}
		n, _ = res.RowsAffected()
	}
	s.con.mu.Lock()
	prev, had := s.con.pins[key]
	s.con.deletePinLocked(key)
	s.con.pinWrites++
	upkeep := s.con.upkeepChangedLocked(UpkeepHash(prev), "")
	s.con.mu.Unlock()
	if s.db == nil {
		if had {
			s.InvalidateDetailVariants()
			if upkeep {
				s.notePinsChanged()
			}
			s.invalidatePinVisibility()
			s.emitPinRemoved(key, prev, true, "owner")
		}
		return had, nil
	}
	s.InvalidateDetailVariants()
	s.notifyPin(key)
	removed := had || n > 0
	if removed {
		if upkeep {
			s.notePinsChanged()
		}
		s.invalidatePinVisibility()
		s.emitPinRemoved(key, prev, had, "owner")
	}
	return removed, nil
}

// Pins lists every pin, newest first.
func (s *Service) Pins() []Pin {
	s.con.mu.Lock()
	out := make([]Pin, 0, len(s.con.pins))
	for _, p := range s.con.pins {
		out = append(out, p)
	}
	s.con.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].PinnedAt.Equal(out[j].PinnedAt) {
			return out[i].PinnedAt.After(out[j].PinnedAt)
		}
		return out[i].TitleKey < out[j].TitleKey
	})
	return out
}

// PinFor returns a title's pin.
func (s *Service) PinFor(key core.RatingKey) (Pin, bool) {
	s.con.mu.Lock()
	defer s.con.mu.Unlock()
	p, ok := s.con.pins[key]
	return p, ok
}

// pinColumns are the resolver_pins columns scanPin reads.
type storedPinRelease struct {
	*core.Release
	Origin *core.ReleaseOrigin `json:"origin,omitempty"`
}

func marshalPinRelease(rel core.Release) ([]byte, error) {
	return json.Marshal(storedPinRelease{Release: &rel, Origin: rel.Origin})
}

const pinColumns = `rating_key, release_json, title_name, note, pinned_at, last_status, last_reason, last_checked_at, fallback`

// scanPin reads one resolver_pins row (pinColumns).
func scanPin(row interface{ Scan(...any) error }) (Pin, error) {
	var key, pinnedAt, checkedAt, fallback int64
	var raw, status string
	var p Pin
	if err := row.Scan(&key, &raw, &p.TitleName, &p.Note, &pinnedAt, &status, &p.LastReason, &checkedAt, &fallback); err != nil {
		return p, err
	}
	p.TitleKey = core.RatingKey(key)
	p.Fallback = fallback != 0
	stored := storedPinRelease{Release: &p.Release}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil || p.Release.ID == "" {
		return p, fmt.Errorf("resolver pin %d unreadable: %v", key, err)
	}
	p.Release.Origin = stored.Origin
	p.PinnedAt = time.Unix(pinnedAt, 0)
	p.LastStatus = PinStatus(status)
	if checkedAt > 0 {
		p.LastCheckedAt = time.Unix(checkedAt, 0)
	}
	return p, nil
}

// ReloadStoredChoices re-reads pins and viewer choices from the
// database after an out-of-band rewrite (the 0.4 arr-file to
// local-file release migration).
func (s *Service) ReloadStoredChoices(ctx context.Context) {
	s.loadPins(ctx)
	s.loadViewerChoices(ctx)
}

// loadPins replaces the in-memory pins with the stored ones. A read that
// fails, or that began before a pin write on this node, keeps the cached
// pins and joins the pin recovery.
func (s *Service) loadPins(ctx context.Context) {
	if err := s.loadPinsOnce(ctx); err != nil {
		if !errors.Is(err, errPinReadStale) {
			s.log.Warn("resolver pins unavailable", "err", err)
		}
		s.recoverPins(0, true)
	}
}

// errPinReadStale is a pin read that began before a write on this node: it
// may predate that write, so it is discarded and read again.
var errPinReadStale = errors.New("resolver: pins changed during the read")

// pinWritesNow returns the count of this node's pin writes so far.
func (s *Service) pinWritesNow() uint64 {
	s.con.mu.Lock()
	defer s.con.mu.Unlock()
	return s.con.pinWrites
}

func (s *Service) loadPinsOnce(ctx context.Context) error {
	writes := s.pinWritesNow()
	rows, err := s.db.QueryContext(ctx, `SELECT `+pinColumns+` FROM resolver_pins`)
	if err != nil {
		return err
	}
	defer rows.Close()
	pins := map[core.RatingKey]Pin{}
	byRelease := map[string][]core.RatingKey{}
	for rows.Next() {
		p, err := scanPin(rows)
		if err != nil {
			s.log.Warn("resolver pin unreadable", "err", err)
			continue
		}
		pins[p.TitleKey] = p
		byRelease[p.Release.ID] = append(byRelease[p.Release.ID], p.TitleKey)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if s.afterPinRead != nil {
		s.afterPinRead()
	}
	s.con.mu.Lock()
	if s.con.pinWrites != writes {
		s.con.mu.Unlock()
		return errPinReadStale
	}
	// Browse visibility depends on which titles have pins, not the pin's
	// release or last check result. A full cluster reload can follow a burst
	// of verification hints even when no pin was added or removed.
	changed := !maps.EqualFunc(s.con.pins, pins, func(Pin, Pin) bool { return true })
	upkeep := !maps.Equal(upkeepHashes(s.con.pins), upkeepHashes(pins))
	s.con.pins, s.con.pinsByRelease = pins, byRelease
	s.con.mu.Unlock()
	if changed {
		s.invalidatePinVisibility()
	}
	if upkeep {
		s.notePinsChanged()
	}
	return nil
}

// upkeepHashes is the set of torrents pin upkeep checks for pins.
func upkeepHashes(pins map[core.RatingKey]Pin) map[string]bool {
	out := map[string]bool{}
	for _, p := range pins {
		if h := UpkeepHash(p); h != "" {
			out[h] = true
		}
	}
	return out
}

// upkeepChangedLocked reports whether replacing one pin, whose upkeep hash
// was before and is now after, changed the set of torrents upkeep checks.
// c.mu must be held, after the change.
func (c *consoleState) upkeepChangedLocked(before, after string) bool {
	if before == after {
		return false
	}
	n := map[string]int{}
	for _, p := range c.pins {
		if h := UpkeepHash(p); h != "" && (h == before || h == after) {
			n[h]++
		}
	}
	return before != "" && n[before] == 0 || after != "" && n[after] == 1
}

// notePinsChanged tells the preferred pin upkeep that the torrents it
// checks have changed. A pin's status note does not call it.
func (s *Service) notePinsChanged() {
	if s.pinsChanged != nil {
		s.pinsChanged()
	}
}

func (s *Service) invalidatePinVisibility() {
	if s.pinVisibilityChanged != nil {
		s.pinVisibilityChanged()
	}
}

// reloadPin re-reads one title's pin after another node changed it. A read
// that fails, or that began before a pin write on this node, keeps the
// cached pin and joins the pin recovery.
func (s *Service) reloadPin(ctx context.Context, key core.RatingKey) {
	if s.db == nil || key == 0 {
		return
	}
	if err := s.reloadPinOnce(ctx, key); err != nil {
		if !errors.Is(err, errPinReadStale) {
			s.log.Warn("resolver pin unavailable", "err", err)
		}
		s.recoverPins(key, false)
	}
}

func (s *Service) reloadPinOnce(ctx context.Context, key core.RatingKey) error {
	writes := s.pinWritesNow()
	p, err := scanPin(s.db.QueryRowContext(ctx, `SELECT `+pinColumns+` FROM resolver_pins WHERE rating_key=?`, int64(key)))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if s.afterPinRead != nil {
		s.afterPinRead()
	}
	s.con.mu.Lock()
	if s.con.pinWrites != writes {
		s.con.mu.Unlock()
		return errPinReadStale
	}
	before, had := s.con.pins[key]
	if err == nil {
		s.con.setPinLocked(p)
	} else {
		s.con.deletePinLocked(key) // unpinned on another node
	}
	after, has := s.con.pins[key]
	upkeep := s.con.upkeepChangedLocked(UpkeepHash(before), UpkeepHash(after))
	s.con.mu.Unlock()
	if had != has {
		s.invalidatePinVisibility()
	}
	s.InvalidateDetailVariants()
	if upkeep {
		s.notePinsChanged()
	}
	return nil
}

// pinReloadRetries bounds the reads of one pin recovery.
const pinReloadRetries = 5

// pinRecovery is the set of pin reads that failed and wait for a retry:
// some titles, or all pins. One recovery at a time serves them all.
type pinRecovery struct {
	mu      sync.Mutex
	keys    map[core.RatingKey]bool
	all     bool
	running bool
}

// recoverPins adds a failed read, of one title or of all pins (all), to
// the pin recovery and starts it unless it is already running: a failed
// read joins the one in flight instead of starting another. The recovery
// reads again after 1, 2, 4, 8 and 16 seconds, each time what is still
// waiting, on the service's own context; then it gives up and logs, and the
// next change to a pin or the next full reload reads it again. Close stops
// it.
func (s *Service) recoverPins(key core.RatingKey, all bool) {
	r := &s.pinRecovery
	r.mu.Lock()
	defer r.mu.Unlock()
	if all {
		r.all = true
	} else {
		if r.keys == nil {
			r.keys = map[core.RatingKey]bool{}
		}
		r.keys[key] = true
	}
	if r.running {
		return
	}
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if s.bgClosed {
		r.keys, r.all = nil, false
		return
	}
	r.running = true
	s.bgWG.Add(1)
	go s.runPinRecovery()
}

func (s *Service) runPinRecovery() {
	defer s.bgWG.Done()
	r := &s.pinRecovery
	for try := 0; ; try++ {
		t := time.NewTimer(time.Second << try)
		select {
		case <-s.bgCtx.Done():
			t.Stop()
			r.mu.Lock()
			r.keys, r.all, r.running = nil, false, false
			r.mu.Unlock()
			return
		case <-t.C:
		}
		r.mu.Lock()
		keys, all := r.keys, r.all
		r.keys, r.all = nil, false
		r.mu.Unlock()
		if s.onPinRecovery != nil {
			s.onPinRecovery(slices.Sorted(maps.Keys(keys)), all)
		}
		var failed []core.RatingKey
		failedAll := false
		var err error
		if all {
			// A full read also covers every single title.
			if err = s.loadPinsOnce(s.bgCtx); err != nil {
				failedAll = true
			}
		} else {
			for key := range keys {
				if e := s.reloadPinOnce(s.bgCtx, key); e != nil {
					err = e
					failed = append(failed, key)
				}
			}
		}
		r.mu.Lock()
		if failedAll {
			r.all = true
		}
		for _, key := range failed {
			if r.keys == nil {
				r.keys = map[core.RatingKey]bool{}
			}
			r.keys[key] = true
		}
		if len(r.keys) == 0 && !r.all {
			r.running = false
			r.mu.Unlock()
			return
		}
		if try+1 >= pinReloadRetries {
			titles, all := len(r.keys), r.all
			r.keys, r.all, r.running = nil, false, false
			r.mu.Unlock()
			// The last error, or none when only reads asked for during the
			// last round are dropped.
			s.log.Warn("resolver pin reload given up", "titles", titles, "all", all, "err", err)
			return
		}
		r.mu.Unlock()
	}
}

// setPinLocked makes p its title's pin, replacing any earlier one in both
// pins and pinsByRelease. c.mu must be held.
func (c *consoleState) setPinLocked(p Pin) {
	c.deletePinLocked(p.TitleKey)
	c.pins[p.TitleKey] = p
	c.pinsByRelease[p.Release.ID] = append(c.pinsByRelease[p.Release.ID], p.TitleKey)
}

// deletePinLocked removes a title's pin from pins and pinsByRelease. c.mu
// must be held.
func (c *consoleState) deletePinLocked(key core.RatingKey) {
	p, ok := c.pins[key]
	if !ok {
		return
	}
	delete(c.pins, key)
	keys := slices.DeleteFunc(c.pinsByRelease[p.Release.ID], func(k core.RatingKey) bool { return k == key })
	if len(keys) == 0 {
		delete(c.pinsByRelease, p.Release.ID)
	} else {
		c.pinsByRelease[p.Release.ID] = keys
	}
}

// notePin records the outcome of trying a title's pin, when releaseID is
// still the pinned release.
func (s *Service) notePin(ctx context.Context, key core.RatingKey, releaseID string, status PinStatus, reason string) {
	s.notePinForClient(ctx, key, releaseID, status, reason, "")
}

func (s *Service) notePinForClient(ctx context.Context, key core.RatingKey, releaseID string, status PinStatus, reason, client string) {
	if backgroundNextEpisode(ctx) {
		return // A bounded link preparation cannot report the outcome of Play.
	}
	s.notePinStatus(ctx, key, releaseID, status, reason, client, false)
}

// NotePinnedOpenFailure records an open or read failure while retaining the pin.
func (s *Service) NotePinnedOpenFailure(ctx context.Context, req core.ResolveRequest, releaseID, reason string) {
	if req.Title != nil {
		ctx = context.WithValue(ctx, requestBookkeepingKey{}, true)
		s.notePinForClient(ctx, req.Title.Key, releaseID, PinUnhealthy, reason, clientDisplayName(req.Client))
	}
}

// NotePreferredOpenFailure records on the title's pin that releaseID, the
// preferred release a resolve selected, failed to open for playback, as
// resolvePreferred records a failed validation: rejected for this title, or
// else unavailable. Only a pin that is still a preference for releaseID
// changes. The write is queued behind the healthy status that the resolve
// queued before playback opened the release.
func (s *Service) NotePreferredOpenFailure(ctx context.Context, req core.ResolveRequest, releaseID, reason string, rejected bool) {
	if req.Title == nil {
		return
	}
	status := PinUnavailable
	if rejected {
		status = PinRejected
	}
	ctx = context.WithValue(ctx, requestBookkeepingKey{}, true)
	s.notePinStatus(ctx, req.Title.Key, releaseID, status, reason, clientDisplayName(req.Client), true)
}

// notePinStatus is notePinForClient; preferredOnly limits it, in memory and
// in the database, to a pin that is still a preference for releaseID.
func (s *Service) notePinStatus(ctx context.Context, key core.RatingKey, releaseID string, status PinStatus, reason, client string, preferredOnly bool) {
	now := s.now()
	s.con.mu.Lock()
	p, ok := s.con.pins[key]
	matched := ok && p.Release.ID == releaseID
	if preferredOnly {
		matched = matched && p.Fallback
		ok = matched // and no write
	}
	if matched {
		p.LastStatus, p.LastReason, p.LastCheckedAt = status, reason, now
		s.con.pins[key] = p
		s.con.pinWrites++
	}
	s.con.mu.Unlock()
	if matched {
		s.emitPinStatusEvent(p, status, reason, client)
	}
	if !ok || s.db == nil {
		return
	}
	query := `UPDATE resolver_pins SET last_status=?, last_reason=?, last_checked_at=? WHERE rating_key=? AND release_id=?`
	if preferredOnly {
		query += ` AND fallback=1`
	}
	s.persistWrite(ctx, func(ctx context.Context) error {
		_, err := s.db.ExecContext(ctx, query,
			string(status), reason, now.Unix(), int64(key), releaseID)
		if err != nil {
			return err
		}
		s.notifyPin(key)
		return nil
	})
}

// notePinsBlocked marks pins of a newly blocklisted release as failing, so
// the Pinned list shows why the pin is being skipped.
// skipPreferenceKey carries, on a resolve's context, the preferred release
// that resolve already tried and could not use; ranking leaves it out.
type skipPreferenceKey struct{}

// pinForResolve returns the title's pin when it applies to req, else nil
// and, when there is a pin, why it does not apply.
func (s *Service) pinForResolve(req core.ResolveRequest) (*Pin, string) {
	if req.Title == nil {
		return nil, ""
	}
	p, ok := s.PinFor(req.Title.Key)
	if !ok {
		return nil, ""
	}
	switch {
	case s.titleReleaseBlocked(req.Title.Key, p.Release.ID):
		return nil, ""
	case req.Prefer != "" && req.Prefer != p.Release.ID && !autoVersion(req.Prefer):
		return nil, "skipped: viewer picked another version"
	case p.Fallback && req.Prefer != "" && !autoVersion(req.Prefer):
		// A strict pin keeps a same-release pick on its own path so nothing
		// else can play; a preference has no such constraint to keep.
		return nil, "skipped: viewer picked a version"
	case req.Client.Download:
		return nil, "skipped: downloads use their own profile"
	case pinExcludedByRouting(s.resolverCfg(), p.Release):
		// Routing drops this release from every pass, so the resolver would
		// never pick it. Playback reads the pin here too and must not refuse
		// the release the resolver chose instead.
		return nil, pinSkippedByRoutingNote
	}
	return &p, ""
}

// notePinSkippedByRouting shows in the Pinned list why a pin is not being
// used. It writes only when the shown status would change.
func (s *Service) notePinSkippedByRouting(ctx context.Context, req core.ResolveRequest, reason string) {
	if req.Title == nil {
		return
	}
	p, ok := s.PinFor(req.Title.Key)
	if !ok || !pinExcludedByRouting(s.resolverCfg(), p.Release) || (p.LastStatus == PinRejected && p.LastReason == reason) {
		return
	}
	s.notePinForClient(ctx, req.Title.Key, p.Release.ID, PinRejected, reason, clientDisplayName(req.Client))
}

// PinnedReleaseID returns the authoritative playback source, if this request
// uses a strict owner pin. Playback uses it to recheck warm/resume and failover
// paths that can otherwise reuse a release without calling Resolve. See
// PreferredRelease for a pin with fallback.
func (s *Service) PinnedReleaseID(req core.ResolveRequest) string {
	if override, ok := s.sourceOverrideFor(req); ok {
		if override.Mode == onlySource {
			return override.releaseID(req.Title.Key)
		}
		return ""
	}
	if pin, _ := s.pinForResolve(req); pin != nil && !pin.Fallback {
		return pin.Release.ID
	}
	return ""
}

// HasPlaybackPin reports whether a title has an owner pin. Callers apply
// viewer access rules independently.
func (s *Service) HasPlaybackPin(key core.RatingKey) bool {
	pin, ok := s.PinFor(key)
	return ok && !s.titleReleaseBlocked(key, pin.Release.ID)
}

// PreferredRelease returns the applicable pin with fallback.
func (s *Service) PreferredRelease(req core.ResolveRequest) (string, bool) {
	pin, _ := s.pinForResolve(req)
	if pin == nil || !pin.Fallback {
		return "", false
	}
	return pin.Release.ID, true
}

func (s *Service) localFilesFor(ctx context.Context, req core.SearchRequest) []core.Release {
	// Native local files ride the "local files first" path, so the
	// owner's preference follows the data (0.4).
	if provider, ok := s.indexer.(core.NativeLocalFileIndexer); ok {
		return provider.NativeLocalFileReleases(ctx, req)
	}
	return nil
}

func pinCandidateTrace(rel core.Release) CandidateTrace {
	return CandidateTrace{origin: rel.Origin, IndexerID: rel.IndexerID, ReleaseID: rel.ID, Name: rel.Name,
		Indexer: rel.Indexer, Size: rel.Size, Height: rel.Info.Height, Pinned: true, src: sourceOf(rel)}
}

func pinPlaybackTarget(rel core.Release, req core.SearchRequest) core.Release {
	// Use episode numbers to select a file in a pack. An explicit file
	// keeps its original selection. Single releases need no title match.
	_, dated := releaseparse.ReleaseBroadcastDate(rel, req)
	if dated || ((rel.Info.FullSeason || rel.UsenetEpisodePack()) && rel.Target == nil) {
		id := rel.ID
		rel = withTarget(rel, req)
		rel.ID = id
	}
	if rel.Target != nil {
		t := *rel.Target
		t.MovieTitles, t.ShowTitles, t.SpecialTitles, t.WantedLanguages = nil, nil, nil, nil
		t.MovieYear, t.ShowYear, t.OriginalLanguage, t.EpisodeTitle = 0, 0, "", ""
		t.ExpectedIDs, t.ReportedIDs = core.IDs{}, core.IDs{}
		rel.Target = &t
	}
	return rel
}

// pinFlightKey separates in-flight resolves by the applicable pin: its release
// and its mode. Two requests share a resolve only when they would try the same
// pinned or preferred release in the same way. A viewer show choice that
// matches no candidate leaves the pin in charge, so it keeps the pin here, as
// does a viewer title choice the request excludes.
func (s *Service) pinFlightKey(req core.ResolveRequest) string {
	pin, _ := s.pinForResolve(req)
	switch {
	case pin == nil:
		return ""
	case pin.Fallback:
		return "prefer:" + pin.Release.ID
	}
	return pin.Release.ID
}

func autoVersion(prefer string) bool {
	slot, ok := parseVersionSlot(prefer)
	return ok && slot.Kind == "auto"
}

// rememberedChoiceRejectReason checks a viewer's saved version before ranking.
func (s *Service) rememberedChoiceRejectReason(rel core.Release, sreq core.SearchRequest, exclude map[string]bool) string {
	if _, reason := releaseparse.BroadcastMatch(rel, sreq); reason != "" {
		return reason
	}
	switch {
	case s.ExecutableRelease(rel):
		return core.ReasonNotMediaFile
	case rel.Password && rel.Protocol == core.ProtocolTorrent:
		return "passworded"
	case exclude[rel.ID]:
		return "excluded (already tried)"
	case s.isBadRelease(rel):
		return "marked bad"
	case nonVideoRelease(rel, nil, sreq):
		return ReasonNotAVideoFile
	case sreq.Type == core.TypeEpisode && rel.Info.FullSeason && rel.Protocol != core.ProtocolTorrent && rel.Protocol != core.ProtocolUsenet:
		return "season pack (skipped in v1)"
	case sreq.Type == core.TypeEpisode && rel.Info.FullSeason && !packCoversSeasonCour(rel.Info, sreq):
		return "season/episode mismatch"
	}
	return ""
}

// withRelease returns results with rel appended when it is not already
// among them.
func withRelease(results []core.Release, rel core.Release) []core.Release {
	for _, r := range results {
		if r.ID == rel.ID || (rel.ContentID != "" && r.ContentID == rel.ContentID) {
			return results
		}
	}
	if rel.Info.Title == "" && rel.Info.Height == 0 && rel.Info.Source == core.SourceUnknown && newznab.NormalizeInfoHash(rel.Name) == "" {
		rel.Info = releaseparse.Parse(rel.Name)
	}
	return append(results, rel)
}

// pinFirst moves the pinned candidate to the front: Resolve tries it
// before the ranking.
func pinFirst(cands []candidate, pinID string) []candidate {
	if pinID == "" {
		return cands
	}
	for i, c := range cands {
		if c.rel.ID == pinID {
			out := make([]candidate, 0, len(cands))
			out = append(out, c)
			out = append(out, cands[:i]...)
			return append(out, cands[i+1:]...)
		}
	}
	return cands
}

// candidateReason is a candidate's trace reason, for pin status notes. The
// latest entry wins: the pin attempt traces after any earlier look.
func candidateReason(tr *Trace, id string) string {
	for i := len(tr.Candidates) - 1; i >= 0; i-- {
		if c := tr.Candidates[i]; c.ReleaseID == id {
			if c.Reason != "" {
				return c.Reason
			}
			if c.HealthChecked && !c.Healthy {
				return "health: unhealthy"
			}
		}
	}
	return "not playable for this client"
}

// RekeyTitle moves the owner's release choices inside a title-match
// transaction. An existing destination pin remains the owner's choice.
func (s *Service) RekeyTitle(ctx context.Context, tx *sql.Tx, ranges []core.TitleKeyRange, name string) ([]core.RatingKey, error) {
	var changed []core.RatingKey
	for _, r := range ranges {
		keys, err := rekeyPins(ctx, tx, r, name)
		if err != nil {
			return nil, err
		}
		changed = append(changed, keys...)
	}
	return changed, nil
}

func rekeyPins(ctx context.Context, tx *sql.Tx, r core.TitleKeyRange, name string) ([]core.RatingKey, error) {
	rows, err := tx.QueryContext(ctx, `DELETE FROM resolver_pins WHERE rating_key BETWEEN ? AND ? RETURNING `+pinColumns, r.First, r.Last)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pins []Pin
	for rows.Next() {
		p, err := scanPin(rows)
		if err != nil {
			return nil, err
		}
		pins = append(pins, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	keys := make([]core.RatingKey, 0, len(pins)*2)
	for _, p := range pins {
		dest := p.TitleKey + core.RatingKey(r.Delta)
		data, err := marshalPinRelease(p.Release)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key,release_id,release_json,title_name,note,pinned_at,fallback)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT(rating_key) DO NOTHING`, int64(dest), p.Release.ID, string(data), name, p.Note, p.PinnedAt.Unix(), store.BoolInt(p.Fallback)); err != nil {
			return nil, err
		}
		keys = append(keys, p.TitleKey, dest)
	}
	return keys, nil
}

// TitlePinsRebound publishes the committed bindings to the in-memory pin index.
func (s *Service) TitlePinsRebound(ctx context.Context, keys []core.RatingKey) {
	for _, key := range keys {
		s.reloadPin(ctx, key)
		s.notifyPin(key)
	}
}

// pinInfoHash accepts what owners paste: a hex or base32 info hash, a
// urn:btih: reference, or a whole magnet link.
func pinInfoHash(raw string) string {
	raw = strings.TrimSpace(raw)
	if h := newznab.NormalizeInfoHash(raw); h != "" {
		return h
	}
	if h := newznab.InfoHashFromMagnet(raw); h != "" {
		return newznab.NormalizeInfoHash(h)
	}
	if len(raw) > len("urn:btih:") && strings.EqualFold(raw[:len("urn:btih:")], "urn:btih:") {
		return newznab.NormalizeInfoHash(raw[len("urn:btih:"):])
	}
	return ""
}
