package resolver

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const slowPlaybackRetention = 7 * 24 * time.Hour

func init() {
	store.Register("resolver", 24, `
CREATE TABLE resolver_slow_playback (
  rating_key BIGINT NOT NULL,
  release_id TEXT NOT NULL,
  source_path TEXT NOT NULL,
  expires_at BIGINT NOT NULL,
  PRIMARY KEY (rating_key, release_id, source_path)
);
CREATE INDEX resolver_slow_playback_expires ON resolver_slow_playback(expires_at);`)
}

type slowPlaybackPath struct {
	releaseID string
	source    string
}

type playbackSourceKey struct {
	title core.RatingKey
	slowPlaybackPath
}

// New delivery verdicts are process-local. Only older versions wrote them
// to resolver_slow_playback.
func (s *Service) rememberSlowPlayback(key playbackSourceKey, now time.Time) {
	s.delivery.mu.Lock()
	defer s.delivery.mu.Unlock()
	if s.delivery.slow == nil {
		s.delivery.slow = make(map[playbackSourceKey]int64)
	}
	if _, exists := s.delivery.slow[key]; !exists {
		boundMap(s.delivery.slow, 256, func(expiry int64) bool { return expiry <= now.Unix() })
	}
	s.delivery.slow[key] = max(s.delivery.slow[key], now.Add(slowPlaybackRetention).Unix())
}

func (s *Service) clearSlowPlayback(ctx context.Context, key playbackSourceKey) error {
	s.delivery.mu.Lock()
	delete(s.delivery.slow, key)
	s.delivery.mu.Unlock()
	if s.db == nil {
		return nil
	}
	// A confirmed burst also clears any verdict written before the upgrade.
	_, err := s.db.ExecContext(ctx, `DELETE FROM resolver_slow_playback WHERE rating_key=? AND release_id=? AND source_path=?`,
		int64(key.title), key.releaseID, key.source)
	return err
}

func (s *Service) readSlowPlayback(ctx context.Context, title core.RatingKey, releaseIDs []string, now int64) (map[slowPlaybackPath]int64, error) {
	if len(releaseIDs) == 0 {
		return nil, nil
	}
	out := make(map[slowPlaybackPath]int64)
	s.delivery.mu.Lock()
	for key, expires := range s.delivery.slow {
		if key.title == title && expires > now {
			out[key.slowPlaybackPath] = expires
		}
	}
	s.delivery.mu.Unlock()
	if s.db == nil {
		return out, nil
	}
	// Existing installations may still have pre-upgrade verdicts. Read
	// those until they expire, without renewing them on disk.
	const batchSize = 500
	for start := 0; start < len(releaseIDs); start += batchSize {
		batch := releaseIDs[start:min(start+batchSize, len(releaseIDs))]
		args := make([]any, 0, len(batch)+2)
		args = append(args, int64(title), now)
		for _, id := range batch {
			args = append(args, id)
		}
		rows, err := s.db.QueryContext(ctx, `
SELECT release_id, source_path, expires_at FROM resolver_slow_playback
WHERE rating_key=? AND expires_at>? AND release_id IN (`+store.Placeholders(len(batch))+`)`, args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var path slowPlaybackPath
			var expiry int64
			if err := rows.Scan(&path.releaseID, &path.source, &expiry); err != nil {
				rows.Close()
				return out, err
			}
			out[path] = max(out[path], expiry)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// Source paths use stable configured accounts or HTTP origins. Usenet can
// fetch articles from several servers in one play, so its evidence belongs
// to the configured pool. A different pool starts with its own history.
type playbackPaths []string

func (p playbackPaths) observedPath() string {
	if len(p) == 1 {
		return p[0]
	}
	return ""
}

type playbackSourcePaths struct {
	usenet string
	debrid playbackPaths
}

func configuredPlaybackPaths(cfg config.Config) playbackSourcePaths {
	var paths playbackSourcePaths
	var usenet []string
	for _, p := range cfg.Usenet.Providers {
		if p.Enabled {
			usenet = append(usenet, fmt.Sprintf("%q %q %d %d %t %t", p.ID, strings.ToLower(strings.TrimSpace(p.Host)), p.Port, p.Priority, p.TLS, p.Backfill))
		}
	}
	slices.Sort(usenet)
	paths.usenet = fmt.Sprintf("usenet:%x", sha256.Sum256([]byte(strings.Join(usenet, "\n"))))
	for _, p := range cfg.Debrid.Providers {
		if p.Enabled && p.ID != "" {
			paths.debrid = append(paths.debrid, "debrid:"+p.ID)
		}
	}
	return paths
}

func (paths playbackSourcePaths) forRelease(r core.Release) playbackPaths {
	switch r.Protocol {
	case core.ProtocolUsenet:
		return playbackPaths{paths.usenet}
	case core.ProtocolTorrent:
		if r.PlaybackProvider != "" {
			return playbackPaths{"debrid:" + r.PlaybackProvider}
		}
		if len(paths.debrid) == 0 {
			return playbackPaths{"debrid-unknown"}
		}
		return paths.debrid
	case core.ProtocolHTTP:
		host := r.PlaybackHTTPHost
		if host == "" {
			for _, raw := range []string{r.StreamURL, r.StreamOrigin} {
				if u, err := url.Parse(raw); err == nil && u.Host != "" {
					host = u.Host
					break
				}
			}
		}
		if host != "" {
			return playbackPaths{fmt.Sprintf("http:host:%q:%q", strings.ToLower(host), r.StreamProvider)}
		}
		if r.StreamProvider != "" {
			return playbackPaths{"http:provider:" + r.StreamProvider}
		}
		return playbackPaths{"http:indexer:" + r.IndexerID}
	}
	return nil
}

func (s *Service) playbackPaths(r core.Release) playbackPaths {
	s.cfgMu.RLock()
	paths := s.slowPlaybackPaths
	s.cfgMu.RUnlock()
	return paths.forRelease(r)
}

type slowPlaybackHistory struct {
	now               int64
	paths             playbackSourcePaths
	rows              map[slowPlaybackPath]int64
	reusableProviders map[string]string
}

func (s *Service) slowPlaybackHistory(ctx context.Context, title core.RatingKey, releases []core.Release, now time.Time) slowPlaybackHistory {
	s.cfgMu.RLock()
	paths := s.slowPlaybackPaths
	s.cfgMu.RUnlock()
	ids := make([]string, 0, len(releases))
	seen := make(map[string]bool, len(releases))
	for _, r := range releases {
		if r.ID != "" && !seen[r.ID] && len(paths.forRelease(r)) != 0 {
			ids = append(ids, r.ID)
			seen[r.ID] = true
		}
	}
	unix := now.Unix()
	rows, err := s.readSlowPlayback(ctx, title, ids, unix)
	if err != nil && ctx.Err() == nil {
		s.logger().Warn("could not read slow playback", "error", err)
	}
	history := slowPlaybackHistory{now: unix, paths: paths, rows: rows}
	if len(rows) == 0 || len(paths.debrid) < 2 {
		return history
	}
	if reader, ok := s.indexer.(interface {
		ReusablePlaybackProviders(context.Context, []core.Release) map[string]string
	}); ok {
		withSlowPath := make(map[string]bool)
		for key := range rows {
			if strings.HasPrefix(key.source, "debrid:") {
				withSlowPath[key.releaseID] = true
			}
		}
		var torrents []core.Release
		for _, r := range releases {
			if r.Protocol == core.ProtocolTorrent && r.PlaybackProvider == "" && withSlowPath[r.ID] {
				torrents = append(torrents, r)
			}
		}
		history.reusableProviders = reader.ReusablePlaybackProviders(ctx, torrents)
	}
	return history
}

func (h slowPlaybackHistory) penalty(r core.Release) int {
	if len(h.rows) == 0 {
		return 0
	}
	if r.Protocol == core.ProtocolTorrent && r.PlaybackProvider == "" {
		r.PlaybackProvider = h.reusableProviders[r.ID]
	}
	// Before opening a torrent the account may be unknown. Keep its rank
	// if any eligible account has no slow verdict for this exact release.
	var remaining int64
	for i, source := range h.paths.forRelease(r) {
		expires := h.rows[slowPlaybackPath{r.ID, source}]
		if expires <= h.now {
			return 0
		}
		if i == 0 || expires-h.now < remaining {
			remaining = expires - h.now
		}
	}
	// Age in hours to keep observations made close together in the same tier.
	return int((remaining + 3599) / 3600)
}

func (s *Service) PlaybackSourceWasSlow(ctx context.Context, title core.RatingKey, release core.Release) bool {
	return s.slowPlaybackHistory(ctx, title, []core.Release{release}, s.now()).penalty(release) > 0
}
