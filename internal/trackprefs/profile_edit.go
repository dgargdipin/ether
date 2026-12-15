package trackprefs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/braedonsaunders/ether/internal/reqmemo"
)

var ErrTrackEditConflict = errors.New("concurrent track preference write")
var ErrInvalidTrackEdit = errors.New("invalid track preference edit")

type TrackEdit struct {
	Patch             ScopedRules
	PreserveLanguages bool
	PreserveMode      bool
	PreserveQuality   bool
	ClearField        string
}

func mergeFirstLanguage(current, incoming []string) []string {
	if len(incoming) == 1 && len(current) > 0 && current[0] == incoming[0] {
		return current
	}
	return incoming
}

// WriteTrackEdit runs within the active viewer's preference transaction.
// The viewer lock serializes Silo edits, and the rules CAS also detects writers
// that use the shared rules service directly.
func (s *Service) WriteTrackEdit(ctx context.Context, tx *sql.Tx, user int64, scope, id string, edit TrackEdit, fallback Rules) (Rules, error) {
	if scope != "profile" {
		return Rules{}, writeScopedEdit(ctx, tx, user, scope, id, edit, fallback)
	}
	var old string
	err := tx.QueryRowContext(ctx, `SELECT rules FROM trackprefs_rules WHERE user_id=?`, user).Scan(&old)
	exists := err == nil
	rules := fallback
	if exists {
		rules = Default()
		err = json.Unmarshal([]byte(old), &rules)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return rules, err
	}
	patch := mergeTrackEdit(rules, edit)
	if patch.AudioLanguages != nil {
		rules.AudioLanguages = *patch.AudioLanguages
	}
	if patch.SubtitleLanguages != nil {
		rules.SubtitleLanguages = *patch.SubtitleLanguages
	}
	if patch.SubtitleMode != nil {
		rules.SubtitleMode = *patch.SubtitleMode
	}
	if patch.SubtitleAppearance != nil {
		rules.SubtitleAppearance = *patch.SubtitleAppearance
	}
	if patch.MaxBitrateKbps != nil {
		rules.MaxBitrateKbps = *patch.MaxBitrateKbps
	}
	if patch.MaxHeight != nil {
		rules.MaxHeight = *patch.MaxHeight
		rules.PreferredQuality = *patch.PreferredQuality
	}
	rules.canonicalizeLanguages()
	if err := rules.Validate(); err != nil {
		return rules, fmt.Errorf("%w: %v", ErrInvalidTrackEdit, err)
	}
	data, err := json.Marshal(rules)
	if err != nil {
		return rules, err
	}
	var result sql.Result
	if exists {
		result, err = tx.ExecContext(ctx, `UPDATE trackprefs_rules SET rules=? WHERE user_id=? AND rules=?`, string(data), user, old)
	} else {
		result, err = tx.ExecContext(ctx, `INSERT INTO trackprefs_rules(user_id,rules) VALUES(?,?) ON CONFLICT(user_id) DO NOTHING`, user, string(data))
	}
	if err != nil {
		return rules, err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		err = ErrTrackEditConflict
	}
	return rules, err
}

func mergeTrackEdit(current Rules, edit TrackEdit) ScopedRules {
	p := edit.Patch
	if edit.PreserveLanguages {
		if p.AudioLanguages != nil {
			langs := mergeFirstLanguage(canonicalLanguages(current.AudioLanguages), canonicalLanguages(*p.AudioLanguages))
			p.AudioLanguages = &langs
		}
		if p.SubtitleLanguages != nil {
			langs := mergeFirstLanguage(canonicalLanguages(current.SubtitleLanguages), canonicalLanguages(*p.SubtitleLanguages))
			p.SubtitleLanguages = &langs
		}
	}
	if edit.PreserveMode && p.SubtitleMode != nil && *p.SubtitleMode == "foreign-only" && current.SubtitleMode == "forced-only" {
		p.SubtitleMode = &current.SubtitleMode
	}
	if edit.PreserveQuality && p.MaxHeight != nil && *p.MaxHeight == current.MaxHeight {
		p.MaxHeight, p.PreferredQuality = nil, nil
	}
	return p
}

func writeScopedEdit(ctx context.Context, tx *sql.Tx, user int64, scope, id string, edit TrackEdit, current Rules) error {
	if edit.ClearField != "" {
		if !scopedField(edit.ClearField) {
			return ErrInvalidTrackEdit
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM trackprefs_scoped WHERE user_id=? AND scope=? AND scope_id=? AND field=?`, user, scope, id, edit.ClearField)
		return err
	}
	if edit.PreserveLanguages || edit.PreserveMode {
		rows, err := tx.QueryContext(ctx, `SELECT field,value FROM trackprefs_scoped WHERE user_id=? AND scope=? AND scope_id=? AND field IN ('audio','subtitle','subtitle_mode')`, user, scope, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var field, raw string
			if err := rows.Scan(&field, &raw); err != nil {
				return err
			}
			switch field {
			case "audio":
				err = json.Unmarshal([]byte(raw), &current.AudioLanguages)
			case "subtitle":
				err = json.Unmarshal([]byte(raw), &current.SubtitleLanguages)
			case "subtitle_mode":
				err = json.Unmarshal([]byte(raw), &current.SubtitleMode)
			}
			if err != nil {
				return err
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	p := mergeTrackEdit(current, edit)
	return putScoped(ctx, tx, user, scope, id, p)
}

// InvalidateTrackEdit publishes the committed change to subsequent readers.
func (s *Service) InvalidateTrackEdit(ctx context.Context) {
	s.forgetRules()
	reqmemo.ForgetPrefix(ctx, "trackprefs:")
}
