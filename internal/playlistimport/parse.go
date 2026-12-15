// Package playlistimport reads playlist files (M3U/M3U8 and CSV) into track
// descriptions a library's kind can identify.
package playlistimport

import (
	"encoding/csv"
	"errors"
	"io"
	"math"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// MaxTracks bounds one import.
const MaxTracks = core.MaxPlaylistImportTracks

// ErrUnreadable means the file is not a playlist this package reads.
var ErrUnreadable = errors.New("playlistimport: unreadable playlist")

// Source holds the bounded set of tracks to match and the source's full count.
type Source struct {
	Name      string
	Tracks    []core.ImportTrack
	Total     int
	Truncated bool
}

func (s *Source) add(t core.ImportTrack) {
	s.Total++
	if len(s.Tracks) >= MaxTracks {
		s.Truncated = true
		return
	}
	if t.DurationSec <= 0 || math.IsNaN(t.DurationSec) || math.IsInf(t.DurationSec, 0) {
		t.DurationSec = 0
	}
	s.Tracks = append(s.Tracks, t)
}

// FromLink collects tracks returned by a plugin and preserves its source count.
func FromLink(page core.KindImportResponse) Source {
	s := Source{Name: page.Name}
	for _, t := range page.Tracks {
		s.add(t)
	}
	s.Total = max(s.Total, page.Total)
	s.Truncated = s.Truncated || page.Truncated || s.Total > len(s.Tracks)
	if page.Truncated && page.Total <= 0 && s.Total == len(s.Tracks) {
		s.Total = 0
	}
	return s
}

// Parse reads the playlist name and at most MaxTracks track descriptions.
func Parse(format, text string) (string, []core.ImportTrack, error) {
	s, err := ParseSource(format, text)
	return s.Name, s.Tracks, err
}

// ParseWithTruncation reports whether the file contains more tracks than the import limit.
func ParseWithTruncation(format, text string) (string, []core.ImportTrack, bool, error) {
	s, err := ParseSource(format, text)
	return s.Name, s.Tracks, s.Truncated, err
}

// ParseSource reads a playlist file and records how many valid tracks it contains.
func ParseSource(format, text string) (Source, error) {
	text = strings.TrimPrefix(text, "\uFEFF")
	switch strings.ToLower(format) {
	case "m3u", "m3u8":
		return parseM3U(text)
	case "csv":
		return parseCSV(text)
	}
	return Source{}, ErrUnreadable
}

func parseM3U(text string) (Source, error) {
	var out Source
	var extinf core.ImportTrack
	for raw := range strings.SplitSeq(text, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case line == "" || line == "#EXTM3U":
		case strings.HasPrefix(line, "#PLAYLIST:"):
			out.Name = strings.TrimSpace(strings.TrimPrefix(line, "#PLAYLIST:"))
		case strings.HasPrefix(line, "#EXTINF:"):
			info := strings.TrimPrefix(line, "#EXTINF:")
			secs, rest := splitExtinf(info)
			secs, _, _ = strings.Cut(strings.TrimSpace(secs), " ")
			extinf = splitArtistTitle(rest)
			extinf.DurationSec = duration(secs, false)
		case strings.HasPrefix(line, "#"):
		default:
			t := extinf
			extinf = core.ImportTrack{}
			if t.Title == "" {
				base := path.Base(strings.ReplaceAll(line, "\\", "/"))
				name := strings.TrimSpace(strings.TrimSuffix(base, path.Ext(base)))
				prefix := trackNumber.FindString(name)
				rest := strings.TrimPrefix(name, prefix)
				if !strings.Contains(prefix, " - ") || strings.Contains(rest, " - ") {
					name = rest
				}
				fallback := splitArtistTitle(name)
				fallback.DurationSec = t.DurationSec
				t = fallback
			}
			if t.Title != "" {
				out.add(t)
			}
		}
	}
	if len(out.Tracks) == 0 {
		return Source{}, ErrUnreadable
	}
	return out, nil
}

// splitExtinf finds the display-name comma outside quoted attributes.
func splitExtinf(info string) (string, string) {
	var quote byte
	for i := range len(info) {
		c := info[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"':
			quote = c
		case '\'':
			if i > 0 && info[i-1] == '=' {
				quote = c
			}
		case ',':
			return info[:i], info[i+1:]
		}
	}
	return info, ""
}

// splitArtistTitle reads "Artist - Title".
func splitArtistTitle(s string) core.ImportTrack {
	if artist, title, ok := strings.Cut(s, " - "); ok && strings.TrimSpace(artist) != "" {
		return core.ImportTrack{Artist: strings.TrimSpace(artist), Title: strings.TrimSpace(title)}
	}
	return core.ImportTrack{Title: strings.TrimSpace(s)}
}

// trackNumber is a leading "03 - " or "03. " on a file name.
var trackNumber = regexp.MustCompile(`^\d{1,3}(?:\s*-\s+|\.\s+)`)

func parseCSV(text string) (Source, error) {
	r := csv.NewReader(strings.NewReader(text))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	r.ReuseRecord = true
	headers, err := r.Read()
	if err != nil {
		return Source{}, ErrUnreadable
	}
	col := map[string]int{}
	durationMS, artistList := false, false
	artistRank := 0
	for i, h := range headers {
		key := strings.ToLower(strings.TrimSpace(h))
		switch {
		case key == "title" || key == "track" || key == "track name" || key == "name" || key == "song":
			setOnce(col, "title", i)
		case strings.HasPrefix(key, "artist"):
			rank, list := artistColumn(key)
			if rank > artistRank {
				col["artist"], artistRank, artistList = i, rank, list
			}
		case key == "album" || key == "album name":
			setOnce(col, "album", i)
		case key == "isrc":
			setOnce(col, "isrc", i)
		case strings.HasPrefix(key, "duration") || key == "length" || key == "time":
			if _, exists := col["duration"]; !exists {
				col["duration"], durationMS = i, strings.Contains(key, "ms")
			}
		}
	}
	if _, ok := col["title"]; !ok {
		return Source{}, ErrUnreadable
	}
	cell := func(row []string, k string) string {
		i, ok := col[k]
		if !ok || i >= len(row) {
			return ""
		}
		return strings.TrimSpace(row[i])
	}
	var out Source
	for {
		row, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Source{}, ErrUnreadable
		}
		title := cell(row, "title")
		if title == "" {
			continue
		}
		artist := cell(row, "artist")
		if artistList {
			artist = firstArtist(artist)
		}
		out.add(core.ImportTrack{
			Title: title, Artist: artist, Album: cell(row, "album"),
			ISRC: strings.ToUpper(cell(row, "isrc")), DurationSec: duration(cell(row, "duration"), durationMS),
		})
	}
	if len(out.Tracks) == 0 {
		return Source{}, ErrUnreadable
	}
	return out, nil
}

func artistColumn(key string) (rank int, list bool) {
	switch key {
	case "artist", "artist name":
		return 2, false
	case "artists", "artist name(s)", "artist names":
		return 2, true
	}
	if strings.HasPrefix(key, "artist id") || strings.HasPrefix(key, "artist uri") {
		return 0, false
	}
	return 1, false
}

func setOnce(m map[string]int, k string, i int) {
	if _, ok := m[k]; !ok {
		m[k] = i
	}
}

// firstArtist keeps the main artist of "A, B" or "A; B".
func firstArtist(s string) string {
	for _, sep := range []string{";", ","} {
		if a, _, ok := strings.Cut(s, sep); ok {
			return strings.TrimSpace(a)
		}
	}
	return s
}

// duration reads seconds, milliseconds (ms columns) or m:ss.
func duration(s string, ms bool) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if m, sec, ok := strings.Cut(s, ":"); ok {
		mi, err1 := strconv.Atoi(m)
		se, err2 := strconv.ParseFloat(sec, 64)
		if err1 == nil && err2 == nil {
			return float64(mi)*60 + se
		}
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 {
		return 0
	}
	if ms {
		return v / 1000
	}
	return v
}
