package mediaservers

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

type Explanation struct {
	Cause            string `json:"cause"`
	ServerID         int64  `json:"serverId,omitempty"`
	Aired            int    `json:"aired"`
	Held             int    `json:"held"`
	UnreachableSince int64  `json:"unreachableSince,omitempty"`
	ServerName       string `json:"serverName,omitempty"`
}

// Explain checks the same combined library that the matching client sees.
func (s *Service) Explain(ctx context.Context, id int64, key core.RatingKey) (Explanation, error) {
	if key.Kind() != core.KindMovie && key.Kind() != core.KindShow {
		return Explanation{}, ErrInvalid
	}
	server, err := s.get(ctx, id)
	if err != nil {
		return Explanation{}, err
	}
	held := s.Held(server.Protocol)
	out := Explanation{Cause: "not_held"}
	switch {
	case !server.StepAside:
		out.Cause = "step_aside_off"
	case server.Problem != "":
		out.Cause = "scan_failed"
	case server.CheckedAt == 0:
		out.Cause = "not_scanned"
	}
	if key.Kind() == core.KindMovie {
		if _, ok := held.Movies[key]; ok {
			out.Cause = "held"
		} else if offline, ok := s.explainOffline(ctx, server, key, core.StepAsideSchedule{}); ok {
			return offline, nil
		}
		return out, nil
	}
	schedules, err := s.cat.StepAsideAiredEpisodes(ctx, []core.RatingKey{key})
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return Explanation{}, err
	}
	schedule := schedules[key]
	copies := held.ShowCopies[key]
	if serverID, counts := schedule.BestCopy(copies, id); counts.Complete() {
		return Explanation{Cause: "held", ServerID: serverID, Aired: counts.Aired, Held: counts.Held}, nil
	}
	if offline, ok := s.explainOffline(ctx, server, key, schedule); ok {
		return offline, nil
	}
	copy, ok := copies[id]
	if ok {
		out.ServerID = id
	}
	counts := schedule.Counts(copy)
	out.Aired, out.Held = counts.Aired, counts.Held
	switch {
	case out.Held > 0:
		out.Cause = "missing_episodes"
	case out.Aired == 0 && out.Cause == "not_held":
		out.Cause = "no_episode_list"
	}
	return out, nil
}

// Explain an offline copy only if it could have hidden the title on its own.
func (s *Service) explainOffline(ctx context.Context, server Server, key core.RatingKey, schedule core.StepAsideSchedule) (Explanation, bool) {
	s.mu.Lock()
	snapshots := s.snapshots
	s.mu.Unlock()
	var best Explanation
	for id, v := range snapshots {
		if v.protocol != server.Protocol || !v.offline {
			continue
		}
		candidate := Explanation{Cause: "server_offline", ServerID: id, UnreachableSince: v.unreachableSince}
		copy := core.StepAsideShowCopy{Episodes: make(map[core.RatingKey]struct{})}
		found := false
		for _, item := range v.items {
			for _, held := range item.Keys {
				if key.Kind() == core.KindMovie && held == key {
					found = true
				}
				if key.Kind() == core.KindShow && held.Kind() == core.KindEpisode &&
					(item.Show == key || (item.Show == 0 && held.Parent().Parent() == key)) {
					copy.Episodes[held] = struct{}{}
				}
			}
			if found {
				break
			}
		}
		if key.Kind() == core.KindShow {
			counts := schedule.Counts(copy)
			candidate.Aired, candidate.Held = counts.Aired, counts.Held
			found = counts.Complete()
		}
		if found && (best.ServerID == 0 || id == server.ID || (best.ServerID != server.ID && id < best.ServerID)) {
			best = candidate
		}
	}
	if best.ServerID == 0 {
		return Explanation{}, false
	}
	if best.ServerID == server.ID {
		best.ServerName = server.Name
	} else if holder, err := s.get(ctx, best.ServerID); err == nil {
		best.ServerName = holder.Name
	}
	return best, true
}
