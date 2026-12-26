package app

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/remote"
)

// nodeWebPlayers advertises the actual browser listeners, independently of
// the private transport and the Plex addresses published for this cluster.
func (a *App) nodeWebPlayers(cfg *config.Config) map[string]string {
	if !cfg.Server.NodeRoles.Has(config.RoleServer) || a.frontends == nil || a.frontends.control == nil {
		return nil
	}
	runtime := a.frontends
	policy := cfg.OperatorPolicy()
	var players map[string]string
	for _, id := range []frontend.Protocol{"vela", "jellyfin"} {
		if !policy.Allows("frontend:"+string(id)) || !frontendDesired(*cfg, id) {
			continue
		}
		status := runtime.control.listeners.status(context.Background(), id)
		if !status.Mounted || (id == "vela" && !status.WebPlayerReady) {
			continue
		}
		runtime.sharedStatus(id, &status)
		published := cfg.Frontends[string(id)].EffectivePublishedAddresses()
		for _, addresses := range [][]string{published, status.ConnectURLs} {
			for _, raw := range addresses {
				address, err := remote.ParsePublishedAddress(raw)
				if err != nil || !usableRequestHost(address.Host, false) {
					continue
				}
				suffix := "/"
				if id == "jellyfin" {
					suffix = "/web/ether-signin"
				}
				if players == nil {
					players = make(map[string]string, 2)
				}
				players[string(id)] = strings.TrimRight(address.URI, "/") + suffix
				break
			}
			if players[string(id)] != "" {
				break
			}
		}
	}
	return players
}

// peerWebPlayers uses the same live membership view as other clustered
// services. Codes are issued by the receiving console against shared storage.
func (a *App) peerWebPlayers(ctx context.Context) map[string]string {
	if !a.clustered() {
		return nil
	}
	nodes, err := a.cluster.Nodes(ctx)
	if err != nil {
		return nil
	}
	self := a.cluster.Self().ID
	players := make(map[string]string, 2)
	for _, node := range nodes {
		if node.ID == self || !node.Live || node.Draining || !node.Caps.Roles.Has(config.RoleServer) ||
			(node.Caps.Diagnostics != nil && !node.Caps.Diagnostics.AcceptingNew) {
			continue
		}
		for _, id := range []string{"vela", "jellyfin"} {
			if players[id] == "" {
				players[id] = node.Caps.WebPlayers[id]
			}
		}
		if players["vela"] != "" && players["jellyfin"] != "" {
			break
		}
	}
	return players
}
