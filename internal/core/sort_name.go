package core

import (
	"strings"
	"unicode"
)

// sortNameKey folds a client's bound into the sort-title collation. A bound
// is not a title: a leading article and surrounding spaces stay, as
// Jellyfin compares it ("batman " is the word, not every "batman…").
func sortNameKey(s string) string {
	word := strings.TrimSpace(s)
	if word == "" {
		return ""
	}
	at := strings.Index(s, word)
	return s[:at] + FoldSortTitle(word) + s[at+len(word):]
}

// SortNameBounds folds and intersects the client's alphabet jump bounds.
// Both catalogue tables and projected plugin titles use this ordering.
func SortNameBounds(f Filter) (lower, upper string, bounded, none bool) {
	atLeast := func(lo string) {
		bounded = true
		if lo > lower {
			lower = lo
		}
	}
	below := func(hi string) {
		bounded = true
		if upper == "" || hi < upper {
			upper = hi
		}
	}
	prefix := func(p string) {
		atLeast(p)
		if hi, ok := prefixEnd(p); ok {
			below(hi)
		}
	}
	// Plex's buckets: '#' sorts before 'a', '~' from '{' (past 'z'), and a
	// letter is its own prefix, exactly as jumpBucketSQL counts them.
	if fc := strings.TrimSpace(f.FirstCharacter); fc != "" {
		switch {
		case fc == "#" || fc == "0":
			below("a")
		case fc == "~" || fc == "…":
			atLeast("{")
		case len(fc) == 1 && ((fc[0] >= 'a' && fc[0] <= 'z') || (fc[0] >= 'A' && fc[0] <= 'Z')):
			prefix(strings.ToLower(fc))
		}
	}
	// Jellyfin skips blank bounds; NameLessThan=A is its "#" bucket.
	if p := sortNameKey(f.NameStartsWith); p != "" {
		prefix(p)
	}
	if v := sortNameKey(f.NameStartsWithOrGreater); v != "" {
		atLeast(v)
	}
	if v := sortNameKey(f.NameLessThan); v != "" {
		below(v)
	}
	return lower, upper, bounded, upper != "" && lower >= upper
}

// prefixEnd is the least string above every string that starts with p: p
// with its last code point raised by one. UTF-8 keeps code point order
// byte-wise, so the result stays valid text either engine can bind.
func prefixEnd(p string) (string, bool) {
	rs := []rune(p)
	for i := len(rs) - 1; i >= 0; i-- {
		r := rs[i] + 1
		if r == 0xD800 {
			r = 0xE000 // past the surrogates, which are not text
		}
		if r <= unicode.MaxRune {
			rs[i] = r
			return string(rs[:i+1]), true
		}
	}
	return "", false
}
