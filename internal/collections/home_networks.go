package collections

import (
	"cmp"
	"context"
	"hash/fnv"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

const networkTitleWindow = 200

// The TMDB brand images are independent of catalogue membership.
var networkLogos = map[string]string{
	"hbo max":     "/aS2zvJWn9mwiCOeaaCkIh4wleZS.jpg",
	"netflix":     "/9A1JSVmSxsyaBK4SUFsYVqbAYfW.jpg",
	"disney+":     "/dgPueyEdOwpQ10fjuhL2WYFQwQs.jpg",
	"hulu":        "/giwM8XX4V2AQb9vsoN7yti82tKK.jpg",
	"prime video": "/68MNrwlkpF7WnmNPXLah69CR5cb.jpg",
	"apple tv+":   "/A3WLxoSkmuxwaQkpfwL6H8WwWwM.jpg",
	"paramount+":  "/fts6X10Jn4QT0X6ac3udKEn2tJA.jpg",
	"peacock":     "/d9cPwjnMYUEdjsfPuX96akc807z.jpg",
	"starz":       "/pDcaPupcS7YxKce2sQePrq8k1gK.jpg",
	"amc+":        "/j96rCGRPVyOWkXAJXVffl3Jy3OR.jpg",
}

var networkAliases = map[string][]string{
	"hbo max":   {"Max"},
	"apple tv+": {"Apple TV"},
	"amc+":      {"AMC Plus"},
	"itv":       {"ITV1"},
}

var networkLogoPath = regexp.MustCompile(`^/[a-zA-Z0-9_-]+\.(jpg|png|webp)$`)

type homeNetwork struct {
	card  core.Collection
	names []string
}

func WithHomeNetworkCollections(names func() []string, filters func(context.Context, *core.User) ([]core.Filter, error)) Option {
	return func(s *Service) {
		s.homeNetworkNames, s.homeNetworkFilters = names, filters
	}
}

func (s *Service) homeNetworks() []homeNetwork {
	if s.homeNetworkNames == nil {
		return nil
	}
	var networks []homeNetwork
	seen := map[core.RatingKey]bool{}
	for _, raw := range s.homeNetworkNames() {
		name, logo, _ := strings.Cut(raw, "|")
		name = strings.TrimSpace(name)
		if name == "" || len(name) > 80 {
			continue
		}
		fold := strings.ToLower(name)
		hash := fnv.New64a()
		_, _ = hash.Write([]byte(fold))
		key := core.HomeNetworkKey(hash.Sum64())
		if seen[key] {
			continue
		}
		seen[key] = true
		if logo = strings.TrimSpace(logo); !networkLogoPath.MatchString(logo) {
			logo = networkLogos[strings.ToLower(name)]
		}
		names := append([]string{name}, networkAliases[strings.ToLower(name)]...)
		networks = append(networks, homeNetwork{core.Collection{Key: key, Title: name, Kind: "network", Type: core.TypeShow, LogoPath: logo, PosterPath: logo, GeneratedPoster: s.art != nil}, names})
		if len(networks) == core.MaxCollectionCards {
			break
		}
	}
	return networks
}

func (s *Service) HomeNetworkKeys() []core.RatingKey {
	var keys []core.RatingKey
	for _, n := range s.homeNetworks() {
		keys = append(keys, n.card.Key)
	}
	return keys
}

type networkFacetSource interface {
	HomeNetworkPresence(context.Context, []core.Filter, []string) (map[string]core.RatingKey, error)
	HomeNetworkWindow(context.Context, []core.Filter, []string, int) ([]core.Title, error)
}

func (s *Service) networkFilters(ctx context.Context, u *core.User) ([]core.Filter, error) {
	return reqmemo.Do(ctx, "home-network-filters:"+strconv.FormatInt(u.ID, 10), func() ([]core.Filter, error) {
		return s.homeNetworkFilters(ctx, u)
	})
}

func (s *Service) networkPresence(ctx context.Context, u *core.User, networks []homeNetwork) (map[string]core.RatingKey, error) {
	source, ok := s.cat.(networkFacetSource)
	if !ok || u == nil || len(networks) == 0 {
		return nil, nil
	}
	return reqmemo.Do(ctx, "home-network-presence:"+strconv.FormatInt(u.ID, 10), func() (map[string]core.RatingKey, error) {
		filters, err := s.networkFilters(ctx, u)
		if err != nil {
			return nil, err
		}
		var names []string
		seen := map[string]bool{}
		for _, network := range networks {
			for _, name := range network.names {
				name = strings.ToLower(name)
				if !seen[name] {
					seen[name] = true
					names = append(names, name)
				}
			}
		}
		return source.HomeNetworkPresence(ctx, filters, names)
	})
}

func (n homeNetwork) visibleKey(proofs map[string]core.RatingKey) core.RatingKey {
	for _, name := range n.names {
		if key := proofs[strings.ToLower(name)]; key != 0 {
			return key
		}
	}
	return 0
}

func (s *Service) networkWindow(ctx context.Context, u *core.User, key core.RatingKey) (core.Collection, []core.Title, error) {
	source, ok := s.cat.(networkFacetSource)
	if !ok || u == nil {
		return core.Collection{}, nil, core.ErrNotFound
	}
	ctx = core.WithCatalogViewer(ctx, u)
	networks := s.homeNetworks()
	for _, n := range networks {
		if n.card.Key != key {
			continue
		}
		filters, err := s.networkFilters(ctx, u)
		if err != nil {
			return core.Collection{}, nil, err
		}
		titles, err := source.HomeNetworkWindow(ctx, filters, n.names, networkTitleWindow)
		if err != nil {
			return core.Collection{}, nil, err
		}
		if len(titles) != 0 {
			orderNetworkTitles(titles, s.now())
			applyNetworkArtwork(&n.card, s.NetworkCardArtwork(ctx, n.card.Title, false))
			return n.card, titles, nil
		}
		break
	}
	return core.Collection{}, nil, core.ErrNotFound
}

func (s *Service) networkCardPage(ctx context.Context, u *core.User, key core.RatingKey, after int64, offset, limit int, layout *core.Collection) ([]core.CollectionCardMember, string, error) {
	card, titles, err := s.networkWindow(ctx, u, key)
	if err != nil {
		return nil, "", err
	}
	keys := make([]core.RatingKey, len(titles))
	for i, title := range titles {
		keys[i] = title.Key
	}
	if layout != nil {
		*layout = card
	}
	var members []core.CollectionCardMember
	for i, title := range titles {
		if i < offset || int64(i) <= after {
			continue
		}
		if len(members) >= limit {
			break
		}
		members = append(members, core.CollectionCardMember{Position: int64(i), Key: title.Key})
	}
	return members, buildHash(core.CollectionSpec{}, keys, nil), nil
}

// Rank the existing popularity-index window by recent activity. A show that
// last aired years ago needs substantially more popularity to lead the page.
func orderNetworkTitles(titles []core.Title, now time.Time) {
	type rank struct {
		score    float64
		activity time.Time
	}
	ranks := make(map[core.RatingKey]rank, len(titles))
	for _, title := range titles {
		activity := title.Released
		if title.LastAirDate.After(activity) && !title.LastAirDate.After(now) {
			activity = title.LastAirDate
		}
		age := max(now.Sub(activity).Hours()/24, 0)
		popularity := math.Log1p(max(title.Popularity, 0)) + 0.25*math.Log1p(float64(max(title.VoteCount, 0)))
		decay := 1 + age/180
		ranks[title.Key] = rank{popularity / (decay * decay), activity}
	}
	slices.SortFunc(titles, func(a, b core.Title) int {
		x, y := ranks[a.Key], ranks[b.Key]
		return cmp.Or(cmp.Compare(y.score, x.score), y.activity.Compare(x.activity), cmp.Compare(a.Key, b.Key))
	})
}

// QueueHomeNetworkArtwork starts lookups for the visible cards selected for Home.
func (s *Service) QueueHomeNetworkArtwork(ctx context.Context, cards []core.Collection) {
	for _, card := range cards {
		if card.Key.IsHomeNetwork() {
			s.NetworkCardArtwork(ctx, card.Title, true)
		}
	}
}
