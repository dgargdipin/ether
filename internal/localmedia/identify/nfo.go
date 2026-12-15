package identify

import (
	"bytes"
	"regexp"
	"strconv"
	"strings"
)

// nfoData is what identify takes from an .nfo file. NFO files in the
// wild are often malformed XML, so parsing is regex-based and tolerant:
// it looks for the handful of tags that carry identity and ignores the
// rest of the document entirely (and never expands XML entities).
type nfoData struct {
	IDs      IDs
	Root     string // "movie", "tvshow", "episodedetails", "" (URL-only or unknown)
	Season   int    // -1 when absent
	Episode  int    // -1 when absent
	Aired    string // YYYY-MM-DD
	HasIDs   bool
	Revision string
}

var (
	reXMLComment    = regexp.MustCompile(`(?s)<!--.*?-->`)
	reXMLDoctype    = regexp.MustCompile(`(?is)<!DOCTYPE\b[^>\[ ]*(?:\s+[^>\[]*)?(?:\[[^\]]*\])?[^>]*>`)
	reNestedActor   = regexp.MustCompile(`(?is)<actor\b[^>]*>.*?</actor>`)
	reNestedSet     = regexp.MustCompile(`(?is)<set\b[^>]*>.*?</set>`)
	reNestedCollect = regexp.MustCompile(`(?is)<collection\b[^>]*>.*?</collection>`)

	reUniqueTag = regexp.MustCompile(`(?is)<uniqueid\b([^>]*)>\s*([^<\s]+)\s*</uniqueid>`)
	reAttrType  = regexp.MustCompile(`(?i)\btype\s*=\s*["'](tmdb|imdb|tvdb|anidb)["']`)
	reAttrDef   = regexp.MustCompile(`(?i)\bdefault\s*=\s*["']true["']`)
	reTMDBIDEl  = regexp.MustCompile(`(?is)<tmdbid>\s*(\d+)\s*</tmdbid>`)
	reTVDBIDEl  = regexp.MustCompile(`(?is)<tvdbid>\s*(\d+)\s*</tvdbid>`)
	reIMDBIDEl  = regexp.MustCompile(`(?is)<imdbid>\s*(tt\d+)\s*</imdbid>`)
	reIMDBIDEl2 = regexp.MustCompile(`(?is)<imdb_id>\s*(tt\d+)\s*</imdb_id>`)
	reIDEl      = regexp.MustCompile(`(?is)<id>\s*(-?\d+|tt\d+)\s*</id>`)
	reSeasonEl  = regexp.MustCompile(`(?is)<season>\s*(\d+)\s*</season>`)
	reEpisodeEl = regexp.MustCompile(`(?is)<episode>\s*(\d+)\s*</episode>`)
	reAiredEl   = regexp.MustCompile(`(?is)<(?:aired|premiered)>\s*(\d{4}-\d{2}-\d{2})`)
	reURLTMDB   = regexp.MustCompile(`(?i)themoviedb\.org/(?:movie|tv)/(\d+)`)
	reURLIMDB   = regexp.MustCompile(`(?i)imdb\.com/title/(tt\d+)`)
	reURLTVDB   = regexp.MustCompile(`(?i)thetvdb\.com/(?:\?[^<\s]*?[?&]id=|series/[^<\s/]*[?&]id=|dereferrer/series/)(\d+)`)
)

func parseNFO(data []byte) nfoData {
	d := nfoData{Season: -1, Episode: -1}
	// Bound the work: identity tags live near the top of real NFOs, and
	// a hostile or broken file must not cost real time.
	if len(data) > MaxNFOBytes {
		data = data[:MaxNFOBytes]
	}
	text := string(bytes.TrimSpace(data))
	// Strip DOCTYPE/entity blocks and XML comments so XML bombs or
	// commented-out IDs cannot spoof identity tags.
	text = reXMLDoctype.ReplaceAllString(text, " ")
	text = reXMLComment.ReplaceAllString(text, " ")
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "<tvshow"):
		d.Root = "tvshow"
	case strings.Contains(lower, "<episodedetails"):
		d.Root = "episodedetails"
	case strings.Contains(lower, "<movie"):
		d.Root = "movie"
	}

	// URL-only NFO (Kodi scraper files are often nothing but a URL).
	if !strings.Contains(text, "<") || d.Root == "" {
		if m := reURLTMDB.FindStringSubmatch(text); m != nil {
			d.IDs.TMDB, _ = strconv.ParseInt(m[1], 10, 64)
		}
		if m := reURLIMDB.FindStringSubmatch(text); m != nil {
			d.IDs.IMDB = strings.ToLower(m[1])
		}
		if m := reURLTVDB.FindStringSubmatch(text); m != nil {
			d.IDs.TVDB, _ = strconv.ParseInt(m[1], 10, 64)
		}
		d.HasIDs = !d.IDs.empty()
		if d.HasIDs {
			return d
		}
		if d.Root == "" {
			return d
		}
	}

	// Ignore nested <actor>, <set>, <collection> blocks so person/collection
	// IDs are never mistaken for the movie or show ID.
	body := reNestedActor.ReplaceAllString(text, " ")
	body = reNestedSet.ReplaceAllString(body, " ")
	body = reNestedCollect.ReplaceAllString(body, " ")

	setID := func(typ, val string, overwrite bool) {
		switch strings.ToLower(typ) {
		case "tmdb":
			if overwrite || d.IDs.TMDB == 0 {
				if n, err := strconv.ParseInt(val, 10, 64); err == nil && n > 0 {
					d.IDs.TMDB = n
				}
			}
		case "tvdb":
			if overwrite || d.IDs.TVDB == 0 {
				if n, err := strconv.ParseInt(val, 10, 64); err == nil && n > 0 {
					d.IDs.TVDB = n
				}
			}
		case "anidb":
			if overwrite || d.IDs.AniDB == 0 {
				if n, err := strconv.ParseInt(val, 10, 64); err == nil && n > 0 {
					d.IDs.AniDB = n
				}
			}
		case "imdb":
			if overwrite || d.IDs.IMDB == "" {
				v := strings.ToLower(val)
				if !strings.HasPrefix(v, "tt") {
					if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
						v = "tt" + leftPad(strconv.FormatInt(n, 10), 7)
					} else {
						return
					}
				}
				d.IDs.IMDB = v
			}
		}
	}
	// First pass: record first-seen <uniqueid> per type; default="true"
	// overrides regardless of attribute ordering.
	for _, m := range reUniqueTag.FindAllStringSubmatch(body, -1) {
		attrs, val := m[1], m[2]
		tm := reAttrType.FindStringSubmatch(attrs)
		if tm == nil {
			continue
		}
		setID(tm[1], val, reAttrDef.MatchString(attrs))
	}
	if m := reTMDBIDEl.FindStringSubmatch(body); m != nil && d.IDs.TMDB == 0 {
		d.IDs.TMDB, _ = strconv.ParseInt(m[1], 10, 64)
	}
	if m := reTVDBIDEl.FindStringSubmatch(body); m != nil && d.IDs.TVDB == 0 {
		d.IDs.TVDB, _ = strconv.ParseInt(m[1], 10, 64)
	}
	if d.IDs.IMDB == "" {
		if m := reIMDBIDEl.FindStringSubmatch(body); m != nil {
			d.IDs.IMDB = strings.ToLower(m[1])
		} else if m := reIMDBIDEl2.FindStringSubmatch(body); m != nil {
			d.IDs.IMDB = strings.ToLower(m[1])
		}
	}
	// Bare <id>: IMDB if tt..., else TVDB on tvshow/episodedetails files
	// (Kodi's legacy meaning), TMDB on movie files. A -1 is the old "no id"
	// sentinel and is ignored.
	if m := reIDEl.FindStringSubmatch(body); m != nil {
		rawID := strings.ToLower(m[1])
		if strings.HasPrefix(rawID, "tt") {
			if d.IDs.IMDB == "" {
				d.IDs.IMDB = rawID
			}
		} else if n, _ := strconv.ParseInt(rawID, 10, 64); n > 0 {
			if d.Root == "movie" {
				if d.IDs.TMDB == 0 {
					d.IDs.TMDB = n
				}
			} else if d.IDs.TVDB == 0 {
				d.IDs.TVDB = n
			}
		}
	}
	if d.IDs.empty() {
		if m := reURLTMDB.FindStringSubmatch(body); m != nil {
			d.IDs.TMDB, _ = strconv.ParseInt(m[1], 10, 64)
		}
		if m := reURLIMDB.FindStringSubmatch(body); m != nil && d.IDs.IMDB == "" {
			d.IDs.IMDB = strings.ToLower(m[1])
		}
		if m := reURLTVDB.FindStringSubmatch(body); m != nil && d.IDs.TVDB == 0 {
			d.IDs.TVDB, _ = strconv.ParseInt(m[1], 10, 64)
		}
	}
	if m := reSeasonEl.FindStringSubmatch(body); m != nil {
		d.Season, _ = strconv.Atoi(m[1])
	}
	if m := reEpisodeEl.FindStringSubmatch(body); m != nil {
		d.Episode, _ = strconv.Atoi(m[1])
	}
	if m := reAiredEl.FindStringSubmatch(body); m != nil {
		d.Aired = m[1]
	}
	d.HasIDs = !d.IDs.empty()
	return d
}

func leftPad(s string, n int) string {
	for len(s) < n {
		s = "0" + s
	}
	return s
}
