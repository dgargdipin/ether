package plugins

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"time"
)

const maxPendingFetchHosts = 4096

type fetchTrafficKey struct {
	plugin string
	host   string
}

type fetchTrafficDelta struct {
	count int
	bytes int64
}

func (h *host) noteFetchTraffic(req FetchRequest, size int64) {
	u, err := url.Parse(req.URL)
	if err != nil {
		return
	}
	m := h.m
	key := fetchTrafficKey{plugin: h.plugin, host: u.Hostname()}
	for {
		m.fetchTrafficMu.Lock()
		delta, present := m.fetchTraffic[key]
		if present || len(m.fetchTraffic) < maxPendingFetchHosts {
			if m.fetchTraffic == nil {
				m.fetchTraffic = make(map[fetchTrafficKey]fetchTrafficDelta)
			}
			delta.count++
			delta.bytes += size + int64(len(req.Body))
			m.fetchTraffic[key] = delta
			m.fetchTrafficMu.Unlock()
			return
		}
		m.fetchTrafficMu.Unlock()

		// Drain at the limit so a burst of distinct hosts keeps its counts
		// without growing the queue while waiting for the next scheduler tick.
		m.flushFetchTraffic(context.Background())
	}
}

func (m *Manager) flushFetchTraffic(ctx context.Context) {
	m.fetchTrafficFlushMu.Lock()
	defer m.fetchTrafficFlushMu.Unlock()
	m.fetchTrafficMu.Lock()
	pending := m.fetchTraffic
	m.fetchTraffic = nil
	m.fetchTrafficMu.Unlock()
	if len(pending) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()

	type batch struct {
		hosts map[string]int
		bytes int64
	}
	batches := make(map[string]*batch)
	for key, delta := range pending {
		b := batches[key.plugin]
		if b == nil {
			b = &batch{hosts: make(map[string]int)}
			batches[key.plugin] = b
		}
		b.hosts[key.host] = delta.count
		b.bytes += delta.bytes
	}
	for plugin, b := range batches {
		if err := m.store.addFetchTraffic(ctx, plugin, b.hosts, b.bytes); err != nil {
			m.log.Debug("plugin traffic accounting failed", "plugin", plugin, "err", err)
		}
	}
}

func (s *storage) addFetchTraffic(ctx context.Context, plugin string, hosts map[string]int, bytes int64) error {
	for {
		var raw string
		var previousBytes int64
		err := s.db.QueryRowContext(ctx, `
SELECT COALESCE(h.observed, '{}'), COALESCE(h.egress_bytes, 0)
FROM plugins_installed i LEFT JOIN plugins_health h ON h.plugin = i.id WHERE i.id = ?`, plugin).Scan(&raw, &previousBytes)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var observed map[string]int
		_ = json.Unmarshal([]byte(raw), &observed)
		if observed == nil {
			observed = make(map[string]int)
		}
		for host, count := range hosts {
			observed[host] += count
		}
		merged, _ := json.Marshal(observed)
		// Compare only the traffic fields so another node's increments can
		// be merged without clobbering concurrent health status changes.
		result, err := s.db.ExecContext(ctx, `
INSERT INTO plugins_health(plugin, observed, egress_bytes)
SELECT id, ?, ? FROM plugins_installed WHERE id = ?
ON CONFLICT(plugin) DO UPDATE SET observed = excluded.observed, egress_bytes = excluded.egress_bytes
WHERE plugins_health.observed = ? AND plugins_health.egress_bytes = ?`,
			string(merged), previousBytes+bytes, plugin, raw, previousBytes)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 0 {
			return err
		}
	}
}
