// Package identify matches local media files to catalogue identities.
//
// It is pure: the caller supplies a directory listing plus callbacks for
// reading .nfo text and searching TMDB, and gets one Proposal per video
// or disc. It does no database, network or filesystem access of its own.
//
// Identity order, per file: Arr IDs (authoritative, no matching at all),
// then ID tags in names, then .nfo IDs, then name parsing plus a scored
// search. Anything that looks like a movie or episode but scores below
// ConfidenceBar is NeedsLook with the top candidates; anything with no
// movie or TV signals at all is a personal item.
package identify

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"golang.org/x/text/unicode/norm"
)

// ConfidenceBar is the score at or above which a parse+search match is
// accepted without a human look. With the scoring in score.go an exact
// title plus exact year scores 1.0, an exact title with no year 0.925,
// and a one-word-different title (a sequel or a same-name remake with a
// wrong year) lands at or below 0.78, so 0.80 keeps the corpus's clean
// matches in and its near-misses in Needs a look. Ties within 0.05 of
// the top score also force Needs a look regardless of the bar.
const ConfidenceBar = 0.80

// MaxNFOBytes bounds how much of an .nfo file identify will inspect.
// Callers implementing Options.ReadNFO should limit reads to at most
// MaxNFOBytes (for example with io.LimitReader).
const MaxNFOBytes = 1 << 20

// Kind mirrors the scan package's entry kinds so identify stays
// independent of scan; wave 2 adapts between them.
type Kind uint8

const (
	KindOther Kind = iota
	KindVideo
	KindSubtitle
	KindNFO
	KindImage
	KindDisc // a BDMV/VIDEO_TS folder or an .iso file
	KindStrm
)

// Entry is one listed file (or disc folder). RelPath is relative to the
// library root; either separator is accepted and it is normalised to
// slashes and NFC before use.
type Entry struct {
	RelPath string
	Size    int64
	Kind    Kind
	// ModTime is the file's stored change time, when known. A file
	// cannot belong to a title first released after it, so it breaks
	// same-name ties; zero disables that evidence.
	ModTime time.Time
}

// IDs are external database ids. Zero means unknown.
type IDs struct {
	TMDB  int64
	IMDB  string
	TVDB  int64
	AniDB int64
}

func (i IDs) empty() bool { return i.TMDB == 0 && i.IMDB == "" && i.TVDB == 0 && i.AniDB == 0 }

func (i *IDs) merge(o IDs) {
	if i.TMDB == 0 {
		i.TMDB = o.TMDB
	}
	if i.IMDB == "" {
		i.IMDB = o.IMDB
	}
	if i.TVDB == 0 {
		i.TVDB = o.TVDB
	}
	if i.AniDB == 0 {
		i.AniDB = o.AniDB
	}
}

// EpisodeCoordinate keeps the season attached to its episode number.
type EpisodeCoordinate struct {
	Season  int
	Episode int
}

// ArrInfo is the identity Sonarr/Radarr assert for a managed file.
type ArrInfo struct {
	IDs         IDs
	Kind        string // "movie" or "episode"
	Coordinates []EpisodeCoordinate
	Season      int   // for callers supplying a single season
	Episodes    []int // for callers supplying a single season
	Absolute    []int
	AirDate     string // YYYY-MM-DD
	File        *ArrFile
}

// ArrFile holds the facts supplied by a mapped Arr snapshot.
type ArrFile struct {
	Key          string
	Size         int64
	Info         core.MediaInfo
	PreviousPath string
	DiskRelPath  string
}

type arrAssignment struct {
	IDs         IDs
	Kind        string
	Coordinates []EpisodeCoordinate
	Season      int
	Absolute    []int
	AirDate     string
}

func (a ArrInfo) assignment() arrAssignment {
	coords := slices.Clone(a.Coordinates)
	if len(coords) == 0 {
		for _, episode := range a.Episodes {
			coords = append(coords, EpisodeCoordinate{Season: a.Season, Episode: episode})
		}
	}
	coords = slices.DeleteFunc(coords, func(ep EpisodeCoordinate) bool {
		return ep.Season < 0 || ep.Episode <= 0
	})
	slices.SortFunc(coords, func(a, b EpisodeCoordinate) int {
		if a.Season != b.Season {
			return cmp.Compare(a.Season, b.Season)
		}
		return cmp.Compare(a.Episode, b.Episode)
	})
	coords = slices.Compact(coords)
	season := a.Season
	if len(coords) > 0 {
		season = 0
	} else {
		coords = nil
	}
	ids := a.IDs
	ids.IMDB = strings.TrimSpace(ids.IMDB)
	return arrAssignment{IDs: ids, Kind: a.Kind, Coordinates: coords, Season: season, Absolute: a.Absolute, AirDate: a.AirDate}
}

func (a arrAssignment) evidence() string {
	// All fields are plain strings, integers or slices of those types.
	data, _ := json.Marshal(a)
	return string(data)
}

// Evidence is the normalized assignment stored with the file's match.
func (a ArrInfo) Evidence() string {
	return a.assignment().evidence()
}

// Candidate is one possible identity, best first in a Proposal.
type Candidate struct {
	IDs           IDs
	Title         string
	OriginalTitle string
	AltTitles     []string
	Year          int
	Kind          string // "movie" or "tv"
	Score         float64
}

// Searcher is the injected TMDB search. kind is "movie", "tv", or ""
// for either. It returns candidates in any order; identify scores them.
type Searcher interface {
	Search(ctx context.Context, query string, year int, kind string) ([]Candidate, error)
}

// EpisodeChecker reports whether a candidate show really has a season
// and episode. known is false when the checker cannot tell (no TMDB id,
// lookup failed); unknown is never counted for or against a candidate.
// Implementations should cache per show and season.
type EpisodeChecker func(ctx context.Context, ids IDs, season, episode int) (exists, known bool)

// SearcherFunc adapts a plain function to Searcher.
type SearcherFunc func(ctx context.Context, query string, year int, kind string) ([]Candidate, error)

func (f SearcherFunc) Search(ctx context.Context, query string, year int, kind string) ([]Candidate, error) {
	return f(ctx, query, year, kind)
}

// Options carries the callbacks and per-file facts Identify needs.
type Options struct {
	// PersonalOnly collects companions without rematching or grouping home videos.
	PersonalOnly bool
	// RefreshMatch decides whether to resolve title evidence after collecting
	// companions. Nil resolves every item, as in a folder preview.
	RefreshMatch func(rel, evidence, arrEvidence string) bool
	// OnMatchError allows scans to store companions and retry title resolution.
	// A nil callback preserves Identify's usual error behavior.
	OnMatchError func(rel string, err error)
	// Arr maps a normalised relpath to its Arr-asserted identity.
	Arr map[string]ArrInfo
	// ReadNFO returns the text of an .nfo entry by relpath.
	// Implementations should bound reads to MaxNFOBytes.
	ReadNFO func(relPath string) ([]byte, error)
	// Searcher may be nil; without it parse-only items that look like
	// movies or episodes come back NeedsLook with no candidates.
	Searcher Searcher
	// EpisodeChecker, when set, breaks same-name show ties with
	// season and episode existence (see score.go). May be nil.
	EpisodeChecker EpisodeChecker
	// AbsoluteMapper converts an anime absolute episode number to a
	// season and episode for the identified show. May be nil, in which
	// case absolute numbers are reported as-is and never folded into
	// seasons.
	AbsoluteMapper func(ids IDs, absolute int) (season, episode int, ok bool)
}

// Sidecar is a subtitle file attached to a video.
type Sidecar struct {
	RelPath  string
	Language string // BCP 47 primary tag, e.g. "en", "pt-BR", "zh-Hant"; "" if unknown
	Forced   bool
	SDH      bool
	Default  bool
}

// ProposalKind values for Proposal.Kind.
const (
	KindMovie    = "movie"
	KindEpisode  = "episode"
	KindExtra    = "extra"
	KindPersonal = "personal"
)

// Proposal is the identification of one video, disc, or stacked set.
type Proposal struct {
	RelPath        string
	Kind           string // KindMovie, KindEpisode, KindExtra, KindPersonal
	Title          string // parsed title (show title for episodes)
	Year           int
	Candidates     []Candidate // best first, at most 3
	Confidence     float64     // 0..1
	NeedsLook      bool
	Source         string // "arr", "tag", "nfo", "parse+search", "none"
	ArrEvidence    string
	MatchEvidence  string
	CompanionsOnly bool
	RetryMatch     bool

	Season   int // -1 when not an episode or unknown
	Episodes []int
	Absolute []int
	AirDate  string // YYYY-MM-DD for date-named daily episodes

	Edition      string
	VersionGroup string // files of the same movie in one folder share this

	ExtraType string // trailer, featurette, behindthescenes, deleted, interview, scene, short, other
	ExtraOf   string // relpath of the owning title folder ("" = the root)

	Parts    []string // stacked parts in order, including RelPath when stacked
	Sidecars []Sidecar

	PersonalPath []string // folder chain, set for personal items
}

// Identify runs the full pipeline over one root's entries and returns
// one Proposal per video, disc or stacked set, sorted by RelPath.
func Identify(ctx context.Context, entries []Entry, opts Options) ([]Proposal, error) {
	idx := newIndex(entries, opts)
	items := idx.collectItems()
	out := make([]Proposal, 0, len(items))
	for _, it := range items {
		p, err := idx.identifyItem(ctx, it)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RelPath < out[j].RelPath })
	return out, nil
}

// normalizePath converts separators to slashes and folds to NFC so a
// macOS NFD name and its NFC twin are the same path.
func normalizePath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "./")
	return norm.NFC.String(p)
}

func splitPath(p string) []string {
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

func dirOf(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i]
	}
	return ""
}

func baseOf(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// stemOf drops the final extension of a file name.
func stemOf(name string) string {
	if i := strings.LastIndex(name, "."); i > 0 {
		return name[:i]
	}
	return name
}

func extOf(name string) string {
	if i := strings.LastIndex(name, "."); i > 0 {
		return strings.ToLower(name[i+1:])
	}
	return ""
}
