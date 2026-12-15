package migrate

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

type csvLocaleKey struct{}

func csvRowWarning(ctx context.Context, line int, message extend.Text) string {
	number := strconv.Itoa(line)
	locale, _ := ctx.Value(csvLocaleKey{}).(string)
	return rowtext.Template(message.Source, "line", number).
		Render(locale, strings.ReplaceAll(message.Source, "{line}", number))
}

// PreviewCSV accepts Letterboxd diary/ratings/watchlist and Trakt CSV columns.
// Letterboxd's export lacks external IDs, so exact title AND year are required.
func (s *Service) PreviewCSV(ctx context.Context, viewer int64, format, kind string, r io.Reader) (Plan, error) {
	p := Plan{Source: "csv:" + format + ":" + kind, Items: []Item{}, Lists: []List{}, Warnings: []string{}}
	if viewer <= 0 {
		return p, errors.New("viewer required")
	}
	if _, err := s.viewer(ctx, viewer); err != nil {
		return p, errors.New("unknown viewer")
	}
	if format != "letterboxd" && format != "trakt" {
		return p, errors.New("format must be letterboxd or trakt")
	}
	if kind != "history" && kind != "ratings" && kind != "watchlist" {
		return p, errors.New("kind must be history, ratings or watchlist")
	}
	// Read one byte beyond the limit so an oversized file cannot masquerade
	// as EOF and leave the owner with a silently truncated import plan.
	input, e := io.ReadAll(io.LimitReader(r, (16<<20)+1))
	if e != nil {
		return p, e
	}
	if len(input) > 16<<20 {
		return p, errors.New("CSV size limit exceeded")
	}
	rd := csv.NewReader(bytes.NewReader(input))
	header, e := rd.Read()
	if e != nil {
		return p, e
	}
	cols := map[string][]int{}
	for i, v := range header {
		name := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(v, "\ufeff")))
		cols[name] = append(cols[name], i)
	}
	for line := 2; line <= 100002; line++ {
		row, e := rd.Read()
		if e == io.EOF {
			break
		}
		if e != nil {
			return p, fmt.Errorf("CSV row %d: %w", line, e)
		}
		if line == 100002 {
			return p, errors.New("CSV row limit exceeded")
		}
		var conflictingIdentity bool
		read := func(row []string, checkConflict bool, names ...string) string {
			var first string
			for _, name := range names {
				for _, i := range cols[name] {
					v := strings.TrimSpace(row[i])
					if v == "" {
						continue
					}
					if first == "" {
						first = v
					} else if checkConflict && !strings.EqualFold(first, v) {
						conflictingIdentity = true
					}
				}
			}
			return first
		}
		get := func(row []string, names ...string) string {
			return read(row, true, names...)
		}
		title := get(row, "name", "title")
		year, _ := strconv.Atoi(get(row, "year"))
		typ := strings.ToLower(get(row, "ether type", "type"))
		switch typ {
		case "":
			typ = "movie"
		case "series", "tv":
			typ = "show"
		}
		season, seasonErr := strconv.Atoi(get(row, "ether season", "season", "season_number", "season number"))
		episode, episodeErr := strconv.Atoi(get(row, "ether episode", "episode", "episode_number", "episode number"))
		epTitle := get(row, "episode_title", "episode title")
		if typ == "movie" && (seasonErr == nil && season > 0 || episodeErr == nil && episode > 0) {
			typ = "episode"
		}
		identity := media{
			Type: typ, Title: title, Year: year, Season: season, Episode: episode,
			seasonPresent: seasonErr == nil, episodePresent: episodeErr == nil,
		}
		// Atoi can return a nonzero saturated value on overflow.
		if seasonErr != nil {
			identity.Season = 0
		}
		if episodeErr != nil {
			identity.Episode = 0
		}
		key := s.resolveCSVRow(ctx, row, get, identity, format)
		if conflictingIdentity {
			p.Warnings = append(p.Warnings, csvRowWarning(ctx, line, extend.T("Row {line} has conflicting title details.")))
			continue
		}
		if key == 0 {
			p.Warnings = append(p.Warnings, fmt.Sprintf("Row %d unmatched: %s (%d)", line, title, year))
			continue
		}
		rawRating := read(row, false, "rating")
		rating, ratingErr := strconv.ParseFloat(rawRating, 64)
		hasRating := rawRating != ""
		if format == "letterboxd" {
			rating *= 2
		}
		if hasRating && (ratingErr != nil || math.IsNaN(rating) || rating < 0 || rating > 10) {
			p.Warnings = append(p.Warnings, csvRowWarning(ctx, line, extend.T("Row {line} has an invalid rating.")))
			rating, hasRating = 0, false
		}
		if kind == "ratings" && !hasRating {
			continue
		}
		var watchedAt, ratedAt *time.Time
		if kind == "history" {
			watchedAt = csvTime(read(row, false, "ether watched at", "watched date", "watched_at", "date", "rated_at"))
			if watchedAt == nil {
				p.Warnings = append(p.Warnings, fmt.Sprintf("Row %d missing valid watched date", line))
				continue
			}
		}
		if hasRating && kind != "watchlist" {
			date := read(row, false, "ether rated at", "rated_at")
			if date == "" && read(row, false, "ether watched at") == "" {
				date = read(row, false, "date")
			}
			if kind == "ratings" && date == "" {
				date = read(row, false, "watched date", "watched_at")
			}
			if date == "" {
				ratedAt = watchedAt
			} else if ratedAt = csvTime(date); ratedAt == nil {
				p.Warnings = append(p.Warnings, csvRowWarning(ctx, line, extend.T("Row {line} has an invalid rating date.")))
				rating, hasRating = 0, false
				if kind == "ratings" {
					continue
				}
			}
		}
		itemTitle := title
		if typ == "episode" && epTitle != "" && title != "" && !strings.EqualFold(epTitle, title) {
			itemTitle = epTitle
		}
		it := Item{
			External: fingerprint([]byte(strings.Join(row, "\x00"))), Key: key, Viewer: viewer,
			Title: itemTitle, Rating: rating, WatchedAt: watchedAt, RatedAt: ratedAt, HasRating: hasRating,
		}
		if watchedAt != nil {
			it.Views = 1
			it.ViewedAt = watchedAt.Unix()
		}
		it.Watchlist = kind == "watchlist"
		p.Items = append(p.Items, it)
	}
	return s.savePlan(ctx, p)
}

// Zero nanoseconds is reserved for missing dates in stored watch state.
func csvTime(date string) *time.Time {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02"} {
		at, err := time.Parse(layout, date)
		if err == nil {
			if ns := at.UnixNano(); ns != 0 && time.Unix(0, ns).Equal(at) {
				at = at.UTC()
				return &at
			}
			break
		}
	}
	return nil
}

type guid = struct {
	ID string `xml:"id,attr"`
}

func (s *Service) resolveCSVRow(ctx context.Context, row []string, get func([]string, ...string) string, m media, format string) core.RatingKey {
	typ, title, year, season, episode := m.Type, m.Title, m.Year, m.Season, m.Episode
	tmdbID := get(row, "tmdb id", "tmdb_id", "tmdb")
	imdbID := get(row, "imdb id", "imdb_id", "imdb")
	tvdbID := get(row, "tvdb id", "tvdb_id", "tvdb")
	showTMDB := get(row, "show_tmdb_id", "show tmdb id")
	showIMDB := get(row, "show_imdb_id", "show imdb id")
	showTVDB := get(row, "show_tvdb_id", "show tvdb id")
	showTitle := get(row, "show_title", "show title")

	if typ == "episode" {
		// A composite TMDB identifier carries episode coordinates even
		// when the CSV has no separate season and episode columns.
		if strings.Contains(tmdbID, "/") {
			m.GUIDs = []guid{{ID: "tmdb://" + tmdbID}}
			if k, err := s.mapMediaGUIDs(ctx, m); err == nil && k != 0 {
				return k
			}
		}
		if m.hasEpisodeCoordinates() {
			for _, id := range []string{showTMDB, tmdbID} {
				if n, err := strconv.ParseInt(id, 10, 64); err == nil && n > 0 && n < pmsTMDBIDLimit {
					k := pmsEpisodeKey(core.ShowKey(n), season, episode)
					if s.catalog == nil {
						return k
					}
					if _, err := s.catalogGet(ctx, k); err == nil {
						return k
					}
					if _, err := s.catalogGet(ctx, core.ShowKey(n)); err == nil {
						return k
					}
				}
			}
			var showGUIDs []guid
			for _, id := range []string{showIMDB, imdbID} {
				if id != "" {
					showGUIDs = append(showGUIDs, guid{ID: "imdb://" + id})
				}
			}
			for _, id := range []string{showTVDB, tvdbID} {
				if id != "" {
					showGUIDs = append(showGUIDs, guid{ID: "tvdb://" + id})
				}
			}
			if len(showGUIDs) > 0 {
				if showKey, err := s.mapMediaGUIDs(ctx, media{Type: "show", GUIDs: showGUIDs}); err == nil {
					if key := pmsEpisodeKey(showKey, season, episode); key != 0 {
						return key
					}
				}
			}
		}
		// Generic IMDb/TVDB columns can carry a show ID in Trakt exports,
		// so try them as episode IDs after the coordinate-based lookup.
		m.GUIDs = nil
		if imdbID != "" {
			m.GUIDs = append(m.GUIDs, guid{ID: "imdb://" + imdbID})
		}
		if tvdbID != "" {
			m.GUIDs = append(m.GUIDs, guid{ID: "tvdb://" + tvdbID})
		}
		if len(m.GUIDs) > 0 {
			if k, err := s.mapMediaGUIDs(ctx, m); err == nil && k != 0 {
				return k
			}
		}
		if m.hasEpisodeCoordinates() && s.catalog != nil {
			for _, st := range []string{showTitle, title} {
				if st == "" {
					continue
				}
				var t *core.Title
				var err error
				if format == "letterboxd" {
					t, err = s.searchTitle(ctx, "show", st, year, exactTitleYear)
				} else {
					t, err = s.searchShow(ctx, st, year, season)
				}
				if errors.Is(err, errAmbiguousTitle) {
					return 0
				}
				if err == nil && t != nil {
					if key := pmsEpisodeKey(t.Key, season, episode); key != 0 {
						return key
					}
				}
			}
		}
		return 0
	}

	if tmdbID != "" {
		m.GUIDs = append(m.GUIDs, guid{ID: "tmdb://" + tmdbID})
	}
	if imdbID != "" {
		m.GUIDs = append(m.GUIDs, guid{ID: "imdb://" + imdbID})
	}
	if tvdbID != "" {
		m.GUIDs = append(m.GUIDs, guid{ID: "tvdb://" + tvdbID})
	}
	if format == "letterboxd" && len(m.GUIDs) == 0 {
		if t, err := s.searchTitle(ctx, typ, title, year, exactTitleYear); err == nil {
			return t.Key
		}
		return 0
	}
	key, _ := s.mapMedia(ctx, m)
	return key
}

func (s *Service) ExportCSV(ctx context.Context, viewer int64, format, kind string, w io.Writer) error {
	if format != "letterboxd" && format != "trakt" {
		return errors.New("invalid format")
	}
	if kind != "history" && kind != "ratings" && kind != "watchlist" {
		return errors.New("invalid kind")
	}
	type entry struct {
		k       core.RatingKey
		rating  float64
		at      time.Time
		ratedAt time.Time
	}
	entries := []entry{}
	var e error
	if kind == "watchlist" {
		keys, err := watchlist.ExportKeys(ctx, s.db, viewer)
		if err != nil {
			return err
		}
		for _, key := range keys {
			entries = append(entries, entry{k: key})
		}
	} else {
		exported, err := s.state.ExportEntries(ctx, viewer, kind == "ratings")
		if err != nil {
			return err
		}
		for _, v := range exported {
			entries = append(entries, entry{k: v.Key, rating: v.Rating, at: v.At, ratedAt: v.RatedAt})
		}
	}
	wr := csv.NewWriter(w)
	if format == "letterboxd" {
		e = wr.Write([]string{"Date", "Name", "Year", "Rating", "Watched Date", "TMDB ID", "Ether Watched At", "Ether Rated At", "Ether Type", "Ether Season", "Ether Episode"})
	} else {
		dateHeader := "watched_at"
		if kind == "ratings" {
			dateHeader = "rated_at"
		}
		header := []string{"title", "year", "type", "tmdb_id", "imdb_id", "rating", dateHeader, "season", "episode", "episode_title"}
		if kind == "history" {
			header = append(header, "rated_at")
		}
		e = wr.Write(header)
	}
	if e != nil {
		return e
	}
	for _, v := range entries {
		if s.catalog == nil {
			return errors.New("catalog unavailable")
		}
		t, e := s.catalogGet(ctx, v.k)
		if e != nil {
			return e
		}
		date := ""
		if !v.at.IsZero() {
			date = v.at.UTC().Format(time.RFC3339Nano)
		}
		rating := v.rating
		if format == "letterboxd" {
			rating /= 2
		}
		ratingText := ""
		if rating > 0 {
			ratingText = strconv.FormatFloat(rating, 'f', -1, 64)
		}
		rowTitle, rowYear, rowTMDB, rowIMDB := t.Title, t.Year, t.IDs.TMDB, t.IDs.IMDB
		typ := t.Type
		var seasonStr, episodeStr, epTitle string
		if t.Type == core.TypeEpisode || v.k.Kind() == core.KindEpisode {
			typ = core.TypeEpisode
			epTitle = t.Title
			if t.ShowTitle != "" {
				rowTitle = t.ShowTitle
			}
			if t.ShowYear > 0 {
				rowYear = t.ShowYear
			}
			switch {
			case t.ShowIDs.TMDB > 0:
				rowTMDB = t.ShowIDs.TMDB
			case t.ShowKey.TMDB() > 0:
				rowTMDB = t.ShowKey.TMDB()
			case v.k.TMDB() > 0:
				rowTMDB = v.k.TMDB()
			}
			if rowIMDB == "" && t.ShowIDs.IMDB != "" {
				rowIMDB = t.ShowIDs.IMDB
			}
			season, episode := t.Season, t.Episode
			if season <= 0 {
				season = v.k.Season()
			}
			if episode <= 0 {
				episode = v.k.Episode()
			}
			if season >= 0 && episode >= 0 && (episode > 0 || v.k.TMDB() > 0) {
				seasonStr, episodeStr = strconv.Itoa(season), strconv.Itoa(episode)
			}
		} else if v.k.Kind() == core.KindShow {
			typ = core.TypeShow
		}
		ratedAt := ""
		if rating > 0 && !v.ratedAt.IsZero() {
			ratedAt = v.ratedAt.UTC().Format(time.RFC3339Nano)
		}
		if format == "letterboxd" {
			day, watched, watchedAt := "", "", ""
			if date != "" {
				day = v.at.UTC().Format("2006-01-02")
				if kind == "history" {
					watched, watchedAt = day, date
				}
			}
			e = wr.Write([]string{day, t.Title, strconv.Itoa(t.Year), ratingText, watched, strconv.FormatInt(rowTMDB, 10), watchedAt, ratedAt, string(typ), seasonStr, episodeStr})
		} else {
			row := []string{rowTitle, strconv.Itoa(rowYear), string(typ), strconv.FormatInt(rowTMDB, 10), rowIMDB, ratingText, date, seasonStr, episodeStr, epTitle}
			if kind == "history" {
				row = append(row, ratedAt)
			}
			e = wr.Write(row)
		}
		if e != nil {
			return e
		}
	}
	wr.Flush()
	return wr.Error()
}
