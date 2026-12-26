package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/artwork"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/mediux"
	"golang.org/x/sync/errgroup"
)

const mediuxAdminBase = "/ether/api/artwork/mediux"

type ownerMediUX struct {
	app          *App
	client       *mediux.Client
	previewStore *artworkservice.Source
	remoteMu     sync.Mutex
	remoteWork   map[context.Context]context.CancelCauseFunc
}

func (a *App) mediuxArtwork() admin.MediUXService {
	if a.artwork == nil || a.images == nil || a.catalog == nil || a.collections == nil {
		return nil
	}
	a.mediuxOnce.Do(func() {
		previews := a.artwork
		if a.opts.fixtureMediUXTransport != nil && a.opts.fixtureNow != nil {
			fixture := *previews
			fixture.Now = a.opts.fixtureNow
			previews = &fixture
		}
		a.mediuxService = &ownerMediUX{app: a, client: mediux.NewWithTransport(a.opts.fixtureMediUXTransport), previewStore: previews}
		a.cfg.Subscribe(a.mediuxService.configChanged)
	})
	return a.mediuxService
}

func (m *ownerMediUX) BeginRemote(ctx context.Context) (context.Context, func(), error) {
	m.remoteMu.Lock()
	defer m.remoteMu.Unlock()
	if m.app.cfg.Read().MediUX.Disabled {
		return nil, nil, admin.ErrMediUXDisabled
	}
	work, cancel := context.WithCancelCause(ctx)
	if m.remoteWork == nil {
		m.remoteWork = make(map[context.Context]context.CancelCauseFunc)
	}
	m.remoteWork[work] = cancel
	return work, func() {
		m.remoteMu.Lock()
		delete(m.remoteWork, work)
		m.remoteMu.Unlock()
		cancel(nil)
	}, nil
}

func (m *ownerMediUX) configChanged(cfg config.Config) {
	if !cfg.MediUX.Disabled {
		return
	}
	m.remoteMu.Lock()
	defer m.remoteMu.Unlock()
	if m.app.cfg.Read().MediUX.Disabled {
		for _, cancel := range m.remoteWork {
			cancel(admin.ErrMediUXDisabled)
		}
		clear(m.remoteWork)
	}
}

func artworkOwner(owner int64) *core.Viewer { return &core.Viewer{ID: owner, IsOwner: true} }

type mediuxSetCard struct {
	SetID       string              `json:"setId"`
	SetType     mediux.Kind         `json:"setType"`
	Title       string              `json:"title"`
	Creator     mediux.Creator      `json:"creator"`
	Languages   []string            `json:"languages"`
	Textless    bool                `json:"textless"`
	Popularity  int                 `json:"popularity"`
	DateUpdated time.Time           `json:"dateUpdated"`
	Counts      map[string]int      `json:"counts"`
	Thumbs      []map[string]string `json:"thumbs"`
}

func mediuxCard(set mediux.Set, summary bool) mediuxSetCard {
	card := mediuxSetCard{SetID: strconv.FormatInt(set.Ref.ID, 10), SetType: set.Kind, Title: set.Title, Creator: set.Creator,
		Popularity: max(set.DownloadAverage, set.DownloadCount), DateUpdated: set.UpdatedAt,
		Counts: map[string]int{}, Thumbs: []map[string]string{}, Languages: []string{}}
	if set.Language != "" {
		card.Languages = append(card.Languages, set.Language)
	}
	available := make(map[mediux.AssetKind]mediux.Asset)
	for _, asset := range mediuxAssets(set) {
		card.Counts[mediuxAssetCountKey(asset.Kind)]++
		rep := mediuxRepresentativeKind(asset.Kind)
		if _, found := available[rep]; !found {
			available[rep] = asset
		}
		if lang := asset.Art.Language; lang != "" && !slices.Contains(card.Languages, lang) {
			card.Languages = append(card.Languages, lang)
		}
	}
	card.Textless = slices.Contains(card.Languages, "xx")
	if set.Ref.ID > 0 {
		for _, kind := range []mediux.AssetKind{mediux.Poster, mediux.Backdrop, mediux.SeasonPoster, mediux.TitleCard} {
			show := set.Kind == mediux.Show
			asset, found := available[kind]
			if !found && !(summary && (show || kind == mediux.Poster || kind == mediux.Backdrop)) {
				continue
			}
			ref := set.Ref
			username := ""
			if summary {
				username = set.Creator.Username
			} else if credit := artworkservice.MediuxAssetAttribution(asset, set.Ref, set.Creator, ""); credit != nil {
				username = credit.CreatorUsername
			}
			if ref.Kind == mediux.Boxset && asset.Set.ID > 0 {
				ref = asset.Set
			}
			imageURL := mediuxThumbnailURL(ref, kind)
			thumb := map[string]string{"kind": string(kind), "label": set.Title,
				"imageUrl": imageURL, "describeUrl": imageURL + "&describe=1"}
			if username != "" {
				thumb["creatorUsername"] = username
			}
			card.Thumbs = append(card.Thumbs, thumb)
		}
	}
	return card
}

func mediuxAssetCountKey(kind mediux.AssetKind) string {
	switch kind {
	case mediux.SeasonPoster:
		return "seasonPosters"
	case mediux.TitleCard:
		return "titleCards"
	case mediux.CollectionPoster:
		return "collectionPosters"
	default:
		return string(kind)
	}
}

func mediuxRepresentativeKind(kind mediux.AssetKind) mediux.AssetKind {
	if kind == mediux.CollectionPoster {
		return mediux.Poster
	}
	return kind
}

func mediuxAssets(set mediux.Set) []mediux.Asset {
	if len(set.Members) == 0 {
		return set.Assets
	}
	assets := slices.Clone(set.Assets)
	for _, member := range set.Members {
		assets = append(assets, member.Assets...)
	}
	return assets
}

func (m *ownerMediUX) List(ctx context.Context, owner int64, q admin.MediUXQuery) (any, error) {
	var kind mediux.Kind
	var id int64
	switch q.Target.Kind() {
	case core.KindCollection, core.KindSmart:
		col, err := m.app.collections.Get(ctx, artworkOwner(owner), q.Target)
		if err != nil {
			return nil, err
		}
		if col.Key.Kind() != core.KindCollection {
			return map[string]any{"sets": []mediuxSetCard{}, "nextCursor": nil}, nil
		}
		kind, id = mediux.Collection, col.Key.TMDB()
	default:
		title, err := m.app.catalog.StoredTitle(ctx, q.Target)
		if err != nil {
			return nil, err
		}
		if title.Type == core.TypeEpisode || title.Type == core.TypeSeason {
			title, err = m.app.catalog.StoredTitle(ctx, title.ShowKey)
			if err != nil {
				return nil, err
			}
		}
		if title.Adult {
			return nil, core.ErrNotFound
		}
		switch title.Type {
		case core.TypeMovie:
			kind = mediux.Movie
		case core.TypeShow:
			kind = mediux.Show
		default:
			return nil, core.ErrUnsupported
		}
		id = title.IDs.TMDB
		if id == 0 && !title.Key.Allocated() {
			id = title.Key.TMDB()
		}
		if id == 0 && kind == mediux.Show && title.IDs.TVDB > 0 {
			id, err = m.client.ShowIDForTVDB(ctx, title.IDs.TVDB)
			if err != nil && !errors.Is(err, mediux.ErrNotFound) {
				return nil, err
			}
		}
	}
	sets := []mediuxSetCard{}
	if id == 0 {
		return map[string]any{"sets": sets, "nextCursor": nil}, nil
	}
	headers, err := m.client.List(ctx, kind, id)
	if err != nil && !errors.Is(err, mediux.ErrNotFound) {
		return nil, err
	}
	if q.Sort != "" && q.Sort != "popular" && q.Sort != "updated" || len(q.Search)+len(q.Creator)+len(q.Language) > 256 {
		return nil, mediux.ErrInput
	}
	query := strings.ToLower(strings.TrimSpace(q.Search))
	creator := strings.ToLower(strings.TrimSpace(q.Creator))
	language := strings.ToLower(strings.TrimSpace(q.Language))
	if query == "textless" {
		language, query = "xx", ""
	}
	headers = slices.DeleteFunc(headers, func(set mediux.Header) bool {
		user := strings.ToLower(set.Creator.Username)
		return set.ID <= 0 || creator != "" && !strings.Contains(user, creator) ||
			language != "" && set.Language != language ||
			query != "" && !strings.Contains(strings.ToLower(set.Title), query) && !strings.Contains(user, query) && set.Language != query
	})
	slices.SortFunc(headers, func(a, b mediux.Header) int {
		if q.Sort == "updated" {
			if order := b.UpdatedAt.Compare(a.UpdatedAt); order != 0 {
				return order
			}
		} else {
			if order := cmp.Compare(b.DownloadAverage, a.DownloadAverage); order != 0 {
				return order
			}
			if order := cmp.Compare(b.DownloadCount, a.DownloadCount); order != 0 {
				return order
			}
		}
		return cmp.Compare(a.ID, b.ID)
	})
	const page = 16
	offset := 0
	if q.Cursor != "" {
		offset, err = strconv.Atoi(q.Cursor)
		if err != nil || offset < 0 || offset > len(headers) {
			return nil, mediux.ErrInput
		}
	}
	end := min(offset+page, len(headers))
	for _, head := range headers[offset:end] {
		sets = append(sets, mediuxCard(mediux.Set{Ref: mediux.Ref{Kind: kind, ID: head.ID}, Header: head}, true))
	}
	var next any
	if end < len(headers) {
		next = strconv.Itoa(end)
	}
	return map[string]any{"sets": sets, "nextCursor": next}, nil
}

func (m *ownerMediUX) Preview(ctx context.Context, owner int64, req admin.MediUXPreviewRequest) (any, error) {
	var key core.RatingKey
	if req.Target != "" {
		var err error
		key, err = core.ParseRatingKey(req.Target)
		if err != nil {
			return nil, mediux.ErrInput
		}
	}
	set, err := m.client.Import(ctx, req.Input, req.Type)
	if err != nil {
		return nil, err
	}
	m.client.ResolveCreators(ctx, &set)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	assets, err := m.resolve(ctx, owner, key, set)
	if err != nil {
		return nil, err
	}
	return m.savePreview(ctx, owner, key, set, assets)
}

func (m *ownerMediUX) savePreview(ctx context.Context, owner int64, key core.RatingKey, set mediux.Set, assets []artworkservice.MediUXPreviewAsset) (any, error) {
	// Store the normalized asset manifest once. Set cards need only headers.
	head := set
	head.Assets = nil
	head.Members = nil
	p, err := m.previewStore.SaveMediUXPreview(ctx, owner, artworkservice.MediUXPreview{Set: head, Target: key, Assets: assets})
	if err != nil {
		return nil, err
	}
	members := make([]mediuxSetCard, 0, len(set.Members))
	for _, child := range set.Members {
		members = append(members, mediuxCard(child, false))
	}
	out := make([]map[string]any, 0, len(assets))
	for _, asset := range assets {
		imageURL := mediuxAdminBase + "/previews/" + p.ID + "/images/" + asset.ID
		wire := map[string]any{"id": asset.ID, "assetId": asset.ID, "setId": strconv.FormatInt(asset.Source.Set.ID, 10),
			"kind": asset.Source.Kind, "targetLabel": asset.Label, "imageUrl": imageURL, "fullUrl": imageURL + "?size=full",
			"placeholderUrl": imageURL + "?size=placeholder",
			"titled":         asset.Source.Art.Language != "xx", "allowed": asset.Block == "", "applied": asset.Applied}
		addMediuxCredit(wire, asset.Source, set.Ref, set.Creator, "")
		if asset.Key != 0 {
			wire["targetKey"] = asset.Key.String()
			if asset.Current != "" {
				current := map[string]any{"imageUrl": "/ether/api/catalog/title/" + asset.Key.String() + "/manual-artwork/" + artworkSlot(asset.Source.Kind), "source": asset.Current}
				if asset.CurrentAttribution != nil {
					current["mediuxAttribution"] = asset.CurrentAttribution
				}
				wire["current"] = current
			} else if asset.Source.Kind == mediux.Poster || asset.Source.Kind == mediux.SeasonPoster {
				wire["current"] = map[string]string{"imageUrl": "/ether/api/catalog/poster/" + asset.Key.String() + "?w=342", "source": "automatic"}
			}
		}
		if asset.Block != "" {
			wire["reason"] = asset.Block
		}
		if asset.Source.Target.Season >= 0 {
			wire["seasonNumber"] = asset.Source.Target.Season
		}
		if asset.Source.Target.Episode > 0 {
			wire["episodeNumber"] = asset.Source.Target.Episode
		}
		out = append(out, wire)
	}
	return map[string]any{"previewId": p.ID, "set": mediuxCard(set, false), "sets": members, "assets": out, "syncAvailable": set.Ref.ID > 0}, nil
}

type artworkProviderGroup struct {
	kind     core.MediaType
	provider string
}

func (m *ownerMediUX) resolve(ctx context.Context, owner int64, target core.RatingKey, set mediux.Set) ([]artworkservice.MediUXPreviewAsset, error) {
	assets := mediuxAssets(set)
	found := make(map[artworkProviderGroup]map[int64][]core.RatingKey)
	groups := make(map[artworkProviderGroup]map[int64]bool)
	for _, asset := range assets {
		t := asset.Target
		if t.Kind != mediux.Movie && t.Kind != mediux.Show || t.ProviderID <= 0 {
			continue
		}
		group := artworkProviderGroup{core.MediaType(t.Kind), t.Provider}
		if groups[group] == nil {
			groups[group] = make(map[int64]bool)
		}
		groups[group][t.ProviderID] = true
	}
	for group, ids := range groups {
		requested := make([]int64, 0, len(ids))
		for id := range ids {
			requested = append(requested, id)
		}
		matches, err := m.app.catalog.ArtworkProviderKeys(ctx, group.provider, group.kind, requested)
		if err != nil {
			return nil, err
		}
		found[group] = matches
	}

	viewer := artworkOwner(owner)
	// A collection may be an Ether-authored collection or a TMDB franchise.
	// For an authored collection, use only its existing members.
	var collectionTarget core.RatingKey
	if target.Kind() == core.KindSmart || target.Kind() == core.KindCollection {
		col, err := m.app.collections.Get(ctx, viewer, target)
		if err != nil {
			return nil, err
		}
		collectionTarget, _ = col.Key.CollectionSection()
	} else if target != 0 {
		title, err := m.app.catalog.StoredTitle(ctx, target)
		if err != nil {
			return nil, err
		}
		if title.Adult {
			return nil, core.ErrNotFound
		}
		if title.Type == core.TypeEpisode || title.Type == core.TypeSeason {
			title, err = m.app.catalog.StoredTitle(ctx, title.ShowKey)
			if err != nil || title.Adult {
				return nil, core.ErrNotFound
			}
		}
		target = title.Key
		group := artworkProviderGroup{core.TypeShow, "tmdb"}
		if title.Type == core.TypeShow && title.IDs.TMDB == 0 && title.IDs.TVDB > 0 && len(groups[group]) > 0 {
			id, err := m.client.ShowIDForTVDB(ctx, title.IDs.TVDB)
			if err != nil && !errors.Is(err, mediux.ErrNotFound) {
				return nil, err
			}
			if groups[group][id] {
				found[group][id] = append(found[group][id], target)
			}
		}
	}
	out := make([]artworkservice.MediUXPreviewAsset, 0, len(assets))
	coordinateSet := make(map[catalog.ArtworkAiredCoordinate]bool)
	positions := make(map[int]catalog.ArtworkAiredCoordinate)
	collectionMembers := make(map[core.RatingKey]map[core.RatingKey]bool)
	franchises := make(map[core.RatingKey]bool)
	for _, asset := range assets {
		t := asset.Target
		item := artworkservice.MediUXPreviewAsset{Source: asset, Label: t.Title}
		switch t.Kind {
		case mediux.Collection:
			key := core.CollectionKey(t.ProviderID)
			if collectionTarget.Kind() == core.KindSmart && set.Kind == mediux.Collection {
				key = collectionTarget
			}
			if collectionTarget == 0 || collectionTarget == key {
				if _, known := franchises[key]; !known {
					c, err := m.app.collections.Get(ctx, viewer, key)
					franchises[key] = err == nil && c != nil
					if err != nil && !errors.Is(err, core.ErrNotFound) {
						return nil, err
					}
				}
				if franchises[key] {
					item.Key = key
				}
			}
		case mediux.Show, mediux.Movie:
			choices := found[artworkProviderGroup{core.MediaType(t.Kind), t.Provider}][t.ProviderID]
			if target != 0 && collectionTarget == 0 && set.Kind != mediux.Boxset {
				if slices.Contains(choices, target) {
					choices = []core.RatingKey{target}
				} else {
					choices = nil
				}
			}
			switch len(choices) {
			case 1:
				item.Key = choices[0]
			case 0:
			default:
				item.Block = "ambiguous_target"
			}
		}
		if item.Key != 0 && (t.Kind == mediux.Movie || t.Kind == mediux.Show) && (t.CollectionID > 0 || collectionTarget != 0) {
			col := collectionTarget
			if col == 0 {
				col = core.CollectionKey(t.CollectionID)
			}
			if col.Kind() == core.KindCollection && t.CollectionID > 0 && col.TMDB() != t.CollectionID {
				item.Key = 0
			} else {
				members, loaded := collectionMembers[col]
				if !loaded {
					var err error
					members, err = m.collectionMemberKeys(ctx, viewer, col)
					if err != nil {
						return nil, err
					}
					collectionMembers[col] = members
				}
				if !members[item.Key] {
					item.Key = 0
				}
			}
		}
		if item.Key != 0 && t.Kind == mediux.Show && t.Season >= 0 {
			pos := catalog.ArtworkAiredCoordinate{Show: item.Key, Season: t.Season, Episode: t.Episode}
			positions[len(out)] = pos
			coordinateSet[pos] = true
		}
		out = append(out, item)
	}
	coordinates := make([]catalog.ArtworkAiredCoordinate, 0, len(coordinateSet))
	for pos := range coordinateSet {
		coordinates = append(coordinates, pos)
	}
	children, err := m.app.catalog.ArtworkAiredKeys(ctx, coordinates)
	if err != nil {
		return nil, err
	}
	for i, pos := range positions {
		item := &out[i]
		match := children[pos]
		t := item.Source.Target
		tmdb := t.EpisodeID
		if pos.Episode == 0 {
			tmdb = t.SeasonID
		}
		if tmdb != 0 {
			match = slices.DeleteFunc(slices.Clone(match), func(c catalog.ArtworkAiredMatch) bool { return c.TMDB != 0 && c.TMDB != tmdb })
		}
		item.Key = 0
		if len(match) == 1 {
			item.Key = match[0].Key
		} else if len(match) > 1 {
			item.Block = "ambiguous_target"
		}
		if t.Episode > 0 {
			item.Label = fmt.Sprintf("S%02dE%02d", t.Season, t.Episode)
			if t.Title != "" {
				item.Label += " · " + t.Title
			}
		} else {
			item.Label = fmt.Sprintf("Season %d", t.Season)
			if t.Season == 0 {
				item.Label += " · Specials"
			}
		}
	}
	seen := make(map[string]bool)
	out = slices.DeleteFunc(out, func(item artworkservice.MediUXPreviewAsset) bool {
		identity := mediuxAssetIdentity(item)
		identity += ":" + item.Source.Art.ID
		if seen[identity] {
			return true
		}
		seen[identity] = true
		return false
	})
	clear(seen)
	for i := range out {
		item := &out[i]
		item.ID = mediuxAssetIdentity(*item)
		if seen[item.ID] {
			item.ID += "-" + item.Source.Art.ID
		}
		seen[item.ID] = true
		if item.Key == 0 && item.Block == "" {
			item.Block = "not_in_library"
		}
		if _, err := item.Source.Art.ImageURL(item.Source.Art.JPEG); item.Block == "" && err != nil {
			item.Block = "unsupported_image"
		}
	}
	return m.app.artwork.MediUXArtworkVersions(ctx, out), nil
}

func mediuxAssetIdentity(item artworkservice.MediUXPreviewAsset) string {
	t := item.Source.Target
	ref := item.Source.Set
	identity := fmt.Sprintf("%s:%d:%s:%s:%d:%d:%d:%s", ref.Kind, ref.ID, item.Source.Kind, t.Provider, t.ProviderID, t.Season, t.Episode, item.Key)
	if item.Key == 0 {
		identity += ":" + item.Source.Art.ID
	}
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:16])
}

func (m *ownerMediUX) collectionMemberKeys(ctx context.Context, viewer *core.Viewer, key core.RatingKey) (map[core.RatingKey]bool, error) {
	set := make(map[core.RatingKey]bool)
	const page = 200
	for offset := 0; offset < 5000; offset += page {
		got, err := m.app.collections.Items(ctx, viewer, key, offset, page)
		if errors.Is(err, core.ErrNotFound) {
			return set, nil
		}
		if err != nil {
			return nil, err
		}
		for _, item := range got.Items {
			set[item.Key] = true
		}
		if len(got.Items) < page {
			return set, nil
		}
	}
	rest, err := m.app.collections.Items(ctx, viewer, key, 5000, 1)
	if err != nil {
		return nil, err
	}
	if len(rest.Items) != 0 {
		return nil, mediux.ErrLimit
	}
	return set, nil
}

func artworkSlot(kind mediux.AssetKind) string {
	switch kind {
	case mediux.TitleCard:
		return frontend.ImageStill
	case mediux.Logo:
		return frontend.ImageLogo
	case mediux.Backdrop:
		return frontend.ImageBackdrop
	default:
		return frontend.ImagePoster
	}
}

func (m *ownerMediUX) fetchMediuxThumbnail(ctx context.Context, art mediux.Art) ([]byte, string, error) {
	src, err := art.ImageURL(true)
	if err != nil {
		return nil, "", err
	}
	data, ct, err := m.fetchMediuxURL(ctx, src)
	if !errors.Is(err, mediux.ErrNotFound) {
		return data, ct, err
	}
	data, ct, err = m.fetchMediuxPlaceholder(ctx, art)
	if !errors.Is(err, mediux.ErrNotFound) {
		return data, ct, err
	}
	return m.fetchMediuxFull(ctx, art, false, false, mediux.ImageRenditions{})
}

func (m *ownerMediUX) fetchMediuxURL(ctx context.Context, src string) ([]byte, string, error) {
	data, ct, err := m.app.images.GetMediUXImage(ctx, src)
	if errors.Is(err, artwork.ErrNotFound) {
		return nil, "", mediux.ErrNotFound
	}
	if err != nil && ctx.Err() == nil {
		return nil, "", mediux.ErrUnavailable
	}
	return data, ct, err
}

func (m *ownerMediUX) fetchMediuxFull(ctx context.Context, art mediux.Art, logo, applying bool, renditions mediux.ImageRenditions) ([]byte, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if copyURL := renditions.JPEGCopyURL(art, logo); copyURL != "" {
		data, ct, err := m.fetchMediuxURL(ctx, copyURL)
		if !errors.Is(err, mediux.ErrNotFound) {
			return data, ct, err
		}
	}
	original, err := m.client.OriginalArt(ctx, art)
	if err != nil {
		return nil, "", err
	}
	// Browsers can display native AVIF. Applied artwork also has to work
	// with Ether's JPEG/PNG transforms and client photo endpoints.
	if applying && original.OriginalFormat() == "avif" {
		return nil, "", mediux.ErrImage
	}
	src, err := original.ImageURL(false)
	if err != nil {
		return nil, "", err
	}
	return m.fetchMediuxURL(ctx, src)
}

func (m *ownerMediUX) Image(ctx context.Context, owner int64, id, asset, size string) ([]byte, string, error) {
	p, err := m.previewStore.LoadMediUXPreview(ctx, owner, id)
	if err != nil {
		return nil, "", mediuxOperationError(err, nil)
	}
	for _, item := range p.Assets {
		if item.ID == asset {
			switch size {
			case "placeholder":
				return m.fetchMediuxPlaceholder(ctx, item.Source.Art)
			case "full":
				art, logo := item.Source.Art, item.Source.Kind == mediux.Logo
				var renditions mediux.ImageRenditions
				if art.WantsJPEG(logo) {
					// If configuration is unavailable, the zero policy permits
					// the original and keeps the JPEG path closed.
					renditions, _ = m.client.ImageRenditions(ctx)
				}
				return m.fetchMediuxFull(ctx, art, logo, false, renditions)
			default:
				return m.fetchMediuxThumbnail(ctx, item.Source.Art)
			}
		}
	}
	return nil, "", core.ErrNotFound
}

func (m *ownerMediUX) download(ctx context.Context, assets []artworkservice.MediUXPreviewAsset) ([]artworkservice.MediUXImage, error) {
	return m.downloadArtwork(ctx, assets, 4, nil)
}

func (m *ownerMediUX) downloadArtwork(ctx context.Context, assets []artworkservice.MediUXPreviewAsset, concurrency int, beforeFetch func(context.Context) error) ([]artworkservice.MediUXImage, error) {
	const maxTransactionBytes = 256 << 20
	result := make([]artworkservice.MediUXImage, len(assets))
	var renditions mediux.ImageRenditions
	if slices.ContainsFunc(assets, func(asset artworkservice.MediUXPreviewAsset) bool {
		return asset.Source.Art.WantsJPEG(asset.Source.Kind == mediux.Logo)
	}) {
		if beforeFetch != nil {
			if err := beforeFetch(ctx); err != nil {
				return nil, err
			}
		}
		renditions, _ = m.client.ImageRenditions(ctx)
	}
	var used atomic.Int64
	group, work := errgroup.WithContext(ctx)
	group.SetLimit(concurrency)
	for index, asset := range assets {
		if work.Err() != nil {
			break
		}
		group.Go(func() error {
			if beforeFetch != nil {
				if err := beforeFetch(work); err != nil {
					return err
				}
			}
			data, ct, err := m.fetchMediuxFull(work, asset.Source.Art, asset.Source.Kind == mediux.Logo, true, renditions)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return err
			}
			if used.Add(int64(len(data))) > maxTransactionBytes {
				return mediux.ErrLimit
			}
			result[index] = artworkservice.MediUXImage{Asset: asset, Data: data, Type: ct}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return result, ctx.Err()
}

func (m *ownerMediUX) Apply(ctx context.Context, owner int64, req admin.MediUXApplyRequest) (any, error) {
	if len(req.AssetIDs) == 0 || len(req.AssetIDs) > mediux.MaxAssets {
		return nil, mediux.ErrInput
	}
	// Keep the historical selection digest so retries from older Consoles still
	// recognize an already-applied preview. New writes always disable scheduling.
	sum := sha256.Sum256([]byte(fmt.Sprintf("%v:%t:%t", slices.Sorted(slices.Values(req.AssetIDs)), req.AutoSync, req.SkipTitleOverlays)))
	choice := hex.EncodeToString(sum[:])
	existing, err := m.app.artwork.RetryMediUXApplication(ctx, owner, req.PreviewID, choice)
	if err == nil {
		return map[string]any{"application": mediuxApplicationWire(existing), "conflicts": []artworkservice.MediUXConflict{}}, nil
	}
	if !errors.Is(err, core.ErrNotFound) {
		return nil, mediuxOperationError(err, nil)
	}
	p, err := m.previewStore.LoadMediUXPreview(ctx, owner, req.PreviewID)
	if err != nil {
		return nil, mediuxOperationError(err, nil)
	}
	wanted := make(map[string]bool, len(req.AssetIDs))
	for _, id := range req.AssetIDs {
		wanted[id] = true
	}
	assets := make([]artworkservice.MediUXPreviewAsset, 0, len(wanted))
	for _, asset := range p.Assets {
		if wanted[asset.ID] && asset.Block == "" {
			assets = append(assets, asset)
		}
	}
	if len(assets) != len(req.AssetIDs) {
		return nil, mediux.ErrInput
	}
	images, err := m.download(ctx, assets)
	if err != nil {
		return nil, err
	}
	if m.app.cfg.Read().MediUX.Disabled {
		return nil, admin.ErrMediUXDisabled
	}
	app, conflicts, err := m.app.artwork.ApplyMediUX(ctx, owner, p, images, choice, false, req.SkipTitleOverlays)
	if err != nil {
		return nil, mediuxOperationError(err, conflicts)
	}
	return map[string]any{"application": mediuxApplicationWire(app), "conflicts": []artworkservice.MediUXConflict{}}, nil
}

func (m *ownerMediUX) Applications(ctx context.Context, owner int64, target core.RatingKey) (any, error) {
	apps, err := m.app.artwork.ListMediUXApplications(ctx, owner, target)
	out := make([]map[string]any, 0, len(apps))
	for _, app := range apps {
		out = append(out, mediuxApplicationWire(app))
	}
	return out, err
}

func (m *ownerMediUX) Update(ctx context.Context, owner int64, id string, req admin.MediUXUpdateRequest) (any, error) {
	autoSync := false
	app, err := m.app.artwork.UpdateMediUX(ctx, owner, id, &autoSync, req.SkipTitleOverlays)
	return map[string]any{"application": mediuxApplicationWire(app)}, err
}

func (m *ownerMediUX) Revert(ctx context.Context, owner int64, id string, assets []string) (any, error) {
	app, count, conflicts, err := m.app.artwork.RevertMediUX(ctx, owner, id, assets)
	if conflicts == nil {
		conflicts = []artworkservice.MediUXConflict{}
	}
	return map[string]any{"application": mediuxApplicationWire(app), "restored": count, "conflicts": conflicts}, err
}

func mediuxApplicationWire(app artworkservice.MediUXApplication) map[string]any {
	assets := make([]map[string]any, 0, len(app.Assets))
	for _, asset := range app.Assets {
		wire := map[string]any{"assetId": asset.ID, "kind": asset.Source.Kind, "targetKey": asset.Key.String(),
			"targetLabel": asset.Label, "status": asset.Status, "imageUrl": "/ether/api/catalog/title/" + asset.Key.String() + "/manual-artwork/" + artworkSlot(asset.Source.Kind)}
		if asset.Status == "applied" {
			revision := ""
			if strings.HasPrefix(asset.Version, "mediux:"+app.ID+":") {
				revision = asset.Version
			}
			addMediuxCredit(wire, asset.Source, app.Set, app.Header.Creator, revision)
		}
		assets = append(assets, wire)
	}
	return map[string]any{"id": app.ID, "targetKey": app.Target.String(), "setId": strconv.FormatInt(app.Set.ID, 10), "setType": app.Set.Kind,
		"creator": app.Header.Creator, "title": app.Header.Title, "dateUpdated": app.Header.UpdatedAt, "appliedAt": app.AppliedAt,
		"autoSync": false, "skipTitleOverlays": app.SkipTitleOverlays, "syncAvailable": app.SyncAvailable(), "assets": assets}
}

func addMediuxCredit(wire map[string]any, asset mediux.Asset, parent mediux.Ref, creator mediux.Creator, revision string) {
	if credit := artworkservice.MediuxAssetAttribution(asset, parent, creator, revision); credit != nil {
		if asset.Creator != nil && asset.Creator.Username != "" {
			creator = *asset.Creator
		}
		wire["creator"], wire["mediuxAttribution"] = creator, credit
	}
}

func mediuxOperationError(err error, conflicts []artworkservice.MediUXConflict) error {
	switch {
	case errors.Is(err, artworkservice.ErrMediUXExpired):
		return admin.MediUXHTTPError{Status: http.StatusGone, Code: "preview_expired", Message: "This preview expired. Open it again to continue."}
	case errors.Is(err, artworkservice.ErrMediUXChanged):
		return admin.MediUXHTTPError{Status: http.StatusConflict, Code: "edited_after", Message: "Some artwork changed. Open a new preview before applying the set.", Details: map[string]any{"conflicts": conflicts}}
	default:
		return err
	}
}
