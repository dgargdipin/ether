package stremio

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
)

const catalogKeyPrefix = "ether:"

func (i *instance) resolveCatalogID(r *http.Request, viewer *frontend.Viewer, device frontend.Device, typ, raw string, stream bool) (frontend.RatingKey, error) {
	kind, mediaType := frontend.KindMovie, frontend.TypeMovie
	switch typ {
	case "movie":
	case "series":
		kind, mediaType = frontend.KindShow, frontend.TypeShow
		if stream {
			kind = frontend.KindEpisode
		}
	default:
		return 0, ids.ErrInvalid
	}
	if value, ok := strings.CutPrefix(raw, catalogKeyPrefix); ok {
		key, err := frontend.ParseRatingKey(value)
		if err != nil || key.Kind() != kind {
			return 0, ids.ErrInvalid
		}
		return key, nil
	}
	id, err := ids.ParseStremio(raw)
	if err != nil || id.HasEpisode != (kind == frontend.KindEpisode) {
		return 0, ids.ErrInvalid
	}
	if id.Source == "tmdb" && !id.HasEpisode {
		return ids.StremioTMDBKey(typ, id)
	}
	req := frontend.ExternalRequest{Source: id.Source, ID: id.ID, Type: mediaType}
	if id.HasEpisode {
		req.Season = &id.Season
		req.Episode = &id.Episode
	}
	return i.host.Experience.ResolveExternal(r.Context(), viewer, device, req)
}

func (i *instance) stream(w http.ResponseWriter, r *http.Request) {
	credential := r.PathValue("credential")
	viewer, err := i.host.Identity.Resolve(r.Context(), credential)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	i.observeClient(r, credential, viewer)
	if i.host.LazyStreams == nil || i.host.Capabilities == nil || i.host.ClientIP == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	typ, raw := r.PathValue("type"), r.PathValue("id")
	if !strings.HasSuffix(raw, ".json") {
		http.NotFound(w, r)
		return
	}
	rawID := strings.TrimSuffix(raw, ".json")
	device := deviceFor(credential)
	var key frontend.RatingKey
	if frontend.ItemRef(rawID).Valid() {
		refs, ok := i.host.KindStreams.(frontend.KindRefKeys)
		if !ok {
			http.NotFound(w, r)
			return
		}
		key, err = refs.KeyForRef(r.Context(), viewer, frontend.ItemRef(rawID))
		if err != nil {
			http.NotFound(w, r)
			return
		}
	} else {
		key, err = i.resolveCatalogID(r, viewer, device, typ, rawID, true)
		if err != nil {
			http.NotFound(w, r)
			return
		}
	}
	ip, ok := i.host.ClientIP(r)
	if !ok {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx := frontend.WithClientIP(r.Context(), ip)
	// The device identity stays per install link; the player identity comes
	// from this request's headers, so a link shared between
	// Stremio Web and a native app gets each player's own capabilities.
	product, platform := streamClient(r)
	declaration := caps.DeviceInfo{Protocol: "stremio", ClientID: device.ID, Product: product, Platform: platform}
	web := platform == "Web"
	if web {
		declaration.VideoCodecs = []string{"h264"}
		declaration.AudioCodecs = []string{"aac"}
		declaration.Containers = []string{"mp4"}
	}
	profile, err := i.host.Capabilities.Build(ctx, frontend.CapabilityRequest{Viewer: viewer, Device: declaration, UserAgent: r.UserAgent()})
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	base := i.imageBase(r)
	if base == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	plan := frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: "stremio", Item: key, Caps: profile.Client, Intent: frontend.PlayIntent{Options: frontend.DecideOptions{DirectPlay: true, DirectStream: true, Protocol: frontend.ProtocolHTTP}}}
	var lazy string
	finishOffer := frontend.MeasureWait(ctx, "stremio.issue_offer")
	if web {
		issuer, ok := i.host.LazyStreams.(frontend.LazyHLSStreams)
		if !ok {
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
		plan.Caps.HLSContainers = []string{"fmp4"}
		plan.Intent.Options.DirectPlay = false
		plan.Intent.Options.Protocol = frontend.ProtocolHLS
		lazy, err = issuer.IssueHLS(ctx, credential, plan, frontend.StreamRequest{Format: frontend.StreamHLS})
	} else {
		lazy, err = i.host.LazyStreams.Issue(ctx, credential, plan)
	}
	finishOffer()
	if err != nil {
		if frontend.WritePlaybackPending(w, err, r.Header.Get("Accept-Language")) || frontend.WritePlaybackSourceProblem(w, err, r.Header.Get("Accept-Language")) {
			return
		}
		var reqLang *frontend.RequiredAudioLanguageError
		if errors.As(err, &reqLang) {
			http.Error(w, reqLang.Error(), http.StatusUnprocessableEntity)
			return
		}
		if errors.Is(err, frontend.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	if !strings.HasPrefix(lazy, "/sessions/lazy/") {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	// Stremio-style clients ask for streams when the viewer opens the
	// stream list, before a pick: resolve and probe now, with the caps the
	// lazy URL will play with, so the pick does not wait for them.
	if warm, ok := i.host.LazyStreams.(frontend.LazyStreamWarmer); ok {
		warm.Warm(ctx, credential, plan)
	}
	base.Path = strings.TrimSuffix(base.Path, "/image/") + lazy
	stream := map[string]any{"name": "Ether", "url": base.String()}
	if label := i.autoVersionName(r, viewer, device, key); label != "" {
		stream["description"] = label
	}
	writeJSON(w, map[string]any{"streams": []any{stream}})
}

// autoVersionLabelBudget bounds the version lookup for a stream answer; a
// slow lookup drops the label, never the stream.
const autoVersionLabelBudget = 1500 * time.Millisecond

// autoVersionName is the name of the version Ether plays (the same label
// Plex, Jellyfin and Emby show, "Auto · 1080p WEB-DL · DD+ 5.1"), or "" when no version is known yet.
func (i *instance) autoVersionName(r *http.Request, viewer *frontend.Viewer, device frontend.Device, key frontend.RatingKey) string {
	defer frontend.MeasureWait(r.Context(), "stremio.auto_label")()
	ctx, cancel := context.WithTimeout(r.Context(), autoVersionLabelBudget)
	defer cancel()
	detail, err := i.host.Experience.Item(ctx, frontend.ItemRequest{Viewer: viewer, Device: device, Key: key, OmitArtwork: true})
	if err != nil || len(detail.Versions) == 0 {
		return ""
	}
	return detail.Versions[0].Name
}

func (i *instance) serveLazy(w http.ResponseWriter, r *http.Request) {
	mediasafety.SetHeaders(w)
	if i.host.LazyStreams == nil {
		http.NotFound(w, r)
		return
	}
	i.host.LazyStreams.ServeHTTP(w, r)
}
