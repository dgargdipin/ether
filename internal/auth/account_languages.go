package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

const (
	accountLanguagesVersion = 14
	addLanguageInheritance  = `ALTER TABLE auth_users ADD COLUMN inherits_languages INTEGER NOT NULL DEFAULT 1`
	createLanguageFallback  = `CREATE TABLE auth_language_fallback (id INTEGER PRIMARY KEY, languages TEXT NOT NULL)`
	seedLanguageFallback    = `INSERT INTO auth_language_fallback(id,languages) VALUES(1,'["en"]')`
	createLanguageDefaults  = `CREATE VIEW auth_language_defaults AS SELECT languages FROM auth_language_fallback WHERE id=1`
)

func init() {
	// Keep the seed in the registered SQL so logical restore can recognize
	// a freshly migrated store. Auth migrations have no dependency on trackprefs.
	store.Register("auth", accountLanguagesVersion, addLanguageInheritance+"; "+createLanguageFallback+
		"; "+seedLanguageFallback+"; "+createLanguageDefaults)
	store.RegisterApply("auth", accountLanguagesVersion, func(ctx context.Context, tx *sql.Tx) error {
		for _, statement := range []string{addLanguageInheritance, createLanguageFallback, seedLanguageFallback, createLanguageDefaults} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		if language, ok := ctx.Value(migrationLanguageKey{}).(string); ok {
			_, err := setAccountLanguageFallback(ctx, tx, language)
			return err
		}
		return nil
	})
}

type migrationLanguageKey struct{}

// WithAccountLanguage supplies the catalogue language during database upgrades.
func WithAccountLanguage(ctx context.Context, language string) context.Context {
	return context.WithValue(ctx, migrationLanguageKey{}, language)
}

func fallbackLanguageJSON(language string) string {
	tag, ok := langtag.ParseBCP47(language)
	if !ok || tag.Primary == "und" {
		tag, _ = langtag.ParseBCP47(config.Defaults("").Catalog.Language)
	}
	return viewerLanguagesJSON([]string{tag.Primary})
}

// SetAccountLanguageFallback also handles stores opened before shared catalogue
// settings were available, such as a node joining an existing cluster.
func SetAccountLanguageFallback(ctx context.Context, db *sql.DB, language string) (bool, error) {
	return setAccountLanguageFallback(ctx, db, language)
}

func setAccountLanguageFallback(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, language string) (bool, error) {
	languages := fallbackLanguageJSON(language)
	// Every start sets the fallback; an unchanged one writes nothing.
	var current string
	err := q.QueryRowContext(ctx, `SELECT languages FROM auth_language_fallback WHERE id=1`).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && current == languages) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	res, err := q.ExecContext(ctx, `UPDATE auth_language_fallback SET languages=? WHERE id=1 AND languages<>?`, languages, languages)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n != 0, err
}

// InsertAccountSQL is the common account insertion statement. The caller owns
// conflict policy, membership checks, and any accompanying identity writes.
func InsertAccountSQL(columns, values, suffix string) string {
	return `INSERT INTO auth_users (` + columns + `) VALUES (` + values + `) ` + suffix
}

// SyncTrackLanguages mirrors the current saved lists. Read the rule under the
// viewer lock so delayed save or reset callbacks cannot restore older lists.
func (s *Service) SyncTrackLanguages(ctx context.Context, user int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE auth_users SET updated_at=updated_at WHERE id=? AND active=1`, user); err != nil {
		return err
	}
	rules, err := loadTrackLanguageRules(ctx, tx, user)
	if err != nil {
		return err
	}
	var changed bool
	if rules == nil {
		if _, err := tx.ExecContext(ctx, `UPDATE auth_users SET inherits_languages=1,
			audio_languages='[]', subtitle_languages='[]', updated_at=?
			WHERE id=? AND active=1 AND (inherits_languages<>1 OR audio_languages<>'[]' OR subtitle_languages<>'[]')`, s.o.Now().Unix(), user); err != nil {
			return err
		}
		// Removing a personal rule can enable inheritance even when the
		// account already stores empty lists and the marker is unchanged.
		changed = true
	} else {
		changed, err = s.WriteTrackLanguages(ctx, tx, user, rules.AudioLanguages, rules.SubtitleLanguages)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if changed {
		s.gen.Add(1)
		err := s.refreshViewer(context.WithoutCancel(ctx), user)
		s.notify("")
		return err
	}
	return nil
}

func loadTrackLanguageRules(ctx context.Context, tx *sql.Tx, user int64) (*trackprefs.Rules, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT rules FROM trackprefs_rules WHERE user_id=?`, user).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rules trackprefs.Rules
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return nil, err
	}
	return &rules, nil
}

// mirrorMergedTrackLanguages keeps the target account in sync if the merge
// moved its source's rules or kept the target's existing rules.
func (s *Service) mirrorMergedTrackLanguages(ctx context.Context, tx *sql.Tx, user int64) error {
	rules, err := loadTrackLanguageRules(ctx, tx, user)
	if err != nil || rules == nil {
		return err
	}
	_, err = s.UpdateViewerLanguagesInTransaction(ctx, tx, user, rules.AudioLanguages, rules.SubtitleLanguages)
	return err
}

// inheritedViewerLanguages resolves each shared list independently. The
// catalogue language supplies a default where the shared list is empty.
func inheritedViewerLanguages(fallback, sharedRules string) (audio, subtitles []string) {
	var shared struct {
		AudioLanguages    []string `json:"audioLanguages"`
		SubtitleLanguages []string `json:"subtitleLanguages"`
	}
	if json.Unmarshal([]byte(sharedRules), &shared) == nil {
		audio, subtitles = shared.AudioLanguages, shared.SubtitleLanguages
	}
	if len(audio) == 0 {
		_ = json.Unmarshal([]byte(fallback), &audio)
	}
	if len(subtitles) == 0 {
		_ = json.Unmarshal([]byte(fallback), &subtitles)
	}
	return audio, subtitles
}

// PersonalAudioLanguages exposes the account's own audio layer to trackprefs.
// Inherited account mirrors would otherwise override frontend account layers.
func (s *Service) PersonalAudioLanguages(user int64) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if r := s.users[user]; r != nil && r.Active && !r.inheritsLanguages {
		return append([]string(nil), r.AudioLanguages...)
	}
	return nil
}
