package mediaservers

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

type Explanation struct {
	Cause    string `json:"cause"`
	ServerID int64  `json:"serverId,omitempty"`
	Aired    int    `json:"aired"`
	Held     int    `json:"held"`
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
