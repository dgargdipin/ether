package app

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/usenet"
)

// Account-wide outbound budgets in a cluster.
//
// Usenet providers limit connections per account, so every node opening
// the configured count would multiply it by the number of nodes. A
// clustered node divides each provider's configured connections among the
// live nodes carrying RoleSource (including full servers) by weight
// (usenet.Shares, config server.clusterWeight) and resizes its pools
// whenever membership changes and every budgetPoll (which also catches
// crashed nodes expiring). Non-source specialists (such as transcode-only
// or delivery-only nodes) do not take a slice of source budgets. A
// standalone server keeps the configured counts.
//
// Debrid providers limit concurrent API calls per account the same way,
// so each provider's concurrency is divided with the same RoleSource
// weights (debrid.Service.SetConcurrencyShare). The engine's media
// connections (debrid.maxConnections) are a per-open-file, node-local
// setting, not an account limit, and are not divided.
//
// TMDB limits requests per API key (all nodes share the bundled or owner
// key), so each node's request rate is the configured rate divided by the
// number of live nodes carrying RoleServer (including full servers), with
// a floor (tmdb.MinClusterRate).
//
// Indexer API and grab budgets need no division: newznab reserves them
// atomically in the shared database. Trakt and OpenSubtitles have no
// client-side budget (they back off on 429 responses), so they are left
// as they are.

// budgetPoll re-reads membership for budget shares.
const budgetPoll = 30 * time.Second

// budgetMembers is the live membership budgets are divided over.
type budgetMembers struct {
	self          string
	weights       map[string]int // live RoleSource nodes: node ID -> weight
	serverWeights map[string]int // live RoleServer nodes: node ID -> weight
}

// liveBudgetMembers reads the live nodes filtered by role; self is always
// included in the pools matching its own roles (its own heartbeat may not be
// visible yet).
func liveBudgetMembers(nodes []cluster.Node, self cluster.Node) budgetMembers {
	m := budgetMembers{
		self:          self.ID,
		weights:       map[string]int{},
		serverWeights: map[string]int{},
	}
	for _, n := range nodes {
		if !n.Live {
			continue
		}
		if n.Caps.Roles.Has(config.RoleSource) {
			m.weights[n.ID] = n.Caps.Weight
		}
		if n.Caps.Roles.Has(config.RoleServer) {
			m.serverWeights[n.ID] = n.Caps.Weight
		}
	}
	if self.Caps.Roles.Has(config.RoleSource) {
		m.weights[self.ID] = self.Caps.Weight
	}
	if self.Caps.Roles.Has(config.RoleServer) {
		m.serverWeights[self.ID] = self.Caps.Weight
	}
	return m
}

// applyBudgets divides the account-wide budgets over m.
func (a *App) applyBudgets(m budgetMembers) {
	if a.fetcher != nil || a.debrid != nil {
		share := func(configured int) int { return usenet.ShareOf(configured, m.self, m.weights) }
		if a.fetcher != nil {
			a.fetcher.SetConnectionShare(share)
		}
		if a.debrid != nil {
			a.debrid.SetConcurrencyShare(share)
		}
	}
	if a.tmdb != nil {
		serverCount := len(m.serverWeights)
		if serverCount < 1 {
			serverCount = 1
		}
		a.tmdb.SetRateShare(serverCount)
	}
}

// runBudgets keeps this node's budget shares in step with membership
// (clustered only).
func (a *App) runBudgets(ctx context.Context) {
	if !a.clustered() {
		return
	}
	poke := make(chan struct{}, 1)
	defer a.cluster.Subscribe(cluster.TopicMembers, func([]byte) {
		select {
		case poke <- struct{}{}:
		default:
		}
	})()
	t := time.NewTicker(budgetPoll)
	defer t.Stop()
	last, lastEgress := "", ""
	for {
		nodes, err := a.cluster.Nodes(ctx)
		if err == nil {
			a.noteEgress(nodes, &lastEgress)
			m := liveBudgetMembers(nodes, a.cluster.Self())
			if key := m.key(); key != last {
				last = key
				a.log.Info("cluster: dividing account-wide budgets",
					"sourceNodes", len(m.weights),
					"serverNodes", len(m.serverWeights),
				)
				a.applyBudgets(m)
			}
		} else if ctx.Err() == nil {
			a.log.Debug("cluster: read members for budgets", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-poke:
		}
	}
}

func formatBudgetWeights(weights map[string]int) string {
	ids := slices.Sorted(maps.Keys(weights))
	var b strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&b, "%s=%d;", id, weights[id])
	}
	return b.String()
}

// key identifies the membership and weights, to skip no-op updates.
func (m budgetMembers) key() string {
	sourceKey := formatBudgetWeights(m.weights)
	serverKey := formatBudgetWeights(m.serverWeights)
	if sourceKey == serverKey {
		return sourceKey
	}
	return sourceKey + "|server:" + serverKey
}
