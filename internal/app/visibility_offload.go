package app

import (
	"context"
	"strings"
	"sync"
	"time"
)

const clusterNodeNameCacheTTL = 15 * time.Second

type clusterNodeNameCache struct {
	mu        sync.Mutex
	fetchedAt time.Time
	names     map[string]string
}

func (c *clusterNodeNameCache) lookup(a *App, nodeID string) string {
	if a == nil || nodeID == "" {
		return ""
	}
	if a.cluster != nil {
		if self := a.cluster.Self(); self.ID == nodeID && strings.TrimSpace(self.Name) != "" {
			return strings.TrimSpace(self.Name)
		}
	}
	now := time.Now()
	c.mu.Lock()
	if c.names != nil && now.Sub(c.fetchedAt) < clusterNodeNameCacheTTL {
		name := c.names[nodeID]
		c.mu.Unlock()
		if name != "" {
			return name
		}
		return nodeID
	}
	c.mu.Unlock()

	names := a.fetchClusterNodeNames()
	if names != nil {
		c.mu.Lock()
		c.names = names
		c.fetchedAt = now
		name := c.names[nodeID]
		c.mu.Unlock()
		if name != "" {
			return name
		}
	}
	return nodeID
}

func (a *App) fetchClusterNodeNames() map[string]string {
	if a == nil || a.cluster == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	nodes, err := a.cluster.AllNodes(ctx)
	if err != nil {
		return nil
	}
	names := make(map[string]string, len(nodes))
	for _, n := range nodes {
		if n.ID != "" {
			if name := strings.TrimSpace(n.Name); name != "" {
				names[n.ID] = name
			}
		}
	}
	return names
}

// recordPlayTranscodeNode records the cluster node transcoding a live play so
// live snapshots, Activity, and persisted stats_plays reflect the active
// encoder node at start and after mid-stream recovery.
func (a *App) recordPlayTranscodeNode(playID, sessionID, nodeID string) {
	if a == nil || a.playback == nil {
		return
	}
	if playID == "" && sessionID != "" {
		playID = a.resolvePlayLogSession(sessionID)
	}
	if playID == "" {
		return
	}
	a.playback.SetTranscodeNode(playID, nodeID)
}
