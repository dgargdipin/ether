package releasehealth

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/braedonsaunders/ether/internal/core"
)

func shortKey(prefix, value string) string {
	sum := sha256.Sum256([]byte(value))
	return prefix + ":" + hex.EncodeToString(sum[:16])
}

func postDate(r core.Release) time.Time {
	if !r.UsenetDate.IsZero() {
		return r.UsenetDate
	}
	return r.PubDate
}

const placeholderWD1 = "wd1:00000000000000000000000000000000"

func releaseKey(key string) bool {
	return key != placeholderWD1 && (validKey(key, "wd1", 16) || validKey(key, "nh1", 20) || validKey(key, "nd1", 16))
}

func canonicalName(name string) string {
	name = cases.Lower(language.Und).String(name)
	name = strings.Join(strings.FieldsFunc(name, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(`<>:"/\|?*`, r) || r == '.'
	}), ".")
	return strings.Trim(strings.TrimSuffix(name, ".nzb"), ".")
}

// selectedUsenetData reports whether the checked descriptor serves a
// selection within a release. Search fingerprints describe the original post.
func selectedUsenetData(r core.Release) bool {
	t := r.Target
	return r.HasExplicitFileTarget() || t != nil &&
		((r.Info.FullSeason || len(r.Info.Episodes) > 1 || len(r.Info.AbsoluteEpisodes) > 1) && t.Episode > 0 ||
			t.AllowNonVideo || len(t.MovieTitles)+len(t.WantedLanguages) > 0)
}

func searchKeys(r core.Release, adjacent bool) []string {
	var keys []string
	date := postDate(r)
	poster := cases.Lower(language.Und).String(strings.TrimSpace(r.Poster))
	size := r.Size
	if r.EnclosureLength > 0 {
		size = r.EnclosureLength
	}
	if size > 0 && size <= (1<<53)-1 && (poster != "" || !date.IsZero()) {
		var day int64
		if !date.IsZero() {
			seconds := date.Unix()
			day = seconds / 86400
			if seconds%86400 < 0 {
				day--
			}
		}
		keys = append(keys, shortKey("wd1", strconv.FormatInt(size, 10)+"|"+poster+"|"+strconv.FormatInt(day, 10)))
	}
	if name := canonicalName(r.Name); name != "" && !date.IsZero() {
		day := date.UTC()
		keys = append(keys, shortKey("nd1", name+"|"+day.Format(time.DateOnly)))
		if adjacent {
			for _, offset := range []int{-1, 1} {
				keys = append(keys, shortKey("nd1", name+"|"+day.AddDate(0, 0, offset).Format(time.DateOnly)))
			}
		}
	}
	return keys
}

// contentKey hashes the sorted, unique, decoded IDs in the event payload.
func contentKey(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	h := sha1.New() // Wire protocol identity, not a security primitive.
	for _, id := range ids {
		_, _ = h.Write([]byte(id))
		_, _ = h.Write([]byte{'\n'})
	}
	return "nh1:" + hex.EncodeToString(h.Sum(nil))
}
