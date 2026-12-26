package availability

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

const gateMigration = `
CREATE TABLE availability_gate (
 policy TEXT NOT NULL,
 rating_key INTEGER NOT NULL,
 first_playable_at INTEGER NOT NULL,
 source_id TEXT NOT NULL DEFAULT '',
 updated_at INTEGER NOT NULL,
 PRIMARY KEY(policy, rating_key)
);
CREATE TABLE availability_gate_policy (
 policy TEXT PRIMARY KEY,
 seeded_at INTEGER NOT NULL
);
ALTER TABLE availability_title_checks ADD COLUMN kind TEXT NOT NULL DEFAULT 'movie';
ALTER TABLE availability_title_checks ADD COLUMN anchor_ts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE availability_title_checks ADD COLUMN window_end_ts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE availability_title_checks ADD COLUMN priority REAL NOT NULL DEFAULT 0;
CREATE INDEX availability_title_checks_due ON availability_title_checks(next_check, priority DESC, rating_key, kind, anchor_ts, window_end_ts) WHERE next_check > 0;
`

func init() {
	store.RegisterAfter("availability_check_policy", "availability_gate")
	store.Register("availability_check_policy", 1, `ALTER TABLE availability_title_checks ADD COLUMN gate_policy TEXT NOT NULL DEFAULT '';`)

	store.RegisterAfter("availability_gate", "availability", "availability_hidden_intervals", "availability_coverage", "availability_checks_retention")
	store.Register("availability_gate", 1, gateMigration)
	store.Register("availability_episode_gate", 1, `CREATE TABLE availability_episode_gate (id INTEGER PRIMARY KEY, cutoff_ts BIGINT NOT NULL);`)
	store.Register("availability_gate", 3, `
CREATE INDEX availability_gate_title ON availability_gate(rating_key);
UPDATE availability_title_checks
SET next_check=0
WHERE checked_at>0;
`)
	store.Register("availability_gate", 4, `
ALTER TABLE availability_gate ADD COLUMN closed INTEGER NOT NULL DEFAULT 0;
CREATE INDEX availability_gate_open_title ON availability_gate(rating_key) WHERE closed=0;
`)
}

const playbackEvidenceReason = "Health check reused from playback resolution"

// Search admissions are visible but still eligible for optional health checks.
const searchEvidenceSource = ":search"

const gateReopenConflict = ` ON CONFLICT(policy,rating_key) DO UPDATE SET
 closed=0,first_playable_at=CASE WHEN availability_gate.closed=1 THEN excluded.first_playable_at ELSE availability_gate.first_playable_at END,
 source_id=excluded.source_id,updated_at=excluded.updated_at
 WHERE availability_gate.closed=1`

const gateOpeningConflict = gateReopenConflict + ` OR (availability_gate.source_id='` + searchEvidenceSource + `' AND excluded.source_id<>'` + searchEvidenceSource + `')`

// computeGatePolicy hashes the profile, resolver, provider usability, and feed
// source identities that govern whether an accepted release opens the gate.
// Window lengths, poll budgets, and upcoming-movie flags are applied in SQL at
// read time so changing them never invalidates existing gate rows.
func computeGatePolicy(policy string, usenet, torrent bool, feeds []core.ReleaseFeed, indexerIDs []string) string {
	return store.AvailabilityPolicyPrefix + hashGatePolicy(store.AvailabilityPolicyPrefix, policy, usenet, torrent, feeds, indexerIDs, false)
}

func legacyGatePolicy(policy string, usenet, torrent bool, feeds []core.ReleaseFeed, indexerIDs []string) string {
	return hashGatePolicy("gate-v3:", policy, usenet, torrent, feeds, indexerIDs, true)
}

func hashGatePolicy(version, policy string, usenet, torrent bool, feeds []core.ReleaseFeed, indexerIDs []string, legacy bool) string {
	generation := func(f core.ReleaseFeed) string {
		if legacy {
			return cmp.Or(f.LegacyGeneration, f.Generation)
		}
		return f.Generation
	}
	if len(indexerIDs) != 0 {
		feeds = slices.DeleteFunc(slices.Clone(feeds), func(f core.ReleaseFeed) bool {
			return !selected(indexerIDs, f.ID)
		})
	}
	h := sha256.New()
	h.Write([]byte(version))
	h.Write([]byte(policy))
	if usenet {
		h.Write([]byte(":u1"))
	} else {
		h.Write([]byte(":u0"))
	}
	if torrent {
		h.Write([]byte(":t1"))
	} else {
		h.Write([]byte(":t0"))
	}
	if len(feeds) == 1 {
		f := feeds[0]
		h.Write([]byte{'|'})
		h.Write([]byte(f.ID))
		h.Write([]byte{'='})
		h.Write([]byte(generation(f)))
		if legacy {
			h.Write([]byte{'/'})
			h.Write([]byte(f.Protocol))
		}
	} else if len(feeds) > 1 {
		order := make([]int, len(feeds))
		for i := range order {
			order[i] = i
		}
		sort.Slice(order, func(i, j int) bool {
			if feeds[order[i]].ID != feeds[order[j]].ID {
				return feeds[order[i]].ID < feeds[order[j]].ID
			}
			a, b := feeds[order[i]], feeds[order[j]]
			return generation(a) < generation(b)
		})
		for _, idx := range order {
			f := feeds[idx]
			h.Write([]byte{'|'})
			h.Write([]byte(f.ID))
			h.Write([]byte{'='})
			h.Write([]byte(generation(f)))
			if legacy {
				h.Write([]byte{'/'})
				h.Write([]byte(f.Protocol))
			}
		}
	}
	var sum [sha256.Size]byte
	return hex.EncodeToString(h.Sum(sum[:0]))
}

func (s *Service) feedUpgradeState() FeedUpgradeState {
	if s.d.FeedUpgradeState == nil {
		return FeedUpgradeComplete
	}
	return s.d.FeedUpgradeState()
}

func (s *Service) feedSources() []core.ReleaseFeed {
	return s.feedsForUpgradeState(s.feedUpgradeState())
}

func (s *Service) feedsForUpgradeState(mode FeedUpgradeState) []core.ReleaseFeed {
	if s.d.Feeds == nil {
		return nil
	}
	if mode != FeedUpgradeComplete {
		if source, ok := s.d.Feeds.(interface{ FeedSourcesForUpgrade() []core.ReleaseFeed }); ok {
			feeds := source.FeedSourcesForUpgrade()
			if mode.WaitingForPeers() {
				for i := range feeds {
					feeds[i].Generation = feeds[i].LegacyGeneration
					if mode == FeedUpgradeWaitingForFirstResultPeers {
						feeds[i].Generation = feeds[i].FirstResultGeneration
					}
				}
			} else {
				for i := range feeds {
					feeds[i].FirstResultGeneration = ""
				}
			}
			return feeds
		}
	}
	return s.d.Feeds.FeedSources()
}

func gatePolicyForUpgrade(settings string, usenet, torrent bool, feeds []core.ReleaseFeed, ids []string, mode FeedUpgradeState) string {
	if mode != FeedUpgradeComplete {
		return legacyGatePolicy(settings, usenet, torrent, feeds, ids)
	}
	return computeGatePolicy(settings, usenet, torrent, feeds, ids)
}

func (s *Service) currentGatePolicy() string {
	mode := s.feedUpgradeState()
	policy, cfg, usenet, torrent := s.discoverySnapFull(mode)
	return gatePolicyForUpgrade(policy, usenet, torrent, s.feedsForUpgradeState(mode), cfg.IndexerIDs, mode)
}

type gateOpening struct {
	key    core.RatingKey
	source string
}

// openGate permanently opens the release gate for (policy, key). Once opened,
// a gate row is never deleted or closed by Invalidate or time passing.
func (s *Service) openGate(ctx context.Context, policy string, key core.RatingKey, sourceID string, at int64) error {
	if !s.hasGateTable || policy == "" || key == 0 {
		return nil
	}
	if sourceID != searchEvidenceSource {
		if err := s.recordPlayableEpisode(ctx, key, time.Unix(at, 0)); err != nil {
			return err
		}
	}
	tx, finish, err := s.beginPolicyWrite(ctx, policy)
	if err != nil {
		return err
	}
	defer finish()
	res, err := tx.ExecContext(ctx, `INSERT INTO availability_gate(policy,rating_key,first_playable_at,source_id,updated_at) VALUES(?,?,?,?,?)`+gateReopenConflict,
		policy, int64(key), at, sourceID, at)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 && sourceID != searchEvidenceSource {
		// A health check can upgrade a search admission without changing
		// visibility. Keep the upgraded source for future check scheduling.
		if _, err := tx.ExecContext(ctx, `UPDATE availability_gate SET source_id=?,updated_at=?
			WHERE policy=? AND rating_key=? AND closed=0 AND source_id=?`, sourceID, at, policy, int64(key), searchEvidenceSource); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if rows > 0 {
		s.gateChanged()
	}
	return nil
}

// saveVerifiedRelease marks a remembered release observation verified and
// opens availability_gate through the single shared rule for movies and episodes.
func (s *Service) saveVerifiedRelease(ctx context.Context, f core.ReleaseFeed, t core.Title, r core.Release, revision int64, policy, reason string, consoleVerified int, gatePolicy, scope string) (bool, error) {
	now := s.now()
	if t.Adult || (!t.IsReleased(now) && t.Type != core.TypeEpisode) {
		return false, nil
	}
	q := queued{id: r.ID, key: t.Key, source: f.ID, generation: f.Generation, revision: revision}
	applied, err := s.completeObservation(ctx, q, "verified", reason, r.ID, policy, now.Unix(), now.Add(6*time.Hour).Unix(), 0, savedSourceCheck{now.Unix(), "verified", scope})
	if err != nil || !applied {
		return applied, err
	}
	if err := s.openGate(ctx, gatePolicy, t.Key, f.ID, now.Unix()); err != nil {
		return true, err
	}
	return true, s.publishConsoleEvidence(ctx, t.Key, r, f.ID, policy, consoleVerified)
}

func (s *Service) gateChanged() {
	s.gateRev.Add(1)
	s.clearVisibility()
	if c, ok := s.d.Catalog.(interface{ ConsoleGateChanged() }); ok {
		c.ConsoleGateChanged()
	}
}

func (s *Service) recordPlayableEpisode(ctx context.Context, key core.RatingKey, at time.Time) error {
	if key.Kind() == core.KindEpisode {
		if c, ok := s.d.Catalog.(interface {
			RecordPlayableEpisode(context.Context, core.RatingKey, time.Time) error
		}); ok {
			return c.RecordPlayableEpisode(ctx, key, at)
		}
	}
	return nil
}

func (s *Service) recordPlayableEpisodes(ctx context.Context, keys []core.RatingKey, at time.Time) error {
	var eps []core.RatingKey
	for _, k := range keys {
		if k.Kind() == core.KindEpisode {
			eps = append(eps, k)
		}
	}
	if len(eps) == 0 {
		return nil
	}
	if batch, ok := s.d.Catalog.(interface {
		RecordPlayableEpisodes(context.Context, []core.RatingKey, time.Time) error
	}); ok {
		return batch.RecordPlayableEpisodes(ctx, eps, at)
	}
	for _, k := range eps {
		if err := s.recordPlayableEpisode(ctx, k, at); err != nil {
			return err
		}
	}
	return nil
}

func insertGateBatch(ctx context.Context, tx *sql.Tx, policy string, openings []gateOpening, nowTS int64) (int64, error) {
	if len(openings) == 0 || policy == "" {
		return 0, nil
	}
	seen := make(map[core.RatingKey]bool, len(openings))
	dedup := make([]gateOpening, 0, len(openings))
	for _, op := range openings {
		if op.key > 0 && !seen[op.key] {
			seen[op.key] = true
			dedup = append(dedup, op)
		}
	}
	var added int64
	const batch = 500
	for chunk := range store.Chunks(dedup, batch) {
		var sb strings.Builder
		sb.Grow(128 + len(chunk)*12)
		sb.WriteString(`INSERT INTO availability_gate(policy,rating_key,first_playable_at,source_id,updated_at) VALUES `)
		args := make([]any, 0, len(chunk)*5)
		for i, op := range chunk {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString("(?,?,?,?,?)")
			args = append(args, policy, int64(op.key), nowTS, op.source, nowTS)
		}
		sb.WriteString(gateOpeningConflict)
		res, err := tx.ExecContext(ctx, sb.String(), args...)
		if err != nil {
			return added, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added += n
		}
	}
	return added, nil
}

func (s *Service) isGateOpen(ctx context.Context, policy string, key core.RatingKey) bool {
	return s.isGateOpenFor(ctx, policy, key, false)
}

func (s *Service) isGateOpenFor(ctx context.Context, policy string, key core.RatingKey, requireCheck bool) bool {
	if !s.hasGateTable || policy == "" || key == 0 {
		return false
	}
	var ok bool
	checked := ""
	if requireCheck {
		checked = " AND source_id<>'" + searchEvidenceSource + "'"
	}
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM availability_gate WHERE policy=? AND rating_key=? AND closed=0`+checked+`)`, policy, int64(key)).Scan(&ok)
	return err == nil && ok
}

// visibleGateKeys includes historical admissions carried under this policy.
func (s *Service) visibleGateKeys(ctx context.Context, policy string, keys []core.RatingKey) map[core.RatingKey]bool {
	if policy == "" {
		return nil
	}
	return s.gateKeys(ctx, store.AvailabilityGateNotClosedSQL("g.rating_key")+" AND g.closed=0 AND ", []any{policy}, keys)
}

func (s *Service) discoveryKeys(keys []core.RatingKey) (string, string) {
	encoded, _ := json.Marshal(keys)
	source := "SELECT value FROM json_each(?)"
	if store.DialectOf(s.db) == store.Postgres {
		source = "SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))"
	}
	return source, string(encoded)
}

func (s *Service) gateKeys(ctx context.Context, filter string, filterArgs []any, keys []core.RatingKey) map[core.RatingKey]bool {
	out := map[core.RatingKey]bool{}
	if !s.hasGateTable || len(keys) == 0 {
		return out
	}
	source, encoded := s.discoveryKeys(keys)
	args := append(slices.Clone(filterArgs), encoded)
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), `SELECT DISTINCT rating_key FROM availability_gate AS g WHERE `+filter+`rating_key IN (`+source+`)`, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k int64
		if rows.Scan(&k) == nil {
			out[core.RatingKey(k)] = true
		}
	}
	return out
}

// reopenRetainedGates applies current rules to retained verified evidence for
// titles being used or checked. Previously verified rows keep the gate's
// retention window. A prior policy rejection can be reversed with a fresh check
// result before the normal verifier runs. Listing pages read published gates in SQL.
func (s *Service) reopenRetainedGates(ctx context.Context, titles map[core.RatingKey]*core.Title, feeds map[string]core.ReleaseFeed, input discoverySnapshot, acceptable map[core.RatingKey]bool) error {
	if len(titles) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	keys := make([]core.RatingKey, 0, len(titles))
	for k := range titles {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var pairs []feedPair
	var sources []string
	source, encoded := s.discoveryKeys(keys)
	rows, err := s.db.QueryContext(ctx, `SELECT rating_key,source_id,generation,payload,check_scope
 FROM availability_releases WHERE last_seen>=?
 AND (state='verified' OR (check_result='verified' AND check_at>?))
 AND rating_key IN (`+source+`)`, input.retentionCutoff().Unix(), input.now.Add(-positiveCheckAge).Unix(), encoded)
	if err != nil {
		return err
	}
	for rows.Next() {
		var k core.RatingKey
		var source, generation, payload, scope string
		if err := rows.Scan(&k, &source, &generation, &payload, &scope); err != nil {
			rows.Close()
			return err
		}
		t := titles[k]
		if t == nil || t.Adult || (!t.IsReleased(input.now) && t.Type != core.TypeEpisode) {
			continue
		}
		feed := feeds[source]
		if source != "probe" && (feed.ID == "" || feed.Generation != generation || !selected(input.availability.IndexerIDs, source)) {
			continue
		}
		r, err := s.decode(payload)
		if err != nil {
			continue
		}
		if r.Protocol == "" {
			r.Protocol = feed.Protocol
		}
		if (scope != "" && scope != input.checkScopes.forProtocol(r.Protocol)) || !input.usable(r.Protocol) || unverifiableHTTPStream(r, r.Protocol) {
			continue
		}
		pairs = append(pairs, feedPair{t: t, r: r})
		sources = append(sources, source)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if len(pairs) == 0 {
		return nil
	}

	var openings []gateOpening
	var openKeys []core.RatingKey
	seen := make(map[core.RatingKey]bool)
	for i, ok := range s.judge(ctx, pairs, true) {
		k := pairs[i].t.Key
		if ok && !seen[k] {
			seen[k] = true
			openings = append(openings, gateOpening{key: k, source: sources[i]})
			openKeys = append(openKeys, k)
		}
	}
	if len(openings) == 0 {
		return ctx.Err()
	}
	if frontend.QuietIdentity(ctx) {
		for _, k := range openKeys {
			acceptable[k] = true
		}
		s.queueDiscoveryPublication(titles, openKeys)
		return nil
	}
	if err := s.recordPlayableEpisodes(ctx, openKeys, input.now); err != nil {
		return err
	}
	tx, finish, err := s.beginPolicyWrite(ctx, input.gatePolicy)
	if err != nil {
		return err
	}
	defer finish()
	added, err := insertGateBatch(ctx, tx, input.gatePolicy, openings, input.now.Unix())
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, k := range openKeys {
		acceptable[k] = true
	}
	if added > 0 {
		s.gateChanged()
	}
	return nil
}

type storedObsState struct {
	gen      string
	state    string
	digest   string
	seen     int64
	revision int64
}

func (s *Service) storedObservationStates(ctx context.Context, titles map[core.RatingKey]*core.Title) map[string]storedObsState {
	keys := make([]core.RatingKey, 0, len(titles))
	for k := range titles {
		keys = append(keys, k)
	}
	out := map[string]storedObsState{}
	if len(keys) == 0 {
		return out
	}
	source, encoded := s.discoveryKeys(keys)
	rows, err := s.db.QueryContext(ctx, `SELECT id,rating_key,source_id,generation,state,policy_digest,last_seen,revision FROM availability_releases WHERE rating_key IN (`+source+`)`, encoded)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, src, gen, state, digest string
		var key, seen, revision int64
		if rows.Scan(&id, &key, &src, &gen, &state, &digest, &seen, &revision) == nil {
			out[observationKey(id, core.RatingKey(key), src)] = storedObsState{gen: gen, state: state, digest: digest, seen: seen, revision: revision}
		}
	}

	return out
}

// retainedFeedMatches reads the existing 2,000 newest matches across the
// requested names. Each Postgres index range can stop at the same limit: a
// row ranked below it for one name cannot reach it in the merged result.
func (s *Service) retainedFeedMatches(ctx context.Context, names []string, cutoff int64) (*sql.Rows, error) {
	if store.DialectOf(s.db) == store.Postgres {
		encoded, err := json.Marshal(names)
		if err != nil {
			return nil, err
		}
		return s.db.QueryContext(ctx, `
SELECT page.source_id, f.generation, f.payload, page.seen_at
FROM (
	SELECT hit.id, hit.source_id, hit.seen_at
	FROM jsonb_array_elements_text(CAST(? AS jsonb)) AS wanted(title)
	CROSS JOIN LATERAL (
		SELECT id, source_id, seen_at
		FROM availability_feed_items
		WHERE match_title = wanted.title AND seen_at >= ?
		ORDER BY seen_at DESC, source_id, id
		LIMIT 2000
	) hit
	ORDER BY hit.seen_at DESC, hit.source_id, hit.id
	LIMIT 2000
) page
CROSS JOIN LATERAL (
	SELECT generation, payload FROM availability_feed_items
	WHERE id = page.id AND source_id = page.source_id
	LIMIT 1
) f
ORDER BY page.seen_at DESC, page.source_id, page.id`, string(encoded), cutoff)
	}
	args := make([]any, 0, len(names)+1)
	for _, name := range names {
		args = append(args, name)
	}
	args = append(args, cutoff)
	return s.db.QueryContext(ctx, `
SELECT source_id,generation,payload,seen_at FROM availability_feed_items
WHERE match_title IN (`+store.Placeholders(len(names))+`) AND seen_at>=?
ORDER BY seen_at DESC, source_id, id LIMIT 2000`, args...)
}

// matchRetainedAndOpenGate matches retained availability_feed_items against
// ungated titles and queues newly matched observations in availability_releases
// for background verification without opening the gate on unverified listings.
// Repeat reads with unchanged feed generations perform zero database writes.
func (s *Service) matchRetainedAndOpenGate(ctx context.Context, titles map[core.RatingKey]*core.Title, feeds map[string]core.ReleaseFeed, input discoverySnapshot, acceptable map[core.RatingKey]bool) {
	if len(titles) == 0 {
		return
	}
	byName := map[string][]*core.Title{}
	for _, t := range titles {
		names := []string{t.Title, t.OriginalTitle}
		if t.Type == core.TypeEpisode {
			names = []string{t.ShowTitle, t.ShowOriginalTitle}
		}
		for _, name := range names {
			n := releaseparse.NormalizeTitle(name)
			if n != "" {
				byName[n] = append(byName[n], t)
			}
		}
	}
	if len(byName) == 0 {
		return
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	type pending struct {
		source, gen, raw string
		seen             int64
	}
	var work []pending
	for start := 0; start < len(names); start += 500 {
		ns := names[start:min(start+500, len(names))]
		rows, err := s.retainedFeedMatches(ctx, ns, input.retentionCutoff().Unix())
		if err != nil {
			continue
		}
		for rows.Next() {
			var p pending
			if rows.Scan(&p.source, &p.gen, &p.raw, &p.seen) == nil {
				work = append(work, p)
			}
		}
		rows.Close()
	}
	if len(work) == 0 {
		return
	}

	type observed struct {
		r    core.Release
		t    *core.Title
		feed core.ReleaseFeed
		p    pending
	}
	var candidates []observed
	var pairs []feedPair
	for _, p := range work {
		f, ok := feeds[p.source]
		if !ok || f.Generation != p.gen || !selected(input.availability.IndexerIDs, p.source) {
			continue
		}
		r, err := s.decode(p.raw)
		if err != nil {
			continue
		}
		if !input.usable(cmp.Or(r.Protocol, f.Protocol)) {
			continue
		}
		r.Info = releaseparse.Parse(r.Name)
		for _, t := range byName[releaseparse.NormalizeTitle(r.Info.Title)] {
			if t.Type == core.TypeEpisode {
				if match, daily := datedEpisodeCandidate(r, *t); daily {
					if !match {
						continue
					}
				} else if !releaseparse.EpisodeMatches(r.Info, t.Season, t.Episode) &&
					(!r.Info.FullSeason || !slices.Contains(r.Info.Seasons, t.Season)) {
					continue
				}
			}
			if t.Type == core.TypeMovie && (len(r.Info.Seasons) > 0 || len(r.Info.Episodes) > 0) {
				continue
			}
			candidates = append(candidates, observed{r: r, t: t, feed: f, p: p})
			pairs = append(pairs, feedPair{t: t, r: r})
		}
	}
	if len(pairs) == 0 {
		return
	}
	var found []observed
	for i, ok := range s.judge(ctx, pairs, false) {
		if ok {
			found = append(found, candidates[i])
		}
	}
	if len(found) == 0 {
		return
	}

	stored := s.storedObservationStates(ctx, titles)

	homeKeys := map[core.RatingKey]bool{}
	var toInsert []observed
	var toOpen []gateOpening
	openedSet := map[core.RatingKey]bool{}
	for _, o := range found {
		if o.t.Type == core.TypeMovie && !o.t.Adult && o.t.IsReleased(input.now) && releasepolicy.IsHomeVideoSource(o.r.Info.Source) &&
			!releasepolicy.MoviePublicationFor(o.t, input.now).DatesUnknown {
			homeKeys[o.t.Key] = true
		}
		okKey := observationKey(o.r.ID, o.t.Key, o.feed.ID)
		st, hasStored := stored[okKey]
		sameGen := hasStored && st.gen == o.feed.Generation
		digest := observationDigest(o.r)
		if !sameGen || (st.digest != digest && st.digest != digest[65:]) {
			if !sameGen || o.p.seen >= st.seen {
				toInsert = append(toInsert, o)
			}
			continue
		}
		if st.state != "verified" || unverifiableHTTPStream(o.r, cmp.Or(o.r.Protocol, o.feed.Protocol)) || o.t.Adult || (!o.t.IsReleased(input.now) && o.t.Type != core.TypeEpisode) {
			continue
		}
		acceptable[o.t.Key] = true
		if s.hasGateTable && input.gatePolicy != "" && !openedSet[o.t.Key] {
			openedSet[o.t.Key] = true
			toOpen = append(toOpen, gateOpening{key: o.t.Key, source: o.feed.ID})
		}
	}

	if frontend.QuietIdentity(ctx) {
		// Verification and catalogue evidence publication belong to the
		// monitor. This pass has already projected the verified matches.
		var keys []core.RatingKey
		for _, observation := range toInsert {
			keys = append(keys, observation.t.Key)
		}
		for _, opening := range toOpen {
			keys = append(keys, opening.key)
		}
		if len(homeKeys) > 0 {
			movies := make([]core.RatingKey, 0, len(homeKeys))
			for key := range homeKeys {
				movies = append(movies, key)
			}
			published := make(map[core.RatingKey]bool, len(movies))
			s.acceptObservedHomeReleases(ctx, movies, published)
			for _, key := range movies {
				if !published[key] {
					keys = append(keys, key)
				}
			}
		}
		s.queueDiscoveryPublication(titles, keys)
		return
	}

	if len(toOpen) > 0 {
		openKeys := make([]core.RatingKey, len(toOpen))
		for i, op := range toOpen {
			openKeys[i] = op.key
		}
		if err := s.recordPlayableEpisodes(ctx, openKeys, input.now); err != nil {
			return
		}
	}
	if len(toInsert) == 0 && len(toOpen) == 0 && len(homeKeys) == 0 {
		return
	}
	tx, finish, err := s.beginPolicyWrite(ctx, input.gatePolicy)
	if err != nil {
		return
	}
	defer finish()
	if len(toInsert) > 0 {
		dedup := make([]observed, 0, len(toInsert))
		pos := make(map[string]int, len(toInsert))
		guarded := make(map[string]bool)
		for _, o := range toInsert {
			if legacyFeedWrite(o.feed) && !guarded[o.feed.ID] {
				if err := s.guardLegacyFeedWrite(ctx, tx, o.feed); err != nil {
					return
				}
				guarded[o.feed.ID] = true
			}
			okKey := observationKey(o.r.ID, o.t.Key, o.feed.ID)
			if idx, exists := pos[okKey]; exists {
				dedup[idx] = o
				continue
			}
			pos[okKey] = len(dedup)
			dedup = append(dedup, o)
		}
		const relBatch = 250
		for chunk := range store.Chunks(dedup, relBatch) {
			args := make([]any, 0, len(chunk)*14)
			for _, o := range chunk {
				args = append(args, o.r.ID, o.t.Key, o.feed.ID, o.feed.Generation, o.p.raw, o.t.Title, o.r.Name, cmp.Or(o.r.Protocol, o.feed.Protocol), o.p.seen, o.p.seen, o.t.Popularity, input.policy, observationDigest(o.r), releaseCheckIdentity(o.r, o.feed.Protocol))
			}
			query := observationUpsert(len(chunk), ` WHERE availability_releases.generation<>excluded.generation OR availability_releases.last_seen<=excluded.last_seen`)
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return
			}
		}
	}
	var homeAdded int64
	var homeBatch []core.RatingKey
	for key := range homeKeys {
		homeBatch = append(homeBatch, key)
	}
	slices.Sort(homeBatch)
	for batch := range store.Chunks(homeBatch, 500) {
		added, err := insertHomeReleaseSources(ctx, tx, batch)
		if err != nil {
			return
		}
		homeAdded += added
	}
	nowTS := input.now.Unix()
	gateAdded, err := insertGateBatch(ctx, tx, input.gatePolicy, toOpen, nowTS)
	if err != nil {
		return
	}
	if err := tx.Commit(); err != nil {
		return
	}
	if len(toInsert) > 0 {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	if homeAdded > 0 {
		s.gateChanged()
	} else if gateAdded > 0 {
		s.gateRev.Add(1)
		if c, ok := s.d.Catalog.(interface{ ConsoleGateChanged() }); ok {
			c.ConsoleGateChanged()
		}
	}
}

func observationKey(id string, key core.RatingKey, source string) string {
	return id + "\x00" + strconv.FormatInt(int64(key), 10) + "\x00" + source
}
