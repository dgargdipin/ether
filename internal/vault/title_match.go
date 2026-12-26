package vault

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// TitleBinding identifies the movie or series independently of the descriptor
// key and the episode coordinates covered by that descriptor.
type TitleBinding struct {
	Key  core.RatingKey
	Type core.MediaType
	IDs  core.IDs
}

func BindingForSearch(req core.SearchRequest) TitleBinding {
	typ := req.Type
	if typ == core.TypeEpisode || req.Episode > 0 {
		typ = core.TypeShow
	} else if typ == "" {
		typ = core.TypeMovie
	}
	return TitleBinding{Key: req.ArrTitleKey, Type: typ, IDs: req.IDs}
}

const episodic = "(season<>0 OR episode<>0 OR EXISTS (SELECT 1 FROM vault_members m WHERE m.key=vault_releases.key AND m.episode>0))"

// matchBinding supplies indexed candidates for both lookup and rematch. A
// populated catalogue key takes precedence. Legacy rows fall back to provider
// IDs, then to compatible names and years where the caller permits it.
func matchBinding(b TitleBinding, name string, year int, rematch bool) (string, []any) {
	var lookups, compatible []string
	var args, compatibilityArgs []any
	if b.Key != 0 {
		lookups = append(lookups, "SELECT key FROM vault_releases WHERE catalog_key=?")
		args = append(args, b.Key)
	}
	for _, id := range []struct {
		col   string
		value any
		empty any
	}{
		{"tmdb", b.IDs.TMDB, int64(0)},
		{"tvdb", b.IDs.TVDB, int64(0)},
		{"imdb", strings.ToLower(strings.TrimSpace(b.IDs.IMDB)), ""},
	} {
		if id.value == id.empty {
			continue
		}
		lookups = append(lookups, "SELECT key FROM vault_releases WHERE "+id.col+"=?")
		args = append(args, id.value)
		compatible = append(compatible, "("+id.col+"=? OR "+id.col+"=?)")
		compatibilityArgs = append(compatibilityArgs, id.empty, id.value)
	}
	if name != "" && (!rematch || (b.IDs.TMDB == 0 && year > 0)) {
		text := "SELECT key FROM vault_releases WHERE title_key=?"
		args = append(args, name)
		if rematch {
			text += " AND owner_match=1 AND tmdb=0 AND tvdb=0 AND imdb=''"
		}
		if year != 0 {
			if b.Type == core.TypeShow && !rematch {
				text += " AND (owner_match=0 OR year=0 OR year=?)"
			} else {
				text += " AND year=?"
			}
			args = append(args, year)
		}
		lookups = append(lookups, text)
	}
	if len(lookups) == 0 {
		return "1=0", nil
	}
	where := "key IN (" + strings.Join(lookups, " UNION ALL ") + ") AND NOT (" + pluginNZBKeyFilter + ")"
	if b.Key != 0 {
		compatible = append([]string{"catalog_key=0"}, compatible...)
		where += " AND (catalog_key=? OR (" + strings.Join(compatible, " AND ") + "))"
		args = append(args, b.Key)
	} else if len(compatible) > 0 {
		where += " AND " + strings.Join(compatible, " AND ")
	}
	args = append(args, compatibilityArgs...)
	numbering := "NOT " + episodic
	if b.Type == core.TypeShow {
		numbering = episodic
	}
	args = append(args, b.Type)
	return where + " AND (title_type=? OR (title_type='' AND " + numbering + "))", args
}

// RekeyTitle changes bindings in the caller's transaction. Automatic
// catalogue aliases may move a binding's key, while owner identity fields
// remain controlled by the owner.
func RekeyTitle(ctx context.Context, tx *sql.Tx, old, next *core.Title, explicit bool) error {
	b := TitleBinding{Key: old.Key, Type: old.Type, IDs: old.IDs}
	name := ""
	if explicit {
		name = releaseparse.NormalizeTitle(old.Title)
	}
	where, args := matchBinding(b, name, old.Year, true)
	set := "catalog_key=?, title_type=?, tmdb=?, tvdb=?, imdb=?, title_key=?, year=?, owner_match=1"
	values := []any{next.Key, next.Type, next.IDs.TMDB, next.IDs.TVDB, strings.ToLower(strings.TrimSpace(next.IDs.IMDB)), releaseparse.NormalizeTitle(next.Title), next.Year}
	if !explicit {
		set = "catalog_key=?"
		if err := rekeyVaultParts(ctx, tx, "UPDATE vault_releases SET "+set+" WHERE owner_match=1 AND "+where, append([]any{next.Key}, args...)...); err != nil {
			return err
		}
		set = "catalog_key=?, title_type=?, tmdb=?, tvdb=?, imdb=?, title_key=?, year=?"
		where = "owner_match=0 AND " + where
	}
	return rekeyVaultParts(ctx, tx, "UPDATE vault_releases SET "+set+" WHERE "+where, append(values, args...)...)
}

func rekeyVaultParts(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	rows, err := tx.QueryContext(ctx, query+" RETURNING key", args...)
	if err != nil {
		return err
	}
	keys, err := readVaultPartKeys(rows)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err := publishVaultParts(ctx, tx, key, true); err != nil {
			return err
		}
	}
	return nil
}
