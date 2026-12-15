package stremio

import (
	"encoding/json"
	"math"
	"math/big"
	"strconv"
	"strings"
)

// ParseCatalogRef reads an external identity from a catalog id: "tt…" or
// "imdb:tt…" → IMDb; "tmdb:550", "tmdb:movie:550" → TMDB; "tvdb:N" → TVDB.
// Series ids may carry ":season:episode"; the show id leads.
func ParseCatalogRef(id string) (imdb string, tmdb, tvdb int64) {
	id = strings.TrimSpace(id)
	lower := strings.ToLower(id)
	if first, _, _ := strings.Cut(lower, ":"); strings.HasPrefix(first, "tt") {
		return IMDbID(first), 0, 0
	}
	if rest, ok := strings.CutPrefix(lower, "imdb:"); ok {
		return IMDbID(strings.SplitN(rest, ":", 2)[0]), 0, 0
	}
	num := func(rest string) int64 {
		for _, p := range strings.Split(rest, ":") {
			if n, err := strconv.ParseInt(p, 10, 64); err == nil && n > 0 {
				return n
			}
			if p != "movie" && p != "series" && p != "tv" && p != "show" {
				return 0
			}
		}
		return 0
	}
	if rest, ok := strings.CutPrefix(lower, "tmdb:"); ok {
		return "", num(rest), 0
	}
	if rest, ok := strings.CutPrefix(lower, "tmdb-"); ok {
		return "", num(rest), 0
	}
	if rest, ok := strings.CutPrefix(lower, "tvdb:"); ok {
		return "", 0, num(rest)
	}
	if rest, ok := strings.CutPrefix(lower, "tvdb-"); ok {
		return "", 0, num(rest)
	}
	return "", 0, 0
}

func parseMetaNumericID(v any, prefix string) int64 {
	switch val := v.(type) {
	case float64:
		if val > 0 && val < 1<<63 && math.Trunc(val) == val {
			return int64(val)
		}
	case int64:
		if val > 0 {
			return val
		}
	case int:
		if val > 0 {
			return int64(val)
		}
	case json.Number:
		if n, err := val.Int64(); err == nil {
			if n > 0 {
				return n
			}
			return 0
		}
		// Keep the original decimal precision when a number uses a fraction
		// or exponent. Bound the work before converting to a rational.
		if len(val) <= 128 {
			if f, err := val.Float64(); err == nil && f >= 1 && f <= 1<<63 {
				if n, ok := new(big.Rat).SetString(string(val)); ok && n.IsInt() && n.Num().IsInt64() {
					return n.Num().Int64()
				}
			}
		}
	case string:
		s := strings.TrimSpace(val)
		if prefix != "" {
			lower := strings.ToLower(s)
			if rest, ok := strings.CutPrefix(lower, prefix+":"); ok {
				s = rest
			} else if rest, ok := strings.CutPrefix(lower, prefix+"-"); ok {
				s = rest
			}
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// MetaIdentity keeps the add-on lookup key separate from provider identities.
type MetaIdentity struct {
	ID, Type, IMDb                           string
	TMDB, TVDB                               int64
	IMDbConflict, TMDBConflict, TVDBConflict bool
}

// MetadataType maps add-on movie and show aliases to their metadata route type.
func MetadataType(typ string) string {
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case TypeMovie:
		return TypeMovie
	case TypeSeries, TypeTV, "show":
		return TypeSeries
	default:
		return ""
	}
}

// Identity resolves each provider independently. Conflicting standard
// fields leave that provider unresolved. AIOMetadata extension aliases
// supply a value only when the standard fields provide no valid evidence.
func (m MetaPreview) Identity() MetaIdentity {
	imdb, tmdb, tvdb := ParseCatalogRef(m.ID)
	out := MetaIdentity{ID: m.ID, Type: MetadataType(m.Type)}
	out.IMDb, out.IMDbConflict = agree("", imdb, IMDbID(m.IMDbID), IMDbID(m.IMDbIDAlt))
	out.TMDB, out.TMDBConflict = agree(0, tmdb, parseMetaNumericID(m.TMDBID, "tmdb"), parseMetaNumericID(m.TMDBIDAlt, "tmdb"),
		parseMetaNumericID(m.MovieDBID, "tmdb"))
	out.TVDB, out.TVDBConflict = agree(0, tvdb, parseMetaNumericID(m.TVDBID, "tvdb"), parseMetaNumericID(m.TVDBIDAlt, "tvdb"))
	if out.IMDb == "" && !out.IMDbConflict {
		out.IMDb = IMDbID(m.AIOIMDbID)
	}
	if out.TMDB == 0 && !out.TMDBConflict {
		out.TMDB = parseMetaNumericID(m.AIOTMDBID, "tmdb")
	}
	if out.TVDB == 0 && !out.TVDBConflict {
		out.TVDB = parseMetaNumericID(m.AIOTVDBID, "tvdb")
	}
	return out
}

func agree[T comparable](empty T, candidates ...T) (T, bool) {
	value := empty
	for _, candidate := range candidates {
		if candidate == empty {
			continue
		}
		if value != empty && value != candidate {
			return empty, true
		}
		value = candidate
	}
	return value, false
}

// Ref returns the resolved provider IDs for a catalogue item.
func (m MetaPreview) Ref() (imdb string, tmdb, tvdb int64) {
	id := m.Identity()
	return id.IMDb, id.TMDB, id.TVDB
}

// Rating returns the optional IMDb rating when the add-on supplied a finite number.
func (m MetaPreview) Rating() float64 {
	var rating float64
	var err error
	switch value := m.IMDBRating.(type) {
	case float64:
		rating = value
	case json.Number:
		rating, err = value.Float64()
	case string:
		rating, err = strconv.ParseFloat(strings.TrimSpace(value), 64)
	}
	if err != nil || math.IsInf(rating, 0) || math.IsNaN(rating) {
		return 0
	}
	return rating
}

// ParseReleaseYear returns a four-digit year explicitly supplied by the add-on.
func ParseReleaseYear(value any) int {
	year := parseMetaNumericID(value, "")
	if year < 1000 || year > 9999 {
		return 0
	}
	return int(year)
}
