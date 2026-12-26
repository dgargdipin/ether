package playback

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func init() {
	// Probed media facts for a resume record's release, so a restart does
	// not put a container probe back on the first Play of a title already
	// played. Keyed like playback_index; a row is only ever read for the
	// release a live resume record names.
	store.Register("playback_probe", 1, `CREATE TABLE playback_probe (
	user_id INTEGER NOT NULL, rating_key INTEGER NOT NULL, release_id TEXT NOT NULL,
	nzb_hash TEXT NOT NULL DEFAULT '', size INTEGER NOT NULL DEFAULT 0,
	info_json TEXT NOT NULL, updated_at INTEGER NOT NULL,
	PRIMARY KEY (user_id, rating_key, release_id)
);`)
	store.Register("playback_probe", 2, `ALTER TABLE playback_probe ADD COLUMN file_identity TEXT NOT NULL DEFAULT '';`)
	store.Register("playback_probe", 3, `ALTER TABLE playback_probe ADD COLUMN file_scope TEXT NOT NULL DEFAULT '';`)
}

// probeFactsRecord is the on-disk shape of playback_probe.info_json.
// Rows written before facts were versioned do not carry FactsVersion and
// are treated as misses so the next open probes again.
type probeFactsRecord struct {
	FactsVersion int                   `json:"factsVersion"`
	Info         core.MediaInfo        `json:"info"`
	Selection    *viewerProbeSelection `json:"selection,omitempty"`
}

func decodePersistedProbe(raw string) (core.MediaInfo, bool) {
	var rec probeFactsRecord
	if !rec.decode(raw) {
		return core.MediaInfo{}, false
	}
	return rec.Info, true
}

func (rec *probeFactsRecord) decode(raw string) bool {
	return len(raw) <= maxPersistedProbeBytes && json.Unmarshal([]byte(raw), rec) == nil &&
		rec.FactsVersion == core.ProbeFactsVersion
}

func probeFactsDigest(facts core.MediaInfo) string {
	raw, err := json.Marshal(probeFactsRecord{FactsVersion: core.ProbeFactsVersion, Info: facts})
	if err != nil || len(raw) > maxPersistedProbeBytes {
		return ""
	}
	return nzbHash(raw)
}

// Bounds on a persisted probe. Stream/chapter counts of real containers
// are far below these; anything larger is not a probe worth trusting.
const (
	maxPersistedProbeBytes    = 64 << 10
	maxPersistedProbeStreams  = 256
	maxPersistedProbeChapters = 1024
)

// persistedProbeFacts returns the sanitized, persistable form of a probed
// MediaInfo, or ok=false when the info is not an exact probe. External
// (sidecar subtitle) streams are dropped entirely: they are per-viewer
// enrichment, and StreamInfo.ExternalURL can carry an expiring or
// credential-bearing URL that must never reach disk. Keyframes travel in
// playback_index, not here (MediaInfo.Keyframes is `json:"-"` regardless).
func persistedProbeFacts(info core.MediaInfo) (core.MediaInfo, bool) {
	if info.Estimated || info.ExternalProbe || info.StreamListIncomplete || info.Size <= 0 || info.Duration <= 0 || len(info.Streams) == 0 {
		return core.MediaInfo{}, false
	}
	if len(info.Streams) > maxPersistedProbeStreams || len(info.Chapters) > maxPersistedProbeChapters {
		return core.MediaInfo{}, false
	}
	out := info
	out.PreferredAudioLanguage = ""
	out.Keyframes = nil
	out.KeyframesSource = ""
	if info.FormatStartTime != nil {
		v := *info.FormatStartTime
		out.FormatStartTime = &v
	}
	out.Streams = make([]core.StreamInfo, 0, len(info.Streams))
	for _, s := range info.Streams {
		if s.External {
			continue
		}
		s.ExternalURL = ""
		out.Streams = append(out.Streams, s)
	}
	if len(out.Streams) == 0 || !out.HasPlayableMedia() {
		return core.MediaInfo{}, false
	}
	out.Chapters = append([]core.Chapter(nil), info.Chapters...)
	return out, true
}

func probeInfoMemoKey(userID int64, key core.RatingKey, releaseID, hash string) string {
	return resumeMemoKey(userID, key) + ":probe:" + releaseID + ":" + hash
}

func decodeStoredProbeRow(releaseID, hash string, size int64, raw string) *probeCache {
	if hash == "" || len(raw) > maxPersistedProbeBytes {
		return nil
	}
	info, ok := decodePersistedProbe(raw)
	if !ok {
		return nil // a corrupt or old-generation row is a cache miss
	}
	facts, ok := persistedProbeFacts(info)
	if !ok || facts.Size != size {
		return nil
	}
	return &probeCache{
		releaseID:    releaseID,
		info:         facts,
		needsAugment: true,
		nzbHash:      hash,
	}
}

func cloneProbeCache(src *probeCache) *probeCache {
	if src == nil {
		return nil
	}
	return &probeCache{
		warmReads:    src.warmReads,
		releaseID:    src.releaseID,
		info:         core.CloneMediaInfo(src.info),
		points:       append([]IndexPoint(nil), src.points...),
		pointsSource: src.pointsSource,
		needsAugment: src.needsAugment,
		nzbHash:      src.nzbHash,
		fileScope:    src.fileScope,
	}
}

func saveProbeWith(ctx context.Context, exec resumeExecer, userID int64, key core.RatingKey, releaseID string, nzb []byte, info core.MediaInfo, at time.Time, release ...core.Release) error {
	reqmemo.ForgetPrefix(ctx, resumeMemoKey(userID, key)+":probe:")
	facts, ok := persistedProbeFacts(info)
	if !ok || releaseID == "" || len(nzb) == 0 {
		return nil
	}
	record := probeFactsRecord{FactsVersion: core.ProbeFactsVersion, Info: facts}
	hash := nzbHash(nzb)
	selector := ""
	if len(release) > 0 {
		selection := openedViewerProbe(release[0], nzb, facts.Size)
		record.Selection = &selection
		selector = encodeFileScope(release[0].SelectedFileScope())
	}
	if tx, ok := exec.(*sql.Tx); ok && selector != "" {
		// Reconciliation has already verified the binding of any surviving row.
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT info_json FROM playback_probe WHERE user_id=? AND rating_key=? AND release_id=? AND nzb_hash=? AND file_scope=?`,
			userID, int64(key), releaseID, hash, selector).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var previous probeFactsRecord
		if previous.decode(raw) {
			if facts, ok := persistedProbeFacts(previous.Info); ok {
				mergeKnownTrailerFacts(&record.Info, facts)
				if previous.Selection != nil && *previous.Selection == *record.Selection &&
					probeFactsDigest(facts) == probeFactsDigest(record.Info) {
					return nil
				}
			}
		}
	}
	b, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if len(b) > maxPersistedProbeBytes {
		return nil
	}
	_, err = exec.ExecContext(ctx, `INSERT INTO playback_probe(user_id,rating_key,release_id,nzb_hash,size,info_json,updated_at,file_identity,file_scope) VALUES(?,?,?,?,?,?,?,?,?)
ON CONFLICT(user_id,rating_key,release_id) DO UPDATE SET nzb_hash=excluded.nzb_hash, size=excluded.size, info_json=excluded.info_json, updated_at=excluded.updated_at, file_identity=excluded.file_identity, file_scope=excluded.file_scope`,
		userID, int64(key), releaseID, hash, facts.Size, string(b), at.UnixMilli(), torrentProbeIdentity(nzb), selector)
	if err != nil {
		return err
	}
	// Keep a small per-title cache across Play Version switches. A resume
	// still owns the title's lifetime; these facts own no source or payload.
	_, err = exec.ExecContext(ctx, `DELETE FROM playback_probe WHERE user_id=? AND rating_key=? AND release_id NOT IN
 (SELECT release_id FROM playback_probe WHERE user_id=? AND rating_key=? ORDER BY updated_at DESC, release_id DESC LIMIT 4)`,
		userID, int64(key), userID, int64(key))
	return err
}

// loadProbeInfoHash loads persisted stream/container facts without querying
// playback_index keyframes. Callers that only check codec compatibility or
// render track lists avoid reading keyframe blobs.
func (s *resumeStore) loadProbeInfoHash(ctx context.Context, userID int64, key core.RatingKey, releaseID, hash string) (*probeCache, error) {
	if hash == "" {
		return nil, nil
	}
	cached, err := reqmemo.Do(ctx, probeInfoMemoKey(userID, key, releaseID, hash), func() (*probeCache, error) {
		var (
			raw, selector string
			size          int64
		)
		err := s.db.QueryRowContext(ctx, `SELECT size, info_json, file_scope FROM playback_probe WHERE user_id=? AND rating_key=? AND release_id=? AND nzb_hash=?`,
			userID, int64(key), releaseID, hash).Scan(&size, &raw, &selector)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		facts := decodeStoredProbeRow(releaseID, hash, size, raw)
		if facts != nil {
			facts.fileScope = selector
		}
		return facts, nil
	})
	if err != nil || cached == nil {
		return nil, err
	}
	return cloneProbeCache(cached), nil
}

// loadProbeHash is loadProbe for the payload with this hash.
func (s *resumeStore) loadProbeHash(ctx context.Context, userID int64, key core.RatingKey, releaseID, hash string) (*probeCache, error) {
	facts, err := s.loadProbeInfoHash(ctx, userID, key, releaseID, hash)
	if err != nil || facts == nil {
		return nil, err
	}
	var scope core.SelectedFileScope
	if facts.fileScope != "" && json.Unmarshal([]byte(facts.fileScope), &scope) != nil {
		return facts, nil
	}
	points, source, err := s.loadIndexWithSource(ctx, userID, key, releaseID, indexBinding(hash, scope))
	if err != nil {
		return nil, err
	}
	facts.points = indexPointsOf(points)
	if len(facts.points) > 0 {
		facts.pointsSource = source
	}
	return facts, nil
}

func (m *Manager) externalProbeCache(title *core.Title, rel core.Release, expectedSize int64, hash string) *probeCache {
	if m == nil || m.deps.ExternalMediaInfo == nil {
		return nil
	}
	ext, ok := m.deps.ExternalMediaInfo(title, rel, "")
	if !ok {
		return nil
	}
	if expectedSize > 0 && ext.Size <= 0 {
		ext.Size = expectedSize
	}
	clean, valid := persistedProbeFacts(ext)
	if !valid {
		return nil
	}
	return &probeCache{
		releaseID:    rel.ID,
		info:         clean,
		points:       indexPointsOf(ext.Keyframes),
		pointsSource: ext.KeyframesSource,
		needsAugment: true,
		nzbHash:      hash,
	}
}

func localPayloadProbeRef(payload []byte) string {
	const prefix = "ETHER-LOCAL/1\n"
	if !bytes.HasPrefix(payload, []byte(prefix)) {
		return ""
	}
	var p struct {
		LocalRef string `json:"localRef"`
	}
	if json.Unmarshal(payload[len(prefix):], &p) != nil {
		return ""
	}
	return strings.TrimSpace(p.LocalRef)
}

// persistedProbe is loadProbe as a cache lookup: any failure is a miss.
func (m *Manager) persistedProbe(ctx context.Context, userID int64, key core.RatingKey, releaseID string, nzb []byte) *probeCache {
	if len(nzb) == 0 {
		if m.resume == nil || releaseID == "" {
			return nil
		}
		return m.resume.liveProbeHash(userID, key, releaseID, "")
	}
	hash := nzbHash(nzb)
	if facts := m.persistedProbeHash(ctx, userID, key, releaseID, hash); facts != nil {
		return facts
	}
	if localRef := localPayloadProbeRef(nzb); localRef != "" {
		if facts := m.externalProbeCache(nil, core.Release{
			ID:       releaseID,
			GUID:     localRef,
			Protocol: "direct",
		}, 0, hash); facts != nil {
			return facts
		}
	}
	// A renewed signed link changes the descriptor hash, not the torrent's
	// immutable file. Keep payload/revision hashes byte-exact everywhere else.
	identity := torrentProbeIdentity(nzb)
	if m.resume == nil || releaseID == "" || identity == "" {
		return nil
	}
	var storedHash string
	if err := m.resume.db.QueryRowContext(ctx, `SELECT nzb_hash FROM playback_probe WHERE user_id=? AND rating_key=? AND release_id=? AND file_identity=?`, userID, int64(key), releaseID, identity).Scan(&storedHash); err != nil {
		return nil
	}
	facts, err := m.resume.loadProbeHash(ctx, userID, key, releaseID, storedHash)
	if err != nil || facts == nil {
		return nil
	}
	facts.nzbHash = hash // probeGeneration still binds reuse to this opened payload and size
	m.log.Debug("reusing torrent file probe after link renewal", "key", key, "release", releaseID)
	return facts
}

// persistedProbeInfoHash returns persisted stream/container facts without
// loading playback_index keyframes.
func (m *Manager) persistedProbeInfoHash(ctx context.Context, userID int64, key core.RatingKey, releaseID, hash string) *probeCache {
	if m.resume == nil || releaseID == "" {
		return nil
	}
	if live := m.resume.liveProbeHash(userID, key, releaseID, hash); live != nil {
		return live
	}
	facts, err := m.resume.loadProbeInfoHash(ctx, userID, key, releaseID, hash)
	if err != nil {
		m.log.Debug("persisted probe info lookup failed", "key", key, "release", releaseID, "err", err)
		return nil
	}
	return facts
}

// persistedProbeHash is persistedProbe for the payload with this hash.
func (m *Manager) persistedProbeHash(ctx context.Context, userID int64, key core.RatingKey, releaseID, hash string) *probeCache {
	if m.resume == nil || releaseID == "" {
		return nil
	}
	if live := m.resume.liveProbeHash(userID, key, releaseID, hash); live != nil {
		return live
	}
	facts, err := m.resume.loadProbeHash(ctx, userID, key, releaseID, hash)
	if err != nil {
		m.log.Debug("persisted probe lookup failed", "key", key, "release", releaseID, "err", err)
		return nil
	}
	if facts != nil {
		m.log.Debug("reusing persisted probe", "key", key, "release", releaseID, "keyframes", len(facts.points))
	}
	return facts
}

// CachedVariantInfo reads only local probe facts for a release already offered
// to this viewer. It never resolves or opens media. Opening still validates the
// payload hash and size before reusing a persisted probe.
func (m *Manager) CachedVariantInfo(ctx context.Context, userID int64, key core.RatingKey, releaseID string) (core.MediaInfo, bool) {
	if m.resume == nil || userID <= 0 || releaseID == "" {
		return core.MediaInfo{}, false
	}
	if live := m.resume.liveProbeHash(userID, key, releaseID, ""); live != nil {
		return core.CloneMediaInfo(live.info), true
	}
	var raw string
	if err := m.resume.db.QueryRowContext(ctx, "SELECT info_json FROM playback_probe WHERE user_id=? AND rating_key=? AND release_id=?", userID, int64(key), releaseID).Scan(&raw); err != nil || len(raw) > maxPersistedProbeBytes {
		return core.MediaInfo{}, false
	}
	info, ok := decodePersistedProbe(raw)
	if !ok {
		return core.MediaInfo{}, false
	}
	return persistedProbeFacts(info)
}

// viewerProbeSelection uses the same selected-file and episode scope as
// release probes. A binding supplied by the offer must also be known to match.
type viewerProbeSelection struct {
	ScopedID  string                 `json:"scope"`
	Content   string                 `json:"content,omitempty"`
	PathHash  string                 `json:"pathHash,omitempty"`
	Size      int64                  `json:"size,omitempty"`
	FileScope core.SelectedFileScope `json:"fileScope,omitzero"`
	hash      string
	identity  string
}

func selectedViewerProbe(rel core.Release) viewerProbeSelection {
	rel.InfoHash = rel.TorrentInfoHash()
	sel := viewerProbeSelection{ScopedID: rel.ScopedContentID(rel.ID), FileScope: rel.SelectedFileScope()}
	// Viewer scope can acquire an exact path after opening a file index.
	sel.FileScope.InfoHash = ""
	sel.FileScope.Path = ""
	if rel.InfoHash != "" {
		sel.Content = "bt:" + rel.InfoHash
	} else if key := vault.KeyOf(rel); key != "" {
		sel.Content = string(key)
	} else {
		sel.Content = rel.ContentID
	}
	// A metainfo file entry carries an exact selected size. Release.Size
	// can describe the entire pack or be an indexer's estimate.
	if rel.Target != nil && rel.Target.FileIndex != nil {
		i := *rel.Target.FileIndex
		if i >= 0 && i < len(rel.TorrentFiles) {
			file := rel.TorrentFiles[i]
			if file.Index == i && !file.SizeApproximate {
				sel.Size = file.Size
				sel.PathHash = probePathHash(file.Path)
			}
		}
	}
	return sel
}

func openedViewerProbe(rel core.Release, payload []byte, size int64) viewerProbeSelection {
	sel := selectedViewerProbe(rel)
	if p, err := debrid.DecodePayload(payload); err == nil && !p.IsDirect() {
		// The descriptor identifies what actually opened. It can provide the
		// torrent hash and scope even when the release record was incomplete.
		rel.InfoHash = p.InfoHash
		if p.Target != nil && (core.Release{Target: p.Target}).HasFileOrEpisodeScope() {
			rel.Target = p.Target
		}
		sel = selectedViewerProbe(rel)
		sel.PathHash = probePathHash(p.Path)
	}
	sel.Size = size
	return sel
}

func probePathHash(path string) string {
	path = strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(path), "\\", "/"), "/")
	if path == "" {
		return ""
	}
	return nzbHash([]byte(path))
}

func (want viewerProbeSelection) matches(stored viewerProbeSelection) bool {
	if !compatibleFileSize(want.Size, stored.Size) {
		return false
	}
	if want.hash != "" {
		return want.FileScope == stored.FileScope && (want.hash == stored.hash ||
			(want.identity != "" && want.identity == stored.identity))
	}
	return want.ScopedID == stored.ScopedID && want.FileScope == stored.FileScope &&
		(want.Content == "" || want.Content == stored.Content) &&
		(want.PathHash == "" || stored.PathHash == "" || want.PathHash == stored.PathHash)
}

type viewerProbe struct {
	info      core.MediaInfo
	selection viewerProbeSelection
}

func (s *resumeStore) liveVariantProbe(userID int64, key core.RatingKey, rel core.Release) (core.MediaInfo, bool) {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	live := s.live[resumeKey{userID, key}]
	if live.probe != nil && live.releaseID == rel.ID &&
		selectedViewerProbe(rel).matches(live.probeSelection) {
		return core.CloneMediaInfo(live.probe.info), true
	}
	return core.MediaInfo{}, false
}

func (m *Manager) cachedSelectedVariantInfo(ctx context.Context, userID int64, key core.RatingKey, rel core.Release) (core.MediaInfo, bool) {
	if m.resume == nil || userID <= 0 || rel.ID == "" {
		return core.MediaInfo{}, false
	}
	if info, ok := m.resume.liveVariantProbe(userID, key, rel); ok {
		return info, true
	}
	return cachedViewerProbe(m.cachedVariantProbes(ctx, userID, key), rel)
}

func cachedViewerProbe(probes map[string]viewerProbe, rel core.Release) (core.MediaInfo, bool) {
	want := selectedViewerProbe(rel)
	if probe, ok := probes[want.ScopedID]; ok && want.matches(probe.selection) {
		return core.CloneMediaInfo(probe.info), true
	}
	return core.MediaInfo{}, false
}

// cachedVariantProbes loads the bounded per-viewer playback_probe set (up to 4
// releases per title) in a single request-memoized query.
func (m *Manager) cachedVariantProbes(ctx context.Context, userID int64, key core.RatingKey) map[string]viewerProbe {
	if m.resume == nil || userID <= 0 || key == 0 {
		return nil
	}
	got, err := reqmemo.Do(ctx, resumeMemoKey(userID, key)+":probe:all", func() (map[string]viewerProbe, error) {
		rows, err := m.resume.db.QueryContext(ctx, `SELECT release_id, info_json FROM playback_probe WHERE user_id=? AND rating_key=?`, userID, int64(key))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]viewerProbe{}
		for rows.Next() {
			var relID, raw string
			if err := rows.Scan(&relID, &raw); err != nil || relID == "" || len(raw) > maxPersistedProbeBytes {
				continue
			}
			var record probeFactsRecord
			if !record.decode(raw) {
				continue
			}
			if facts, ok := persistedProbeFacts(record.Info); ok {
				// Older rows can still serve bare offers. They carry no proof
				// of a selected file, episode, or known content binding.
				selection := viewerProbeSelection{ScopedID: relID, Size: facts.Size}
				if record.Selection != nil {
					selection = *record.Selection
				}
				out[selection.ScopedID] = viewerProbe{info: facts, selection: selection}
			}
		}
		return out, rows.Err()
	})
	if err != nil {
		return nil
	}
	return got
}

func probeReleaseForTitle(rel core.Release, title *core.Title) core.Release {
	if title == nil || title.Type != core.TypeEpisode || title.Episode <= 0 {
		return rel
	}
	if rel.Protocol != core.ProtocolTorrent && rel.TorrentInfoHash() == "" {
		return rel
	}
	if rel.HasFileOrEpisodeScope() {
		return rel
	}
	t := core.ReleaseTarget{Season: title.Season, Episode: title.Episode}
	if rel.Target != nil {
		t = *rel.Target
		t.Season, t.Episode = title.Season, title.Episode
	}
	rel.Target = &t
	return rel
}

// WithCachedVariantInfo enriches only the bounded list of offered versions.
// It checks what Ether already knows first (durable content-ID probes, NZB
// vault tracks, per-viewer playback probes, and already-fetched debrid file
// metadata) without performing any indexer or network calls.
func (m *Manager) WithCachedVariantInfo(ctx context.Context, user *core.User, title *core.Title, variants []core.ReleaseVariant) []core.ReleaseVariant {
	if title == nil {
		return variants
	}
	out := append([]core.ReleaseVariant(nil), variants...)
	releases := make([]core.Release, len(out))
	for i, v := range out {
		rel := probeReleaseForTitle(v.Release, title)
		if rel.ID == "" {
			rel.ID = v.ID
		}
		if !strings.HasPrefix(rel.ID, core.VersionSelectorPrefix) {
			releases[i] = rel
		}
	}
	ctx = m.WithReleaseProbePage(ctx, releases)
	var viewerProbes map[string]viewerProbe
	viewerProbesLoaded := false
	viewerInfoForRelease := func(rel core.Release) (core.MediaInfo, bool) {
		if m.resume == nil || user == nil || user.ID <= 0 {
			return core.MediaInfo{}, false
		}
		if info, ok := m.resume.liveVariantProbe(user.ID, title.Key, rel); ok {
			return info, true
		}
		if !viewerProbesLoaded {
			viewerProbes = m.cachedVariantProbes(ctx, user.ID, title.Key)
			viewerProbesLoaded = true
		}
		return cachedViewerProbe(viewerProbes, rel)
	}
	for i := range out {
		// Menu identity may be a logical slot; probes belong to its concrete source.
		probeRel := releases[i]
		if out[i].Info.ExternalProbe {
			out[i].Info = out[i].PlaybackFacts()
			out[i].SourceEstimate = nil
		}
		if probeRel.ID != "" {
			// Prefer the viewer's selected-file probe for Auto. Other
			// offers continue to prefer shared content and vault facts.
			info, found := core.MediaInfo{}, false
			if out[i].Auto {
				info, found = viewerInfoForRelease(probeRel)
			}
			if !found {
				info, found = m.cachedReleaseProbe(ctx, probeRel)
			}
			if !found && !out[i].Auto {
				info, found = viewerInfoForRelease(probeRel)
			}
			if found {
				out[i].Info = info
			}
			if out[i].Info.Estimated || (!found && !out[i].Info.HasPlayableMedia() && core.CanReadTitleTrackFacts(ctx, title.Key) &&
				(probeRel.Protocol == core.ProtocolTorrent || probeRel.TorrentInfoHash() != "")) {
				m.enrichVariantEstimate(ctx, user, &out[i], title, probeRel)
			}
			if out[i].Release.Size <= 0 {
				out[i].Release.Size = core.VersionPayloadSize(out[i].Release.Size, out[i].PlaybackFacts())
			}
		}
		// A per-language version's streams default to its language's
		// track, probe or estimate alike; the shared probe is not
		// mutated (MarkDefaultAudioLanguage copies).
		if lang := core.VersionSlotLanguage(out[i].ID); lang != "" {
			out[i].Info = releasepolicy.MarkDefaultAudioLanguage(out[i].Info, lang)
		}
		unconfirmedPack := out[i].Availability == core.VersionFetch && releaseparse.TorrentNeedsFileCacheConfirmation(out[i].Release)
		if out[i].Availability != core.VersionUnavailable && !unconfirmedPack {
			relID := out[i].Release.ID
			var uid int64
			if user != nil {
				uid = user.ID
			}
			if relID != "" && m.hasLiveOrCachedRelease(uid, title.Key, relID) {
				out[i].Availability = core.VersionInstant
				out[i].AvailabilityNote = ""
			}
		}
	}
	return out
}

// enrichVariantEstimate uses one selected-file snapshot for debrid facts and
// for checking whether external facts belong to that same file.
func (m *Manager) enrichVariantEstimate(ctx context.Context, user *core.User, v *core.ReleaseVariant, title *core.Title, rel core.Release) {
	var filePath string
	size := v.Info.FileSize
	if m.deps.DebridFileMeta != nil {
		if path, bytes, ok := m.deps.DebridFileMeta(rel); ok {
			filePath = path
			if bytes > 0 {
				size = bytes
			}
		}
	}
	file, consistent := rel.ResolveSelectedFile(filePath, size)
	if !consistent {
		return
	}
	enrichEstimatedFromDebridMeta(v, title, filePath, size)
	var info core.MediaInfo
	var ok bool
	if m.deps.ExternalMediaInfo != nil {
		info, ok = m.deps.ExternalMediaInfo(title, rel, filePath)
	}
	if !ok && m.deps.RemuxDBMediaInfo != nil && core.CanReadTitleTrackFacts(ctx, title.Key) &&
		(rel.Protocol == "" || rel.Protocol == core.ProtocolTorrent) {
		if selected, found := remuxDBSelectedFile(title, rel, file); found {
			info, ok = m.deps.RemuxDBMediaInfo(ctx, user, title, selected)
		}
	}
	if !ok || !file.MatchesSize(info.Size) || !file.MatchesSize(info.FileSize) {
		return
	}
	if info.FileSize <= 0 {
		info.FileSize = v.Info.FileSize
	}
	if !info.Estimated {
		if info.ExternalProbe {
			estimate := v.Info
			estimate.Estimated = true
			v.SourceEstimate = &estimate
		}
		v.Info = info
		return
	}

	// External estimates may only describe part of the file or its streams.
	if info.Container != "" {
		v.Info.Container = info.Container
	}
	if info.Duration > 0 {
		v.Info.Duration = info.Duration
		v.Info.DurationEstimated = info.DurationEstimated
	}
	if info.Size > 0 {
		v.Info.Size = info.Size
	}
	if info.FileSize > 0 {
		v.Info.FileSize = info.FileSize
	}
	if info.BitrateKbps > 0 {
		v.Info.BitrateKbps = info.BitrateKbps
		v.Info.SyntheticBitrate = info.SyntheticBitrate
	}
	if len(info.Streams) > 0 {
		v.Info.Streams = info.Streams
		v.Info.SyntheticVideoCodec = info.SyntheticVideoCodec
		v.Info.StreamListIncomplete = info.StreamListIncomplete
	}
}

// remuxDBSelectedFile combines exact cached payload facts with the release's
// torrent inventory, using the same selection rules as playback.
func remuxDBSelectedFile(title *core.Title, rel core.Release, selected core.SelectedReleaseFile) (core.SelectedReleaseFile, bool) {
	if rel.Target != nil && (rel.Target.Member != "" || rel.Target.MemberIndex != nil || rel.Target.Track != nil) {
		return core.SelectedReleaseFile{}, false
	}
	if len(rel.TorrentFiles) == 0 {
		if selected.Path == "" && selected.FileIndex == nil && rel.KnownFileCount() == 1 &&
			!rel.Info.FullSeason && len(rel.Info.Episodes) <= 1 && len(rel.Info.AbsoluteEpisodes) <= 1 {
			// The sole torrent member is independently identified by
			// its index even when the release has no filename.
			selected.Path = core.NormalizeReleaseFilePath(rel.FileName)
			if selected.Path == "" {
				selected.FileIndex = new(0)
			}
		}
		// A pack needs a selected path or explicit file index. Episode
		// coordinates alone identify the title, not the file in the torrent.
		return selected, selected.Size > 0 && (selected.Path != "" || selected.FileIndex != nil)
	}
	var target core.ReleaseTarget
	if rel.Target != nil {
		target = *rel.Target
	}
	if target.FileIndex == nil {
		target.FileIndex = selected.FileIndex
	}
	if title.Type == core.TypeEpisode && target.Episode <= 0 {
		season, episode, scoped := rel.EpisodeScope()
		if !scoped {
			season, episode = title.Season, title.Episode
		}
		target.Season, target.Episode = season, episode
	}
	rel.Target = &target
	chosen, ok := debrid.CachedReleaseFile(rel)
	if !ok || !selected.MatchesPath(core.NormalizeReleaseFilePath(chosen.Path), true) || !selected.MatchesSize(chosen.Size) {
		return core.SelectedReleaseFile{}, false
	}
	return rel.ResolveSelectedFile(chosen.Path, chosen.Size)
}

// torrentProbeIdentity deliberately excludes transport URLs, expiry and account
// torrent IDs. Direct HTTP/addon links have no immutable content identity and
// continue to require the complete descriptor hash. File paths and sizes remain
// exact, and facts remain scoped to the viewer, title and selected release.
func torrentProbeIdentity(payload []byte) string {
	if !bytes.HasPrefix(payload, []byte(debridPayloadPrefix)) {
		return ""
	}
	var p struct {
		InfoHash string              `json:"infoHash"`
		Path     string              `json:"path"`
		Size     int64               `json:"size"`
		Kind     string              `json:"kind"`
		Provider string              `json:"provider"`
		Target   *core.ReleaseTarget `json:"target,omitempty"`
	}
	if json.Unmarshal(payload[len(debridPayloadPrefix):], &p) != nil || p.Kind == "http" || p.Kind == "" || len(p.InfoHash) != 40 || p.Path == "" || p.Size <= 0 {
		return ""
	}
	p.InfoHash = strings.ToLower(p.InfoHash)
	for _, r := range p.InfoHash {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return ""
		}
	}
	var scope *core.SelectedFileScope
	if p.Target != nil {
		selected := (core.Release{Target: p.Target}).SelectedFileScope()
		if selected != (core.SelectedFileScope{}) {
			scope = &selected
		}
	}
	// Preserve the existing identity for descriptors without a selector.
	p.Target = nil
	encoded, _ := json.Marshal(p)
	if scope != nil {
		encoded = append(encoded, encodeFileScope(*scope)...)
	}
	return nzbHash(encoded)
}

func boundProbeSelection(scope core.SelectedFileScope, size int64, hash, identity string) viewerProbeSelection {
	return viewerProbeSelection{FileScope: scope, Size: size, hash: hash, identity: identity}
}
