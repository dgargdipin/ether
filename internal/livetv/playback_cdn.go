package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var playbackDomainLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func normalizePlaybackDomains(domains []string) ([]string, error) {
	normalized := make([]string, 0, len(domains))
	seen := make(map[string]bool, len(domains))
	for _, domain := range domains {
		pattern := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
		host := strings.TrimPrefix(pattern, "*.")
		labels := strings.Split(host, ".")
		suffix := labels[len(labels)-1]
		if len(host) > 253 || len(labels) < 2 || strings.Trim(suffix, "0123456789") == "" {
			return nil, fmt.Errorf("invalid playback CDN domain")
		}
		for _, label := range labels {
			if !playbackDomainLabel.MatchString(label) {
				return nil, fmt.Errorf("invalid playback CDN domain")
			}
		}
		if !seen[pattern] {
			normalized = append(normalized, pattern)
			seen[pattern] = true
		}
	}
	return normalized, nil
}

func sourcePluginID(src Source) string {
	if id := livePluginID(src.Kind); id != "" {
		return id
	}
	return livePluginID(src.PlaylistURL)
}

func (s *Service) sourceAllowsPlaybackHost(ctx context.Context, sourceID, pluginID, host string) bool {
	src, err := s.storedSourceByID(ctx, sourceID)
	if err != nil || src.Disabled || sourcePluginID(src) != pluginID {
		return false
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, pattern := range src.PlaybackCDNDomains {
		if suffix, wildcard := strings.CutPrefix(pattern, "*"); wildcard {
			if len(host) > len(suffix) && strings.HasSuffix(host, suffix) {
				return true
			}
		} else if host == pattern {
			return true
		}
	}
	return false
}

// setPlaybackDomains edits the grant independently of source imports. It also
// works while the provider is unavailable, so revocation never needs a refresh.
func (s *Service) setPlaybackDomains(ctx context.Context, id string, domains []string) ([]string, error) {
	domains, err := normalizePlaybackDomains(domains)
	if err != nil {
		return nil, err
	}
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.lockChannelWriter(ctx, tx); err != nil {
		return nil, err
	}
	if err := s.lockSourceEdits(ctx, tx, []string{id}); err != nil {
		return nil, err
	}
	var raw []byte
	err = tx.QueryRowContext(ctx, `SELECT data FROM livetv_sources WHERE id=?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var src Source
	if err := json.Unmarshal(raw, &src); err != nil {
		return nil, err
	}
	if sourcePluginID(src) == "" {
		return nil, fmt.Errorf("playback CDN domains require a plugin source")
	}
	encoded, err := json.Marshal(domains)
	if err != nil {
		return nil, err
	}
	query := `UPDATE livetv_sources SET data=json_set(data,'$.playbackCdnDomains',json(?)) WHERE id=?`
	if store.DialectOf(s.o.DB) == store.Postgres {
		query = `UPDATE livetv_sources SET data=jsonb_set(data::jsonb,'{playbackCdnDomains}',CAST(? AS jsonb))::text WHERE id=?`
	}
	if _, err := tx.ExecContext(ctx, query, string(encoded), id); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.forgetSourceAuth(id)
	return domains, nil
}
