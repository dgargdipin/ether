package fanart

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/artwork/selection"
	"github.com/braedonsaunders/ether/internal/core"
)

const artworkHost = "assets.fanart.tv"

var (
	numericIDPattern = regexp.MustCompile(`^[0-9]+$`)
	imdbIDPattern    = regexp.MustCompile(`^tt[0-9]{5,12}$`)
)

type artItem struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Lang   string `json:"lang"`
	Likes  string `json:"likes"`
	Season string `json:"season,omitempty"`
}

type moviePayload struct {
	MoviePoster     []artItem `json:"movieposter"`
	MovieBackground []artItem `json:"moviebackground"`
	HDMovieLogo     []artItem `json:"hdmovielogo"`
	MovieLogo       []artItem `json:"movielogo"`
	MovieThumb      []artItem `json:"moviethumb"`
}

type tvPayload struct {
	TVPoster       []artItem `json:"tvposter"`
	ShowBackground []artItem `json:"showbackground"`
	HDTVLogo       []artItem `json:"hdtvlogo"`
	ClearLogo      []artItem `json:"clearlogo"`
	TVThumb        []artItem `json:"tvthumb"`
	SeasonPoster   []artItem `json:"seasonposter"`
	SeasonThumb    []artItem `json:"seasonthumb"`
}

type rankedImage struct {
	file     core.ArtworkImageFile
	tierRank int // lower is higher priority (0 = HD logo, 1 = SD logo)
}

func imageURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "http://"+artworkHost+"/") {
		raw = "https://" + strings.TrimPrefix(raw, "http://")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != artworkHost ||
		u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || u.Path == "" {
		return ""
	}
	return u.String()
}

func artworkLanguage(lang string) string {
	lang = strings.TrimSpace(lang)
	if lang == "" || lang == "00" {
		return ""
	}
	return selection.Locale(lang)
}

func parseLikes(raw string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return 0
	}
	return v
}

func rankItems(pref selection.Preference, groups ...[]artItem) []core.ArtworkImageFile {
	var ranked []rankedImage
	for tier, items := range groups {
		for _, item := range items {
			u := imageURL(item.URL)
			if u == "" {
				continue
			}
			ranked = append(ranked, rankedImage{
				file: core.ArtworkImageFile{
					FilePath: u,
					ISO639:   artworkLanguage(item.Lang),
					VoteAvg:  parseLikes(item.Likes),
				},
				tierRank: tier,
			})
		}
	}
	if len(ranked) == 0 {
		return nil
	}
	slices.SortStableFunc(ranked, func(a, b rankedImage) int {
		if diff := pref.Rank(b.file.ISO639) - pref.Rank(a.file.ISO639); diff != 0 {
			return diff
		}
		if diff := a.tierRank - b.tierRank; diff != 0 {
			return diff
		}
		if a.file.VoteAvg > b.file.VoteAvg {
			return -1
		}
		if a.file.VoteAvg < b.file.VoteAvg {
			return 1
		}
		return 0
	})
	out := make([]core.ArtworkImageFile, len(ranked))
	for i := range ranked {
		out[i] = ranked[i].file
	}
	return out
}

func filterSeason(items []artItem, season string) []artItem {
	if len(items) == 0 {
		return nil
	}
	var out []artItem
	for _, item := range items {
		if strings.TrimSpace(item.Season) == season {
			out = append(out, item)
		}
	}
	return out
}

func validNumericID(id string) bool {
	return numericIDPattern.MatchString(id) && id != "0"
}

func parseSeasonRef(raw string) (tvdbID, season string, ok bool) {
	tvdbID, season, found := strings.Cut(raw, ":")
	if !found || !validNumericID(tvdbID) || !numericIDPattern.MatchString(season) {
		return "", "", false
	}
	return tvdbID, season, true
}

// Images fetches Fanart.tv artwork for ref using apiKey and ranks candidates
// for lang.
func (c *Client) Images(ctx context.Context, apiKey string, project bool, ref core.ProviderRef, lang string) (core.Artwork, error) {
	pref := selection.New(lang, "")
	switch ref.Type {
	case core.TypeMovie:
		id := strings.TrimSpace(ref.ID)
		if !validNumericID(id) && !imdbIDPattern.MatchString(id) {
			return core.Artwork{}, core.ErrNotFound
		}
		raw, err := c.fetchJSON(ctx, "/movies/"+id, apiKey, project)
		if err != nil {
			return core.Artwork{}, err
		}
		var payload moviePayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return core.Artwork{}, ErrInvalidResponse
		}
		return core.Artwork{
			Posters:   rankItems(pref, payload.MoviePoster),
			Backdrops: rankItems(pref, payload.MovieBackground),
			Logos:     rankItems(pref, payload.HDMovieLogo, payload.MovieLogo),
			Thumbs:    rankItems(pref, payload.MovieThumb),
		}, nil

	case core.TypeShow:
		id := strings.TrimSpace(ref.ID)
		if !validNumericID(id) {
			return core.Artwork{}, core.ErrNotFound
		}
		raw, err := c.fetchJSON(ctx, "/tv/"+id, apiKey, project)
		if err != nil {
			return core.Artwork{}, err
		}
		var payload tvPayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return core.Artwork{}, ErrInvalidResponse
		}
		return core.Artwork{
			Posters:   rankItems(pref, payload.TVPoster),
			Backdrops: rankItems(pref, payload.ShowBackground),
			Logos:     rankItems(pref, payload.HDTVLogo, payload.ClearLogo),
			Thumbs:    rankItems(pref, payload.TVThumb),
		}, nil

	case core.TypeSeason:
		tvdbID, season, ok := parseSeasonRef(strings.TrimSpace(ref.ID))
		if !ok {
			return core.Artwork{}, core.ErrNotFound
		}
		raw, err := c.fetchJSON(ctx, "/tv/"+tvdbID, apiKey, project)
		if err != nil {
			return core.Artwork{}, err
		}
		var payload tvPayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return core.Artwork{}, ErrInvalidResponse
		}
		return core.Artwork{
			Posters: rankItems(pref, filterSeason(payload.SeasonPoster, season)),
			Thumbs:  rankItems(pref, filterSeason(payload.SeasonThumb, season)),
		}, nil

	default:
		return core.Artwork{}, core.ErrUnsupported
	}
}
