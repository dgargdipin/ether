package trackprefs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"strings"

	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("trackprefs", 2, `CREATE TABLE trackprefs_scoped(user_id INTEGER NOT NULL, scope TEXT NOT NULL, scope_id TEXT NOT NULL, field TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY(user_id,scope,scope_id,field));`)
}

// ScopedRules only changes fields explicitly supplied; nil means inherit.
type ScopedRules struct {
	AudioLanguages     *[]string        `json:"audioLanguages,omitempty"`
	SubtitleLanguages  *[]string        `json:"subtitleLanguages,omitempty"`
	SubtitleMode       *string          `json:"subtitleMode,omitempty"`
	SubtitleAppearance *json.RawMessage `json:"subtitleAppearance,omitempty"`
	MaxBitrateKbps     *int             `json:"maxBitrateKbps,omitempty"`
	MaxHeight          *int             `json:"maxHeight,omitempty"`
	PreferredQuality   *string          `json:"preferredQuality,omitempty"`
}

// Scope identifies the authenticated device and the title's series and library.
type Scope struct{ Device, Series, Library string }

// DeleteScopedField clears one override without disturbing concurrent writes
// to the other fields in the same scope.
func (s *Service) DeleteScopedField(ctx context.Context, user int64, scope, id, field string) error {
	if user <= 0 || (scope != "device" && scope != "series" && scope != "library") || id == "" || len(id) > 128 || strings.ContainsAny(id, "\x00\r\n") || !scopedField(field) {
		return errors.New("invalid scoped track preference")
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM trackprefs_scoped WHERE user_id=? AND scope=? AND scope_id=? AND field=?`, user, scope, id, field)
	if err == nil {
		s.forgetRules()
	}
	return err
}

func (s *Service) PutScoped(ctx context.Context, user int64, scope, id string, value ScopedRules) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := putScoped(ctx, tx, user, scope, id, value); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.InvalidateTrackEdit(ctx)
	return nil
}

func putScoped(ctx context.Context, tx *sql.Tx, user int64, scope, id string, value ScopedRules) error {
	if user <= 0 || (scope != "device" && scope != "series" && scope != "library") || id == "" || len(id) > 128 || strings.ContainsAny(id, "\x00\r\n") {
		return errors.New("invalid scoped track preference")
	}
	if value.AudioLanguages != nil {
		canon := canonicalLanguages(*value.AudioLanguages)
		value.AudioLanguages = &canon
	}
	if value.SubtitleLanguages != nil {
		canon := canonicalLanguages(*value.SubtitleLanguages)
		value.SubtitleLanguages = &canon
	}
	check := Default()
	if value.AudioLanguages != nil {
		check.AudioLanguages = *value.AudioLanguages
	}
	if value.SubtitleLanguages != nil {
		check.SubtitleLanguages = *value.SubtitleLanguages
	}
	if value.SubtitleMode != nil {
		check.SubtitleMode = *value.SubtitleMode
	}
	if value.SubtitleAppearance != nil {
		check.SubtitleAppearance = *value.SubtitleAppearance
	}
	if value.MaxBitrateKbps != nil {
		check.MaxBitrateKbps = *value.MaxBitrateKbps
	}
	if value.MaxHeight != nil {
		check.MaxHeight = *value.MaxHeight
	}
	if value.PreferredQuality != nil {
		check.PreferredQuality = *value.PreferredQuality
	}
	if (value.MaxHeight == nil) != (value.PreferredQuality == nil) {
		return errors.New("incomplete quality preference")
	}
	if err := check.Validate(); err != nil {
		return err
	}
	if value.AudioLanguages == nil && value.SubtitleLanguages == nil && value.SubtitleMode == nil && value.SubtitleAppearance == nil && value.MaxBitrateKbps == nil && value.MaxHeight == nil {
		_, err := tx.ExecContext(ctx, `DELETE FROM trackprefs_scoped WHERE user_id=? AND scope=? AND scope_id=?`, user, scope, id)
		return err
	}
	fields := map[string]any{}
	if value.AudioLanguages != nil {
		fields["audio"] = *value.AudioLanguages
	}
	if value.SubtitleLanguages != nil {
		fields["subtitle"] = *value.SubtitleLanguages
	}
	if value.SubtitleMode != nil {
		fields["subtitle_mode"] = *value.SubtitleMode
	}
	if value.SubtitleAppearance != nil {
		fields["appearance"] = json.RawMessage(*value.SubtitleAppearance)
	}
	if value.MaxBitrateKbps != nil {
		fields["bitrate"] = *value.MaxBitrateKbps
	}
	if value.MaxHeight != nil {
		quality := ""
		if value.PreferredQuality != nil {
			quality = *value.PreferredQuality
		}
		fields["height"] = struct {
			Height  int    `json:"height"`
			Quality string `json:"quality"`
		}{*value.MaxHeight, quality}
	}
	for _, field := range scopedFields {
		v, ok := fields[field]
		if !ok {
			continue
		}
		raw, e := json.Marshal(v)
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO trackprefs_scoped(user_id,scope,scope_id,field,value) VALUES(?,?,?,?,?) ON CONFLICT(user_id,scope,scope_id,field) DO UPDATE SET value=excluded.value`, user, scope, id, field, string(raw)); e != nil {
			return e
		}
	}
	return nil
}

// ScopedRules returns the effective rules and whether any override applied.
// Each field inherits independently, with device taking highest precedence.
func (s *Service) ScopedRules(ctx context.Context, user int64, scope Scope) (Rules, bool, error) {
	r, sources, err := s.ScopedRulesWithSources(ctx, user, scope)
	for _, source := range sources {
		if source == "device" || source == "series" || source == "library" {
			return r, true, err
		}
	}
	return r, false, err
}

// ScopedRulesWithSources also identifies the winning scoped override for each field.
func (s *Service) ScopedRulesWithSources(ctx context.Context, user int64, scope Scope) (Rules, map[string]string, error) {
	key := rulesCacheKey{user: user, device: scope.Device, series: scope.Series, library: scope.Library}
	s.mu.Lock()
	generation := s.currentRulesGeneration()
	if hit, ok := s.rulesCache[key]; ok {
		s.mu.Unlock()
		return cloneRules(hit.rules), maps.Clone(hit.sources), nil
	}
	s.mu.Unlock()
	r, err := s.getRules(ctx, generation, user)
	if err != nil {
		return r, nil, err
	}
	sources := map[string]string{}
	if s.options.AccountLayer != nil && user > 0 {
		if layer, ok := s.options.AccountLayer(ctx, user); ok {
			if layer.AutoSelectAudio && layer.AudioLanguage != "" {
				sources["audio"] = layer.Source
			}
			if layer.SubtitleLanguage != "" {
				sources["subtitle"] = layer.Source
			}
			if layer.SubtitleMode != "" {
				sources["subtitle_mode"] = layer.Source
			}
		}
	}
	if _, ok, err := s.storedRules(ctx, generation, user); err != nil {
		return r, nil, err
	} else if ok {
		for _, field := range scopedFields {
			if field == "appearance" && len(r.SubtitleAppearance) == 0 {
				continue
			}
			sources[field] = "profile"
		}
	}
	for _, entry := range []struct{ kind, id string }{{"library", scope.Library}, {"series", scope.Series}, {"device", scope.Device}} {
		if entry.id == "" {
			continue
		}
		stored, e := s.scopedRows(ctx, generation, user, entry.kind, entry.id)
		if e != nil {
			return r, nil, e
		}
		for _, row := range stored {
			field, raw := row.field, row.raw
			switch field {
			case "audio":
				e = json.Unmarshal([]byte(raw), &r.AudioLanguages)
				r.PreferOriginal = false
			case "subtitle":
				e = json.Unmarshal([]byte(raw), &r.SubtitleLanguages)
			case "subtitle_mode":
				e = json.Unmarshal([]byte(raw), &r.SubtitleMode)
			case "appearance":
				r.SubtitleAppearance = append(json.RawMessage(nil), raw...)
			case "bitrate":
				e = json.Unmarshal([]byte(raw), &r.MaxBitrateKbps)
			case "height":
				var quality struct {
					Height  int    `json:"height"`
					Quality string `json:"quality"`
				}
				e = json.Unmarshal([]byte(raw), &quality)
				r.MaxHeight, r.PreferredQuality = quality.Height, quality.Quality
			default:
				e = errors.New("unknown scoped track preference")
			}
			if e != nil {
				return r, nil, e
			}
			sources[field] = entry.kind
		}
	}
	s.mu.Lock()
	if generation == s.rulesGeneration && (s.options.ViewerGeneration == nil || s.options.ViewerGeneration() == s.viewerGeneration) {
		if s.rulesCache == nil {
			s.rulesCache = map[rulesCacheKey]cachedRules{}
		}
		s.rulesCache[key] = cachedRules{rules: cloneRules(r), sources: maps.Clone(sources)}
	}
	s.mu.Unlock()
	return r, sources, nil
}

// LimitBitrate can only tighten an existing client cap; the transcoder still
// applies the independent owner, safety, and remote limits.
var scopedFields = []string{"audio", "subtitle", "subtitle_mode", "appearance", "bitrate", "height"}

func scopedField(field string) bool {
	for _, candidate := range scopedFields {
		if candidate == field {
			return true
		}
	}
	return false
}

func LimitBitrate(existing, preference int) int {
	if preference > 0 && (existing <= 0 || preference < existing) {
		return preference
	}
	return existing
}

type scopedRow struct{ field, raw string }
type scopedLookupKey struct{ kind, id string }

type scopedRead struct {
	rows []scopedRow
	err  error
}

func (s *Service) scopedMemoKey(generation uint64, user int64, kind, id string) string {
	return s.rulesMemoKey("scope:"+kind+":"+id, generation, user)
}

// PreloadScopes loads only overrides for the device, libraries and series
// represented by this page. The indexed lookup also memoizes known absences.
func (s *Service) PreloadScopes(ctx context.Context, user int64, scopes []Scope) error {
	if !reqmemo.Active(ctx) {
		return nil
	}
	seen := map[scopedLookupKey]bool{}
	var keys [][2]string
	for _, scope := range scopes {
		for _, key := range []scopedLookupKey{{"device", scope.Device}, {"library", scope.Library}, {"series", scope.Series}} {
			if key.id != "" && !seen[key] {
				seen[key] = true
				keys = append(keys, [2]string{key.kind, key.id})
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	s.mu.Lock()
	generation := s.currentRulesGeneration()
	s.mu.Unlock()
	encoded, _ := json.Marshal(keys)
	ids := "SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]') FROM json_each(?)"
	if store.DialectOf(s.db) == store.Postgres {
		ids = "SELECT value->>0, value->>1 FROM json_array_elements(CAST(? AS JSON))"
	}
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db),
		`SELECT scope,scope_id,field,value FROM trackprefs_scoped WHERE user_id=? AND (scope,scope_id) IN (`+ids+`)`, user, string(encoded))
	values := make(map[scopedLookupKey][]scopedRow)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var key scopedLookupKey
			var row scopedRow
			if err = rows.Scan(&key.kind, &key.id, &row.field, &row.raw); err != nil {
				break
			}
			values[key] = append(values[key], row)
		}
		if err == nil {
			err = rows.Err()
		}
	}
	for key := range seen {
		_, _ = reqmemo.Do(ctx, s.scopedMemoKey(generation, user, key.kind, key.id), func() (scopedRead, error) {
			return scopedRead{rows: values[key], err: err}, nil
		})
	}
	return err
}

func (s *Service) scopedRows(ctx context.Context, generation uint64, user int64, kind, id string) ([]scopedRow, error) {
	read, err := reqmemo.Do(ctx, s.scopedMemoKey(generation, user, kind, id), func() (scopedRead, error) {
		rows, err := s.loadScopedRows(ctx, generation, user, kind, id)
		return scopedRead{rows: rows}, err
	})
	if err != nil {
		return nil, err
	}
	return read.rows, read.err
}

// loadScopedRows reads one exact scope through the primary key. Pages preload
// the scopes they show (PreloadScopes), so a shelf never reads per item and
// never loads unrelated rules saved for this viewer.
func (s *Service) loadScopedRows(ctx context.Context, generation uint64, user int64, kind, id string) ([]scopedRow, error) {
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), `SELECT field,value FROM trackprefs_scoped
		WHERE user_id=? AND scope=? AND scope_id=?
		AND field IN ('audio','subtitle','subtitle_mode','appearance','bitrate','height')`, user, kind, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []scopedRow
	for rows.Next() {
		var row scopedRow
		if err := rows.Scan(&row.field, &row.raw); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
