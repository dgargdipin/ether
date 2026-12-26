package libraries

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
)

const libraryCols = `sources, id, key, name, source, media_type, plugin_id, kind_key, collection_id, rules, visibility_default, tabs, card_shape, quality_profile, present, present_overrides, sort, hidden, created_at, updated_at, metadata_source, show_specials`

type scanner interface{ Scan(...any) error }

func (s *Service) scanLibrary(sc scanner) (core.Library, error) {
	var lib core.Library
	var id, sort, created, updated int64
	var source, mediaType, rulesJSON, visDefault, tabsJSON, presentJSON, overridesJSON string
	var hidden int
	var showSpecials sql.NullInt64
	var sourcesJSON string
	if err := sc.Scan(&sourcesJSON, &id, &lib.Key, &lib.Name, &source, &mediaType, &lib.PluginID, &lib.KindKey,
		&lib.CollectionID, &rulesJSON, &visDefault, &tabsJSON, &lib.CardShape, &lib.QualityProfile, &presentJSON, &overridesJSON, &sort, &hidden, &created, &updated, &lib.MetadataSource, &showSpecials); err != nil {
		return core.Library{}, err
	}
	lib.ID = core.LibraryID(id)
	lib.Source = core.LibrarySource(source)
	lib.MediaType = core.MediaType(core.NormalizeRuleMediaType(mediaType))
	lib.VisibilityDefault = visDefault
	lib.ShowSpecialsSet = lib.SupportsSeasonRules() && showSpecials.Valid
	lib.ShowSpecials = lib.SupportsSeasonRules() && ((!showSpecials.Valid && s.showSpecialsDefault) || showSpecials.Int64 != 0)
	lib.Sort = int(sort)
	lib.Hidden = hidden != 0
	if created > 0 {
		lib.CreatedAt = time.Unix(created, 0).UTC()
	}
	if updated > 0 {
		lib.UpdatedAt = time.Unix(updated, 0).UTC()
	}
	if rulesJSON != "" && rulesJSON != "[]" {
		var rules []core.LibraryExclusion
		if err := json.Unmarshal([]byte(rulesJSON), &rules); err != nil {
			lib.RulesBroken = true
			rules = nil
			lib.VisibilityDefault = "hide"
		}
		rules = core.NormalizeLibraryRules(rules)
		if len(rules) > 0 {
			lib.Rules = rules
		}
	}
	if lib.Source != core.LibraryPlugin {
		if _, err := libraryfilter.CompilePolicy(lib.Rules, lib.VisibilityDefault); err != nil {
			lib.RulesBroken = true
		}
	}
	if strings.TrimSpace(tabsJSON) != "" {
		var tabs []core.LibraryTab
		if err := json.Unmarshal([]byte(tabsJSON), &tabs); err == nil && len(tabs) > 0 {
			lib.Tabs = tabs
			lib.TabsCustomized = true
		}
	}
	if presentJSON != "" {
		if err := json.Unmarshal([]byte(presentJSON), &lib.Present); err != nil {
			return core.Library{}, err
		}
	}
	if overridesJSON != "" && overridesJSON != "{}" {
		if err := json.Unmarshal([]byte(overridesJSON), &lib.PresentOverrides); err != nil {
			return core.Library{}, err
		}
	}
	if err := json.Unmarshal([]byte(sourcesJSON), &lib.Sources); err != nil {
		return core.Library{}, err
	}
	lib.Sources = defaultSources(lib)
	return lib, nil
}

// insert writes lib (ID already allocated) inside tx and returns it
// with its timestamps set.
func (s *Service) insert(ctx context.Context, tx *sql.Tx, lib core.Library) (core.Library, error) {
	now := s.now()
	lib.CreatedAt, lib.UpdatedAt = now.UTC(), now.UTC()
	rulesJSON := "[]"
	if len(lib.Rules) > 0 {
		b, err := json.Marshal(lib.Rules)
		if err != nil {
			return core.Library{}, err
		}
		rulesJSON = string(b)
	}
	tabsJSON := ""
	if lib.TabsCustomized && len(lib.Tabs) > 0 {
		b, err := json.Marshal(lib.Tabs)
		if err != nil {
			return core.Library{}, err
		}
		tabsJSON = string(b)
	}
	presentJSON, err := json.Marshal(lib.Present)
	if err != nil {
		return core.Library{}, err
	}
	overridesJSON := "{}"
	if !lib.PresentOverrides.IsEmpty() {
		b, err := json.Marshal(lib.PresentOverrides)
		if err != nil {
			return core.Library{}, err
		}
		overridesJSON = string(b)
	}
	hidden := 0
	if lib.Hidden {
		hidden = 1
	}
	sourceData, _ := json.Marshal(defaultSources(lib))
	lib.Sources = defaultSources(lib)
	lib.ShowSpecials = lib.SupportsSeasonRules() && s.showSpecialsDefault
	_, err = tx.ExecContext(ctx, `INSERT INTO libraries(`+libraryCols+`) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)`,
		string(sourceData), int64(lib.ID), lib.Key, lib.Name, string(lib.Source), string(lib.MediaType), lib.PluginID, lib.KindKey,
		lib.CollectionID, rulesJSON, lib.VisibilityDefault, tabsJSON, lib.CardShape, lib.QualityProfile, string(presentJSON), overridesJSON, lib.Sort, hidden, lib.CreatedAt.Unix(), lib.UpdatedAt.Unix(), lib.MetadataSource)
	if err != nil {
		return core.Library{}, err
	}
	return lib, nil
}

// setColumn is the one-column owner edit shared by Rename, SetSort,
// SetHidden and SetPresent. col is a literal from this package, never
// caller input.
func (s *Service) setColumn(ctx context.Context, id core.LibraryID, col string, value any) error {
	res, err := s.db.ExecContext(ctx, `UPDATE libraries SET `+col+`=?, updated_at=? WHERE id=?`, value, s.now().Unix(), int64(id))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return core.ErrNotFound
	}
	s.changed()
	if debuggate.Enabled(ctx, s.log) {
		s.log.DebugContext(ctx, "libraries: updated setting", "library_id", id, "column", col)
	}
	return nil
}

// keyTaken reports whether slug key already names a library in tx.
func keyTaken(ctx context.Context, tx *sql.Tx, key string) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM libraries WHERE key = ?`, key).Scan(&n)
	return n > 0, err
}

// freeKey returns base, or base-2, base-3, …: the first slug no
// library uses yet.
func freeKey(ctx context.Context, tx *sql.Tx, base string) (string, error) {
	key := base
	for i := 2; ; i++ {
		taken, err := keyTaken(ctx, tx, key)
		if err != nil {
			return "", err
		}
		if !taken {
			return key, nil
		}
		key = base + "-" + itoa(i)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

// slugify turns a display name into an immutable library key:
// lower-case letters and digits joined by single dashes. An empty
// result (a name with no letters or digits at all) is invalid.
func slugify(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
		default:
			dash = true
		}
	}
	return b.String()
}
