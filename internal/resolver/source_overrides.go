package resolver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

const sourceOverrideMigrations = "ether_source_overrides"

func init() {
	// Keep fork migrations out of upstream's resolver version sequence.
	store.RegisterAfter(sourceOverrideMigrations, "resolver")
	store.Register(sourceOverrideMigrations, 1, `CREATE TABLE IF NOT EXISTS resolver_source_overrides (
 rating_key BIGINT PRIMARY KEY,
 override_json TEXT NOT NULL
);`)
	// Older fork databases used resolver/12 for the table above. They skip
	// upstream's resolver/12, which adds fallback to resolver_pins.
	const pinFallback = `ALTER TABLE resolver_pins ADD COLUMN fallback INTEGER NOT NULL DEFAULT 0;`
	const resolver12Applied = `EXISTS(SELECT 1 FROM schema_migrations WHERE component='resolver' AND version=12)`
	store.Register(sourceOverrideMigrations, 2, pinFallback)
	store.RegisterSQLiteApply(sourceOverrideMigrations, 2, func(ctx context.Context, tx *sql.Tx) error {
		var repair bool
		if err := tx.QueryRowContext(ctx, `SELECT `+resolver12Applied+` AND NOT EXISTS(SELECT 1 FROM pragma_table_info('resolver_pins') WHERE name='fallback')`).Scan(&repair); err != nil {
			return err
		}
		if !repair {
			return nil
		}
		_, err := tx.ExecContext(ctx, pinFallback)
		return err
	})
	store.RegisterPostgresApply(sourceOverrideMigrations, 2, func(ctx context.Context, tx *sql.Tx) error {
		var applied bool
		if err := tx.QueryRowContext(ctx, `SELECT `+resolver12Applied).Scan(&applied); err != nil {
			return err
		}
		if !applied {
			return nil
		}
		_, err := tx.ExecContext(ctx, `ALTER TABLE resolver_pins ADD COLUMN IF NOT EXISTS fallback INTEGER NOT NULL DEFAULT 0;`)
		return err
	})
}

type sourceOverrideMode string

const (
	preferSource sourceOverrideMode = "prefer"
	onlySource   sourceOverrideMode = "only"
)

type sourceOverride struct {
	Key       core.RatingKey              `json:"key,string"`
	Title     string                      `json:"title"`
	Mode      sourceOverrideMode          `json:"mode"`
	Release   core.Release                `json:"release"`
	Files     map[string]core.ReleaseFile `json:"files,omitempty"`
	UpdatedAt time.Time                   `json:"updatedAt"`
}

type sourceOverrides struct {
	mu      sync.RWMutex
	entries map[core.RatingKey]sourceOverride
}

func (s *Service) loadSourceOverrides(ctx context.Context) {
	s.overrides.mu.Lock()
	defer s.overrides.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT override_json FROM resolver_source_overrides`)
	if err != nil {
		s.log.Warn("load source overrides", "err", err)
		return
	}
	defer rows.Close()
	entries := make(map[core.RatingKey]sourceOverride)
	for rows.Next() {
		var raw string
		var entry sourceOverride
		if err := rows.Scan(&raw); err != nil {
			return
		}
		if err := json.Unmarshal([]byte(raw), &entry); err != nil {
			s.log.Warn("decode source override", "err", err)
			continue
		}
		entries[entry.Key] = entry
	}
	if rows.Err() == nil {
		s.overrides.entries = entries
	}
}

func (s *Service) saveSourceOverride(ctx context.Context, entry sourceOverride) error {
	s.overrides.mu.Lock()
	defer s.overrides.mu.Unlock()
	if s.db != nil {
		raw, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO resolver_source_overrides(rating_key,override_json) VALUES (?,?)
 ON CONFLICT(rating_key) DO UPDATE SET override_json=excluded.override_json`, int64(entry.Key), string(raw)); err != nil {
			return err
		}
	}
	if s.overrides.entries == nil {
		s.overrides.entries = make(map[core.RatingKey]sourceOverride)
	}
	s.overrides.entries[entry.Key] = entry
	return nil
}

func (s *Service) deleteSourceOverride(ctx context.Context, key core.RatingKey) error {
	s.overrides.mu.Lock()
	defer s.overrides.mu.Unlock()
	if s.db != nil {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM resolver_source_overrides WHERE rating_key=?`, int64(key)); err != nil {
			return err
		}
	}
	delete(s.overrides.entries, key)
	return nil
}

func (s *Service) listSourceOverrides() []sourceOverride {
	s.overrides.mu.RLock()
	defer s.overrides.mu.RUnlock()
	out := make([]sourceOverride, 0, len(s.overrides.entries))
	for _, entry := range s.overrides.entries {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out
}

func (s *Service) sourceOverrideFor(req core.ResolveRequest) (sourceOverride, bool) {
	if req.Title == nil || req.Client.Download || !core.IsAutoVersionSelector(req.Prefer) {
		return sourceOverride{}, false
	}
	key := req.Title.Key
	s.overrides.mu.RLock()
	defer s.overrides.mu.RUnlock()
	if entry, ok := s.overrides.entries[key]; ok {
		return entry, true
	}
	if key.Kind() == core.KindEpisode {
		season := req.Title.ParentKey
		if season == 0 {
			season = key.Parent()
		}
		if entry, ok := s.overrides.entries[season]; season.Kind() == core.KindSeason && ok {
			return entry, true
		}
		show := req.Title.ShowKey
		if show == 0 {
			show = key.Parent().Parent()
		}
		if entry, ok := s.overrides.entries[show]; ok {
			return entry, true
		}
	}
	return sourceOverride{}, false
}

// SourceOverrideID identifies the first source for ordinary playback, including
// strict overrides with no mapping, so a client cannot reuse a different file.
func (s *Service) SourceOverrideID(req core.ResolveRequest) string {
	if entry, ok := s.sourceOverrideFor(req); ok {
		key := req.Title.Key
		if entry.Mode == onlySource || entry.Key == key || entry.Files[key.String()].Path != "" {
			return entry.releaseID(key)
		}
	}
	return ""
}

func (o sourceOverride) releaseID(key core.RatingKey) string {
	return core.SourceOverrideReleaseID(o.Release.InfoHash, key, o.Files[key.String()].Path)
}

// Match identity includes the selected path so a correction cannot reuse a
// probe, bad mark or warmed source for a different file of the same torrent.
func (o sourceOverride) releaseFor(title *core.Title, req core.SearchRequest) (core.Release, bool) {
	file, mapped := o.Files[title.Key.String()]
	rel := o.Release
	rel.ID = o.releaseID(title.Key)
	if mapped {
		fileName := strings.ReplaceAll(file.Path, "\\", "/")
		fileName = fileName[strings.LastIndex(fileName, "/")+1:]
		rel.Name, rel.Size, rel.Info = fileName, file.Size, releaseparse.Parse(fileName)
	}
	// The owner has bound the torrent to this catalogue item. The file
	// selector still verifies the actual requested file at acquisition.
	rel.Info.FullSeason = false
	if title.Key.Kind() == core.KindEpisode {
		rel.Info.Seasons, rel.Info.Episodes = nil, nil
		rel.Info.AbsoluteEpisodes, rel.Info.AirDate = nil, ""
		rel.Info.Cour, rel.Info.CourRelative = 0, false
	}
	rel = withTarget(rel, req)
	if mapped && rel.Target != nil {
		rel.Target.ExactFile = file.Path
		rel.Target.OwnerOverride = true
	}
	return rel, mapped || o.Key == title.Key
}

func (s *Service) attemptSourceOverride(ctx context.Context, override sourceOverride, req core.ResolveRequest, profile core.QualityProfile, trace *Trace) (*core.Resolution, error) {
	search := s.numberedRequest(ctx, s.searchRequest(ctx, req.Title), true)
	rel, mapped := override.releaseFor(req.Title, search)
	if !mapped {
		return nil, fmt.Errorf("source override has no verified file for this episode: %w", core.ErrNotAvailable)
	}
	if s.isBadRelease(override.Release) {
		return nil, fmt.Errorf("source override is blocked: %w", core.ErrNotAvailable)
	}
	if slices.Contains(req.Exclude, rel.ID) || excludedByRelease(req.ExcludeReleases, rel) {
		return nil, fmt.Errorf("source override excluded for this attempt: %w", core.ErrNotAvailable)
	}
	req.Prefer, req.PreferredOnly = rel.ID, true
	// The owner named this exact file. Profile custom formats still describe
	// the release, but their hard vetoes (a -10000 "blocked" score) must not
	// refuse a source the owner explicitly chose; device, container and
	// transcoding limits still apply below.
	rankProfile := profile
	rankProfile.CustomFormatScores = nil
	rankProfile.ReleaseRules = nil
	rankProfile.PluginScores = nil
	rankProfile.MinCustomFormatScore = nil
	candidates, _, err := s.rankCandidatesLocal(ctx, req, search, rankProfile, []core.Release{rel}, trace, rel.ID, false)
	if err != nil {
		return nil, err
	}
	out, err := s.resolvePreferred(ctx, req, nil, candidates, trace, 1)
	if err == nil && out.resolution != nil {
		return out.resolution, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if candidateReason(trace, rel.ID) == ReasonNeedsVideoTranscode {
		return nil, core.ErrVideoTranscodingDisabled
	}
	if err == nil {
		err = core.ErrNotAvailable
	}
	return nil, fmt.Errorf("source override cannot play this title: %w", err)
}

func (s *Service) sourceOverridesChanged(key core.RatingKey) {
	s.InvalidateDetailVariants()
	s.notify("source-override:" + key.String())
}

var errInvalidSourceOverride = errors.New("invalid source override")
