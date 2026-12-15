// Package namematch defines the name forms shared by person search and ranking.
package namematch

import (
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const joiners = "-'’‘.‐‑"

var substitutions = []struct{ from, to string }{
	{"ł", "l"}, {"ø", "o"}, {"đ", "d"}, {"ð", "d"},
	{"ß", "ss"}, {"æ", "ae"}, {"œ", "oe"},
}

var transliterate = func() *strings.Replacer {
	var pairs []string
	for _, pair := range substitutions {
		pairs = append(pairs, pair.from, pair.to)
	}
	return strings.NewReplacer(pairs...)
}()

type Terms struct {
	Split   []string
	Compact []string
	Joined  string
}

func Fold(name string) string {
	folded := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, norm.NFD.String(name))
	return transliterate.Replace(folded)
}

func Parse(name string) Terms {
	folded := Fold(name)
	split := strings.FieldsFunc(folded, isBoundary)
	terms := Terms{Split: split, Joined: strings.Join(split, "")}
	if strings.ContainsAny(folded, joiners) {
		compact := strings.Map(func(r rune) rune {
			if strings.ContainsRune(joiners, r) {
				return -1
			}
			return r
		}, folded)
		if words := strings.FieldsFunc(compact, isBoundary); !slices.Equal(words, split) {
			terms.Compact = words
		}
	}
	return terms
}

func isBoundary(r rune) bool {
	return !(unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.Is(unicode.Co, r))
}

func (t Terms) Exact(other Terms) bool {
	return t.Joined != "" && t.Joined == other.Joined
}

// IndexText stores the full-name key first, followed by the searchable tokens.
func (t Terms) IndexText() string {
	return t.Joined + " " + strings.Join(t.Split, " ") + " " + strings.Join(t.Compact, " ")
}

// MatchesPrefix checks the same forms used for indexed retrieval.
func (t Terms) MatchesPrefix(other Terms) bool {
	if t.Exact(other) || (len(t.Split) > 1 && strings.HasPrefix(other.Joined, t.Joined)) {
		return true
	}
	for _, query := range [][]string{t.Split, t.Compact} {
		for _, name := range [][]string{other.Split, other.Compact} {
			if MatchWords(query, name, true) {
				return true
			}
		}
	}
	return false
}

// MatchWords assigns each query word a distinct matching name word.
func MatchWords(query, name []string, prefix bool) bool {
	if len(query) == 0 || len(query) > len(name) || len(name) > 32 {
		return false
	}
	var used uint32
	for _, term := range query {
		found := false
		for i, word := range name {
			if used&(1<<i) == 0 && (word == term || (prefix && strings.HasPrefix(word, term))) {
				used |= 1 << i
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
