package plexmeta

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plexprovider"
	"github.com/braedonsaunders/ether/internal/retryafter"
)

type providerItem struct {
	Slug                  string  `json:"slug"`
	GUID                  string  `json:"guid"`
	Type                  string  `json:"type"`
	Title                 string  `json:"title"`
	Summary               string  `json:"summary"`
	Tagline               string  `json:"tagline"`
	Year                  int     `json:"year"`
	OriginallyAvailableAt string  `json:"originallyAvailableAt"`
	ContentRating         string  `json:"contentRating"`
	Studio                string  `json:"studio"`
	Thumb                 string  `json:"thumb"`
	Art                   string  `json:"art"`
	Rating                float64 `json:"rating"`
	AudienceRating        float64 `json:"audienceRating"`
	RatingImage           string  `json:"ratingImage"`
	AudienceRatingImage   string  `json:"audienceRatingImage"`
	Index                 *int    `json:"index"`
	ParentIndex           *int    `json:"parentIndex"`
	Genre                 []struct {
		Tag string `json:"tag"`
	} `json:"Genre"`
	Role     []providerPerson `json:"Role"`
	Director []providerPerson `json:"Director"`
	Writer   []providerPerson `json:"Writer"`
	// The provider also sends Guid, Rating, Studio and Summary arrays.
	// encoding/json matches keys case-insensitively, so without their own
	// fields they land in guid/rating/studio/summary and fail the decode.
	GUIDs     json.RawMessage `json:"Guid"`
	Ratings   json.RawMessage `json:"Rating"`
	Studios   json.RawMessage `json:"Studio"`
	Summaries json.RawMessage `json:"Summary"`
}

type providerPerson struct {
	Tag   string `json:"tag"`
	Role  string `json:"role"`
	Thumb string `json:"thumb"`
}

func (it providerItem) ProviderIdentity() (string, string) {
	return it.GUID, it.Type
}

func (s *Service) refresh(ctx context.Context, k core.RatingKey) error {
	guid := s.o.GUID(ctx, k)
	if guid == "" {
		return nil
	}
	hex, kind := guidHex(guid)
	if hex == "" {
		return nil
	}
	items, total, err := s.getItems(ctx, "/library/metadata/"+url.PathEscape(hex))
	if err != nil {
		return err
	}
	item, selection := plexprovider.SelectTitle(items, total, guid, kind)
	var found Overlay
	switch selection {
	case plexprovider.TitleExact, plexprovider.TitleFallback:
		found = overlayFrom(item, s.o.BaseURL)
	case plexprovider.TitleInconsistent:
		return plexprovider.ErrInvalidPage
	}
	return s.store(ctx, k, guid, found, s.o.Now())
}

func overlayFrom(item providerItem, base string) Overlay {
	o := Overlay{
		Slug:                strings.TrimSpace(item.Slug),
		ContentRating:       strings.TrimSpace(item.ContentRating),
		Year:                item.Year,
		Summary:             strings.TrimSpace(item.Summary),
		Tagline:             strings.TrimSpace(item.Tagline),
		Studio:              strings.TrimSpace(item.Studio),
		ThumbURL:            allowedPlexImage(absURL(base, item.Thumb)),
		ArtURL:              allowedPlexImage(absURL(base, item.Art)),
		Rating:              item.Rating,
		AudienceRating:      item.AudienceRating,
		RatingImage:         strings.TrimSpace(item.RatingImage),
		AudienceRatingImage: strings.TrimSpace(item.AudienceRatingImage),
	}
	// Keep scalar metadata usable even if the provider sends a malformed array.
	var scores []Rating
	if json.Unmarshal(item.Ratings, &scores) == nil {
		o.Ratings = scores
	}
	if t, err := time.Parse("2006-01-02", item.OriginallyAvailableAt); err == nil {
		o.AvailableAt = t
		if o.Year == 0 {
			o.Year = t.Year()
		}
	}
	for _, g := range item.Genre {
		if tag := strings.TrimSpace(g.Tag); tag != "" {
			o.Genres = append(o.Genres, tag)
		}
	}
	o.Cast = peopleFrom(base, item.Role)
	o.Directors = peopleFrom(base, item.Director)
	o.Writers = peopleFrom(base, item.Writer)
	return o
}

func peopleFrom(base string, in []providerPerson) []Person {
	out := make([]Person, 0, len(in))
	for _, p := range in {
		if name := strings.TrimSpace(p.Tag); name != "" {
			out = append(out, Person{Name: name, Role: strings.TrimSpace(p.Role), Thumb: allowedPlexImage(absURL(base, p.Thumb))})
		}
	}
	return out
}

func allowedPlexImage(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || !ImageHost(u.Host) {
		return ""
	}
	return raw
}

func absURL(base, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") {
		return raw
	}
	if strings.HasPrefix(raw, "/") {
		return strings.TrimRight(base, "/") + raw
	}
	return raw
}

func guidHex(guid string) (hex, kind string) {
	for _, k := range []string{"movie", "show", "season", "episode"} {
		prefix := "plex://" + k + "/"
		if strings.HasPrefix(guid, prefix) && len(guid) == len(prefix)+24 {
			return strings.TrimPrefix(guid, prefix), k
		}
	}
	return "", ""
}

func (s *Service) getItems(ctx context.Context, path string) ([]providerItem, int, error) {
	u := strings.TrimRight(s.o.BaseURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("Plex metadata request invalid")
	}
	if s.o.Token != nil {
		req.Header.Set("X-Plex-Token", s.o.Token())
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Product", "Ether")
	req.Header.Set("X-Plex-Client-Identifier", s.clientID())
	req.Header.Set("X-Plex-Container-Start", "0")
	req.Header.Set("X-Plex-Container-Size", strconv.Itoa(pageSize))
	client := *s.o.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		s.brk.Failure(0, false)
		return nil, 0, fmt.Errorf("Plex metadata unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		wait, _ := retryafter.Parse(resp.Header.Get("Retry-After"), s.o.Now(), 24*time.Hour)
		s.brk.Failure(wait, true)
		return nil, 0, fmt.Errorf("Plex metadata HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNotFound {
		s.brk.Success()
		return nil, 0, nil
	}
	if resp.StatusCode != http.StatusOK {
		s.brk.Failure(0, false)
		return nil, 0, fmt.Errorf("Plex metadata HTTP %d", resp.StatusCode)
	}
	items, total, err := plexprovider.ReadPage[providerItem](resp.Body)
	if err != nil {
		s.brk.Failure(0, false)
		return nil, 0, err
	}
	s.brk.Success()
	return items, total, nil
}

// ImageHost reports whether host is a Plex artwork CDN Ether may proxy.
func ImageHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if i := strings.LastIndexByte(h, ':'); i > 0 && !strings.HasSuffix(h, "]") {
		h = h[:i]
	}
	switch h {
	case "metadata-static.plex.tv", "image.plex.tv", "images.plex.tv", "metadata.provider.plex.tv":
		return true
	}
	return false
}
