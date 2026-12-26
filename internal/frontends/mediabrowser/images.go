package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

type cardArtworkKey struct{}

type cardArtwork struct {
	shape    string
	preview  bool
	wideCard bool
}

func withRowCardArtwork(r *http.Request, row frontend.Row) *http.Request {
	card, _ := r.Context().Value(cardArtworkKey{}).(cardArtwork)
	if row.Layout.Present.Card != "" {
		card.shape = row.Layout.Present.Card
	}
	card.preview = row.PreviewOnFocus && !row.RankedTop10
	card.wideCard = row.Layout.Present.Layout == frontend.RowStyleWide && !row.Layout.Present.CleanBackdrop && !row.RankedTop10
	return r.WithContext(context.WithValue(r.Context(), cardArtworkKey{}, card))
}

func wideCardRow(r *http.Request) bool {
	if r == nil {
		return false
	}
	card, _ := r.Context().Value(cardArtworkKey{}).(cardArtwork)
	return card.wideCard && supportsCardArtwork(r)
}

func (i *instance) withLibraryCardArtwork(r *http.Request, viewer *frontend.Viewer, viewID string) *http.Request {
	if !supportsCardArtwork(r) {
		return r
	}
	card, _ := r.Context().Value(cardArtworkKey{}).(cardArtwork)
	if card.shape != "" {
		return r
	}
	if viewID == "" {
		viewID, _, _ = parseLibraryParentView(r)
	}
	if viewID == "" || i.host.Experience == nil || viewer == nil {
		return r
	}
	views, err := i.cardLibraryViews(r, viewer)
	if err != nil {
		return r
	}
	for _, view := range views {
		if view.ID == viewID && (view.Card == "landscape" || view.Card == "square") {
			card.shape = view.Card
			return r.WithContext(context.WithValue(r.Context(), cardArtworkKey{}, card))
		}
	}
	return r
}

func applyCardArtwork(r *http.Request, item map[string]any) {
	card, _ := r.Context().Value(cardArtworkKey{}).(cardArtwork)
	if !card.preview && !card.wideCard && card.shape != "landscape" && card.shape != "square" {
		return
	}
	if !supportsCardArtwork(r) {
		return
	}
	tags, _ := item["ImageTags"].(map[string]string)
	backdrops, _ := item["BackdropImageTags"].([]string)
	var tag, kind string
	ratio := float64(16) / 9
	switch {
	case card.shape == "square" && !card.preview && !card.wideCard:
		kind, tag, ratio = "Disc", tags["Disc"], 1
	case card.wideCard && len(backdrops) > 0 && backdrops[0] != "":
		kind, tag = "Backdrop", backdrops[0]
	case card.shape == "landscape":
		kind, tag = "Thumb", tags["Thumb"]
	}
	if kind != "Disc" && (card.preview || tag == "") && len(backdrops) > 0 && backdrops[0] != "" {
		kind, tag = "Backdrop", backdrops[0]
	}
	if tag == "" {
		if tags["Primary"] != "" && (card.shape == "landscape" || card.wideCard || kind == "Disc") {
			// Automatic cards can crop the existing Primary when the library
			// requests a different shape and there is no matching source.
			item["PrimaryImageAspectRatio"] = ratio
		}
		return
	}

	// Automatic cards choose Primary; keep the source type on its grant so
	// the image route can validate it without treating a backdrop as a poster.
	primaryTag := primaryCardImageTag(kind, tag)
	primaryTags := make(map[string]string, len(tags)+1)
	for key, value := range tags {
		primaryTags[key] = value
	}
	primaryTags["Primary"] = primaryTag
	item["ImageTags"] = primaryTags
	item["PrimaryImageAspectRatio"] = ratio
	if old, ok := item["ImageBlurHashes"].(map[string]any); ok {
		hashes := make(map[string]any, len(old))
		for key, values := range old {
			if key != "Primary" {
				hashes[key] = values
			}
		}
		if byTag, ok := old[kind].(map[string]string); ok && byTag[tag] != "" {
			hashes["Primary"] = map[string]string{primaryTag: byTag[tag]}
		}
		item["ImageBlurHashes"] = hashes
	}
}

// Native clients can reuse list artwork on details. Only clients that render
// the Jellyfin Web interface (in a browser, the desktop shells or the Android
// app's web view) treat the substituted Primary as card artwork.
func supportsCardArtwork(r *http.Request) bool {
	return isJellyfinWebClient(device(r).Product)
}

func isJellyfinWebClient(product string) bool {
	return strings.EqualFold(product, "Jellyfin Web") || strings.EqualFold(product, "Jellyfin Android") ||
		isDesktopMediaBrowserClient(product)
}

// jellyfinDetailMenuClient reports the apps that start playback from Jellyfin
// Web's detail page. The Android app names itself "Jellyfin for Android".
func jellyfinDetailMenuClient(product string) bool {
	return isJellyfinWebClient(product) || strings.EqualFold(product, "Jellyfin for Android")
}

// Square is a frame in Jellyfin Web. Its explicit square artwork preference
// is Disc, so use that slot only for an existing image with known square pixels.
func isSquareImage(img frontend.Image) bool {
	return img.Width > 0 && img.Width == img.Height
}

func aliasImageTag(kind, tag string) string {
	return kind + "." + tag
}

func primaryCardImageTag(kind, tag string) string {
	if kind != "Disc" {
		return aliasImageTag(kind, tag)
	}
	// A Disc tag already carries the source type. Primary grants can use
	// their own route without the alias.
	if grant, ok := strings.CutPrefix(tag, "Primary."); ok {
		return grant
	}
	return tag
}

func imageAliasRequest(r *http.Request, tag string) (*http.Request, string) {
	source, secret, ok := strings.Cut(tag, ".")
	if !ok || secret == "" {
		return r, tag
	}
	requested := strings.ToLower(r.PathValue("imageType"))
	switch source {
	case "Primary":
		if requested != "disc" {
			return r, tag
		}
	case "Thumb", "Backdrop":
		if requested != "primary" && requested != "disc" {
			return r, tag
		}
	default:
		return r, tag
	}
	const marker = "/images/"
	at := strings.LastIndex(strings.ToLower(r.URL.Path), marker)
	if at < 0 {
		return r, tag
	}
	start := at + len(marker)
	aliased := r.Clone(r.Context())
	aliased.URL.Path = r.URL.Path[:start] + source + r.URL.Path[start+len(requested):]
	aliased.URL.RawPath = ""
	aliased.SetPathValue("imageType", source)
	return aliased, secret
}

// Infuse can identify itself in the client fields or just in its user agent.
func isInfuseRequest(r *http.Request) bool {
	return frontend.InfuseJellyfin(device(r).Product) ||
		strings.HasPrefix(strings.ToLower(r.UserAgent()), "infuse/")
}

type rankedRowKey struct{}

func withRankedRow(r *http.Request, enabled bool, titles []frontend.Title, offset int) *http.Request {
	if !enabled || isInfuseRequest(r) || offset < 0 || offset >= frontend.RankedRowSize || len(titles) > frontend.RankedRowSize-offset {
		return r
	}
	ranks := map[frontend.RatingKey]int{}
	for n, t := range titles {
		if t.Key == 0 || ranks[t.Key] != 0 {
			return r
		}
		ranks[t.Key] = offset + n + 1
	}
	return r.WithContext(context.WithValue(r.Context(), rankedRowKey{}, ranks))
}
func rankedRowRanks(r *http.Request) map[frontend.RatingKey]int {
	ranks, _ := r.Context().Value(rankedRowKey{}).(map[frontend.RatingKey]int)
	return ranks
}

func (i *instance) gridImagesFor(r *http.Request, titles []frontend.Title) map[frontend.RatingKey]map[string]any {
	return i.gridImagesWithParents(r, titles)
}

// gridListImages signs the artwork a library list carries. Like Jellyfin, a
// list carries every image type's tag unless the app narrows them with
// EnableImageTypes (or turns images off): apps build wide rows and the
// home-screen spotlight from BackdropImageTags and ImageTags.Thumb/Logo,
// and request nothing for a type whose tag is missing. Page grants are
// stateless, so the extra kinds cost response bytes, not writes.
func (i *instance) gridListImages(r *http.Request, titles []frontend.Title) map[frontend.RatingKey]map[string]any {
	kinds := listImageKinds(r)
	if kinds != nil && len(kinds) == 0 {
		return map[frontend.RatingKey]map[string]any{}
	}
	if kinds == nil {
		return i.gridImagesWithParents(r, titles)
	}
	images := i.gridImageRows(r, titles, nil, kinds)
	return filterDiscImageSources(r, images)
}

// filterDiscImageSources removes image types loaded solely to find square art.
func filterDiscImageSources(r *http.Request, images map[frontend.RatingKey]map[string]any) map[frontend.RatingKey]map[string]any {
	enabled := map[string]bool{}
	for _, value := range route.Query(r.URL.Query(), "EnableImageTypes") {
		for _, kind := range strings.Split(value, ",") {
			enabled[strings.ToLower(strings.TrimSpace(kind))] = true
		}
	}
	if !enabled["disc"] {
		return images
	}
	for _, row := range images {
		if !enabled["primary"] {
			delete(row, "AlbumPrimaryImageTag")
		}
		tags, _ := row["ImageTags"].(map[string]string)
		hashes, _ := row["ImageBlurHashes"].(map[string]any)
		for kind := range tags {
			if !enabled[strings.ToLower(kind)] {
				delete(tags, kind)
				delete(hashes, kind)
			}
		}
		if !enabled["primary"] {
			delete(row, "PrimaryImageAspectRatio")
		}
		if !enabled["backdrop"] {
			delete(row, "BackdropImageTags")
			delete(hashes, "Backdrop")
		}
		if len(tags) == 0 {
			delete(row, "ImageTags")
		}
		if len(hashes) == 0 {
			delete(row, "ImageBlurHashes")
		}
	}
	return images
}

// Sign a page and its parent images together. Both sets use the same policy
// and all image kinds, so splitting them repeats the authorization and facts.
func (i *instance) gridImagesWithParents(r *http.Request, titles []frontend.Title) map[frontend.RatingKey]map[string]any {
	if i == nil {
		return nil
	}
	if i.protocol != "jellyfin" || r == nil {
		return i.gridImageRows(r, titles, nil, nil)
	}
	cache, _ := r.Context().Value(showArtworkCacheKey{}).(map[frontend.RatingKey]map[string]any)
	if cache == nil {
		return i.gridImageRows(r, titles, nil, nil)
	}
	batch := append([]frontend.Title(nil), titles...)
	seen := map[frontend.RatingKey]bool{}
	for _, title := range titles {
		seen[title.Key] = true
	}
	parents := map[frontend.RatingKey]bool{}
	for _, title := range titles {
		if title.Type != "episode" && title.Type != "season" {
			continue
		}
		show := parentShowKey(title)
		if _, ok := cache[show]; show == 0 || ok {
			continue
		}
		parents[show] = true
		if !seen[show] {
			batch = append(batch, frontend.Title{Key: show})
			seen[show] = true
		}
	}
	rows := i.gridImageRows(r, batch, nil, nil)
	for key := range parents {
		cache[key] = rows[key]
	}
	return rows
}

func listIncludesThumb(r *http.Request) bool {
	if v := route.Query(r.URL.Query(), "EnableImages"); len(v) == 1 && strings.EqualFold(v[0], "false") {
		return false
	}
	types := route.Query(r.URL.Query(), "EnableImageTypes")
	return len(types) == 0 || slices.ContainsFunc(types, func(value string) bool {
		return slices.ContainsFunc(strings.Split(value, ","), func(kind string) bool {
			return strings.EqualFold(strings.TrimSpace(kind), "thumb")
		})
	})
}

// listImageKinds maps EnableImages/EnableImageTypes to image kinds: nil is
// every kind, an empty slice is none.
func listImageKinds(r *http.Request) []string {
	if v := route.Query(r.URL.Query(), "EnableImages"); len(v) == 1 && strings.EqualFold(v[0], "false") {
		return []string{}
	}
	types := route.Query(r.URL.Query(), "EnableImageTypes")
	if len(types) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var kinds []string
	add := func(k ...string) {
		for _, kind := range k {
			if !seen[kind] {
				seen[kind] = true
				kinds = append(kinds, kind)
			}
		}
	}
	for _, value := range types {
		for _, t := range strings.Split(value, ",") {
			switch strings.ToLower(strings.TrimSpace(t)) {
			case "primary":
				add(frontend.ImagePoster, frontend.ImageStill)
			case "disc":
				add(frontend.ImagePoster, frontend.ImageStill, frontend.ImageThumb, frontend.ImageBackdrop)
			case "backdrop":
				add(frontend.ImageBackdrop)
			case "thumb":
				add(frontend.ImageThumb)
			case "logo":
				add(frontend.ImageLogo)
			case "banner":
				add(frontend.ImageBanner)
			}
		}
	}
	if len(kinds) == 0 {
		// Only types Ether has no artwork for: keep the poster.
		return []string{frontend.ImagePoster, frontend.ImageStill}
	}
	return kinds
}

func (i *instance) gridImageRows(r *http.Request, titles []frontend.Title, keys []frontend.RatingKey, kinds []string) map[frontend.RatingKey]map[string]any {
	if len(kinds) > 0 && !slices.Contains(kinds, frontend.ImagePoster) {
		return i.signGridImageRows(r, titles, keys, kinds)
	}
	seen := make(map[frontend.RatingKey]bool, len(titles))
	for _, title := range titles {
		seen[title.Key] = true
	}
	batch := titles
	var covers map[frontend.RatingKey]frontend.RatingKey
	var added []frontend.RatingKey
	for _, title := range titles {
		album := trackCoverAlbum(title)
		if album == 0 {
			continue
		}
		if covers == nil {
			covers = make(map[frontend.RatingKey]frontend.RatingKey)
		}
		covers[title.Key] = album
		if !seen[album] {
			if len(added) == 0 {
				batch = append([]frontend.Title(nil), titles...)
			}
			added = append(added, album)
			seen[album] = true
			batch = append(batch, frontend.Title{Key: album})
		}
	}
	if len(added) > 0 && len(keys) > 0 {
		keys = append(append([]frontend.RatingKey(nil), keys...), added...)
	}
	rows := i.signGridImageRows(r, batch, keys, kinds)
	for track, album := range covers {
		if tag := primaryGridImageTag(rows[album]); tag != "" {
			if rows[track] == nil {
				rows[track] = map[string]any{}
			}
			rows[track]["AlbumPrimaryImageTag"] = tag
		}
	}
	for _, album := range added {
		delete(rows, album)
	}
	return rows
}

func trackCoverAlbum(title frontend.Title) frontend.RatingKey {
	if track, ok := title.MusicTrack(); ok && track.CoverOwner != title.Key {
		return track.CoverOwner
	}
	return 0
}

func primaryGridImageTag(row map[string]any) string {
	tags, _ := row["ImageTags"].(map[string]string)
	return tags["Primary"]
}

func (i *instance) signGridImageRows(r *http.Request, titles []frontend.Title, keys []frontend.RatingKey, kinds []string) map[frontend.RatingKey]map[string]any {
	frontend.FinishCatalogueReads(r.Context())
	out := make(map[frontend.RatingKey]map[string]any)
	token := authhdr.MediaBrowserToken(r)
	if len(titles) > 0 {
		if signer, ok := i.host.ImageGrants.(frontend.ImagePageSigner); ok {
			// A full browse page and its distinct parents fit one signing call.
			const pageBatch = 1000
			for start := 0; start < len(titles); start += pageBatch {
				end := min(start+pageBatch, len(titles))
				rows, err := signer.SignPage(r.Context(), frontend.ImagePageRequest{Ranked: rankedRowRanks(r), WideCard: wideCardRow(r), Credential: token, Device: device(r), Titles: titles[start:end], Kinds: gridKinds(kinds)})
				if err != nil {
					continue
				}
				i.collectGridImages(out, rows)
			}
			return out
		}
		if len(keys) == 0 {
			keys = make([]frontend.RatingKey, len(titles))
			for n, title := range titles {
				keys[n] = title.Key
			}
		}
	}
	batch, ok := i.host.ImageGrants.(frontend.ImageGrantBatch)
	if !ok {
		return out
	}
	for start := 0; start < len(keys); start += 50 {
		end := min(start+50, len(keys))
		rows, err := batch.IssueBatch(r.Context(), frontend.ImageBatchRequest{Credential: token, Device: device(r), Items: keys[start:end], Kinds: gridKinds(kinds)})
		if err != nil {
			continue
		}
		i.collectGridImages(out, rows)
	}
	return out
}

func gridKinds(kinds []string) []string {
	if len(kinds) > 0 {
		return kinds
	}
	return []string{frontend.ImagePoster, frontend.ImageStill, frontend.ImageBackdrop, frontend.ImageLogo, frontend.ImageThumb, frontend.ImageBanner}
}

func (i *instance) collectGridImages(out map[frontend.RatingKey]map[string]any, rows []frontend.ImageBatchItem) {
	for _, row := range rows {
		if !row.Authoritative {
			continue
		}
		hasPoster := false
		for _, image := range row.Images {
			if image.Image.Kind == frontend.ImagePoster && image.Secret != "" {
				hasPoster = true
				break
			}
		}
		tags := map[string]string{}
		backdrops := []string{}
		result := map[string]any{}
		primarySelected := false
		var square string
		for _, img := range row.Images {
			if img.Secret == "" {
				continue
			}
			kind := ""
			switch img.Image.Kind {
			case frontend.ImagePoster:
				kind = "Primary"
				tags["Primary"] = img.Secret
				primarySelected = true
				i.addImageMetadata(result, "Primary", img.Secret, img.Image)
				switch row.Item.Kind() {
				case frontend.KindMovie, frontend.KindShow, frontend.KindSeason, frontend.KindCollection, frontend.KindSmart:
					setMissing(result, "PrimaryImageAspectRatio", float64(2)/3)
				}
			case frontend.ImageStill:
				kind = "Primary"
				if !primarySelected && !hasPoster {
					tags["Primary"] = img.Secret
					primarySelected = true
					i.addImageMetadata(result, "Primary", img.Secret, img.Image)
					setMissing(result, "PrimaryImageAspectRatio", float64(16)/9)
				}
			case frontend.ImageBackdrop:
				kind = "Backdrop"
				backdrops = append(backdrops, img.Secret)
				i.addImageMetadata(result, "Backdrop", img.Secret, img.Image)
			case frontend.ImageLogo:
				tags["Logo"] = img.Secret
				i.addImageMetadata(result, "Logo", img.Secret, img.Image)
			case frontend.ImageThumb:
				kind = "Thumb"
				tags["Thumb"] = img.Secret
				i.addImageMetadata(result, "Thumb", img.Secret, img.Image)
			case frontend.ImageBanner:
				tags["Banner"] = img.Secret
				i.addImageMetadata(result, "Banner", img.Secret, img.Image)
			}
			if square == "" && kind != "" && isSquareImage(img.Image) {
				square = aliasImageTag(kind, img.Secret)
				i.addImageMetadata(result, "Disc", square, img.Image)
			}
		}
		if square != "" {
			tags["Disc"] = square
		}
		if len(tags) > 0 {
			result["ImageTags"] = tags
		}
		if len(backdrops) > 0 {
			result["BackdropImageTags"] = backdrops
		}
		out[row.Item] = result
	}
}

func (i *instance) imageTags(r *http.Request, detail frontend.ItemDetail, token string) (map[string]any, []string, map[string]any) {
	tags, backdrops, metadata := i.ownImageTags(r, detail, token)
	if album := trackCoverAlbum(detail.Title); album != 0 {
		rows := i.signGridImageRows(r, []frontend.Title{{Key: album}}, nil, []string{frontend.ImagePoster})
		if tag := primaryGridImageTag(rows[album]); tag != "" {
			metadata["AlbumPrimaryImageTag"] = tag
		}
	}
	return tags, backdrops, metadata
}

func (i *instance) ownImageTags(r *http.Request, detail frontend.ItemDetail, token string) (map[string]any, []string, map[string]any) {
	tags := map[string]any{}
	backdrops := []string{}
	metadata := map[string]any{}
	if i.host.ImageGrants == nil || !detail.ImagesAuthoritative {
		return tags, backdrops, metadata
	}
	if signer, ok := i.host.ImageGrants.(frontend.ImagePageSigner); ok {
		request := frontend.ImagePageRequest{
			Credential: token, Device: device(r), Titles: []frontend.Title{detail.Title},
			Kinds: gridKinds(nil),
		}
		parent := frontend.RatingKey(0)
		parents, _ := r.Context().Value(showArtworkCacheKey{}).(map[frontend.RatingKey]map[string]any)
		if i.protocol == "jellyfin" && parents != nil && (detail.Title.Type == "episode" || detail.Title.Type == "season") {
			key := parentShowKey(detail.Title)
			if _, loaded := parents[key]; !loaded && key != 0 && key != detail.Title.Key {
				parent = key
				request.Titles = append(request.Titles, frontend.Title{Key: key})
			}
		}
		rows, err := signer.SignPage(r.Context(), request)
		if parent != 0 {
			if err != nil {
				request.Titles = request.Titles[:1]
				rows, err = signer.SignPage(r.Context(), request)
			} else {
				for _, row := range rows {
					if row.Item == parent && row.Authoritative {
						i.collectGridImages(parents, []frontend.ImageBatchItem{row})
					}
				}
			}
		}
		if err == nil && len(rows) > 0 && rows[0].Authoritative && rows[0].Item == detail.Title.Key {
			images := make([]frontend.Image, len(rows[0].Images))
			secrets := make([]string, len(rows[0].Images))
			for n, granted := range rows[0].Images {
				images[n] = granted.Image
				secrets[n] = granted.Secret
			}
			tags, backdrops, metadata = i.tagGrantedImages(images, secrets)
			detailPrimaryAspectRatio(metadata, tags, detail.Title.Key)
			return tags, backdrops, metadata
		}
	}
	hasPoster := false
	for _, img := range detail.Images {
		switch strings.ToLower(img.Kind) {
		case "poster", "primary":
			hasPoster = true
		}
	}
	primarySelected := false
	for _, img := range detail.Images {
		kind := ""
		switch strings.ToLower(img.Kind) {
		case "poster", "primary":
			kind = "Primary"
		case "logo":
			kind = "Logo"
		case "thumb":
			kind = "Thumb"
		case "still":
			// An episode still is the primary image when the title has no poster.
			if hasPoster || primarySelected {
				kind = "Thumb"
			} else {
				kind = "Primary"
			}
		case "banner":
			kind = "Banner"
		case "backdrop":
			kind = "Backdrop"
		}
		if kind == "" {
			continue
		}
		if _, exists := tags[kind]; exists && kind != "Backdrop" {
			continue
		}
		grant, err := i.host.ImageGrants.Issue(r.Context(), frontend.ImageGrantRequest{Credential: token, Device: device(r), Item: detail.Title.Key, Image: img})
		if err == nil && grant != "" {
			if kind == "Backdrop" {
				backdrops = append(backdrops, grant)
			} else {
				tags[kind] = grant
			}
			if kind == "Primary" {
				primarySelected = true
			}
			i.addImageMetadata(metadata, kind, grant, img)
			if (kind == "Primary" || kind == "Thumb" || kind == "Backdrop") && tags["Disc"] == nil && isSquareImage(img) {
				square := aliasImageTag(kind, grant)
				tags["Disc"] = square
				i.addImageMetadata(metadata, "Disc", square, img)
			}
		}
	}
	detailPrimaryAspectRatio(metadata, tags, detail.Title.Key)
	return tags, backdrops, metadata
}

// Jellyfin Web defaults the detail frame to square when Primary has no ratio.
func detailPrimaryAspectRatio(metadata, tags map[string]any, key frontend.RatingKey) {
	if tags["Primary"] == nil {
		return
	}
	switch key.Kind() {
	case frontend.KindMovie, frontend.KindShow, frontend.KindSeason, frontend.KindCollection, frontend.KindSmart:
		setMissing(metadata, "PrimaryImageAspectRatio", float64(2)/3)
	case frontend.KindEpisode:
		setMissing(metadata, "PrimaryImageAspectRatio", float64(16)/9)
	}
}

func (i *instance) tagGrantedImages(images []frontend.Image, secrets []string) (map[string]any, []string, map[string]any) {
	tags := map[string]any{}
	backdrops := []string{}
	metadata := map[string]any{}
	hasPoster := false
	for _, img := range images {
		switch strings.ToLower(img.Kind) {
		case "poster", "primary":
			hasPoster = true
		}
	}
	primarySelected := false
	for n, img := range images {
		kind := ""
		switch strings.ToLower(img.Kind) {
		case "poster", "primary":
			kind = "Primary"
		case "logo":
			kind = "Logo"
		case "thumb":
			kind = "Thumb"
		case "still":
			if hasPoster || primarySelected {
				kind = "Thumb"
			} else {
				kind = "Primary"
			}
		case "banner":
			kind = "Banner"
		case "backdrop":
			kind = "Backdrop"
		}
		if kind == "" || n >= len(secrets) || secrets[n] == "" {
			continue
		}
		if _, exists := tags[kind]; exists && kind != "Backdrop" {
			continue
		}
		if kind == "Backdrop" {
			backdrops = append(backdrops, secrets[n])
		} else {
			tags[kind] = secrets[n]
		}
		if kind == "Primary" {
			primarySelected = true
		}
		i.addImageMetadata(metadata, kind, secrets[n], img)
	}
	return tags, backdrops, metadata
}

// addImageMetadata attaches facts only after the matching grant was issued.
func (i *instance) addImageMetadata(dto map[string]any, kind, tag string, img frontend.Image) {
	if tag == "" {
		return
	}
	if kind == "Primary" && img.Width > 0 && img.Height > 0 {
		dto["PrimaryImageAspectRatio"] = float64(img.Width) / float64(img.Height)
	}
	if i.protocol != "jellyfin" || img.BlurHash == "" {
		return
	}
	hashes, _ := dto["ImageBlurHashes"].(map[string]any)
	if hashes == nil {
		hashes = map[string]any{}
		dto["ImageBlurHashes"] = hashes
	}
	byTag, _ := hashes[kind].(map[string]string)
	if byTag == nil {
		byTag = map[string]string{}
		hashes[kind] = byTag
	}
	byTag[tag] = img.BlurHash
}
func (i *instance) userImage(w http.ResponseWriter, r *http.Request) {
	if i.host.ImageGrants == nil {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	if raw := r.PathValue("index"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n != 0 {
			mediaBrowserError(w, r, http.StatusNotFound)
			return
		}
	}
	tags := route.Query(r.URL.Query(), "tag")
	if len(tags) > 1 {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	if len(tags) == 1 && tags[0] != "" && i.serveImageTag(w, r, tags[0]) {
		return
	}
	v, token, err := i.authenticate(r)
	if err != nil || v == nil {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), principalKey{}, principal{viewer: v, token: token}))
	if v, token, err = i.viewer(r); err != nil || v == nil {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	target := r.PathValue("userId")
	if target == "" {
		if qs := route.Query(r.URL.Query(), "userId"); len(qs) == 1 {
			target = qs[0]
		} else if len(qs) > 1 {
			mediaBrowserError(w, r, http.StatusNotFound)
			return
		}
	}
	if target != "" {
		uid, err := ids.ParseGUID(ids.User, target)
		if err != nil || uid != v.ID {
			mediaBrowserError(w, r, http.StatusNotFound)
			return
		}
	}
	img, ok := frontend.ViewerAvatarImage(v)
	if !ok {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	grant, err := i.host.ImageGrants.Issue(r.Context(), frontend.ImageGrantRequest{
		Credential: token,
		Device:     device(r),
		Image:      img,
	})
	if err != nil || grant == "" {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	i.host.ImageGrants.Serve(w, r, grant)
}

func (i *instance) image(w http.ResponseWriter, r *http.Request) {
	if i.host.ImageGrants == nil {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	tags := route.Query(r.URL.Query(), "tag")
	if len(tags) == 1 && tags[0] != "" {
		grantRequest, grant := imageAliasRequest(r, tags[0])
		if i.serveImageTag(w, grantRequest, grant) {
			return
		}
		if grantRequest != r && strings.EqualFold(r.PathValue("imageType"), "Primary") {
			r = grantRequest
		}
	}
	if len(tags) > 1 {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	// Jellyfin treats tag as an optional cache-buster, and clients such as
	// Moonfin omit it (#405). Serve those requests in serveTaglessImage.
	i.serveTaglessImage(w, r)
}

// serveTaglessImage answers an image request with no tag. A tag is a
// short-lived capability minted for one viewer after that viewer was
// shown the item. Two tag-less shapes exist in the wild:
//
//   - The request carries the client's own live credential (header or
//     api_key). Resolve the item and image exactly as that viewer, then
//     mint the same scoped grant in-process and serve through it. Grant
//     Issue and Serve re-authorize against current policy, so this path
//     only returns artwork the credential holder could already have
//     obtained a tag for.
//   - The request is fully anonymous. Some clients (Moonfin on Smart
//     TVs) build image URLs with no tag and load them with a plain
//     <img>, so no credential can ever arrive; Jellyfin itself serves
//     these. Ether serves them only via servePublicImage: title artwork
//     for titles every active viewer may see. Anything hidden from
//     anyone — and every unresolvable id — stays the same 404, so the
//     anonymous path is not an oracle for restricted titles.
//
// A tag that is expired, invalid or forged falls back here once Serve
// declines it. The tag carries no authority of its own, so the request is
// authorized exactly as the same URL without a tag would be.
func (i *instance) serveTaglessImage(w http.ResponseWriter, r *http.Request) {
	wireID, imageType := r.PathValue("itemId"), r.PathValue("imageType")
	index := 0
	if raw := r.PathValue("index"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			mediaBrowserError(w, r, http.StatusNotFound)
			return
		}
		index = n
	}
	v, token, err := i.authenticate(r)
	if err != nil || v == nil {
		i.servePublicImage(w, r, wireID, imageType, index)
		return
	}
	if frontend.IsAPIKeyCredential(token) {
		i.servePublicImage(w, r, wireID, imageType, index)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), principalKey{}, principal{viewer: v, token: token}))
	if v, token, err = i.viewer(r); err != nil || v == nil {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	if frontend.IsCatchUpGUID(wireID) {
		if lib, ok := i.host.LiveTV.(frontend.CatchUpLibrary); ok {
			if item, err := lib.CatchUpItem(r.Context(), v, wireID); err == nil {
				if img, ok := taglessImage(item.Artwork, imageType, index); ok {
					if tag := i.catchUpImageTag(r, token, item, img); tag != "" {
						i.host.ImageGrants.Serve(w, r, tag)
						return
					}
				}
			}
		}
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	primaryOnly := strings.EqualFold(imageType, "Primary") && index == 0
	if _, err := ids.ParseGUID(ids.Channel, wireID); err == nil {
		if !primaryOnly || i.host.LiveTV == nil {
			mediaBrowserError(w, r, http.StatusNotFound)
			return
		}
		ch, err := i.host.LiveTV.ResolveChannelGUID(r.Context(), v, wireID)
		if err != nil || ch.ID == "" {
			mediaBrowserError(w, r, http.StatusNotFound)
			return
		}
		for _, img := range ch.Images {
			if img.Kind != frontend.ImageChannel {
				continue
			}
			grant, err := i.host.ImageGrants.Issue(r.Context(), frontend.ImageGrantRequest{Credential: token, Device: device(r), Channel: ch.ID, Image: img})
			if err == nil && grant != "" {
				i.host.ImageGrants.Serve(w, r, grant)
				return
			}
			break
		}
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	if viewNum, err := ids.ParseGUID(ids.View, wireID); err == nil {
		if !primaryOnly {
			mediaBrowserError(w, r, http.StatusNotFound)
			return
		}
		secret, _, ok := i.libraryCollageGrant(r, v, viewNum, wireID)
		if !ok || secret == "" {
			mediaBrowserError(w, r, http.StatusNotFound)
			return
		}
		i.host.ImageGrants.Serve(w, r, secret)
		return
	}
	if _, err := ids.ParseGUID(ids.Programme, wireID); err == nil && i.host.LiveTV != nil {
		p, err := i.host.LiveTV.ResolveProgrammeGUID(r.Context(), v, wireID, i.programmeLookupQuery(r))
		if err == nil {
			if image, ok := taglessImage(p.Images, imageType, index); ok {
				grant, err := i.host.ImageGrants.Issue(r.Context(), frontend.ProgrammeImageGrant(p, image, token, device(r)))
				if err == nil && grant != "" {
					i.host.ImageGrants.Serve(w, r, grant)
					return
				}
			}
		}
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	item, images, portrait, err := i.imageTarget(r, v, wireID)
	if err != nil {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	img, ok := taglessImage(images, imageType, index)
	if !ok && portrait && primaryOnly {
		for _, candidate := range images {
			if candidate.Kind == frontend.ImagePerson && candidate.Path != "" {
				img, ok = candidate, true
				break
			}
		}
	}
	if !ok {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	grant, err := i.host.ImageGrants.Issue(r.Context(), frontend.ImageGrantRequest{Credential: token, Device: device(r), Item: item, Image: img})
	if err != nil || grant == "" {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	i.host.ImageGrants.Serve(w, r, grant)
}

// imageTarget resolves the same edition and person IDs the browse DTOs emit.
// Artwork-only reads avoid detail enrichment (release lists and user state).
func (i *instance) imageTarget(r *http.Request, v *frontend.Viewer, wireID string) (frontend.RatingKey, []frontend.Image, bool, error) {
	key, err := i.resolveItemKey(r, v, wireID)
	if err != nil {
		if people, ok := i.host.Experience.(frontend.PeopleReader); ok {
			person, e := people.Person(i.identityContext(r), v, device(r), wireID, frontend.PersonReadOptions{})
			if e == nil && person.ArtworkItem != 0 {
				return person.ArtworkItem, person.Images, true, nil
			}
		}
		return 0, nil, false, ids.ErrInvalid
	}
	if artwork, ok := i.host.Experience.(frontend.ItemArtwork); ok {
		images, complete, e := artwork.ItemArtwork(frontend.WithoutArtworkMetadata(i.identityContext(r)), v, device(r), key)
		if e != nil {
			return 0, nil, false, e
		}
		if !complete {
			return 0, nil, false, frontend.ErrNotFound
		}
		return key, images, false, nil
	}
	if i.host.Experience == nil {
		return 0, nil, false, frontend.ErrNotFound
	}
	detail, e := i.host.Experience.Item(frontend.WithNoContainerExpand(i.identityContext(r)), frontend.ItemRequest{Viewer: v, Device: device(r), Key: key})
	if e != nil || !detail.ImagesAuthoritative {
		return 0, nil, false, frontend.ErrNotFound
	}
	return key, detail.Images, false, nil
}

// servePublicImage serves title artwork to a fully anonymous tag-less
// request. Only plain title items are eligible (person, channel, user
// and library-view images stay grant-only), the title must be visible
// to every active viewer (frontend.PublicArtwork), and the bytes are
// served through the grant service's public path, which re-checks all
// of that before writing (frontend.PublicImageServer).
func (i *instance) servePublicImage(w http.ResponseWriter, r *http.Request, wireID, imageType string, index int) {
	public, experienceOK := i.host.Experience.(frontend.PublicArtwork)
	server, grantsOK := i.host.ImageGrants.(frontend.PublicImageServer)
	if !experienceOK || !grantsOK {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	key, err := ids.ParseRatingKeyGUID(wireID)
	if err != nil {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	images, _, visible, err := public.PublicArtwork(frontend.WithoutArtworkMetadata(i.identityContext(r)), device(r), key)
	if err != nil || !visible {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	img, ok := taglessImage(images, imageType, index)
	if !ok {
		mediaBrowserError(w, r, http.StatusNotFound)
		return
	}
	server.ServePublic(w, r, device(r), key, img)
}

// taglessImage picks the index-th descriptor for a Jellyfin/Emby image
// type, in the same priority imageTags uses when it mints tags: a poster
// is Primary, an episode still stands in when there is no poster, and a
// still is also the Thumb fallback.
func taglessImage(images []frontend.Image, imageType string, index int) (frontend.Image, bool) {
	// Every chapter shares the item's primary artwork.
	if strings.EqualFold(imageType, "Chapter") {
		imageType, index = "Primary", 0
	}
	var kinds []string
	switch strings.ToLower(imageType) {
	case "primary":
		kinds = []string{frontend.ImagePoster, "primary", frontend.ImageStill}
	case "art", "backdrop":
		kinds = []string{frontend.ImageBackdrop}
	case "logo":
		kinds = []string{frontend.ImageLogo}
	case "thumb":
		kinds = []string{frontend.ImageThumb, frontend.ImageStill}
	case "banner":
		kinds = []string{frontend.ImageBanner}
	case "disc":
		for _, img := range images {
			if img.Path != "" && isSquareImage(img) && (img.Kind == frontend.ImagePoster || img.Kind == frontend.ImageThumb || img.Kind == frontend.ImageBackdrop || img.Kind == frontend.ImageStill) {
				if index == 0 {
					return img, true
				}
				break
			}
		}
		return frontend.Image{}, false
	default:
		return frontend.Image{}, false
	}
	var candidates []frontend.Image
	for _, kind := range kinds {
		for _, img := range images {
			if strings.EqualFold(img.Kind, kind) && img.Path != "" {
				candidates = append(candidates, img)
			}
		}
	}
	if index >= len(candidates) {
		return frontend.Image{}, false
	}
	return candidates[index], true
}

// mediaBrowserError uses the ProblemDetails shape returned by Jellyfin.
func mediaBrowserError(w http.ResponseWriter, r *http.Request, status int) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "about:blank", "title": http.StatusText(status), "status": status})
	}
}

// itemImages advertises only artwork with the same scoped tags as the item DTO.
func (i *instance) itemImages(w http.ResponseWriter, r *http.Request) {
	v, token, err := i.viewer(r)
	if err != nil || v == nil {
		mediaBrowserError(w, r, 401)
		return
	}
	key, err := i.resolveItemKey(r, v, r.PathValue("itemId"))
	if err != nil {
		mediaBrowserError(w, r, 404)
		return
	}
	if i.host.Experience == nil {
		mediaBrowserError(w, r, 503)
		return
	}
	detail, err := i.host.Experience.Item(frontend.WithNoContainerExpand(i.identityContext(r)), frontend.ItemRequest{Viewer: v, Device: device(r), Key: key})
	if err != nil {
		mediaBrowserError(w, r, 404)
		return
	}
	// Container details carry their key outside Title. Bind their images to
	// the authorized item, as the detail endpoint does.
	detail.Title.Key = key
	tags, backdrops, _ := i.imageTags(r, detail, token)
	images := []map[string]any{}
	for _, kind := range []string{"Primary", "Logo", "Thumb", "Banner", "Disc"} {
		if tag, ok := tags[kind].(string); ok && tag != "" {
			images = append(images, map[string]any{"ImageType": kind, "ImageIndex": 0, "ImageTag": tag, "Size": 0, "Width": 0, "Height": 0})
		}
	}
	for index, tag := range backdrops {
		images = append(images, map[string]any{"ImageType": "Backdrop", "ImageIndex": index, "ImageTag": tag, "Size": 0, "Width": 0, "Height": 0})
	}
	for _, info := range images {
		if img, ok := taglessImage(detail.Images, info["ImageType"].(string), info["ImageIndex"].(int)); ok {
			info["Width"], info["Height"] = img.Width, img.Height
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(images)
}

// serveImageTag serves a tagged image request through its grant and reports
// whether the grant answered. Jellyfin treats tag as a cache-buster: clients
// cache item rows (and their tags) for hours, so an expired, invalid or
// forged tag is not a refusal. The caller then authorizes the request as
// the tag-less URL.
func (i *instance) serveImageTag(w http.ResponseWriter, r *http.Request, tag string) bool {
	miss := &grantMissWriter{ResponseWriter: w}
	if isInfuseRequest(r) {
		r = r.WithContext(frontend.WithPlainRowArtwork(r.Context()))
	}
	i.host.ImageGrants.Serve(miss, r, tag)
	if !miss.missed {
		return true
	}
	for _, key := range []string{"Content-Type", "Content-Length", "X-Content-Type-Options", "Cache-Control"} {
		w.Header().Del(key)
	}
	return false
}

// grantMissWriter passes a grant's response through unless the grant answers
// 404, which it swallows so the caller can fall back.
type grantMissWriter struct {
	http.ResponseWriter
	missed, wrote bool
}

func (w *grantMissWriter) WriteHeader(code int) {
	if !w.wrote && code == http.StatusNotFound {
		w.missed = true
		return
	}
	w.wrote = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *grantMissWriter) Write(b []byte) (int, error) {
	if w.missed {
		return len(b), nil
	}
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

func (w *grantMissWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
