package collections

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

type networkBrand struct {
	id    int
	color string
}

var networkBrands = map[string]networkBrand{
	"netflix":     {213, "#e50914"},  // Netflix Brand Site, netflix.com/brand
	"hulu":        {453, "#1ce783"},  // Hulu Press, press.hulu.com
	"disney+":     {2739, "#02d6e8"}, // Disney+ brand identity, disneyplus.com
	"apple tv+":   {2552, "#000000"}, // Apple TV identity, apple.com/apple-tv
	"paramount+":  {4330, "#0064ff"}, // Paramount+ brand identity, paramountplus.com
	"prime video": {1024, "#00a8e1"}, // Prime Video brand assets, amazon.com/primevideo
	"hbo max":     {3186, "#002be7"}, // HBO Max brand identity, hbomax.com
	"peacock":     {3353, "#000000"}, // Peacock brand identity, peacocktv.com
	"starz":       {318, "#000000"},  // STARZ brand identity, starz.com
	"amc+":        {4661, "#00e5ff"}, // AMC+ brand identity, amcplus.com
}

type networkArtworkIndex interface {
	NetworkArtwork(context.Context, string) (int, string, error)
	NetworkArtworkByID(context.Context, int) (string, error)
}

type networkWordmarkClient interface {
	NetworkWordmark(context.Context, int) (string, error)
	ImageURL(string, string) string
	HasKey() bool
}

type networkArtworkEntry struct {
	path    string
	retryAt time.Time
}

type networkArtworkCache struct {
	mu      sync.Mutex
	results *lru.Cache[string, networkArtworkEntry]
	pending map[string]bool
}

func networkArtworkName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	for canonical, aliases := range networkAliases {
		for _, alias := range aliases {
			if strings.EqualFold(alias, name) {
				return canonical
			}
		}
	}
	return name
}

// NetworkCardArtwork returns the current image and optionally starts a lookup
// for a visible network. Both the catalogue read and the TMDB fallback run in
// the background. TMDB owns the durable response cache for its fallback.
func (s *Service) NetworkCardArtwork(ctx context.Context, name string, start bool) core.NetworkCardArtwork {
	return s.networkCardArtwork(ctx, name, 0, start)
}

func (s *Service) networkCardArtwork(ctx context.Context, name string, id int, start bool) core.NetworkCardArtwork {
	label := strings.ToLower(strings.TrimSpace(name))
	name = networkArtworkName(label)
	result := core.NetworkCardArtwork{LogoPath: networkLogos[label], BrandColor: networkBrands[name].color}
	if result.BrandColor == "" {
		result.BrandColor = "#222222"
	}
	if s.homeNetworkNames != nil {
		for _, raw := range s.homeNetworkNames() {
			configured, logo, _ := strings.Cut(raw, "|")
			if strings.EqualFold(strings.TrimSpace(configured), label) {
				if logo = strings.TrimSpace(logo); networkLogoPath.MatchString(logo) {
					result.LogoPath = logo
					return s.networkArtworkURL(result)
				}
				break
			}
		}
	}
	key := "network-wordmark:" + name
	if id > 0 {
		key = "network-wordmark-id:" + strconv.Itoa(id)
	}
	path, _ := reqmemo.Do(ctx, key, func() (string, error) {
		cache := &s.networkArtwork
		cache.mu.Lock()
		defer cache.mu.Unlock()
		if cache.results != nil {
			entry, _ := cache.results.Get(key)
			return entry.path, nil
		}
		return "", nil
	})
	if start {
		s.queueNetworkArtwork(key, name, id)
	}
	if path != "" {
		result.LogoPath, result.LogoIsWordmark = path, true
	}
	return s.networkArtworkURL(result)
}

func (s *Service) networkArtworkURL(art core.NetworkCardArtwork) core.NetworkCardArtwork {
	if tmdb, ok := s.opts.tmdb.(networkWordmarkClient); ok && art.LogoPath != "" {
		art.LogoURL = tmdb.ImageURL(art.LogoPath, "original")
	}
	return art
}

func (s *Service) queueNetworkArtwork(key, name string, id int) {
	cache := &s.networkArtwork
	cache.mu.Lock()
	if cache.results == nil {
		cache.results = lru.New(lru.Options[string, networkArtworkEntry]{MaxEntries: 2048})
		cache.pending = make(map[string]bool)
	}
	entry, _ := cache.results.Get(key)
	if cache.pending[key] || len(cache.pending) >= 128 || time.Now().Before(entry.retryAt) {
		cache.mu.Unlock()
		return
	}
	cache.pending[key] = true
	cache.mu.Unlock()
	if s.background.Start(func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		path, err := s.resolveNetworkArtwork(ctx, name, id)
		retry := 10 * time.Minute
		if err != nil || path == "" {
			retry = time.Minute
			path = entry.path
		}
		cache.mu.Lock()
		cache.results.Add(key, networkArtworkEntry{path: path, retryAt: time.Now().Add(retry)})
		delete(cache.pending, key)
		cache.mu.Unlock()
	}) {
		return
	}
	cache.mu.Lock()
	delete(cache.pending, key)
	cache.mu.Unlock()
}

func (s *Service) resolveNetworkArtwork(ctx context.Context, name string, id int) (string, error) {
	index, hasIndex := s.cat.(networkArtworkIndex)
	if hasIndex && id > 0 {
		if path, err := index.NetworkArtworkByID(ctx, id); err != nil || path != "" {
			return path, err
		}
	}
	if hasIndex && id == 0 {
		for _, label := range append([]string{name}, networkAliases[name]...) {
			found, path, err := index.NetworkArtwork(ctx, strings.ToLower(label))
			if err != nil || path != "" {
				return path, err
			}
			if id == 0 {
				id = found
			}
		}
	}
	if id == 0 {
		id = networkBrands[name].id
	}
	if id == 0 {
		for _, network := range knownNetworks {
			if networkArtworkName(network.Name) == name {
				id = int(network.ID)
				break
			}
		}
	}
	if tmdb, ok := s.opts.tmdb.(networkWordmarkClient); ok && id > 0 && tmdb.HasKey() {
		return tmdb.NetworkWordmark(ctx, id)
	}
	return "", nil
}

func applyNetworkArtwork(card *core.Collection, art core.NetworkCardArtwork) {
	card.BrandColor, card.LogoIsWordmark = art.BrandColor, art.LogoIsWordmark
	if art.LogoPath != "" {
		if card.Key.IsHomeNetwork() && art.LogoIsWordmark {
			card.NetworkFallbackLogo = card.LogoPath
		}
		card.LogoPath, card.PosterPath = art.LogoPath, art.LogoPath
	}
}

func (s *Service) networkCollectionArtwork(ctx context.Context, spec core.CollectionSpec) core.NetworkCardArtwork {
	if len(spec.Rules) != 1 {
		return core.NetworkCardArtwork{}
	}
	rule := spec.Rules[0]
	if rule.Op != "is" && rule.Op != "in" {
		return core.NetworkCardArtwork{}
	}
	switch {
	case rule.Field == "tmdbNetwork":
		refs, _, err := refList(rule.Value)
		if err == nil && len(refs) == 1 {
			name := refs[0].Name
			if known, ok := networkByID(refs[0].ID); ok {
				name = known
			} else if name == "" {
				name = rule.Label
			}
			return s.networkCardArtwork(ctx, name, int(refs[0].ID), true)
		}
	case rule.Field == "network" || strings.HasPrefix(spec.TemplateID, "network-"):
		if names, err := stringList(rule.Value); err == nil && len(names) > 0 {
			return s.NetworkCardArtwork(ctx, names[0], true)
		}
	}
	return core.NetworkCardArtwork{}
}
