// Package animemap maps TMDB and TVDB titles to the anime databases (Kitsu,
// MyAnimeList, AniList, AniDB) whose ids anime-only Stremio addons and SeaDex
// look titles up by.
//
// The primary mapping is Fribb/anime-lists on GitHub, supplemented by
// Anime-Lists/anime-lists (XML) and anime-offline-database (JSON) to fill
// missing IDs and unmapped titles/seasons ("Fribb wins, others fill gaps").
// Datasets are read lazily at runtime only when needed; Ether ships no copy.
// All inputs are untrusted: downloads are size- and time-bounded, failures
// back off, and any ambiguity yields no mapping rather than a guess.
package animemap

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// Default dataset URLs read when Options.URL is empty.
const (
	DefaultURL                = "https://raw.githubusercontent.com/Fribb/anime-lists/master/anime-list-mini.json"
	DefaultAnimeListsURL      = "https://raw.githubusercontent.com/Anime-Lists/anime-lists/master/anime-list-full.xml"
	DefaultOfflineDatabaseURL = "https://github.com/manami-project/anime-offline-database/releases/latest/download/anime-offline-database-minified.json"
)

// Databases an anime addon or ranking source may look titles up by.
const (
	Kitsu   = "kitsu"
	MAL     = "mal"
	AniList = "anilist"
	AniDB   = "anidb"
)

const (
	defaultMaxBytes = 96 << 20 // anime-offline-database-minified.json is ~60 MiB
	defaultTimeout  = 90 * time.Second
	defaultTTL      = 24 * time.Hour
	failureBackoff  = time.Hour
)

var allDatabases = []string{Kitsu, MAL, AniList, AniDB}

// ErrUnavailable reports that the dataset could not be loaded (or is
// backing off after a failure). Callers treat it as "no mapping".
var ErrUnavailable = errors.New("animemap: anime id mapping unavailable")

// Options configure a Service.
type Options struct {
	URL                string       // "" = DefaultURL
	AnimeListsURL      string       // "" = DefaultAnimeListsURL when URL is ""
	OfflineDatabaseURL string       // "" = DefaultOfflineDatabaseURL when URL is ""
	CacheDir           string       // "" = memory cache only
	Client             *http.Client // nil = a public-only safefetch client
	Logger             *slog.Logger
	Now                func() time.Time
	TTL                time.Duration // 0 = 24h
	MaxBytes           int64         // 0 = 96 MiB
	Timeout            time.Duration // 0 = 90s
}

// Service loads the datasets lazily and answers lookups from memory (backed
// by an optional durable cache in Options.CacheDir).
type Service struct {
	opts Options

	mu              sync.Mutex
	idx             atomic.Pointer[index]
	feeds           [feedCount]feedState
	legacy          bool
	diskChecked     bool
	loading         chan struct{}
	keepLoad        flight.Group[struct{}, *index]
	keepDiskChecked bool      // owned by the sole Keep loader
	keepRetry       time.Time // owned by the sole Keep loader
}

// New returns a Service; nothing is fetched until the first lookup.
func New(opts Options) *Service {
	if opts.URL == "" {
		opts.URL = DefaultURL
		if opts.AnimeListsURL == "" {
			opts.AnimeListsURL = DefaultAnimeListsURL
		}
		if opts.OfflineDatabaseURL == "" {
			opts.OfflineDatabaseURL = DefaultOfflineDatabaseURL
		}
	}
	if opts.Client == nil {
		opts.Client = (&safefetch.Guard{}).Client(egress.Client(egress.CapMetadata, 0))
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.TTL <= 0 {
		opts.TTL = defaultTTL
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = defaultMaxBytes
	}
	if opts.Timeout <= 0 {
		opts.Timeout = defaultTimeout
	}
	return &Service{opts: opts}
}

// entry is one anime database entry (a season, cour, film or special).
type entry = Entry

// Entry describes one anime mapping in the selected provider order. Cached entries are read-only.
type Entry struct {
	recordID     int              // links the TMDB and TVDB copies within one merged index
	Names        []string         `json:"names,omitempty"`
	EpisodeCount int              `json:"episodeCount,omitempty"`
	IDs          map[string]int64 `json:"ids"`
	Kind         string           `json:"kind,omitempty"`       // TV, ONA, OVA, MOVIE, SPECIAL
	Season       int              `json:"season"`               // TMDB (or TVDB in tvdbShows) season; -1 when none
	Offset       int              `json:"offset,omitempty"`     // episodes before the entry's first episode
	TVDBSeason   int              `json:"tvdbSeason"`           // TVDB season; -1 when none or non-numeric
	TVDBOffset   int              `json:"tvdbOffset,omitempty"` // TVDB episodes before the entry's first episode
	Fribb        bool             `json:"fribb,omitempty"`      // true when authoritative from Fribb
}

type index struct {
	keepChecked atomic.Bool  // This complete generation was checked by a Keep lookup.
	usableState atomic.Int32 // keepUsable: 0 unknown, 1 dated with primary mappings, 2 not
	asOf        time.Time    // oldest successful contribution, independent of retry backoff
	generation  uint64
	titles      map[animeTitleKey]animeTitle
	shows       map[int64][]entry  // TMDB tv id
	movies      map[int64][]entry  // TMDB movie id
	tvdbShows   map[int64][]entry  // TVDB show id (Season/Offset hold TVDB numbering)
	imdbMovies  map[string][]entry // lower-case tt... IMDb id for films
}

// providerCoordinates keeps optional coordinates attached to their series IDs.
type providerCoordinates struct {
	seriesIDs []int64
	season    int // -1 represents explicit absolute numbering when hasSeason is set
	hasSeason bool
	offset    int
	hasOffset bool
}

func (c providerCoordinates) indexedSeason() int {
	if !c.hasSeason {
		return -1
	}
	return c.season
}

func (c *providerCoordinates) fillMissing(other providerCoordinates) {
	if len(other.seriesIDs) == 0 {
		return
	}
	for _, id := range c.seriesIDs {
		if !slices.Contains(other.seriesIDs, id) {
			return
		}
	}
	if len(c.seriesIDs) == 0 {
		c.seriesIDs = other.seriesIDs
	}
	if other.hasSeason {
		if c.hasSeason && c.season != other.season {
			return
		}
		c.season, c.hasSeason = other.season, true
	}
	if !c.hasOffset && other.hasOffset {
		c.offset, c.hasOffset = other.offset, true
	}
}

// rawRecord is an intermediate dataset entry prior to multi-source merging.
type rawRecord struct {
	names      []string
	episodes   int
	ids        map[string]int64
	kind       string
	tmdb       providerCoordinates
	tmdbMovies []int64
	tvdb       providerCoordinates
	imdb       []string
	fribb      bool
}

// rawEntry is the part of a Fribb dataset entry Ether reads. Numbers may come
// as numbers or numeric strings; TMDB movie ids as a number or a list;
// TVDB seasons may be non-numeric strings (such as "a"), which are ignored
// except when explicitly marking absolute whole-series numbering.
type rawEntry struct {
	Type    string          `json:"type"`
	Kitsu   json.Number     `json:"kitsu_id"`
	MAL     json.Number     `json:"mal_id"`
	AniList json.Number     `json:"anilist_id"`
	AniDB   json.Number     `json:"anidb_id"`
	TMDB    json.RawMessage `json:"themoviedb_id"`
	TVDB    json.RawMessage `json:"tvdb_id"`
	IMDB    json.RawMessage `json:"imdb_id"`
	Season  struct {
		TMDB json.RawMessage `json:"tmdb"`
		TVDB json.RawMessage `json:"tvdb"`
	} `json:"season"`
	Offset struct {
		TMDB json.RawMessage `json:"tmdb"`
		TVDB json.RawMessage `json:"tvdb"`
	} `json:"episode_offset"`
}

// setNumbers decodes optional season and offset values from either feed format.
func (c *providerCoordinates) setNumbers(season, offset string, allowAbsolute bool) {
	if v, err := strconv.Atoi(strings.TrimSpace(season)); err == nil && v >= 0 {
		c.season, c.hasSeason = v, true
	} else if allowAbsolute && strings.EqualFold(strings.TrimSpace(season), "a") {
		c.season, c.hasSeason = -1, true
	}
	if v, err := strconv.Atoi(strings.TrimSpace(offset)); err == nil && v >= 0 {
		c.offset, c.hasOffset = v, true
	}
}

// coordinateText unwraps quoted JSON values before applying the coordinate rules.
func coordinateText(raw json.RawMessage) string {
	if len(raw) > 0 && raw[0] == '"' {
		var value string
		if json.Unmarshal(raw, &value) == nil {
			return value
		}
	}
	return string(raw)
}

func parseFribbRecords(r io.Reader) ([]*rawRecord, error) {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return nil, fmt.Errorf("animemap: dataset is not a JSON array")
	}
	var out []*rawRecord
	for dec.More() {
		var raw rawEntry
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("animemap: bad dataset entry: %w", err)
		}
		ids := map[string]int64{}
		for db, n := range map[string]json.Number{Kitsu: raw.Kitsu, MAL: raw.MAL, AniList: raw.AniList, AniDB: raw.AniDB} {
			if v, err := strconv.ParseInt(n.String(), 10, 64); err == nil && v > 0 {
				ids[db] = v
			}
		}
		if len(ids) == 0 {
			continue
		}
		rec := &rawRecord{
			ids:   ids,
			kind:  strings.ToUpper(strings.TrimSpace(raw.Type)),
			fribb: true,
		}
		if len(raw.TMDB) > 0 {
			var tmdb struct {
				TV    json.RawMessage `json:"tv"`
				Movie json.RawMessage `json:"movie"`
			}
			if json.Unmarshal(raw.TMDB, &tmdb) == nil {
				rec.tmdb.seriesIDs = numbers(tmdb.TV)
				rec.tmdbMovies = numbers(tmdb.Movie)
			}
		}
		rec.tvdb.seriesIDs = numbers(raw.TVDB)
		rec.imdb = imdbList(raw.IMDB)
		rec.tmdb.setNumbers(coordinateText(raw.Season.TMDB), coordinateText(raw.Offset.TMDB), false)
		rec.tvdb.setNumbers(coordinateText(raw.Season.TVDB), coordinateText(raw.Offset.TVDB), true)
		out = append(out, rec)
	}
	if err := finishJSON(dec, ']'); err != nil {
		return nil, err
	}
	return out, nil
}

func finishJSON(dec *json.Decoder, end json.Delim) error {
	if tok, err := dec.Token(); err != nil || tok != end {
		return errors.New("animemap: incomplete JSON dataset")
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("animemap: trailing data after JSON dataset")
	}
	return nil
}

// parseAnimeListsRecords streams Anime-Lists/anime-lists XML (<anime-list><anime .../>).
func parseAnimeListsRecords(r io.Reader) ([]*rawRecord, error) {
	dec := xml.NewDecoder(r)
	sawRoot, closedRoot := false, false
	var out []*rawRecord
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("animemap: bad anime-lists XML: %w", err)
		}
		switch token := tok.(type) {
		case xml.EndElement:
			closedRoot = true
		case xml.CharData:
			if (!sawRoot || closedRoot) && strings.TrimSpace(string(token)) != "" {
				return nil, errors.New("animemap: text outside anime-lists XML root")
			}
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if closedRoot {
			return nil, errors.New("animemap: extra anime-lists XML root")
		}
		if !sawRoot {
			if se.Name.Local != "anime-list" {
				return nil, fmt.Errorf("animemap: anime-lists XML root is %q, want anime-list", se.Name.Local)
			}
			sawRoot = true
			continue
		}
		if se.Name.Local != "anime" {
			if err := dec.Skip(); err != nil {
				return nil, fmt.Errorf("animemap: bad anime-lists XML element: %w", err)
			}
			continue
		}
		var anidbStr, tvdbStr, tvdbSeasonStr, tvdbOffsetStr, tmdbTVStr, tmdbSeasonStr, tmdbOffsetStr, tmdbMovieStr, imdbStr string
		for _, attr := range se.Attr {
			switch attr.Name.Local {
			case "anidbid":
				anidbStr = attr.Value
			case "tvdbid":
				tvdbStr = attr.Value
			case "defaulttvdbseason":
				tvdbSeasonStr = attr.Value
			case "episodeoffset":
				tvdbOffsetStr = attr.Value
			case "tmdbtv":
				tmdbTVStr = attr.Value
			case "tmdbseason":
				tmdbSeasonStr = attr.Value
			case "tmdboffset":
				tmdbOffsetStr = attr.Value
			case "tmdbid":
				tmdbMovieStr = attr.Value
			case "imdbid":
				imdbStr = attr.Value
			}
		}
		var body struct {
			Name string `xml:"name"`
		}
		if err := dec.DecodeElement(&body, &se); err != nil {
			return nil, fmt.Errorf("animemap: bad anime-lists XML anime entry: %w", err)
		}
		anidb, err := strconv.ParseInt(strings.TrimSpace(anidbStr), 10, 64)
		if err != nil || anidb <= 0 {
			continue
		}
		rec := &rawRecord{
			ids: map[string]int64{AniDB: anidb},
		}
		rec.names = entryNames(nil, body.Name)
		rec.tmdb.seriesIDs = csvPositiveInts(tmdbTVStr)
		for _, m := range csvPositiveInts(tmdbMovieStr) {
			if len(rec.tmdb.seriesIDs) == 0 || !slices.Contains(rec.tmdb.seriesIDs, m) {
				rec.tmdbMovies = append(rec.tmdbMovies, m)
			}
		}
		tvdbTrim := strings.TrimSpace(tvdbStr)
		if v, err := strconv.ParseInt(tvdbTrim, 10, 64); err == nil && v > 0 {
			rec.tvdb.seriesIDs = []int64{v}
		} else {
			switch strings.ToLower(tvdbTrim) {
			case "movie":
				rec.kind = "MOVIE"
			case "ova":
				rec.kind = "OVA"
			case "ona":
				rec.kind = "ONA"
			case "tv special", "special":
				rec.kind = "SPECIAL"
			}
		}
		rec.imdb = csvIMDB(imdbStr)
		rec.tmdb.setNumbers(tmdbSeasonStr, tmdbOffsetStr, true)
		rec.tvdb.setNumbers(tvdbSeasonStr, tvdbOffsetStr, true)
		if len(rec.tmdb.seriesIDs) == 0 && len(rec.tmdbMovies) == 0 && len(rec.tvdb.seriesIDs) == 0 && len(rec.imdb) == 0 {
			continue
		}
		out = append(out, rec)
	}
	if !closedRoot {
		return nil, fmt.Errorf("animemap: incomplete anime-lists XML")
	}
	return out, nil
}

// parseOfflineDatabaseRecords streams anime-offline-database JSON ({"data":[...]}).
func parseOfflineDatabaseRecords(r io.Reader) ([]*rawRecord, error) {
	dec := json.NewDecoder(r)
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("animemap: offline database is not a JSON object")
	}
	sawData := false
	var out []*rawRecord
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("animemap: bad offline database key: %w", err)
		}
		key, _ := keyTok.(string)
		if key != "data" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil, fmt.Errorf("animemap: bad offline database field %q: %w", key, err)
			}
			continue
		}
		arrTok, err := dec.Token()
		if err != nil || arrTok != json.Delim('[') {
			return nil, fmt.Errorf("animemap: offline database data is not an array")
		}
		sawData = true
		for dec.More() {
			var item struct {
				Title    string   `json:"title"`
				Synonyms []string `json:"synonyms"`
				Episodes int      `json:"episodes"`
				Type     string   `json:"type"`
				Sources  []string `json:"sources"`
			}
			if err := dec.Decode(&item); err != nil {
				return nil, fmt.Errorf("animemap: bad offline database entry: %w", err)
			}
			ids := parseSourceURLs(item.Sources)
			if len(ids) == 0 {
				continue
			}
			out = append(out, &rawRecord{
				names:    entryNames([]string{item.Title}, item.Synonyms...),
				episodes: max(0, item.Episodes),
				ids:      ids,
				kind:     strings.ToUpper(strings.TrimSpace(item.Type)),
			})
		}
		if endTok, err := dec.Token(); err != nil || endTok != json.Delim(']') {
			return nil, fmt.Errorf("animemap: truncated offline database data array")
		}
	}
	if !sawData {
		return nil, fmt.Errorf("animemap: offline database missing data array")
	}
	if err := finishJSON(dec, '}'); err != nil {
		return nil, err
	}
	return out, nil
}

func parseSourceURLs(sources []string) map[string]int64 {
	var ids map[string]int64
	for _, raw := range sources {
		db, id := parseSourceURL(raw)
		if db == "" || id <= 0 {
			continue
		}
		if ids == nil {
			ids = make(map[string]int64, 4)
		}
		if existing, ok := ids[db]; ok && existing != id {
			// Conflicting IDs within one source list: drop that db rather than guess.
			ids[db] = -1
			continue
		}
		ids[db] = id
	}
	for db, id := range ids {
		if id <= 0 {
			delete(ids, db)
		}
	}
	return ids
}

func parseSourceURL(u string) (string, int64) {
	u = strings.TrimSpace(u)
	if i := strings.Index(u, "://"); i >= 0 {
		u = u[i+3:]
	}
	u = strings.TrimPrefix(u, "www.")
	var db, rest string
	switch {
	case strings.HasPrefix(u, "anidb.net/anime/"):
		db, rest = AniDB, u[len("anidb.net/anime/"):]
	case strings.HasPrefix(u, "anilist.co/anime/"):
		db, rest = AniList, u[len("anilist.co/anime/"):]
	case strings.HasPrefix(u, "myanimelist.net/anime/"):
		db, rest = MAL, u[len("myanimelist.net/anime/"):]
	case strings.HasPrefix(u, "kitsu.app/anime/"):
		db, rest = Kitsu, u[len("kitsu.app/anime/"):]
	case strings.HasPrefix(u, "kitsu.io/anime/"):
		db, rest = Kitsu, u[len("kitsu.io/anime/"):]
	default:
		return "", 0
	}
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return "", 0
	}
	v, err := strconv.ParseInt(rest[:end], 10, 64)
	if err != nil || v <= 0 {
		return "", 0
	}
	return db, v
}

func entryNames(first []string, more ...string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, group := range [][]string{first, more} {
		for _, name := range group {
			name = strings.TrimSpace(name)
			if len(name) == 0 || len(name) > 512 {
				continue
			}
			key := strings.ToLower(name)
			if !seen[key] {
				seen[key] = true
				out = append(out, name)
				if len(out) == 128 {
					return out
				}
			}
		}
	}
	return out
}

// buildIndex merges Fribb (authoritative) with Anime-Lists XML and
// anime-offline-database JSON ("Fribb wins, others fill gaps").
func buildIndex(fribb, xmlList, aodb []*rawRecord) *index {
	type dbKey struct {
		db string
		id int64
	}
	aodbByID := make(map[dbKey][]*rawRecord, len(aodb)*2)
	for _, a := range aodb {
		for db, id := range a.ids {
			if id > 0 {
				k := dbKey{db: db, id: id}
				aodbByID[k] = append(aodbByID[k], a)
			}
		}
	}
	xmlByAniDB := make(map[int64][]*rawRecord, len(xmlList))
	for _, x := range xmlList {
		if id := x.ids[AniDB]; id > 0 {
			xmlByAniDB[id] = append(xmlByAniDB[id], x)
		}
	}

	enrichFromAODB := func(rec *rawRecord) {
		if len(aodbByID) == 0 {
			return
		}
		var matches []*rawRecord
		seen := map[*rawRecord]bool{}
		addCompatible := func(cands []*rawRecord) {
			for _, c := range cands {
				if seen[c] {
					continue
				}
				conflict := false
				for db, existing := range rec.ids {
					if existing > 0 {
						if cid := c.ids[db]; cid > 0 && cid != existing {
							conflict = true
							break
						}
					}
				}
				if !conflict {
					seen[c] = true
					matches = append(matches, c)
				}
			}
		}
		if anidb := rec.ids[AniDB]; anidb > 0 {
			addCompatible(aodbByID[dbKey{db: AniDB, id: anidb}])
		}
		if len(matches) == 0 {
			for _, db := range []string{AniList, MAL, Kitsu} {
				if id := rec.ids[db]; id > 0 {
					addCompatible(aodbByID[dbKey{db: db, id: id}])
				}
			}
		}
		if len(matches) == 0 {
			return
		}
		if len(matches) == 1 {
			rec.names = entryNames(rec.names, matches[0].names...)
			rec.episodes = matches[0].episodes
		}
		for _, db := range allDatabases {
			if rec.ids[db] > 0 {
				continue // Existing ID wins.
			}
			var agreed int64
			for _, m := range matches {
				v := m.ids[db]
				if v <= 0 {
					continue
				}
				if agreed != 0 && agreed != v {
					agreed = -1
					break
				}
				agreed = v
			}
			if agreed > 0 {
				rec.ids[db] = agreed
			}
		}
		if rec.kind == "" || rec.kind == "UNKNOWN" {
			var kind string
			for _, m := range matches {
				if m.kind == "" || m.kind == "UNKNOWN" {
					continue
				}
				if kind != "" && kind != m.kind {
					kind = "?"
					break
				}
				kind = m.kind
			}
			if kind != "" && kind != "?" {
				rec.kind = kind
			}
		}
	}

	fribbAniDBTMDB := map[int64]bool{}
	fribbAniDBTVDB := map[int64]bool{}
	fribbAniDBIMDB := map[int64]bool{}

	for _, f := range fribb {
		enrichFromAODB(f)
		if anidb := f.ids[AniDB]; anidb > 0 {
			if xs := xmlByAniDB[anidb]; len(xs) == 1 {
				x := xs[0]
				f.names = entryNames(x.names, f.names...)
				if len(f.tmdbMovies) == 0 || len(f.tmdb.seriesIDs) > 0 {
					if len(f.tmdb.seriesIDs) == 0 {
						f.tmdbMovies = x.tmdbMovies
					}
					f.tmdb.fillMissing(x.tmdb)
				}
				f.tvdb.fillMissing(x.tvdb)
				if len(f.imdb) == 0 {
					f.imdb = x.imdb
				}
			}
			if len(f.tmdb.seriesIDs) > 0 || len(f.tmdbMovies) > 0 {
				fribbAniDBTMDB[anidb] = true
			}
			if len(f.tvdb.seriesIDs) > 0 {
				fribbAniDBTVDB[anidb] = true
			}
			if len(f.imdb) > 0 {
				fribbAniDBIMDB[anidb] = true
			}
		}
	}

	idx := &index{
		shows:      map[int64][]entry{},
		movies:     map[int64][]entry{},
		tvdbShows:  map[int64][]entry{},
		imdbMovies: map[string][]entry{},
	}

	var recordID int
	addRecord := func(rec *rawRecord, allowTMDB, allowTVDB, allowIMDB bool) {
		if len(rec.ids) == 0 {
			return
		}
		recordID++
		e := entry{
			recordID:   recordID,
			IDs:        rec.ids,
			Kind:       rec.kind,
			Season:     rec.tmdb.indexedSeason(),
			Offset:     rec.tmdb.offset,
			TVDBSeason: rec.tvdb.indexedSeason(),
			TVDBOffset: rec.tvdb.offset,
			Fribb:      rec.fribb,
		}
		show := e
		show.Names, show.EpisodeCount = rec.names, rec.episodes
		if allowTMDB {
			for _, tv := range rec.tmdb.seriesIDs {
				idx.shows[tv] = append(idx.shows[tv], show)
			}
			for _, m := range rec.tmdbMovies {
				idx.movies[m] = append(idx.movies[m], e)
			}
		}
		if allowTVDB {
			tvdbEntry := show
			tvdbEntry.Season = rec.tvdb.indexedSeason()
			tvdbEntry.Offset = rec.tvdb.offset
			for _, tvdb := range rec.tvdb.seriesIDs {
				idx.tvdbShows[tvdb] = append(idx.tvdbShows[tvdb], tvdbEntry)
			}
		}
		if allowIMDB && (rec.kind == "MOVIE" || (len(rec.tmdbMovies) > 0 && len(rec.tmdb.seriesIDs) == 0)) {
			for _, tt := range rec.imdb {
				idx.imdbMovies[tt] = append(idx.imdbMovies[tt], e)
			}
		}
	}

	for _, f := range fribb {
		addRecord(f, true, true, true)
	}
	for _, x := range xmlList {
		enrichFromAODB(x)
		if x.kind == "" || x.kind == "UNKNOWN" {
			switch {
			case len(x.tmdbMovies) > 0 && len(x.tmdb.seriesIDs) == 0 && len(x.tvdb.seriesIDs) == 0:
				x.kind = "MOVIE"
			case x.tvdb.hasSeason && x.tvdb.season == 0 && (!x.tmdb.hasSeason || x.tmdb.season == 0):
				x.kind = "SPECIAL"
			case len(x.tmdb.seriesIDs) > 0 || len(x.tvdb.seriesIDs) > 0:
				x.kind = "TV"
			case len(x.imdb) > 0:
				x.kind = "MOVIE"
			}
		}
		anidb := x.ids[AniDB]
		addRecord(x, !fribbAniDBTMDB[anidb], !fribbAniDBTVDB[anidb], !fribbAniDBIMDB[anidb])
	}
	return idx
}

// numbers reads a JSON number, numeric string or list of either.
func numbers(raw json.RawMessage) []int64 {
	if len(raw) == 0 {
		return nil
	}
	var list []json.Number
	if json.Unmarshal(raw, &list) != nil {
		var one json.Number
		if json.Unmarshal(raw, &one) != nil {
			return nil
		}
		list = []json.Number{one}
	}
	var out []int64
	for _, n := range list {
		if v, err := strconv.ParseInt(n.String(), 10, 64); err == nil && v > 0 {
			out = append(out, v)
		}
	}
	return out
}

func imdbList(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var list []string
	if json.Unmarshal(raw, &list) != nil {
		var one string
		if json.Unmarshal(raw, &one) != nil {
			return nil
		}
		list = []string{one}
	}
	var out []string
	for _, s := range list {
		if tt := normIMDB(s); tt != "" && !slices.Contains(out, tt) {
			out = append(out, tt)
		}
	}
	return out
}

func csvPositiveInts(s string) []int64 {
	if s == "" {
		return nil
	}
	var out []int64
	for _, part := range strings.Split(s, ",") {
		v, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err == nil && v > 0 && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func csvIMDB(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		if tt := normIMDB(part); tt != "" && !slices.Contains(out, tt) {
			out = append(out, tt)
		}
	}
	return out
}

func normIMDB(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) < 3 || !strings.HasPrefix(s, "tt") {
		return ""
	}
	for i := 2; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return ""
		}
	}
	return s
}

// Lookup maps a search request to db's id and, for an episode, the
// episode's number inside that entry. ok is false when the request has no
// unambiguous mapping. err is non-nil only when the dataset is unavailable.
func (s *Service) Lookup(ctx context.Context, req core.SearchRequest, db string) (id int64, episode int, ok bool, err error) {
	id, episode, _, ok, err = s.LookupWithGeneration(ctx, req, db)
	return id, episode, ok, err
}

// LookupWithGeneration is Lookup plus the generation of the snapshot that
// answered, hit or miss. The generation is zero unless that snapshot is
// current and was checked by Keep, so it can be compared with KeepGeneration.
func (s *Service) LookupWithGeneration(ctx context.Context, req core.SearchRequest, db string) (id int64, episode int, generation uint64, ok bool, err error) {
	if req.Type == core.TypeEpisode && req.EffectiveEpisodeOrder().Kind != core.OrderAired {
		return 0, 0, 0, false, nil
	}
	idx, err := s.load(ctx)
	if err != nil {
		return 0, 0, 0, false, err
	}
	id, episode, ok = idx.lookup(req, db)
	if !ok && core.KeepWork(ctx) && s.expired(idx) {
		idx, err = s.refreshKeep(ctx, false)
		if err == nil {
			// The map expired after load: check the new one the same way.
			idx, err = s.checkForKeep(ctx, idx)
		}
		if err != nil {
			return 0, 0, 0, false, err
		}
		id, episode, ok = idx.lookup(req, db)
	}
	if idx.keepChecked.Load() && !s.expired(idx) {
		generation = idx.generation
	}
	return id, episode, generation, ok, nil
}

// LookupCached answers from the in-memory index or the durable local disk
// cache (even if past TTL) without ever performing network I/O.
func (s *Service) LookupCached(req core.SearchRequest, db string) (id int64, episode int, ok bool) {
	idx := s.cachedIndex()
	if idx == nil {
		return 0, 0, false
	}
	return idx.lookup(req, db)
}

// KeepGeneration identifies a current snapshot already checked by Keep.
// A restored or newly published index starts without this mark.
func (s *Service) KeepGeneration() uint64 {
	if idx := s.idx.Load(); idx != nil && idx.keepChecked.Load() && !s.expired(idx) {
		return idx.generation
	}
	return 0
}

// LookupMemory never starts a disk load or waits for one.
func (s *Service) LookupMemory(req core.SearchRequest, db string) (int64, int, bool) {
	if idx := s.idx.Load(); idx != nil && idx.keepChecked.Load() && !s.expired(idx) {
		return idx.lookup(req, db)
	}
	return 0, 0, false
}

// EntriesMemory returns only the published show bucket.
func (s *Service) EntriesMemory(req core.SearchRequest) ([]Entry, uint64) {
	if !req.AnimeEpisode() || req.EffectiveEpisodeOrder().Kind != core.OrderAired {
		return nil, 0
	}
	if idx := s.idx.Load(); idx != nil && idx.keepChecked.Load() && !s.expired(idx) {
		return idx.episodeEntries(req), idx.generation
	}
	return nil, 0
}

// EntriesCached reads an immutable show bucket without initiating a refresh.
func (s *Service) EntriesCached(req core.SearchRequest) ([]Entry, uint64) {
	if !req.AnimeEpisode() || req.EffectiveEpisodeOrder().Kind != core.OrderAired {
		return nil, 0
	}
	idx := s.cachedIndex()
	if idx == nil {
		return nil, 0
	}
	return idx.episodeEntries(req), idx.generation
}

func (s *Service) cachedIndex() *index {
	s.mu.Lock()
	s.loadDiskLocked()
	idx := s.idx.Load()
	s.mu.Unlock()
	return idx
}

// LookupCour maps an offset TMDB anime season episode to its 1-based cour
// (part) number within that season, its 1-based episode inside that cour, and
// its anime-lists TVDB season/episode numbering when present.
func (s *Service) LookupCour(ctx context.Context, req core.SearchRequest) (core.CourMapping, bool, error) {
	idx, err := s.load(ctx)
	if err != nil {
		return core.CourMapping{}, false, err
	}
	m, ok := idx.lookupCour(req)
	if !ok && core.KeepWork(ctx) && s.expired(idx) {
		idx, err = s.refreshKeep(ctx, false)
		if err != nil {
			return core.CourMapping{}, false, err
		}
		m, ok = idx.lookupCour(req)
	}
	return m, ok, nil
}

func (idx *index) lookupCour(req core.SearchRequest) (core.CourMapping, bool) {
	if req.EffectiveEpisodeOrder() != (core.EpisodeOrder{Source: core.MetadataTMDB, Kind: core.OrderAired}) ||
		req.IDs.TMDB <= 0 || req.Episode <= 1 {
		return core.CourMapping{}, false
	}
	selected := selectEpisode(idx.shows[req.IDs.TMDB], req)
	if len(selected.entries) == 0 || selected.whole || selected.offset <= 0 {
		return core.CourMapping{}, false
	}

	var out core.CourMapping
	first := selected.entries[0]
	if first.TVDBSeason > 0 && !slices.ContainsFunc(selected.entries, func(e entry) bool {
		return e.Fribb == first.Fribb && (e.TVDBSeason != first.TVDBSeason || e.TVDBOffset != first.TVDBOffset)
	}) {
		out.TVDBSeason = first.TVDBSeason
		out.TVDBEpisode = selected.episode + first.TVDBOffset
	}
	if _, hasOpening := selected.offsets[0]; hasOpening {
		out.Cour = 1
		for offset := range selected.offsets {
			if offset < selected.offset {
				out.Cour++
			}
		}
		out.Episode = selected.episode
	}
	return out, out.Cour > 0 || out.TVDBSeason > 0
}

func (idx *index) episodeEntries(req core.SearchRequest) []entry {
	order := req.EffectiveEpisodeOrder()
	if order.Kind != core.OrderAired {
		return nil
	}
	switch order.Source {
	case core.MetadataTVDB:
		return idx.tvdbShows[req.IDs.TVDB]
	case core.MetadataTMDB:
		if entries := idx.shows[req.IDs.TMDB]; len(entries) > 0 {
			return entries
		}
		tvdb := idx.tvdbShows[req.IDs.TVDB]
		// Older callers may supply only a TVDB ID without specifying an order.
		if req.IDs.TMDB <= 0 && req.EpisodeSource == "" && req.EpisodeOrder.Source == "" {
			return tvdb
		}
		if canFallbackTMDBToTVDB(tvdb, req) {
			return tvdb
		}
	}
	return nil
}

func (idx *index) lookup(req core.SearchRequest, db string) (int64, int, bool) {
	switch req.Type {
	case core.TypeMovie:
		if req.IDs.TMDB > 0 {
			if entries := idx.movies[req.IDs.TMDB]; len(entries) > 0 {
				if id, ep, ok, covered := singleTiered(entries, db); covered {
					return id, ep, ok
				}
			}
		}
		if tt := normIMDB(req.IDs.IMDB); tt != "" {
			if id, ep, ok, _ := singleTiered(idx.imdbMovies[tt], db); ok {
				return id, ep, true
			}
		}
		return 0, 0, false
	case core.TypeEpisode:
		selected := selectEpisode(idx.episodeEntries(req), req)
		if id := selected.ids[db]; id > 0 {
			return id, selected.episode, true
		}
	}
	return 0, 0, false
}

func canFallbackTMDBToTVDB(entries []entry, req core.SearchRequest) bool {
	if len(entries) == 0 {
		return false
	}
	hasSeason1 := false
	hasWhole := false
	for _, e := range entries {
		if entryKindRank(e.Kind) == nonEpisodic || e.Season == 0 {
			continue
		}
		if e.Season < 0 {
			hasWhole = true
			continue
		}
		if e.Season != 1 || e.Offset > 0 {
			return false // multi-season or offset-split TVDB layout: need explicit TMDB season map
		}
		hasSeason1 = true
	}
	if hasSeason1 {
		return req.Season == 1 && !hasWhole
	}
	return hasWhole && (req.AbsoluteEpisode > 0 || req.Season == 1)
}

// singleTiered checks Fribb entries first, falling back to gap-filling entries
// only when no Fribb entry maps db. covered is true when entries held at least
// one candidate for db (including an ambiguous tie).
func singleTiered(entries []entry, db string) (int64, int, bool, bool) {
	if id, ok, covered := singleTier(entries, db, true); covered {
		return id, 0, ok, true
	}
	id, ok, covered := singleTier(entries, db, false)
	return id, 0, ok, covered
}

func singleTier(entries []entry, db string, fribb bool) (int64, bool, bool) {
	var id int64
	covered := false
	for _, e := range entries {
		if e.Fribb != fribb {
			continue
		}
		v := e.IDs[db]
		if v <= 0 {
			continue
		}
		covered = true
		if id != 0 && id != v {
			return 0, false, true
		}
		id = v
	}
	return id, id != 0, covered
}

func fetchAndParse[T any](ctx context.Context, client *http.Client, rawURL string, maxBytes int64, decode func(io.Reader) (T, error)) (T, error) {
	var zero T
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return zero, err
	}
	req.Header.Set("User-Agent", httpclient.UserAgent())
	resp, err := client.Do(req)
	if err != nil {
		return zero, fmt.Errorf("animemap: fetch failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return zero, fmt.Errorf("animemap: dataset HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return zero, fmt.Errorf("animemap: dataset is %d bytes, over the %d byte limit", resp.ContentLength, maxBytes)
	}
	lr := &io.LimitedReader{R: resp.Body, N: maxBytes + 1}
	out, err := decode(lr)
	if lr.N <= 0 {
		return zero, fmt.Errorf("animemap: dataset exceeds the %d byte limit", maxBytes)
	}
	if err != nil {
		return zero, err
	}
	return out, nil
}
