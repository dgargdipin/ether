package identify

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// fakeDB is the canned TMDB the corpus searches against. The fake
// searcher mimics a real title search: it returns rows whose title
// shares tokens with the query, so scoring (not the fake) decides.
var fakeDB = []Candidate{
	{IDs: IDs{TMDB: 603, IMDB: "tt0133093"}, Title: "The Matrix", Year: 1999, Kind: "movie"},
	{IDs: IDs{TMDB: 78}, Title: "Blade Runner", Year: 1982, Kind: "movie"},
	{IDs: IDs{TMDB: 335984}, Title: "Blade Runner 2049", Year: 2017, Kind: "movie"},
	{IDs: IDs{TMDB: 27205}, Title: "Inception", Year: 2010, Kind: "movie"},
	{IDs: IDs{TMDB: 129}, Title: "Spirited Away", OriginalTitle: "千と千尋の神隠し", Year: 2001, Kind: "movie"},
	{IDs: IDs{TMDB: 530915}, Title: "1917", Year: 2019, Kind: "movie"},
	{IDs: IDs{TMDB: 999001}, Title: "1942", Year: 1979, Kind: "movie"},
	{IDs: IDs{TMDB: 999002}, Title: "The Movie: Subtitle", AltTitles: []string{"Movie - Subtitle"}, Year: 2020, Kind: "movie"},
	{IDs: IDs{TMDB: 999003}, Title: "Amélie", OriginalTitle: "Le Fabuleux Destin d'Amélie Poulain", Year: 2001, Kind: "movie"},
	{IDs: IDs{TMDB: 1396, TVDB: 81189}, Title: "Breaking Bad", Year: 2008, Kind: "tv"},
	{IDs: IDs{TMDB: 1399}, Title: "Game of Thrones", Year: 2011, Kind: "tv"},
	{IDs: IDs{TMDB: 999101}, Title: "The Daily Show", Year: 1996, Kind: "tv"},
	{IDs: IDs{TMDB: 37854, AniDB: 69}, Title: "One Piece", Year: 1999, Kind: "tv"},
	{IDs: IDs{TMDB: 70523}, Title: "Dark", Year: 2017, Kind: "tv"},
	{IDs: IDs{TMDB: 999102}, Title: "Show Name", Year: 2021, Kind: "tv"},
	{IDs: IDs{TMDB: 999103}, Title: "My Anime", Year: 2022, Kind: "tv"},
}

func fakeSearch(_ context.Context, query string, year int, kind string) ([]Candidate, error) {
	qt := tokenSet(releaseparse.NormalizeTitle(query))
	var out []Candidate
	for _, c := range fakeDB {
		if kind != "" && c.Kind != kind {
			continue
		}
		ct := tokenSet(releaseparse.NormalizeTitle(c.Title))
		hit := false
		for t := range qt {
			if ct[t] {
				hit = true
				break
			}
		}
		if !hit && c.OriginalTitle != "" && releaseparse.NormalizeTitle(c.OriginalTitle) == releaseparse.NormalizeTitle(query) {
			hit = true
		}
		if hit {
			out = append(out, c)
		}
	}
	return out, nil
}

type want struct {
	rel          string
	kind         string
	source       string
	tmdb         int64
	imdb         string
	tvdb         int64
	season       int
	eps          []int
	abs          []int
	airDate      string
	edition      string
	extraType    string
	extraOf      string
	needsLook    bool
	parts        []string
	sidecars     []Sidecar
	sameGroupAs  string
	personalPath []string
}

type row struct {
	name     string
	entries  []string // v: video, s: subtitle, n: nfo, d: disc, o: other
	nfo      map[string]string
	arr      map[string]ArrInfo
	noSearch bool
	mapper   func(IDs, int) (int, int, bool)
	want     []want
}

func runRow(t *testing.T, r row) {
	t.Helper()
	var entries []Entry
	for _, e := range r.entries {
		kind := KindOther
		switch e[:2] {
		case "v:":
			kind = KindVideo
		case "s:":
			kind = KindSubtitle
		case "n:":
			kind = KindNFO
		case "d:":
			kind = KindDisc
		case "t:":
			kind = KindStrm
		}
		entries = append(entries, Entry{RelPath: e[2:], Kind: kind, Size: 1000})
	}
	opts := Options{Arr: r.arr, AbsoluteMapper: r.mapper}
	if !r.noSearch {
		opts.Searcher = SearcherFunc(fakeSearch)
	}
	if r.nfo != nil {
		opts.ReadNFO = func(rel string) ([]byte, error) {
			if txt, ok := r.nfo[rel]; ok {
				return []byte(txt), nil
			}
			return nil, fmt.Errorf("no such nfo %s", rel)
		}
	}
	props, err := Identify(context.Background(), entries, opts)
	if err != nil {
		t.Fatalf("%s: Identify error: %v", r.name, err)
	}
	byRel := map[string]Proposal{}
	for _, p := range props {
		byRel[p.RelPath] = p
	}
	if len(props) != len(r.want) {
		t.Errorf("%s: got %d proposals, want %d: %+v", r.name, len(props), len(r.want), rels(props))
	}
	for _, w := range r.want {
		p, ok := byRel[normalizePath(w.rel)]
		if !ok {
			t.Errorf("%s: missing proposal for %s (have %v)", r.name, w.rel, rels(props))
			continue
		}
		check := func(field string, got, wantv any) {
			if fmt.Sprint(got) != fmt.Sprint(wantv) {
				t.Errorf("%s %s: %s = %v, want %v", r.name, w.rel, field, got, wantv)
			}
		}
		if w.kind != "" {
			check("Kind", p.Kind, w.kind)
		}
		if w.source != "" {
			check("Source", p.Source, w.source)
		}
		check("NeedsLook", p.NeedsLook, w.needsLook)
		if w.eps != nil || w.season != 0 {
			check("Season", p.Season, w.season)
		}
		if w.eps != nil {
			check("Episodes", p.Episodes, w.eps)
		}
		if p.Kind == KindEpisode && p.Source == "parse+search" && r.mapper == nil &&
			(w.eps != nil || w.airDate != "" || w.abs != nil) {
			season, episodes, recognized := ParseEpisodeCoordinates(w.rel, false, len(p.Parts) > 0)
			check("Named coordinates recognized", recognized, w.eps != nil)
			if recognized {
				check("Named season", season, w.season)
				check("Named episodes", episodes, w.eps)
			}
		}
		if w.abs != nil {
			check("Absolute", p.Absolute, w.abs)
		}
		if w.airDate != "" {
			check("AirDate", p.AirDate, w.airDate)
		}
		if w.edition != "" {
			check("Edition", p.Edition, w.edition)
		}
		if w.extraType != "" {
			check("ExtraType", p.ExtraType, w.extraType)
			check("ExtraOf", p.ExtraOf, w.extraOf)
		}
		if w.parts != nil {
			check("Parts", p.Parts, w.parts)
		}
		if w.personalPath != nil {
			check("PersonalPath", p.PersonalPath, w.personalPath)
		}
		if w.tmdb != 0 || w.imdb != "" || w.tvdb != 0 {
			if len(p.Candidates) == 0 {
				t.Errorf("%s %s: no candidates, want tmdb=%d imdb=%s tvdb=%d", r.name, w.rel, w.tmdb, w.imdb, w.tvdb)
			} else {
				if w.tmdb != 0 {
					check("TMDB", p.Candidates[0].IDs.TMDB, w.tmdb)
				}
				if w.imdb != "" {
					check("IMDB", p.Candidates[0].IDs.IMDB, w.imdb)
				}
				if w.tvdb != 0 {
					check("TVDB", p.Candidates[0].IDs.TVDB, w.tvdb)
				}
			}
		}
		if w.sidecars != nil {
			if len(p.Sidecars) != len(w.sidecars) {
				t.Errorf("%s %s: sidecars = %+v, want %+v", r.name, w.rel, p.Sidecars, w.sidecars)
			} else {
				for i, ws := range w.sidecars {
					got := p.Sidecars[i]
					if ws.Language != "" {
						check("Sidecar.Language", got.Language, ws.Language)
					}
					check("Sidecar.Forced", got.Forced, ws.Forced)
					check("Sidecar.SDH", got.SDH, ws.SDH)
					check("Sidecar.Default", got.Default, ws.Default)
				}
			}
		}
		if w.sameGroupAs != "" {
			other := byRel[normalizePath(w.sameGroupAs)]
			if p.VersionGroup == "" || p.VersionGroup != other.VersionGroup {
				t.Errorf("%s: VersionGroup of %s (%q) != %s (%q)", r.name, w.rel, p.VersionGroup, w.sameGroupAs, other.VersionGroup)
			}
		}
	}
}

func rels(props []Proposal) []string {
	var out []string
	for _, p := range props {
		out = append(out, p.RelPath)
	}
	return out
}

func TestCorpus(t *testing.T) {
	rows := corpusRows()
	t.Logf("corpus rows: %d", len(rows))
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) { runRow(t, r) })
	}
}

func corpusRows() []row {
	return []row{
		// ---- Clean movie layouts (Plex/Jellyfin/Radarr naming) ----
		{name: "plex movie folder", entries: []string{"v:The Matrix (1999)/The Matrix (1999).mkv"},
			want: []want{{rel: "The Matrix (1999)/The Matrix (1999).mkv", kind: "movie", source: "parse+search", tmdb: 603}}},
		{name: "radarr quality suffix", entries: []string{"v:The Matrix (1999)/The Matrix (1999) Bluray-2160p.mkv"},
			want: []want{{rel: "The Matrix (1999)/The Matrix (1999) Bluray-2160p.mkv", kind: "movie", tmdb: 603}}},
		{name: "radarr trash naming", entries: []string{"v:The Matrix (1999)/The Matrix (1999) [Remux-2160p][DV HDR10+][TrueHD 7.1].mkv"},
			want: []want{{rel: "The Matrix (1999)/The Matrix (1999) [Remux-2160p][DV HDR10+][TrueHD 7.1].mkv", kind: "movie", tmdb: 603}}},
		{name: "flat movie at root", entries: []string{"v:Inception (2010).mkv"},
			want: []want{{rel: "Inception (2010).mkv", kind: "movie", tmdb: 27205}}},
		{name: "scene movie", entries: []string{"v:The.Matrix.1999.1080p.BluRay.x264-GROUP/The.Matrix.1999.1080p.BluRay.x264-GROUP.mkv"},
			want: []want{{rel: "The.Matrix.1999.1080p.BluRay.x264-GROUP/The.Matrix.1999.1080p.BluRay.x264-GROUP.mkv", kind: "movie", tmdb: 603}}},
		{name: "blade runner 2049 not 1982", entries: []string{"v:Blade Runner 2049 (2017)/Blade Runner 2049 (2017).mkv"},
			want: []want{{rel: "Blade Runner 2049 (2017)/Blade Runner 2049 (2017).mkv", kind: "movie", tmdb: 335984}}},
		{name: "blade runner 1982", entries: []string{"v:Blade Runner (1982)/Blade Runner (1982).mkv"},
			want: []want{{rel: "Blade Runner (1982)/Blade Runner (1982).mkv", kind: "movie", tmdb: 78}}},
		{name: "numeric title 1917", entries: []string{"v:1917 (2019)/1917 (2019).mkv"},
			want: []want{{rel: "1917 (2019)/1917 (2019).mkv", kind: "movie", tmdb: 530915}}},
		{name: "folder 1942 is not a season", entries: []string{"v:1942/1942 (1979).mkv"},
			want: []want{{rel: "1942/1942 (1979).mkv", kind: "movie", tmdb: 999001}}},
		{name: "colon replaced with dash", entries: []string{"v:The Movie - Subtitle (2020)/The Movie - Subtitle (2020).mkv"},
			want: []want{{rel: "The Movie - Subtitle (2020)/The Movie - Subtitle (2020).mkv", kind: "movie", tmdb: 999002}}},
		{name: "colon fullwidth", entries: []string{"v:The Movie： Subtitle (2020)/The Movie： Subtitle (2020).mkv"},
			want: []want{{rel: "The Movie： Subtitle (2020)/The Movie： Subtitle (2020).mkv", kind: "movie", tmdb: 999002}}},
		{name: "windows separators", entries: []string{`v:The Matrix (1999)\The Matrix (1999).mkv`},
			want: []want{{rel: "The Matrix (1999)/The Matrix (1999).mkv", kind: "movie", tmdb: 603}}},
		{name: "nfd accents", entries: []string{"v:Amélie (2001)/Amélie (2001).mkv"},
			want: []want{{rel: "Amélie (2001)/Amélie (2001).mkv", kind: "movie", tmdb: 999003}}},
		{name: "original language title", entries: []string{"v:千と千尋の神隠し (2001)/千と千尋の神隠し (2001).mkv"},
			want: []want{{rel: "千と千尋の神隠し (2001)/千と千尋の神隠し (2001).mkv", kind: "movie", tmdb: 129}}},
		{name: "wrong year needs look", entries: []string{"v:The Matrix (2005)/The Matrix (2005).mkv"},
			want: []want{{rel: "The Matrix (2005)/The Matrix (2005).mkv", kind: "movie", needsLook: true}}},
		{name: "unknown movie needs look not personal", entries: []string{"v:Nonexistent Film (1999)/Nonexistent Film (1999).mkv"},
			want: []want{{rel: "Nonexistent Film (1999)/Nonexistent Film (1999).mkv", kind: "movie", needsLook: true}}},
		{name: "off by one year ok", entries: []string{"v:Inception (2011)/Inception (2011).mkv"},
			want: []want{{rel: "Inception (2011)/Inception (2011).mkv", kind: "movie", tmdb: 27205}}},

		// ---- Versions and editions ----
		{name: "two resolutions one group", entries: []string{
			"v:The Matrix (1999)/The Matrix (1999) - 2160p.mkv",
			"v:The Matrix (1999)/The Matrix (1999) - 1080p.mkv"},
			want: []want{
				{rel: "The Matrix (1999)/The Matrix (1999) - 2160p.mkv", kind: "movie", tmdb: 603},
				{rel: "The Matrix (1999)/The Matrix (1999) - 1080p.mkv", kind: "movie", tmdb: 603, sameGroupAs: "The Matrix (1999)/The Matrix (1999) - 2160p.mkv"}}},
		{name: "edition tag", entries: []string{"v:Blade Runner (1982) {edition-Final Cut}/Blade Runner (1982) {edition-Final Cut}.mkv"},
			want: []want{{rel: "Blade Runner (1982) {edition-Final Cut}/Blade Runner (1982) {edition-Final Cut}.mkv", kind: "movie", tmdb: 78, edition: "Final Cut"}}},
		{name: "edition from name", entries: []string{"v:Blade Runner (1982)/Blade Runner (1982) Director's Cut.mkv"},
			want: []want{{rel: "Blade Runner (1982)/Blade Runner (1982) Director's Cut.mkv", kind: "movie", tmdb: 78, edition: "Director's Cut"}}},
		{name: "editions share extras on title folder", entries: []string{
			"v:Movie (2020)/The Movie - Subtitle (2020) {edition-Extended}.mkv",
			"v:Movie (2020)/Trailers/trailer.mkv"},
			want: []want{
				{rel: "Movie (2020)/The Movie - Subtitle (2020) {edition-Extended}.mkv", kind: "movie", edition: "Extended"},
				{rel: "Movie (2020)/Trailers/trailer.mkv", kind: "extra", extraType: "trailer", extraOf: "Movie (2020)"}}},

		// ---- Episodes ----
		{name: "sonarr default", entries: []string{"v:Breaking Bad/Season 01/Breaking Bad - S01E01 - Pilot.mkv"},
			want: []want{{rel: "Breaking Bad/Season 01/Breaking Bad - S01E01 - Pilot.mkv", kind: "episode", tmdb: 1396, season: 1, eps: []int{1}}}},
		{name: "sonarr numeric episode title", entries: []string{"v:Breaking Bad/Season 01/Breaking Bad - S01E01 - 24 Hours.mkv"},
			want: []want{{rel: "Breaking Bad/Season 01/Breaking Bad - S01E01 - 24 Hours.mkv", kind: "episode", tmdb: 1396, season: 1, eps: []int{1}}}},
		{name: "sonarr bare season folder", entries: []string{"v:Breaking Bad/01/Breaking Bad - S01E02 - Cat's in the Bag.mkv"},
			want: []want{{rel: "Breaking Bad/01/Breaking Bad - S01E02 - Cat's in the Bag.mkv", kind: "episode", tmdb: 1396, season: 1, eps: []int{2}}}},
		{name: "flat show folder", entries: []string{"v:Breaking Bad/Breaking Bad S02E03.mkv"},
			want: []want{{rel: "Breaking Bad/Breaking Bad S02E03.mkv", kind: "episode", tmdb: 1396, season: 2, eps: []int{3}}}},
		{name: "number only file in season folder", entries: []string{"v:Breaking Bad/Season 3/S03E01.mkv"},
			want: []want{{rel: "Breaking Bad/Season 3/S03E01.mkv", kind: "episode", tmdb: 1396, season: 3, eps: []int{1}}}},
		{name: "1x02", entries: []string{"v:Breaking Bad/Breaking Bad 1x02.mkv"},
			want: []want{{rel: "Breaking Bad/Breaking Bad 1x02.mkv", kind: "episode", tmdb: 1396, season: 1, eps: []int{2}}}},
		{name: "multi episode dash e", entries: []string{"v:Breaking Bad/Season 01/Breaking Bad - S01E01-E02.mkv"},
			want: []want{{rel: "Breaking Bad/Season 01/Breaking Bad - S01E01-E02.mkv", kind: "episode", season: 1, eps: []int{1, 2}}}},
		{name: "filename beats directory episode marker", entries: []string{"v:Show S01E01/Show S01E02.mkv"}, noSearch: true,
			want: []want{{rel: "Show S01E01/Show S01E02.mkv", kind: "episode", season: 1, eps: []int{2}, needsLook: true}}},
		{name: "directory-only episode marker", entries: []string{"v:Show Name/Show Name S01E02-E03/video.mkv"}, noSearch: true,
			want: []want{{rel: "Show Name/Show Name S01E02-E03/video.mkv", kind: "episode", season: 1, eps: []int{2, 3}, needsLook: true}}},
		{name: "multi episode joined", entries: []string{"v:Breaking Bad/Season 01/Breaking Bad - S01E01E02.mkv"},
			want: []want{{rel: "Breaking Bad/Season 01/Breaking Bad - S01E01E02.mkv", kind: "episode", season: 1, eps: []int{1, 2}}}},
		{name: "multi episode short range", entries: []string{"v:Breaking Bad/Season 01/Breaking Bad - S01E01-02.mkv"},
			want: []want{{rel: "Breaking Bad/Season 01/Breaking Bad - S01E01-02.mkv", kind: "episode", season: 1, eps: []int{1, 2}}}},
		{name: "multi episode range of three", entries: []string{"v:Show Name/Season 01/Show Name - S01E01-E03.mkv"},
			want: []want{{rel: "Show Name/Season 01/Show Name - S01E01-E03.mkv", kind: "episode", season: 1, eps: []int{1, 2, 3}}}},
		{name: "specials folder", entries: []string{"v:Breaking Bad/Specials/Breaking Bad - S00E01 - BTS.mkv"},
			want: []want{{rel: "Breaking Bad/Specials/Breaking Bad - S00E01 - BTS.mkv", kind: "episode", season: 0, eps: []int{1}}}},
		{name: "season 00 folder", entries: []string{"v:Breaking Bad/Season 00/Breaking Bad - S00E02.mkv"},
			want: []want{{rel: "Breaking Bad/Season 00/Breaking Bad - S00E02.mkv", kind: "episode", season: 0, eps: []int{2}}}},
		{name: "show with year folder", entries: []string{"v:Breaking Bad (2008)/Season 01/Breaking Bad (2008) - S01E01.mkv"},
			want: []want{{rel: "Breaking Bad (2008)/Season 01/Breaking Bad (2008) - S01E01.mkv", kind: "episode", tmdb: 1396, season: 1, eps: []int{1}}}},
		{name: "scene episode", entries: []string{"v:Breaking.Bad.S01E01.1080p.WEB.H264-GRP.mkv"},
			want: []want{{rel: "Breaking.Bad.S01E01.1080p.WEB.H264-GRP.mkv", kind: "episode", tmdb: 1396, season: 1, eps: []int{1}}}},
		{name: "daily show dashed date", entries: []string{"v:The Daily Show/The Daily Show 2024-03-05.mkv"},
			want: []want{{rel: "The Daily Show/The Daily Show 2024-03-05.mkv", kind: "episode", tmdb: 999101, airDate: "2024-03-05"}}},
		{name: "daily show dotted date", entries: []string{"v:The Daily Show/The.Daily.Show.2024.03.05.720p.mkv"},
			want: []want{{rel: "The Daily Show/The.Daily.Show.2024.03.05.720p.mkv", kind: "episode", airDate: "2024-03-05"}}},
		{name: "title year episode clean", entries: []string{"v:Dark (2017)/Dark (2017) - S01E02 - Lies.mkv"},
			want: []want{{rel: "Dark (2017)/Dark (2017) - S01E02 - Lies.mkv", kind: "episode", tmdb: 70523, season: 1, eps: []int{2}}}},

		// ---- Anime ----
		{name: "fansub absolute over 100", entries: []string{"v:One Piece/[Fansub] One Piece - 101 [1080p].mkv"},
			want: []want{{rel: "One Piece/[Fansub] One Piece - 101 [1080p].mkv", kind: "episode", tmdb: 37854, abs: []int{101}}}},
		{name: "fansub absolute 1071 stays absolute", entries: []string{"v:One Piece/[Group] One Piece - 1071 [1080p][HEVC].mkv"},
			want: []want{{rel: "One Piece/[Group] One Piece - 1071 [1080p][HEVC].mkv", kind: "episode", abs: []int{1071}}}},
		{name: "anime absolute with mapper", entries: []string{"v:My Anime/[Sub] My Anime - 25 [720p].mkv"},
			mapper: func(_ IDs, abs int) (int, int, bool) { return 2, abs - 24, true },
			want:   []want{{rel: "My Anime/[Sub] My Anime - 25 [720p].mkv", kind: "episode", tmdb: 999103, season: 2, eps: []int{1}, abs: []int{25}}}},
		{name: "anime with season folder and bare numbers", entries: []string{"v:My Anime/Season 01/[Sub] My Anime - 03.mkv"},
			want: []want{{rel: "My Anime/Season 01/[Sub] My Anime - 03.mkv", kind: "episode", abs: []int{3}}}},

		// ---- ID tags beat search ----
		{name: "tmdb folder tag wrong title", entries: []string{"v:Totally Wrong Name {tmdb-603}/file.mkv"},
			want: []want{{rel: "Totally Wrong Name {tmdb-603}/file.mkv", kind: "movie", source: "tag", tmdb: 603}}},
		{name: "imdb file tag", entries: []string{"v:whatever [imdbid-tt0133093].mkv"},
			want: []want{{rel: "whatever [imdbid-tt0133093].mkv", source: "tag", imdb: "tt0133093"}}},
		{name: "tvdb show folder tag", entries: []string{"v:Some Show {tvdb-81189}/Season 01/Some Show - S01E01.mkv"},
			want: []want{{rel: "Some Show {tvdb-81189}/Season 01/Some Show - S01E01.mkv", kind: "episode", source: "tag", tvdb: 81189, season: 1, eps: []int{1}}}},

		// ---- Arr is authoritative ----
		{name: "arr overrides everything", entries: []string{"v:Random Folder/garbage name.mkv"},
			arr:  map[string]ArrInfo{"Random Folder/garbage name.mkv": {IDs: IDs{TMDB: 603}, Kind: "movie"}},
			want: []want{{rel: "Random Folder/garbage name.mkv", kind: "movie", source: "arr", tmdb: 603}}},
		{name: "arr episode numbers win over name", entries: []string{"v:Show/ep.mkv"},
			arr:  map[string]ArrInfo{"Show/ep.mkv": {IDs: IDs{TVDB: 81189}, Kind: "episode", Season: 4, Episodes: []int{9}}},
			want: []want{{rel: "Show/ep.mkv", kind: "episode", source: "arr", tvdb: 81189, season: 4, eps: []int{9}}}},
		{name: "arr mixed root", entries: []string{"v:arr.mkv", "v:Inception (2010).mkv"},
			arr: map[string]ArrInfo{"arr.mkv": {IDs: IDs{TMDB: 603}, Kind: "movie"}},
			want: []want{
				{rel: "arr.mkv", kind: "movie", source: "arr", tmdb: 603},
				{rel: "Inception (2010).mkv", kind: "movie", source: "parse+search", tmdb: 27205}}},

		// ---- NFO ----
		{name: "movie nfo uniqueid", entries: []string{"v:Odd Name/odd.mkv", "n:Odd Name/movie.nfo"},
			nfo:  map[string]string{"Odd Name/movie.nfo": `<movie><uniqueid type="tmdb" default="true">603</uniqueid></movie>`},
			want: []want{{rel: "Odd Name/odd.mkv", kind: "movie", source: "nfo", tmdb: 603}}},
		{name: "movie nfo url only", entries: []string{"v:Odd Name/odd.mkv", "n:Odd Name/movie.nfo"},
			nfo:  map[string]string{"Odd Name/movie.nfo": `https://www.themoviedb.org/movie/27205-inception`},
			want: []want{{rel: "Odd Name/odd.mkv", source: "nfo", tmdb: 27205}}},
		{name: "stem nfo imdb url", entries: []string{"v:Odd Name/odd.mkv", "n:Odd Name/odd.nfo"},
			nfo:  map[string]string{"Odd Name/odd.nfo": `https://www.imdb.com/title/tt0133093/`},
			want: []want{{rel: "Odd Name/odd.mkv", source: "nfo", imdb: "tt0133093"}}},
		{name: "tvshow nfo", entries: []string{"v:Odd Show/Season 01/eps01e01.mkv", "n:Odd Show/tvshow.nfo"},
			nfo:  map[string]string{"Odd Show/tvshow.nfo": `<tvshow><uniqueid type="tvdb">81189</uniqueid></tvshow>`},
			want: []want{{rel: "Odd Show/Season 01/eps01e01.mkv", kind: "episode", source: "nfo", tvdb: 81189, season: 1, eps: []int{1}}}},
		{name: "episode nfo numbers", entries: []string{"v:Breaking Bad/Season 02/episode.mkv", "n:Breaking Bad/Season 02/episode.nfo", "n:Breaking Bad/tvshow.nfo"},
			nfo: map[string]string{
				"Breaking Bad/tvshow.nfo":            `<tvshow><tmdbid>1396</tmdbid></tvshow>`,
				"Breaking Bad/Season 02/episode.nfo": `<episodedetails><season>2</season><episode>5</episode></episodedetails>`,
			},
			want: []want{{rel: "Breaking Bad/Season 02/episode.mkv", kind: "episode", source: "nfo", tmdb: 1396, season: 2, eps: []int{5}}}},
		{name: "malformed nfo still parsed", entries: []string{"v:Odd/odd.mkv", "n:Odd/movie.nfo"},
			nfo:  map[string]string{"Odd/movie.nfo": "<movie><title>x & y<uniqueid type='imdb'>tt0133093</uniqueid><unclosed>"},
			want: []want{{rel: "Odd/odd.mkv", source: "nfo", imdb: "tt0133093"}}},

		// ---- Extras ----
		{name: "trailer suffix", entries: []string{"v:The Matrix (1999)/The Matrix (1999)-trailer.mkv"},
			want: []want{{rel: "The Matrix (1999)/The Matrix (1999)-trailer.mkv", kind: "extra", extraType: "trailer", extraOf: "The Matrix (1999)"}}},
		{name: "extras folder at root", entries: []string{"v:Trailers/some trailer.mkv"},
			want: []want{{rel: "Trailers/some trailer.mkv", kind: "extra", extraType: "trailer", extraOf: ""}}},

		// ---- Stacked parts and discs ----
		{name: "cd1 cd2", entries: []string{"v:The Matrix (1999)/The Matrix (1999) cd1.avi", "v:The Matrix (1999)/The Matrix (1999) cd2.avi"},
			want: []want{{rel: "The Matrix (1999)/The Matrix (1999) cd1.avi", kind: "movie", tmdb: 603,
				parts: []string{"The Matrix (1999)/The Matrix (1999) cd1.avi", "The Matrix (1999)/The Matrix (1999) cd2.avi"}}}},
		{name: "part1 part2", entries: []string{"v:Movie/Inception (2010).part1.mkv", "v:Movie/Inception (2010).part2.mkv"},
			want: []want{{rel: "Movie/Inception (2010).part1.mkv", kind: "movie", tmdb: 27205,
				parts: []string{"Movie/Inception (2010).part1.mkv", "Movie/Inception (2010).part2.mkv"}}}},
		{name: "lone part 1 stays single", entries: []string{"v:Inception (2010) Part 1.mkv"},
			want: []want{{rel: "Inception (2010) Part 1.mkv", kind: "movie", tmdb: 27205}}},
		{name: "bdmv disc folder", entries: []string{"d:The Matrix (1999)/BDMV"},
			want: []want{{rel: "The Matrix (1999)/BDMV", kind: "movie", tmdb: 603}}},
		{name: "disc folder is the title", entries: []string{"d:Inception (2010)"},
			want: []want{{rel: "Inception (2010)", kind: "movie", tmdb: 27205}}},
		{name: "iso file", entries: []string{"d:The Matrix (1999).iso"},
			want: []want{{rel: "The Matrix (1999).iso", kind: "movie", tmdb: 603}}},

		// ---- Personal ----
		{name: "home video", entries: []string{"v:Family/2023/Birthday party.mp4"},
			want: []want{{rel: "Family/2023/Birthday party.mp4", kind: "personal", personalPath: []string{"Family", "2023"}}}},
		{name: "phone clip", entries: []string{"v:IMG_4021.mov"},
			want: []want{{rel: "IMG_4021.mov", kind: "personal"}}},
		{name: "no searcher movie-ish needs look", entries: []string{"v:The Matrix (1999).mkv"}, noSearch: true,
			want: []want{{rel: "The Matrix (1999).mkv", kind: "movie", needsLook: true}}},

		// ---- More layouts ----
		{name: "jellyfin tmdbid file tag", entries: []string{"v:Movies/Film [tmdbid-27205].mkv"},
			want: []want{{rel: "Movies/Film [tmdbid-27205].mkv", kind: "movie", source: "tag", tmdb: 27205}}},
		{name: "imdbid in movie folder", entries: []string{"v:The Matrix (1999) [imdbid-tt0133093]/The Matrix (1999).mkv"},
			want: []want{{rel: "The Matrix (1999) [imdbid-tt0133093]/The Matrix (1999).mkv", kind: "movie", source: "tag", imdb: "tt0133093"}}},
		{name: "tag and edition together", entries: []string{"v:Film {edition-IMAX} [tmdbid-27205]/Film {edition-IMAX}.mkv"},
			want: []want{{rel: "Film {edition-IMAX} [tmdbid-27205]/Film {edition-IMAX}.mkv", kind: "movie", source: "tag", tmdb: 27205, edition: "IMAX"}}},
		{name: "triple joined episodes", entries: []string{"v:Show Name/Season 01/Show Name - S01E01E02E03.mkv"},
			want: []want{{rel: "Show Name/Season 01/Show Name - S01E01E02E03.mkv", kind: "episode", season: 1, eps: []int{1, 2, 3}}}},
		{name: "daily show guest after date", entries: []string{"v:The Daily Show/The Daily Show 2024-03-05 Jane Guest.mkv"},
			want: []want{{rel: "The Daily Show/The Daily Show 2024-03-05 Jane Guest.mkv", kind: "episode", airDate: "2024-03-05"}}},
		{name: "fansub version suffix", entries: []string{"v:My Anime/[Sub] My Anime - 01v2 [720p].mkv"},
			want: []want{{rel: "My Anime/[Sub] My Anime - 01v2 [720p].mkv", kind: "episode", abs: []int{1}}}},
		{name: "absolute no fansub group big number", entries: []string{"v:One Piece/One Piece - 500.mkv"},
			want: []want{{rel: "One Piece/One Piece - 500.mkv", kind: "episode", abs: []int{500}}}},
		{name: "deeper nesting", entries: []string{"v:Movies/A-C/The Matrix (1999)/The Matrix (1999).mkv"},
			want: []want{{rel: "Movies/A-C/The Matrix (1999)/The Matrix (1999).mkv", kind: "movie", tmdb: 603}}},
		{name: "video_ts disc", entries: []string{"d:Inception (2010)/VIDEO_TS"},
			want: []want{{rel: "Inception (2010)/VIDEO_TS", kind: "movie", tmdb: 27205}}},
		{name: "disc episode", entries: []string{"d:Breaking Bad/Season 01/Breaking Bad - S01E01/BDMV"},
			want: []want{{rel: "Breaking Bad/Season 01/Breaking Bad - S01E01/BDMV", kind: "episode", season: 1, eps: []int{1}}}},
		{name: "strm movie", entries: []string{"t:Inception (2010).strm"},
			want: []want{{rel: "Inception (2010).strm", kind: "movie", tmdb: 27205}}},
		{name: "personal deep", entries: []string{"v:Trips/2022/Japan/Day 3 - market walk.mp4"},
			want: []want{{rel: "Trips/2022/Japan/Day 3 - market walk.mp4", kind: "personal", personalPath: []string{"Trips", "2022", "Japan"}}}},
		{name: "sub hi flag", entries: []string{"v:M/The Matrix (1999).mkv", "s:M/The Matrix (1999).en.hi.srt"},
			want: []want{{rel: "M/The Matrix (1999).mkv", kind: "movie", sidecars: []Sidecar{{Language: "en", SDH: true}}}}},
		{name: "sub no language", entries: []string{"v:M/The Matrix (1999).mkv", "s:M/The Matrix (1999).srt"},
			want: []want{{rel: "M/The Matrix (1999).mkv", kind: "movie", sidecars: []Sidecar{{}}}}},
		{name: "plex label version", entries: []string{
			"v:The Matrix (1999)/The Matrix (1999) - 4K.mkv",
			"v:The Matrix (1999)/The Matrix (1999) - HD.mkv"},
			want: []want{
				{rel: "The Matrix (1999)/The Matrix (1999) - 4K.mkv", kind: "movie", tmdb: 603},
				{rel: "The Matrix (1999)/The Matrix (1999) - HD.mkv", kind: "movie", tmdb: 603, sameGroupAs: "The Matrix (1999)/The Matrix (1999) - 4K.mkv"}}},
		{name: "dotted scene year no parens", entries: []string{"v:Inception.2010.mkv"},
			want: []want{{rel: "Inception.2010.mkv", kind: "movie", tmdb: 27205}}},
		{name: "file season beats folder season", entries: []string{"v:Breaking Bad/Season 01/Breaking Bad - S02E01.mkv"},
			want: []want{{rel: "Breaking Bad/Season 01/Breaking Bad - S02E01.mkv", kind: "episode", season: 2, eps: []int{1}}}},
		{name: "scene proper episode", entries: []string{"v:Breaking.Bad.S03E04.PROPER.720p.HDTV.x264-GRP.mkv"},
			want: []want{{rel: "Breaking.Bad.S03E04.PROPER.720p.HDTV.x264-GRP.mkv", kind: "episode", tmdb: 1396, season: 3, eps: []int{4}}}},
		{name: "episode title with numbers", entries: []string{"v:Show Name/Season 01/Show Name - S01E02 - 2 Fast.mkv"},
			want: []want{{rel: "Show Name/Season 01/Show Name - S01E02 - 2 Fast.mkv", kind: "episode", tmdb: 999102, season: 1, eps: []int{2}}}},
		{name: "blade runner year decoy needs look", entries: []string{"v:Blade Runner (2017)/Blade Runner (2017).mkv"},
			want: []want{{rel: "Blade Runner (2017)/Blade Runner (2017).mkv", kind: "movie", needsLook: true}}},
		{name: "special flat s00", entries: []string{"v:Breaking Bad/Breaking Bad - S00E03.mkv"},
			want: []want{{rel: "Breaking Bad/Breaking Bad - S00E03.mkv", kind: "episode", season: 0, eps: []int{3}}}},
		{name: "arr windows path key", entries: []string{`v:Show\ep.mkv`},
			arr:  map[string]ArrInfo{`Show\ep.mkv`: {IDs: IDs{TVDB: 81189}, Kind: "episode", Season: 1, Episodes: []int{1}}},
			want: []want{{rel: "Show/ep.mkv", kind: "episode", source: "arr", tvdb: 81189, season: 1, eps: []int{1}}}},
		{name: "sonarr quality in episode name", entries: []string{"v:Breaking Bad/Season 01/Breaking Bad - S01E01 - Pilot WEBDL-1080p.mkv"},
			want: []want{{rel: "Breaking Bad/Season 01/Breaking Bad - S01E01 - Pilot WEBDL-1080p.mkv", kind: "episode", tmdb: 1396, season: 1, eps: []int{1}}}},
		{name: "show tag in season folder parent chain", entries: []string{"v:Library/Show Name {tmdb-999102}/Season 01/whatever.mkv"},
			want: []want{{rel: "Library/Show Name {tmdb-999102}/Season 01/whatever.mkv", kind: "episode", source: "tag", tmdb: 999102}}},
		{name: "movie two folders same tmdb one group", entries: []string{
			"v:The Matrix (1999)/The Matrix (1999).mkv",
			"v:Matrix, The (1999)/The Matrix (1999).mkv"},
			want: []want{
				{rel: "The Matrix (1999)/The Matrix (1999).mkv", kind: "movie", tmdb: 603},
				{rel: "Matrix, The (1999)/The Matrix (1999).mkv", kind: "movie", tmdb: 603, sameGroupAs: "The Matrix (1999)/The Matrix (1999).mkv"}}},
		{name: "kodi movie nfo id element", entries: []string{"v:Odd/odd.mkv", "n:Odd/movie.nfo"},
			nfo:  map[string]string{"Odd/movie.nfo": `<movie><id>603</id></movie>`},
			want: []want{{rel: "Odd/odd.mkv", kind: "movie", source: "nfo", tmdb: 603}}},
		{name: "nfo ignored when arr present", entries: []string{"v:Odd/odd.mkv", "n:Odd/movie.nfo"},
			nfo:  map[string]string{"Odd/movie.nfo": `<movie><tmdbid>603</tmdbid></movie>`},
			arr:  map[string]ArrInfo{"Odd/odd.mkv": {IDs: IDs{TMDB: 27205}, Kind: "movie"}},
			want: []want{{rel: "Odd/odd.mkv", kind: "movie", source: "arr", tmdb: 27205}}},
		{name: "tag wins over nfo", entries: []string{"v:Odd {tmdb-27205}/odd.mkv", "n:Odd {tmdb-27205}/movie.nfo"},
			nfo:  map[string]string{"Odd {tmdb-27205}/movie.nfo": `<movie><tmdbid>603</tmdbid></movie>`},
			want: []want{{rel: "Odd {tmdb-27205}/odd.mkv", kind: "movie", source: "tag", tmdb: 27205}}},
		{name: "extras never own movie even with year", entries: []string{"v:The Matrix (1999)/Featurettes/The Matrix (1999) Revisited.mkv"},
			want: []want{{rel: "The Matrix (1999)/Featurettes/The Matrix (1999) Revisited.mkv", kind: "extra", extraType: "featurette", extraOf: "The Matrix (1999)"}}},
		{name: "episode extra suffix in show folder", entries: []string{"v:Breaking Bad/Breaking Bad -trailer.mkv"},
			want: []want{{rel: "Breaking Bad/Breaking Bad -trailer.mkv", kind: "extra", extraType: "trailer", extraOf: "Breaking Bad"}}},
		{name: "10x10 is a movie title not s10e10", entries: []string{"v:1917 (2019)/1917 (2019).mkv", "v:10x10 (2019).mkv"},
			want: []want{
				{rel: "1917 (2019)/1917 (2019).mkv", kind: "movie", tmdb: 530915},
				{rel: "10x10 (2019).mkv", kind: "movie", needsLook: true}}},
		{name: "candidate year disambiguator stripped", entries: []string{"v:Dark/Season 01/Dark - S01E01.mkv"},
			want: []want{{rel: "Dark/Season 01/Dark - S01E01.mkv", kind: "episode", tmdb: 70523, season: 1, eps: []int{1}}}},

		// ---- Mixed folder ----
		{name: "mixed root", entries: []string{
			"v:Inception (2010).mkv",
			"v:Breaking Bad/Season 01/Breaking Bad - S01E01.mkv",
			"v:Home Movies/beach day.mp4"},
			want: []want{
				{rel: "Inception (2010).mkv", kind: "movie", tmdb: 27205},
				{rel: "Breaking Bad/Season 01/Breaking Bad - S01E01.mkv", kind: "episode", tmdb: 1396, season: 1, eps: []int{1}},
				{rel: "Home Movies/beach day.mp4", kind: "personal", personalPath: []string{"Home Movies"}}}},
	}
}

// TestCorpusGenerated covers the long mechanical tails (tag spellings,
// extras folders and suffixes, subtitle name forms, season folder
// forms, part suffixes) as generated rows.
func TestCorpusGenerated(t *testing.T) {
	var rows []row

	for _, tag := range []string{
		"{tmdb-603}", "[tmdbid-603]", "{tmdb=603}", "{TMDB-603}", "[tmdb-603]",
	} {
		rel := "Film " + tag + "/Film " + tag + ".mkv"
		rows = append(rows, row{name: "tag " + tag, entries: []string{"v:" + rel},
			want: []want{{rel: rel, source: "tag", tmdb: 603}}})
	}
	for _, tag := range []string{"{imdb-tt0133093}", "[imdbid-tt0133093]", "{imdb=tt0133093}", "[tt0133093]"} {
		rel := "Film " + tag + ".mkv"
		rows = append(rows, row{name: "tag " + tag, entries: []string{"v:" + rel},
			want: []want{{rel: rel, source: "tag", imdb: "tt0133093"}}})
	}
	for _, tag := range []string{"{tvdb-81189}", "[tvdbid-81189]", "{tvdb=81189}"} {
		rel := "Show " + tag + "/Season 01/Show - S01E01.mkv"
		rows = append(rows, row{name: "tag " + tag, entries: []string{"v:" + rel},
			want: []want{{rel: rel, kind: "episode", source: "tag", tvdb: 81189, season: 1, eps: []int{1}}}})
	}
	rows = append(rows, row{name: "tag anidb", entries: []string{"v:Anime {anidb-69}/ep - 01.mkv"},
		want: []want{{rel: "Anime {anidb-69}/ep - 01.mkv", source: "tag"}}})

	for folder, typ := range map[string]string{
		"Trailers": "trailer", "Featurettes": "featurette", "Behind The Scenes": "behindthescenes",
		"Deleted Scenes": "deleted", "Interviews": "interview", "Scenes": "scene",
		"Shorts": "short", "Other": "other", "Extras": "other",
	} {
		rel := "The Matrix (1999)/" + folder + "/clip.mkv"
		rows = append(rows, row{name: "extras folder " + folder, entries: []string{"v:" + rel},
			want: []want{{rel: rel, kind: "extra", extraType: typ, extraOf: "The Matrix (1999)"}}})
	}
	for _, suf := range []struct{ s, typ string }{
		{"-trailer", "trailer"}, {"-featurette", "featurette"}, {"-behindthescenes", "behindthescenes"},
		{"-deleted", "deleted"}, {"-interview", "interview"}, {"-scene", "scene"},
		{"-short", "short"}, {"-other", "other"},
	} {
		rel := "The Matrix (1999)/The Matrix (1999)" + suf.s + ".mkv"
		rows = append(rows, row{name: "extras suffix " + suf.s, entries: []string{"v:" + rel},
			want: []want{{rel: rel, kind: "extra", extraType: suf.typ, extraOf: "The Matrix (1999)"}}})
	}

	for _, sf := range []struct {
		name string
		lang string
	}{
		{"The Matrix (1999).en.srt", "en"},
		{"The Matrix (1999).eng.srt", "en"},
		{"The Matrix (1999).English.srt", "en"},
		{"The Matrix (1999).pt-BR.srt", "pt-BR"},
		{"The Matrix (1999).zh-Hant.srt", "zh-Hant"},
		{"The Matrix (1999).fr.srt", "fr"},
		{"The Matrix (1999).es.ass", "es"},
	} {
		rows = append(rows, row{name: "sub " + sf.name, entries: []string{
			"v:The Matrix (1999)/The Matrix (1999).mkv", "s:The Matrix (1999)/" + sf.name},
			want: []want{{rel: "The Matrix (1999)/The Matrix (1999).mkv", kind: "movie", tmdb: 603,
				sidecars: []Sidecar{{Language: sf.lang}}}}})
	}
	rows = append(rows,
		row{name: "sub forced", entries: []string{"v:M/The Matrix (1999).mkv", "s:M/The Matrix (1999).en.forced.srt"},
			want: []want{{rel: "M/The Matrix (1999).mkv", kind: "movie", sidecars: []Sidecar{{Language: "en", Forced: true}}}}},
		row{name: "sub sdh", entries: []string{"v:M/The Matrix (1999).mkv", "s:M/The Matrix (1999).en.sdh.srt"},
			want: []want{{rel: "M/The Matrix (1999).mkv", kind: "movie", sidecars: []Sidecar{{Language: "en", SDH: true}}}}},
		row{name: "sub cc is sdh", entries: []string{"v:M/The Matrix (1999).mkv", "s:M/The Matrix (1999).en.cc.srt"},
			want: []want{{rel: "M/The Matrix (1999).mkv", kind: "movie", sidecars: []Sidecar{{Language: "en", SDH: true}}}}},
		row{name: "sub default", entries: []string{"v:M/The Matrix (1999).mkv", "s:M/The Matrix (1999).en.default.srt"},
			want: []want{{rel: "M/The Matrix (1999).mkv", kind: "movie", sidecars: []Sidecar{{Language: "en", Default: true}}}}},
		row{name: "sub idx pair", entries: []string{"v:M/The Matrix (1999).mkv", "s:M/The Matrix (1999).en.sub", "o:M/The Matrix (1999).en.idx"},
			want: []want{{rel: "M/The Matrix (1999).mkv", kind: "movie", sidecars: []Sidecar{{Language: "en"}}}}},
		row{name: "subs folder flat", entries: []string{"v:M/The Matrix (1999).mkv", "s:M/Subs/The Matrix (1999).en.srt"},
			want: []want{{rel: "M/The Matrix (1999).mkv", kind: "movie", sidecars: []Sidecar{{Language: "en"}}}}},
		row{name: "subs folder scene pack", entries: []string{
			"v:Breaking Bad/Season 01/Breaking Bad - S01E01.mkv",
			"s:Breaking Bad/Season 01/Subs/Breaking Bad - S01E01/2_English.srt"},
			want: []want{{rel: "Breaking Bad/Season 01/Breaking Bad - S01E01.mkv", kind: "episode",
				sidecars: []Sidecar{{Language: "en"}}}}},
	)

	for _, sf := range []struct {
		folder string
		season int
	}{
		{"Season 1", 1}, {"Season 01", 1}, {"Season 02", 2}, {"Series 3", 3},
		{"S04", 4}, {"Staffel 5", 5}, {"season 6", 6},
	} {
		rel := fmt.Sprintf("Breaking Bad/%s/Breaking Bad - S%02dE01.mkv", sf.folder, sf.season)
		rows = append(rows, row{name: "season folder " + sf.folder, entries: []string{"v:" + rel},
			want: []want{{rel: rel, kind: "episode", tmdb: 1396, season: sf.season, eps: []int{1}}}})
	}

	for _, pf := range [][2]string{
		{"cd1", "cd2"}, {"CD1", "CD2"}, {"disc1", "disc2"}, {"disk1", "disk2"},
		{"part1", "part2"}, {"pt1", "pt2"}, {"dvd1", "dvd2"},
	} {
		a := "Inception (2010) " + pf[0] + ".mkv"
		b := "Inception (2010) " + pf[1] + ".mkv"
		rows = append(rows, row{name: "parts " + pf[0], entries: []string{"v:" + a, "v:" + b},
			want: []want{{rel: a, kind: "movie", tmdb: 27205, parts: []string{a, b}}}})
	}

	t.Logf("generated corpus rows: %d", len(rows))
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) { runRow(t, r) })
	}
}

func TestNFOVariants(t *testing.T) {
	cases := []struct {
		name string
		nfo  string
		ids  IDs
	}{
		{"uniqueid tmdb", `<movie><uniqueid type="tmdb">603</uniqueid></movie>`, IDs{TMDB: 603}},
		{"uniqueid imdb numeric", `<movie><uniqueid type="imdb">133093</uniqueid></movie>`, IDs{IMDB: "tt0133093"}},
		{"tmdbid element", `<movie><tmdbid>27205</tmdbid></movie>`, IDs{TMDB: 27205}},
		{"imdbid element", `<movie><imdbid>tt0133093</imdbid></movie>`, IDs{IMDB: "tt0133093"}},
		{"id on tvshow is tvdb", `<tvshow><id>81189</id></tvshow>`, IDs{TVDB: 81189}},
		{"id minus one ignored", `<tvshow><id>-1</id></tvshow>`, IDs{}},
		{"tvdb url", `https://thetvdb.com/?tab=series&id=81189`, IDs{TVDB: 81189}},
		{"tmdb url tv", `https://www.themoviedb.org/tv/1396-breaking-bad`, IDs{TMDB: 1396}},
		{"empty", ``, IDs{}},
		{"garbage", `not xml at all <<<`, IDs{}},
	}
	for _, c := range cases {
		d := parseNFO([]byte(c.nfo))
		if d.IDs != c.ids {
			t.Errorf("%s: IDs = %+v, want %+v", c.name, d.IDs, c.ids)
		}
	}
}

func TestTagVariants(t *testing.T) {
	cases := map[string]IDs{
		"Movie {tmdb-603}":                   {TMDB: 603},
		"Movie [tmdbid-603]":                 {TMDB: 603},
		"Movie {tmdb=603}":                   {TMDB: 603},
		"Movie {imdb-tt0133093}":             {IMDB: "tt0133093"},
		"Movie [imdbid-tt0133093]":           {IMDB: "tt0133093"},
		"Show {tvdb-81189}":                  {TVDB: 81189},
		"Show [tvdbid-81189]":                {TVDB: 81189},
		"Anime {anidb-69}":                   {AniDB: 69},
		"Movie (1999)":                       {},
		"Movie {edition-IMAX}":               {},
		"Both {tmdb-603} [imdbid-tt0133093]": {TMDB: 603, IMDB: "tt0133093"},
	}
	for name, want := range cases {
		if got := parseIDTags(name); got != want {
			t.Errorf("parseIDTags(%q) = %+v, want %+v", name, got, want)
		}
	}
	if !strings.Contains(stripTags("Movie {tmdb-603}"), "Movie") || strings.Contains(stripTags("Movie {tmdb-603}"), "603") {
		t.Errorf("stripTags broken: %q", stripTags("Movie {tmdb-603}"))
	}
}

func TestTitleSimilarityEdgeCases(t *testing.T) {
	high := [][2]string{
		{"310 to Yuma", "3:10 to Yuma"},
		{"S W A T", "S.W.A.T."},
		{"Chicago P D", "Chicago P.D."},
		{"Nashville", "Nashville (2012)"},
		{"Big Show", "Big Show (US)"},
		{"The Matrix", "The Matrix"},
	}
	for _, c := range high {
		if got := titleSimilarity(c[0], c[1]); got < 0.99 {
			t.Errorf("titleSimilarity(%q,%q) = %.2f, want ~1", c[0], c[1], got)
		}
	}
	low := [][2]string{
		{"Blade Runner", "Blade Runner 2049"},
		{"Movie", "Movie 2"},
		{"Cats", "Dogs"},
	}
	for _, c := range low {
		if got := titleSimilarity(c[0], c[1]); got > 0.6 {
			t.Errorf("titleSimilarity(%q,%q) = %.2f, want <=0.6", c[0], c[1], got)
		}
	}
}
