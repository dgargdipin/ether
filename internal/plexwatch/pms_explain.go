package plexwatch

import (
	"context"
	"fmt"
	"sort"

	"github.com/braedonsaunders/ether/internal/core"
)

// StepAside explain causes, as the console shows them. Each names one concrete
// reason a title is or is not hidden, so the owner never has to guess.
const (
	StepAsideCauseServerOffline   = "server_offline"
	StepAsideCauseHeld            = "held"             // a step-aside server holds it; Ether hides it
	StepAsideCauseMissingEpisodes = "missing_episodes" // the server is missing aired episodes; the show stays visible
	StepAsideCauseNoEpisodeList   = "no_episode_list"  // Ether has not loaded this show's episode list yet
	StepAsideCauseNotHeld         = "not_held"         // no step-aside server holds this title
	StepAsideCauseScanCapped      = "scan_capped"      // matching stopped at the limit; held set is incomplete
	StepAsideCauseScanFailed      = "scan_failed"      // the last scan failed; held set may be stale
	StepAsideCauseNotScanned      = "not_scanned"      // step-aside has not scanned this server yet
	StepAsideCauseStepAsideOff    = "step_aside_off"   // no server has step-aside on
	StepAsideCauseNotFound        = "not_found"        // this key is not a movie or show Ether knows
)

// StepAsideExplanation answers "why is this title still showing (or hidden)?" for
// one movie or show. It is bounded work: the requested title's rows only, never
// a catalogue scan and never a network call.
type StepAsideExplanation struct {
	Year         int      `json:"year"`
	IdentityRule string   `json:"identityRule"`
	Key          int64    `json:"key"`
	Kind         string   `json:"kind"`
	Title        string   `json:"title"`
	Hidden       bool     `json:"hidden"`
	Cause        string   `json:"cause"`
	Servers      []string `json:"servers"`
	// Show fields, populated for shows.
	AiredRegular int      `json:"airedRegular"`
	HeldEpisodes int      `json:"heldEpisodes"`
	Missing      []string `json:"missing"`
	MissingMore  int      `json:"missingMore"`
	// Scan state of the servers consulted (worst of them).
	ScanState        string `json:"scanState"`
	UnreachableSince int64  `json:"unreachableSince,omitempty"`
}

const stepAsideExplainMissingCap = 50

// ExplainStepAside explains one key without scanning the catalogue or the
// server: only the key's own held rows, its aired-episode list (one indexed
// query), and the per-server scan state are read.
func (s *Servers) ExplainStepAside(ctx context.Context, key core.RatingKey) (StepAsideExplanation, error) {
	out := StepAsideExplanation{Key: int64(key), Missing: []string{}, Servers: []string{}}
	if s == nil || s.db == nil {
		return out, nil
	}

	servers, err := s.stepAsideServers(ctx)
	if err != nil {
		return out, err
	}
	if len(servers) == 0 {
		out.Cause = StepAsideCauseStepAsideOff
		out.Kind, out.Title = s.describeKey(ctx, key)
		return out, nil
	}
	out.ScanState = worstScanState(servers)
	out.IdentityRule = "external_id_and_year_within_one"
	if stored, ok := s.catalog.(storedTitleCatalog); ok {
		if title, err := stored.StoredTitle(ctx, key); err == nil && title != nil {
			out.Year = title.Year
		}
	}

	switch key.Kind() {
	case core.KindMovie:
		return s.explainMovie(ctx, out, key, servers)
	case core.KindShow:
		return s.explainShow(ctx, out, key, servers)
	default:
		out.Cause = StepAsideCauseNotFound
		return out, nil
	}
}

type explainServer struct {
	id           int64
	name         string
	state        string
	offlineSince int64
}

func (s *Servers) stepAsideServers(ctx context.Context) ([]explainServer, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,held_synced_at,held_capped,held_failures,problem,unreachable_since
		FROM plexwatch_pms WHERE step_aside<>0 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []explainServer
	cutoff := core.StepAsideOfflineCutoff(s.now())
	for rows.Next() {
		var e explainServer
		var syncedAt int64
		var failures, capped int
		var problem string
		if err := rows.Scan(&e.id, &e.name, &syncedAt, &capped, &failures, &problem, &e.offlineSince); err != nil {
			return nil, err
		}
		if e.offlineSince > cutoff {
			e.offlineSince = 0
		}
		e.state = stepAsideStateFrom(syncedAt, capped != 0, failures, problem)
		out = append(out, e)
	}
	return out, rows.Err()
}

func worstScanState(servers []explainServer) string {
	rank := map[string]int{
		StepAsideStateComplete: 0,
		StepAsideStateNever:    1,
		StepAsideStateMatching: 2,
		StepAsideStateFailed:   3,
	}
	worst := StepAsideStateComplete
	for _, srv := range servers {
		if rank[srv.state] > rank[worst] {
			worst = srv.state
		}
	}
	return worst
}

func (s *Servers) explainMovie(ctx context.Context, out StepAsideExplanation, key core.RatingKey, servers []explainServer) (StepAsideExplanation, error) {
	out.Kind = "movie"
	out.Title = s.titleOf(ctx, key)
	holders, err := s.movieHolders(ctx, key)
	if err != nil {
		return out, err
	}
	var offline explainServer
	for _, e := range servers {
		if _, ok := holders[e.id]; !ok {
			continue
		}
		if e.offlineSince == 0 {
			out.Servers = append(out.Servers, e.name)
		} else if offline.id == 0 {
			offline = e
		}
	}
	switch {
	case len(out.Servers) > 0:
		out.Hidden = true
		out.Cause = StepAsideCauseHeld
	case offline.id != 0:
		out.setOffline(offline)
	case out.ScanState == StepAsideStateFailed:
		out.Cause = StepAsideCauseScanFailed
	case out.ScanState == StepAsideStateMatching:
		out.Cause = StepAsideCauseScanCapped
	case out.ScanState == StepAsideStateNever:
		out.Cause = StepAsideCauseNotScanned
	default:
		out.Cause = StepAsideCauseNotHeld
	}
	return out, nil
}

func (s *Servers) explainShow(ctx context.Context, out StepAsideExplanation, key core.RatingKey, servers []explainServer) (StepAsideExplanation, error) {
	out.Kind = "show"
	out.Title = s.titleOf(ctx, key)

	snapshot := s.Held()
	copies := make(map[int64]core.StepAsideShowCopy)
	if snapshot != nil {
		for _, server := range servers {
			if copy, ok := snapshot.ShowCopies[key][server.id]; ok && server.offlineSince == 0 {
				copies[server.id] = copy
			}
		}
	}
	var schedule core.StepAsideSchedule
	var serverID int64
	var best core.StepAsideCounts
	if len(copies) > 0 || hasOfflineStepAsideServer(servers) {
		var err error
		schedule, err = s.stepAsideAiredForExplanation(ctx, key)
		if err != nil {
			return out, err
		}
		serverID, best = schedule.BestCopy(copies, 0)
		if !best.Complete() && len(schedule.Aired) > 0 {
			for _, server := range servers {
				if server.offlineSince == 0 {
					continue
				}
				copy, err := s.retainedShowCopy(ctx, server.id, key)
				if err != nil {
					return out, err
				}
				if counts := schedule.Counts(copy); counts.Complete() {
					out.setOffline(server)
					out.AiredRegular, out.HeldEpisodes = counts.Aired, counts.Held
					return out, nil
				}
			}
		}
	}
	if len(copies) == 0 {
		switch out.ScanState {
		case StepAsideStateFailed:
			out.Cause = StepAsideCauseScanFailed
		case StepAsideStateMatching:
			out.Cause = StepAsideCauseScanCapped
		case StepAsideStateNever:
			out.Cause = StepAsideCauseNotScanned
		default:
			out.Cause = StepAsideCauseNotHeld
		}
		return out, nil
	}

	held := copies[serverID]
	for _, server := range servers {
		if server.id == serverID {
			out.Servers = []string{server.name}
			break
		}
	}
	out.AiredRegular, out.HeldEpisodes = best.Aired, best.Held
	if best.Aired == 0 {
		out.Cause = StepAsideCauseNoEpisodeList
		return out, nil
	}

	aired := make([]airedEpisode, 0, best.Aired)
	specials := schedule.UsesSpecials(held)
	for key, coord := range schedule.Aired {
		if coord.Season != 0 || specials {
			aired = append(aired, airedEpisode{key: key, season: coord.Season, episode: coord.Episode})
		}
	}
	sort.Slice(aired, func(i, j int) bool {
		if aired[i].season != aired[j].season {
			return aired[i].season < aired[j].season
		}
		return aired[i].episode < aired[j].episode
	})
	for _, ep := range aired {
		if _, ok := held.Episodes[ep.key]; ok {
			continue
		}
		if len(out.Missing) >= stepAsideExplainMissingCap {
			out.MissingMore++
			continue
		}
		out.Missing = append(out.Missing, fmt.Sprintf("S%02dE%02d", ep.season, ep.episode))
	}
	if len(out.Missing) == 0 && out.MissingMore == 0 {
		out.Hidden = true
		out.Cause = StepAsideCauseHeld
		return out, nil
	}
	out.Cause = StepAsideCauseMissingEpisodes
	return out, nil
}

func (out *StepAsideExplanation) setOffline(server explainServer) {
	out.Cause = StepAsideCauseServerOffline
	out.UnreachableSince = server.offlineSince
	out.Servers = []string{server.name}
}

func hasOfflineStepAsideServer(servers []explainServer) bool {
	for _, server := range servers {
		if server.offlineSince > 0 {
			return true
		}
	}
	return false
}

func (s *Servers) retainedShowCopy(ctx context.Context, serverID int64, show core.RatingKey) (core.StepAsideShowCopy, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT h.rating_key FROM `+heldWithAncestry+`
		WHERE h.server_id=? AND h.show_key=? AND `+heldShowKey+`=? AND `+heldKeyKind+`=4
		UNION
		SELECT h.rating_key FROM catalog_allocated_child a JOIN plexwatch_pms_held h ON h.rating_key=a.key
		WHERE a.show_key=? AND h.server_id=? AND `+heldKeyKind+`=4`, serverID, show, show, show, serverID)
	if err != nil {
		return core.StepAsideShowCopy{}, err
	}
	defer rows.Close()
	copy := core.StepAsideShowCopy{Episodes: make(map[core.RatingKey]struct{})}
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return core.StepAsideShowCopy{}, err
		}
		copy.Episodes[key] = struct{}{}
	}
	return copy, rows.Err()
}

// movieHolders returns the ids of step-aside servers holding key.
func (s *Servers) movieHolders(ctx context.Context, key core.RatingKey) (map[int64]struct{}, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT h.server_id FROM plexwatch_pms_held h
		JOIN plexwatch_pms p ON p.id=h.server_id
		WHERE p.step_aside<>0 AND h.rating_key=?`, int64(key))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]struct{}{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

func (s *Servers) stepAsideAiredForExplanation(ctx context.Context, show core.RatingKey) (core.StepAsideSchedule, error) {
	if cat, ok := s.catalog.(core.StepAsideCatalogue); ok {
		schedules, err := cat.StepAsideAiredEpisodes(ctx, []core.RatingKey{show})
		return schedules[show], err
	}
	episodes, err := s.regularAiredEpisodes(ctx, []core.RatingKey{show})
	out := make(core.StepAsideAired, len(episodes[show]))
	for _, ep := range episodes[show] {
		out[ep.key] = core.EpisodeCoordinate{Season: ep.season, Episode: ep.episode}
	}
	return core.StepAsideSchedule{Aired: out}, err
}

// titleOf reads a key's display title from the catalogue, best-effort.
func (s *Servers) titleOf(ctx context.Context, key core.RatingKey) string {
	if s.catalog == nil {
		return ""
	}
	t, err := s.catalog.Get(ctx, key)
	if err != nil || t == nil {
		return ""
	}
	return t.Title
}

// describeKey sets Kind and Title for a key when no step-aside server is active.
func (s *Servers) describeKey(ctx context.Context, key core.RatingKey) (string, string) {
	switch key.Kind() {
	case core.KindMovie:
		return "movie", s.titleOf(ctx, key)
	case core.KindShow:
		return "show", s.titleOf(ctx, key)
	default:
		return "", s.titleOf(ctx, key)
	}
}
