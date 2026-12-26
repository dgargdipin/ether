// Package mediux reads public artwork from MediUX.
package mediux

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	APIHost   = "api.mediux.io"
	ImageHost = "img.mediux.io"
	MaxAssets = 3000
	MaxSets   = 64
)

var (
	ErrInput       = errors.New("mediux: invalid input")
	ErrNotFound    = errors.New("mediux: artwork not found")
	ErrUnavailable = errors.New("mediux: provider unavailable")
	ErrLimit       = errors.New("mediux: import exceeds limits")
	ErrImage       = errors.New("mediux: unsupported image")
)

type LibraryOptions struct {
	LibraryID core.LibraryID `json:"libraryId"`
	Type      core.MediaType `json:"type"`
	Creators  []string       `json:"creators"`
	Language  string         `json:"language"`
	Slots     []AssetKind    `json:"slots"`
}

type Kind string

const (
	Movie        Kind = "movie"
	Show         Kind = "show"
	Collection   Kind = "collection"
	Boxset       Kind = "boxset"
	ImportedYAML Kind = "yaml"
)

type Ref struct {
	Kind Kind  `json:"setType"`
	ID   int64 `json:"setId"`
	YAML bool  `json:"yaml,omitempty"`
}

func (r Ref) path() (string, error) {
	var prefix string
	switch r.Kind {
	case Movie, Show, Collection:
		prefix = "/" + string(r.Kind) + "-set/"
	case Boxset:
		prefix = "/boxsets/"
	default:
		return "", ErrInput
	}
	if r.ID <= 0 {
		return "", ErrInput
	}
	if r.YAML {
		return prefix + strconv.FormatInt(r.ID, 10) + ".yaml", nil
	}
	return prefix + strconv.FormatInt(r.ID, 10), nil
}

type Creator struct {
	ID       string `json:"id,omitempty"`
	Username string `json:"username"`
}

type Header struct {
	ID              int64     `json:"id"`
	Title           string    `json:"title"`
	Creator         Creator   `json:"creator"`
	Language        string    `json:"language"`
	DownloadCount   int       `json:"downloadCount"`
	DownloadAverage int       `json:"downloadAverage"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type Art struct {
	ID                string `json:"id"`
	Extension         string `json:"extension"`
	Language          string `json:"language,omitempty"`
	JPEG              bool   `json:"jpeg,omitempty"`
	OriginalExtension string `json:"originalExtension,omitempty"`
}

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ImageURL constructs a w300 or original URL from the immutable ID.
// JPEG copies require a separately checked ImageRenditions policy.
func (a Art) ImageURL(thumb bool) (string, error) {
	if !uuid.MatchString(a.ID) {
		return "", ErrImage
	}
	if thumb {
		return "https://" + ImageHost + "/assets/w300/" + a.ID + ".avif", nil
	}
	ext := a.OriginalFormat()
	switch ext {
	case "jpg", "jpeg", "png", "webp", "svg", "avif":
		return "https://" + ImageHost + "/assets/original/" + a.ID + "." + ext, nil
	default:
		return "", ErrImage
	}
}

func (a Art) OriginalFormat() string {
	if a.JPEG {
		return a.OriginalExtension
	}
	return a.Extension
}

func (a Art) WantsJPEG(logo bool) bool {
	ext := a.OriginalFormat()
	return !logo && ext != "svg" && (a.JPEG || ext == "avif")
}

func (a Art) PlaceholderURL() (string, error) {
	if !uuid.MatchString(a.ID) {
		return "", ErrImage
	}
	return "https://" + ImageHost + "/assets/placeholder/" + a.ID + ".avif", nil
}

type AssetKind string

const (
	Poster           AssetKind = "poster"
	Backdrop         AssetKind = "backdrop"
	SeasonPoster     AssetKind = "season_poster"
	TitleCard        AssetKind = "title_card"
	Logo             AssetKind = "logo"
	CollectionPoster AssetKind = "collection_poster"
)

type Target struct {
	Kind       Kind   `json:"kind"`
	Provider   string `json:"provider"`
	ProviderID int64  `json:"providerId"`
	// Season -1 addresses the title. Season zero is valid for Specials.
	Season       int    `json:"season"`
	Episode      int    `json:"episode"`
	EpisodeID    int64  `json:"episodeId,omitempty"`
	SeasonID     int64  `json:"seasonId,omitempty"`
	CollectionID int64  `json:"collectionId,omitempty"`
	Title        string `json:"title,omitempty"`
}

type Asset struct {
	Set     Ref       `json:"set"`
	Kind    AssetKind `json:"kind"`
	Target  Target    `json:"target"`
	Art     Art       `json:"art"`
	Creator *Creator  `json:"creator,omitempty"`
}

type Set struct {
	Ref
	Header
	Members []Set   `json:"members,omitempty"`
	Assets  []Asset `json:"assets,omitempty"`
}

type entity struct {
	ID       int64    `json:"id"`
	Title    string   `json:"title"`
	Poster   *Art     `json:"poster"`
	Backdrop *Art     `json:"backdrop"`
	Logo     *Art     `json:"logo"`
	Seasons  []season `json:"seasons"`
	Movies   []entity `json:"movies"`
}

type season struct {
	ID           int64 `json:"id"`
	SeasonNumber *int  `json:"seasonNumber"`
	Poster       *Art  `json:"poster"`
	Backdrop     *Art  `json:"backdrop"`
	Episodes     []struct {
		ID            int64  `json:"id"`
		Title         string `json:"title"`
		EpisodeNumber int    `json:"episodeNumber"`
		Titlecard     *Art   `json:"titlecard"`
	} `json:"episodes"`
}

type entitySet struct {
	Header
	Kind       string      `json:"kind"`
	Movie      *entity     `json:"movie"`
	Show       *entity     `json:"show"`
	Collection *entity     `json:"collection"`
	Sets       []entitySet `json:"sets"`
}

func (p entitySet) set(ref Ref, remaining *int) (Set, error) {
	expected := string(ref.Kind) + "Set"
	if ref.Kind == Boxset {
		expected = "boxset"
	}
	if ref.ID <= 0 || p.ID != ref.ID || p.Kind != expected {
		return Set{}, ErrUnavailable
	}
	set := Set{Ref: ref, Header: p.Header}
	var creator *Creator
	if p.Creator.Username != "" {
		creator = &p.Creator
	}
	add := func(kind AssetKind, target Target, art *Art) {
		if art != nil && *remaining >= 0 {
			if art.Language == "" {
				copy := *art
				copy.Language = p.Language
				art = &copy
			}
			set.Assets = append(set.Assets, Asset{Set: ref, Kind: kind, Target: target, Art: *art, Creator: creator})
			*remaining--
		}
	}
	addTitle := func(kind Kind, e entity, collection int64) {
		target := Target{Kind: kind, Provider: "tmdb", ProviderID: e.ID, Title: e.Title, Season: -1, CollectionID: collection}
		poster := Poster
		if kind == Collection {
			poster = CollectionPoster
		}
		add(poster, target, e.Poster)
		add(Backdrop, target, e.Backdrop)
		add(Logo, target, e.Logo)
	}
	switch ref.Kind {
	case Movie:
		if p.Movie == nil || p.Movie.ID <= 0 {
			return Set{}, ErrUnavailable
		}
		addTitle(Movie, *p.Movie, 0)
	case Show:
		if p.Show == nil || p.Show.ID <= 0 {
			return Set{}, ErrUnavailable
		}
		addTitle(Show, *p.Show, 0)
		for _, s := range p.Show.Seasons {
			if s.SeasonNumber == nil || *s.SeasonNumber < 0 {
				return Set{}, ErrUnavailable
			}
			target := Target{Kind: Show, Provider: "tmdb", ProviderID: p.Show.ID, Title: p.Show.Title, Season: *s.SeasonNumber, SeasonID: s.ID}
			add(SeasonPoster, target, s.Poster)
			add(Backdrop, target, s.Backdrop)
			for _, e := range s.Episodes {
				if e.EpisodeNumber <= 0 {
					return Set{}, ErrUnavailable
				}
				child := target
				child.Title, child.Episode, child.EpisodeID = e.Title, e.EpisodeNumber, e.ID
				add(TitleCard, child, e.Titlecard)
			}
		}
	case Collection:
		if p.Collection == nil || p.Collection.ID <= 0 {
			return Set{}, ErrUnavailable
		}
		addTitle(Collection, *p.Collection, 0)
		for _, movie := range p.Collection.Movies {
			if movie.ID <= 0 {
				return Set{}, ErrUnavailable
			}
			addTitle(Movie, movie, p.Collection.ID)
		}
	case Boxset:
		if len(p.Sets) > MaxSets {
			return Set{}, ErrLimit
		}
		for _, member := range p.Sets {
			kind, _ := strings.CutSuffix(member.Kind, "Set")
			if kind != string(Movie) && kind != string(Show) && kind != string(Collection) {
				return Set{}, ErrUnavailable
			}
			// The API omits a member's creator when it shares the boxset's
			// creator. Mediux boxsets only group the owner's own sets.
			if member.Creator.Username == "" {
				member.Creator = p.Creator
			}
			child, err := member.set(Ref{Kind: Kind(kind), ID: member.ID}, remaining)
			if err != nil {
				return Set{}, err
			}
			set.Members = append(set.Members, child)
		}
	default:
		return Set{}, fmt.Errorf("%w: %s", ErrInput, ref.Kind)
	}
	if *remaining < 0 {
		return Set{}, ErrLimit
	}
	return set, nil
}
