package plextv

import (
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/remote"
)

// recordHealthChecks runs under mu. A timeout or DNS error from inside the
// network says nothing conclusive about access from outside.
func (r *Registrar) recordHealthChecks(identity string, routes []string, started time.Time, results []remote.ProbeResult) {
	if r.healthChecks != nil && (r.healthIdentity != identity || !slices.Equal(routes, r.reachTargets)) {
		r.healthRoutesSince = started
	}
	if r.healthIdentity != identity {
		r.healthChecks = nil
	}
	checks := make(map[string]WANCheck, len(routes))
	for _, result := range results {
		switch {
		case result.OK:
			checks[result.URI] = WANCheck{State: "reachable", Reason: "self_check", Address: result.URI, CheckedAt: started}
		case strings.Contains(result.Error, "different server"):
			checks[result.URI] = WANCheck{State: "unreachable", Reason: "wrong_identity", Address: result.URI, CheckedAt: started}
		default:
			if previous, ok := r.healthChecks[result.URI]; ok {
				checks[result.URI] = previous
			}
		}
	}
	r.healthChecks = checks
	r.healthIdentity = identity
}

// HealthCheck supplies the console's Health row without changing the immediate
// results returned by an explicit check. Cluster evidence stays on the node
// that saw it, and only the leader can use its own Plex connectivity verdict.
func (r *Registrar) HealthCheck(st Status, clustered, plexLeader bool) WANCheck {
	cfg := r.o.Config.Read()
	var custom []string
	var unpublished []string
	for _, c := range r.connections(cfg) {
		if !c.Custom || c.Local || c.URI == "" {
			continue
		}
		if clustered || slices.Contains(st.PublishedURIs, c.URI) {
			custom = append(custom, c.URI)
		} else {
			unpublished = append(unpublished, c.URI)
		}
	}
	routes := r.reachURIs(cfg)
	direct := r.directCheckAddress(cfg)
	r.mu.Lock()
	defer r.mu.Unlock()

	allowClient := r.healthChecks == nil || (r.healthIdentity == cfg.Server.MachineIdentifier &&
		slices.Equal(routes, r.reachTargets) && !r.st.RemoteClientLastSeen.Before(r.healthRoutesSince))
	check := WANCheck{State: "unknown"}
	for _, uri := range routes {
		if slices.Contains(unpublished, uri) || (len(custom) > 0 && !slices.Contains(custom, uri)) {
			continue
		}
		if check.Address == "" {
			check.Address = uri
		}
		if r.healthIdentity == cfg.Server.MachineIdentifier {
			check = preferHealthCheck(check, r.healthChecks[uri])
		}
	}
	if len(custom) == 0 && plexLeader && direct != "" && direct == r.plexCheckedTarget &&
		r.st.PlexReachable != nil && (check.Reason != "wrong_identity" || !check.CheckedAt.After(r.st.PlexReachableCheckedAt)) {
		// An outside Plex verdict outranks loopback evidence unless a newer
		// probe finds that the direct address now belongs to another server.
		state := "unreachable"
		if *r.st.PlexReachable {
			state = "reachable"
		}
		check = WANCheck{State: state, Reason: "plex_tv", Address: direct, CheckedAt: r.st.PlexReachableCheckedAt}
	}
	if seen := r.st.RemoteClientLastSeen; check.Address != "" && allowClient && !seen.IsZero() &&
		(check.State != "unreachable" || !seen.Before(check.CheckedAt)) {
		return WANCheck{State: "reachable", Reason: "outside_client", Address: check.Address, CheckedAt: seen}
	}
	return check
}

// One responding route is enough. Within the same outcome keep the latest
// observation, so an older negative cannot replace newer client evidence.
func preferHealthCheck(current, candidate WANCheck) WANCheck {
	if candidate.State == "" {
		return current
	}
	if current.State == "unknown" ||
		(candidate.State == "reachable" && current.State != "reachable") ||
		(candidate.State == current.State && candidate.CheckedAt.After(current.CheckedAt)) {
		return candidate
	}
	return current
}
