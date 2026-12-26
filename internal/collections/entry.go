package collections

import (
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
)

// entry is the compact, in-memory form of one browsable movie, show, or plugin item:
// everything rule evaluation, sorting and title cards need.
type entry struct {
	key          core.RatingKey
	typ          core.MediaType
	contentKind  core.MediaType
	kindLabel    string
	itemRef      core.ItemRef
	libraryID    core.LibraryID
	title        string
	sortTitle    string
	year         int
	released     int64 // unix seconds, 0 = unknown
	displayAdded int64
	catalogAdded int64
	runtime      int // minutes, 0 = unknown
	rating       float64
	votes        int
	pop          float64
	lang         string
	crating      string
	erating      string
	collID       int64
	poster       string
	backdrop     string
	detail       bool

	genres          []string // display names
	genresLC        []string
	countriesLC     []string
	studiosLC       []string
	keywordsLC      []string
	cast            []int64 // sorted
	directors       []int64
	writers         []int64
	crew            []int64
	castNamesLC     []string
	directorNamesLC []string
	writerNamesLC   []string
	crewNamesLC     []string
}

func (e *entry) effectiveKind() core.MediaType {
	if e.contentKind != "" {
		return e.contentKind
	}
	if pluginID, kindKey, _, ok := e.itemRef.Parse(); ok {
		return core.PluginMediaType(pluginID, kindKey)
	}
	return e.typ
}

func (e *entry) enforcementRating() string {
	if e.erating != "" {
		return e.erating
	}
	return contentrating.EffectiveEnforcement("", e.crating, false, e.keywordsLC)
}

func (e *entry) hasPerson(rf ref) bool {
	in := func(xs []int64, id int64) bool {
		if id <= 0 {
			return false
		}
		i := sort.Search(len(xs), func(i int) bool { return xs[i] >= id })
		return i < len(xs) && xs[i] == id
	}
	matchID := func(id int64) bool {
		if id <= 0 {
			return false
		}
		switch rf.Role {
		case "cast":
			return in(e.cast, id)
		case "director":
			return in(e.directors, id)
		case "writer":
			return in(e.writers, id)
		case "crew":
			return in(e.directors, id) || in(e.writers, id) || in(e.crew, id)
		}
		return in(e.cast, id) || in(e.directors, id) || in(e.writers, id) || in(e.crew, id)
	}
	if rf.ID > 0 {
		return matchID(rf.ID)
	}
	if rf.Name == "" {
		return false
	}
	if pid := core.PluginPersonID(rf.Name); pid > 0 && matchID(pid) {
		return true
	}
	want := strings.ToLower(strings.TrimSpace(rf.Name))
	if want == "" {
		return false
	}
	switch rf.Role {
	case "cast":
		return slices.Contains(e.castNamesLC, want)
	case "director":
		return slices.Contains(e.directorNamesLC, want)
	case "writer":
		return slices.Contains(e.writerNamesLC, want)
	case "crew":
		return slices.Contains(e.directorNamesLC, want) || slices.Contains(e.writerNamesLC, want) || slices.Contains(e.crewNamesLC, want)
	}
	return slices.Contains(e.castNamesLC, want) || slices.Contains(e.directorNamesLC, want) || slices.Contains(e.writerNamesLC, want) || slices.Contains(e.crewNamesLC, want)
}

// card converts an entry to a light core.Title for previews.
func (e *entry) card() core.Title {
	t := core.Title{
		Key: e.key, ItemRef: e.itemRef, Type: e.typ, ContentKind: e.contentKind, KindLabel: e.kindLabel, LibraryID: e.libraryID,
		Title: e.title, Year: e.year, Rating: e.rating, VoteCount: e.votes,
		Popularity: e.pop, ContentRating: e.crating, EnforcementRating: e.enforcementRating(), PosterPath: e.poster, BackdropPath: e.backdrop,
		Runtime: time.Duration(e.runtime) * time.Minute, Language: e.lang, Genres: e.genres,
		CollectionID: e.collID, Countries: e.countriesLC, Studios: e.studiosLC, Keywords: e.keywordsLC,
	}
	if e.released != 0 {
		t.Released = time.Unix(e.released, 0).UTC()
	}
	if !e.key.IsPluginKey() {
		switch e.typ {
		case core.TypeMovie, core.TypeShow:
			t.IDs.TMDB = e.key.TMDB()
		}
	}
	return t
}

// entryFromTitle builds an entry from a full title (TMDB results joined to
// the catalogue, titles loaded from the mirror, or projected plugin items).
func entryFromTitle(t core.Title, in *interner, now time.Time) *entry {
	enf := contentrating.EffectiveEnforcement(t.EnforcementRating, t.ContentRating, t.Adult, t.Keywords)
	// An adult flag overrides an inconsistent family certification.
	if t.Adult && contentrating.EnforceLevelOf(enf) <= contentrating.Parental {
		enf = contentrating.UncertifiedAdult
	}
	e := &entry{
		key: t.Key, typ: t.Type, contentKind: t.ContentKind, kindLabel: in.str(t.KindLabel), itemRef: t.ItemRef, libraryID: t.LibraryID,
		title: t.Title, sortTitle: t.SortTitle, year: t.Year,
		runtime: int(t.Runtime / time.Minute), rating: t.Rating, votes: t.VoteCount, pop: t.Popularity,
		lang: in.lower(t.Language), crating: in.str(t.ContentRating), erating: in.str(enf), collID: t.CollectionID,
		poster: t.PosterPath, backdrop: t.BackdropPath,
	}
	if e.poster == "" && t.Type == core.TypeEpisode && t.StillPath != "" {
		e.poster = t.StillPath
	}
	if e.sortTitle == "" {
		e.sortTitle = sortKey(t.Title)
	} else {
		e.sortTitle = catalog.FoldSortTitle(e.sortTitle)
	}
	if e.year == 0 && !t.Released.IsZero() {
		e.year = t.Released.Year()
	}
	if !t.Released.IsZero() {
		e.released = t.Released.Unix()
	}
	e.catalogAdded = t.CatalogAddedAt
	if t.Key.IsPluginKey() {
		e.catalogAdded = t.PluginAddedAt
		e.displayAdded = t.PluginAddedAt
	} else if added := t.DateAdded(now); !added.IsZero() {
		e.displayAdded = added.Unix()
	}
	for _, g := range t.Genres {
		e.genres = append(e.genres, in.str(g))
		e.genresLC = append(e.genresLC, in.lower(g))
	}
	for _, c := range t.Countries {
		e.countriesLC = append(e.countriesLC, in.lower(c))
	}
	for _, s := range t.Studios {
		e.studiosLC = append(e.studiosLC, in.lower(s))
	}
	for _, k := range t.Keywords {
		e.keywordsLC = append(e.keywordsLC, in.lower(k))
	}
	for _, p := range t.Cast {
		if p.TMDB > 0 {
			e.cast = append(e.cast, p.TMDB)
		}
		if n := in.lower(p.Name); n != "" {
			e.castNamesLC = append(e.castNamesLC, n)
		}
	}
	for _, p := range t.Directors {
		if p.TMDB > 0 {
			e.directors = append(e.directors, p.TMDB)
		}
		if n := in.lower(p.Name); n != "" {
			e.directorNamesLC = append(e.directorNamesLC, n)
		}
	}
	for _, p := range t.Writers {
		if p.TMDB > 0 {
			e.writers = append(e.writers, p.TMDB)
		}
		if n := in.lower(p.Name); n != "" {
			e.writerNamesLC = append(e.writerNamesLC, n)
		}
	}
	for _, p := range t.Crew {
		if p.TMDB > 0 {
			e.crew = append(e.crew, p.TMDB)
		}
		if n := in.lower(p.Name); n != "" {
			e.crewNamesLC = append(e.crewNamesLC, n)
		}
	}
	e.detail = len(t.Keywords) > 0 || len(t.Cast) > 0 || t.Runtime > 0
	e.finish()
	return e
}

func (e *entry) finish() {
	for _, xs := range [][]int64{e.cast, e.directors, e.writers, e.crew} {
		sort.Slice(xs, func(i, j int) bool { return xs[i] < xs[j] })
	}
}

func sortKey(s string) string {
	return catalog.SortTitle(s)
}

// interner shares the many repeated strings (genres, studios, languages).
type interner struct{ m map[string]string }

func newInterner() *interner { return &interner{m: map[string]string{}} }

func (in *interner) str(s string) string {
	if s == "" {
		return ""
	}
	if v, ok := in.m[s]; ok {
		return v
	}
	in.m[s] = s
	return s
}

func (in *interner) lower(s string) string { return in.str(strings.ToLower(strings.TrimSpace(s))) }

// snapshot is the titles one evaluation reads: the catalogue titles its
// rules could match (see ruleSnapshot) plus the titles it joined, keyed and
// in popularity order.
type snapshot struct {
	entries map[core.RatingKey]*entry
	order   []*entry // popularity desc, stable
	builtAt time.Time
}

// mergeEntries returns base with add joined: an added entry replaces the
// one with its key in place, and new keys follow base's order.
func mergeEntries(base *snapshot, add []*entry) *snapshot {
	out := &snapshot{entries: make(map[core.RatingKey]*entry, len(base.entries)+len(add)),
		order: make([]*entry, 0, len(base.order)+len(add)), builtAt: base.builtAt}
	for k, e := range base.entries {
		out.entries[k] = e
	}
	replaced := map[core.RatingKey]*entry{}
	for _, e := range add {
		if _, ok := out.entries[e.key]; ok {
			replaced[e.key] = e
		}
		out.entries[e.key] = e
	}
	for _, e := range base.order {
		if r, ok := replaced[e.key]; ok {
			out.order = append(out.order, r)
			continue
		}
		out.order = append(out.order, e)
	}
	for _, e := range add {
		if _, ok := replaced[e.key]; !ok {
			out.order = append(out.order, e)
		}
	}
	return out
}
