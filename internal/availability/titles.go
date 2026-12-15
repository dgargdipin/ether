package availability

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// NewRelease is one movie inside the evidence window, for the owner list.
type NewRelease struct {
	Key        string `json:"key"`
	Title      string `json:"title"`
	Year       int    `json:"year,omitempty"`
	Poster     string `json:"poster,omitempty"`
	Theatrical int64  `json:"theatrical,omitempty"`
	Digital    int64  `json:"digital,omitempty"`
	Code       string `json:"code"`
	Source     string `json:"source,omitempty"`
	NextCheck  int64  `json:"nextCheck,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

func (s *Service) NewReleases(ctx context.Context) ([]NewRelease, error) {
	ctx = WithDiscoveryMemo(ctx)
	input := s.snapshotFor(ctx)
	cfg := input.availability
	movies, _, err := s.recent(ctx, hiddenMovies, input)
	if err != nil || len(movies) == 0 {
		if err != nil {
			return nil, err
		}
		return []NewRelease{}, nil
	}
	homes := map[core.RatingKey]time.Time{}
	if h, ok := s.d.Catalog.(interface {
		HomeReleases(context.Context, []core.RatingKey) (map[core.RatingKey]time.Time, error)
	}); ok {
		keys := make([]core.RatingKey, len(movies))
		for i := range movies {
			keys[i] = movies[i].Key
		}
		if got, e := h.HomeReleases(ctx, keys); e == nil {
			homes = got
		}
	}
	visible := map[core.RatingKey]bool{}
	for _, t := range s.FilterDiscovery(ctx, movies) {
		visible[t.Key] = true
	}
	var theatrical map[core.RatingKey]bool
	if cfg.ModeFor(hiddenMovies) == config.ModeDigital {
		var hidden []core.RatingKey
		for _, t := range movies {
			if !visible[t.Key] && homes[t.Key].IsZero() {
				hidden = append(hidden, t.Key)
			}
		}
		theatrical = s.theatricalOnlyMovies(ctx, hidden)
	}
	evidence := s.evidenceSources(ctx, movies)
	out := make([]NewRelease, 0, len(movies))
	for _, t := range movies {
		if !evidenceWindow(t, input.now, cfg) || !t.IsReleased(input.now) {
			continue
		}
		row := NewRelease{Key: t.Key.String(), Title: t.Title, Year: t.Year, Poster: posterURL(t.PosterPath), Theatrical: t.Released.Unix()}
		if at, known := homes[t.Key]; known && !at.IsZero() {
			row.Digital = at.Unix()
		}
		check, _ := s.titleCheck(ctx, t.Key)
		state := check.state
		row.Reason = check.reason
		src := evidence[t.Key]
		switch {
		case visible[t.Key] && src == searchEvidenceSource:
			row.Code = "search"
		case visible[t.Key] && src != "":
			row.Code = "playable"
			row.Source = src
		case visible[t.Key] && input.usesReleaseDate(t.Type):
			row.Code = "release_date"
		case visible[t.Key]:
			row.Code = "playable"
			row.Source = "date"
		case state == "quality":
			row.Code = "quality"
		case theatrical[t.Key]:
			row.Code = "theatrical"
		default:
			row.Code = "waiting"
		}
		out = append(out, row)
	}
	return out, nil
}

func (s *Service) evidenceSources(ctx context.Context, movies []core.Title) map[core.RatingKey]string {
	out := map[core.RatingKey]string{}
	if len(movies) == 0 {
		return out
	}
	names := map[string]string{}
	if s.d.Feeds != nil {
		for _, f := range s.d.Feeds.FeedSources() {
			names[f.ID] = f.Name
		}
	}
	gp := s.currentGatePolicy()
	for start := 0; start < len(movies); start += 400 {
		batch := movies[start:min(start+400, len(movies))]
		marks := make([]string, len(batch))
		args := make([]any, len(batch))
		for i, t := range batch {
			marks[i] = "?"
			args[i] = int64(t.Key)
		}
		if s.hasGateTable && gp != "" {
			gateArgs := append([]any{gp}, args...)
			if rows, err := s.db.QueryContext(ctx, `SELECT rating_key,source_id FROM availability_gate WHERE policy=? AND closed=0 AND rating_key IN (`+strings.Join(marks, ",")+`)`, gateArgs...); err == nil {
				for rows.Next() {
					var key int64
					var source string
					if rows.Scan(&key, &source) == nil && source != "" {
						name := names[source]
						if name == "" {
							name = source
						}
						out[core.RatingKey(key)] = name
					}
				}
				rows.Close()
			}
		}
		rows, err := s.db.QueryContext(ctx, `SELECT rating_key,source_id FROM availability_releases WHERE state='verified' AND rating_key IN (`+strings.Join(marks, ",")+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var key int64
			var source string
			if rows.Scan(&key, &source) == nil {
				name := names[source]
				if name == "" {
					name = source
				}
				out[core.RatingKey(key)] = name
			}
		}
		rows.Close()
	}
	return out
}

func posterURL(path string) string {
	if path == "" {
		return ""
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	return "/ether/api/image?path=" + url.QueryEscape(path) + "&w=" + strconv.Itoa(185)
}
