package vela

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// DiscSourceBackend opens the selected catalogue release under ordinary
// playback admission and supplies target-specific playback through the broker.
type DiscSourceBackend interface {
	OpenDisc(context.Context, context.Context, frontend.PlanRequest, string) (frontend.DiscSource, error)
}

type discSessionRequest struct {
	frontend.DiscSessionRequest
	Client *client `json:"client,omitempty"`
}

func (i *instance) discMenusOn() bool {
	return i.discs != nil && (i.discMenusEnabled == nil || i.discMenusEnabled())
}

func (i *instance) discOwner(r *http.Request) (frontend.DiscOwner, *frontend.Viewer, error) {
	v, token, err := i.viewer(r)
	if err != nil {
		return frontend.DiscOwner{}, nil, err
	}
	scope, err := i.grantScope(r.Context(), token, requestDevice(r))
	if err != nil {
		return frontend.DiscOwner{}, nil, err
	}
	return frontend.DiscOwner{Viewer: v.ID, Grant: scope}, v, nil
}

func (i *instance) newDiscSession(w http.ResponseWriter, r *http.Request) {
	owner, v, err := i.discOwner(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	var bodyReq discSessionRequest
	if body(r, &bodyReq) != nil {
		problem(w, 400, "request", "invalid_request")
		return
	}
	req := bodyReq.DiscSessionRequest
	item, err := ids.ParseRatingKeyGUID(req.TitleID)
	if err != nil {
		problem(w, 404, "not-found", "not_found")
		return
	}
	if i.discSources == nil || i.host.Capabilities == nil || !i.discMenusOn() || !i.discs.Feature().Available {
		i.unavailable(w, r)
		return
	}
	dev := requestDevice(r)
	// Reuse the inline or negotiated Vela client profile when available so disc
	// playback inherits HEVC/HDR/resolution/bitrate capabilities and adaptive
	// HLS support, falling back to the shared Vela HLS baseline when cold.
	var c client
	var negotiated bool
	if bodyReq.Client != nil {
		if bodyReq.Client.Device.ID != "" && dev.ID != "" && bodyReq.Client.Device.ID != dev.ID {
			problem(w, 400, "request", "invalid_target")
			return
		}
		c = normalizeDiscClient(*bodyReq.Client, dev)
		i.rememberNegotiatedClient(r, c)
		negotiated = true
	} else {
		c, negotiated = i.discClientFor(r)
	}
	c, viewportCapped := applyDiscViewportCaps(c, negotiated, req.Viewport)
	declared, err := i.clientCapabilities(r, v, c)
	if err != nil {
		fail(w, err, r)
		return
	}
	if viewportCapped && c.MaxHeight > 0 && (declared.Client.MaxHeight == 0 || c.MaxHeight <= declared.Client.MaxHeight) {
		declared.Client.MaxHeight = c.MaxHeight
		declared.Client.ExplicitMaxHeight = true
		if declared.Client.MaxHeightSource == "" {
			declared.Client.MaxHeightSource = "disc viewport"
		}
	}
	req.FormatHint = i.discSessionFormatHint(r.Context(), v, dev, item, req.VersionID, declared.Client)
	s, err := i.discs.Create(r.Context(), owner, req, func(ctx, lifetime context.Context) (frontend.DiscBinding, error) {
		intent := frontend.PlayIntent{ExactVersion: req.VersionID != "", DeclaredCaps: true,
			Options: frontend.DecideOptions{
				MaxWidth:         max(c.MaxWidth, 0),
				MaxHeight:        max(c.MaxHeight, 0),
				MaxBitrateKbps:   clientBitrateKbps(c.MaxBitrate),
				ToneMapMaxHeight: max(req.Viewport.Height, 0),
				DirectPlay:       true,
				DirectStream:     c.HLS || c.MSE,
				AudioStream:      -1,
				SubtitleStream:   -1,
			}}
		opened, err := i.discSources.OpenDisc(ctx, lifetime, frontend.PlanRequest{
			Protocol: "vela", Viewer: v, Device: dev, Item: item, Version: req.VersionID, Caps: declared.Client,
			Intent: intent,
		}, req.Start)
		if err != nil {
			return opened.Binding, err
		}
		var configure func(*frontend.DiscSource)
		configure = func(source *frontend.DiscSource) {
			source.MediaAccess = func(ctx context.Context) error {
				grants, ok := i.host.Identity.(frontend.GrantScopes)
				if !ok {
					return frontend.ErrUnauthorized
				}
				current, accessErr := grants.GrantScopeCurrent(ctx, owner.Grant, dev)
				if accessErr != nil {
					return accessErr
				}
				if current == nil || current.ID != owner.Viewer {
					return frontend.ErrUnauthorized
				}
				return i.authorizeDisc(ctx, current, dev, item, declared.Client)
			}
			if source.Plan != nil {
				i.bindDiscPlayback(r, v, owner.Grant, item, req.TitleID, c, declared.Client, intent, source)
			}
			if retry := source.Retry; retry != nil {
				source.Binding.Retry = func(retryCtx, retryLifetime context.Context) (frontend.DiscBinding, error) {
					next, retryErr := retry(retryCtx, retryLifetime)
					if retryErr != nil {
						return next.Binding, retryErr
					}
					configure(&next)
					return next.Binding, nil
				}
			}
		}
		configure(&opened)
		return opened.Binding, nil
	})
	if err != nil {
		i.discProblem(w, r, v, err)
		return
	}
	send(w, http.StatusOK, s)
}

func (i *instance) discSessionFormatHint(ctx context.Context, viewer *frontend.Viewer, dev frontend.Device, item frontend.RatingKey, version string, caps frontend.ClientCaps) frontend.DiscFormat {
	cache, ok := i.discSources.(interface {
		CachedDisc(int64, frontend.RatingKey) (string, frontend.DiscFormat)
	})
	if viewer != nil && version != "" && i.host.VersionHandles != nil {
		scope := frontend.VersionScope{Viewer: viewer, Device: dev, Protocol: "vela", Caps: caps}
		var target frontend.VersionTarget
		var err error
		if lookup, stored := i.host.VersionHandles.(frontend.StoredVersionLookup); stored {
			target, err = lookup.LookupStoredVersion(ctx, scope, version)
		} else {
			target, err = i.host.VersionHandles.Resolve(ctx, scope, version)
		}
		if err == nil && target.Item == item && target.Release != "" {
			if releaseCache, cached := i.discSources.(interface {
				CachedDiscRelease(int64, frontend.RatingKey, string) (string, frontend.DiscFormat)
			}); cached {
				if format, engine := releaseCache.CachedDiscRelease(viewer.ID, item, target.Release); format != "" {
					return discEngineFormat(format, engine)
				}
			}
			// A freshly issued handle can precede layout discovery. Recover its
			// declared disc format from the same bounded slots used to issue it,
			// rather than inheriting an unrelated cached title-level offer.
			if slots, available := i.host.Editions.(frontend.VersionSlots); available && i.host.Experience != nil {
				if detail, detailErr := i.host.Experience.Item(frontend.WithColdDetail(ctx, item), frontend.ItemRequest{Viewer: viewer, Device: dev, Key: item}); detailErr == nil {
					variants, slotErr := slots.VersionSlots(ctx, frontend.ResolveRequest{Title: &detail.Title, User: viewer, Client: caps}, frontend.MaxVariants, true)
					if slotErr == nil {
						for _, variant := range variants {
							if variant.Release.ID != target.Release {
								continue
							}
							if meta, menu := i.discVersionMeta(viewer.ID, item, variant); menu {
								if meta.Menus == "stream" {
									return frontend.DiscBDJ
								}
								return discEngineFormat(meta.Format, "")
							}
						}
					}
				}
			}
		}
	}
	if ok && viewer != nil {
		if format, engine := cache.CachedDisc(viewer.ID, item); format != "" {
			return discEngineFormat(format, engine)
		}
	}
	// A disc session can only be created while at least one engine is exposed.
	// Without cached layout facts, guess the most common advertised engine
	// (standard Blu-ray, then DVD, then BD-J) rather than the alphabetically
	// first one; the bound engine replaces the guess in a later revision.
	if i.discs != nil {
		formats := i.discs.Feature().Formats
		for _, want := range []frontend.DiscFormat{frontend.DiscHDMV, frontend.DiscDVD, frontend.DiscBDJ} {
			if slices.Contains(formats, want) {
				return want
			}
		}
	}
	return frontend.DiscHDMV
}

func discEngineFormat(layout string, engine frontend.DiscFormat) frontend.DiscFormat {
	switch engine {
	case frontend.DiscDVD, frontend.DiscHDMV, frontend.DiscBDJ:
		return engine
	}
	if strings.EqualFold(layout, "dvd") {
		return frontend.DiscDVD
	}
	return frontend.DiscHDMV
}

func (i *instance) bindDiscPlayback(r *http.Request, viewer *frontend.Viewer, scope string, item frontend.RatingKey, titleID string, c client, caps frontend.ClientCaps, intent frontend.PlayIntent, opened *frontend.DiscSource) {
	closeSource := opened.Close
	dev := requestDevice(r)
	access := frontend.SessionAccess{Viewer: viewer, Device: dev, Protocol: "vela"}
	var playID, menuID string
	stop := func(id string) {
		if id != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = i.host.Sessions.Stop(ctx, access, id)
			i.mu.Lock()
			delete(i.sessions, id)
			i.mu.Unlock()
		}
	}
	opened.Position = func() *float64 {
		i.mu.Lock()
		ps := i.sessions[playID]
		i.mu.Unlock()
		if ps == nil {
			return nil
		}
		ps.mu.Lock()
		defer ps.mu.Unlock()
		value := ps.position.Seconds()
		return &value
	}
	opened.Close = func() {
		stop(playID)
		stop(menuID)
		if closeSource != nil {
			closeSource()
		}
	}
	opened.Playback = func(ctx context.Context, target frontend.DiscPlaybackTarget) (frontend.DiscPlaybackPlan, error) {
		pos, ok := seconds(target.StartSeconds)
		if !ok {
			return nil, frontend.ErrDiscInvalid
		}
		menu := target.Menu || (target.DVD != nil && target.DVD.Menu)
		start := intent
		start.Position, start.ExactVersion, start.ViewerPlay, start.Queued = pos, false, !menu, menu
		if menu {
			start.DeclaredCaps = false
		}
		// Mounted popup graphics leave video running and do not request a
		// background plan. A full scene replaces the previous title delivery.
		stop(playID)
		playID = ""
		stop(menuID)
		menuID = ""
		plan, err := opened.Plan(ctx, target, start)
		if err != nil {
			if menu && !target.AudioOnly && isMenuBackgroundUnavailable(err) {
				return nil, fmt.Errorf("%w: %w", frontend.ErrDiscBackgroundUnavailable, err)
			}
			return nil, err
		}
		out := httptest.NewRecorder()
		i.finishPlayback(out, r.WithContext(ctx), viewer, scope, item, playbackRequest{TitleID: titleID, Client: c, discAuthored: !menu}, caps, plan, start.Options, false, pos, nil)
		if out.Code != 200 {
			err := discPlaybackError(out)
			if menu && !target.AudioOnly && isMenuBackgroundUnavailable(err) {
				return nil, fmt.Errorf("%w: %w", frontend.ErrDiscBackgroundUnavailable, err)
			}
			return nil, err
		}
		var wire frontend.DiscPlaybackPlan
		if err := json.Unmarshal(out.Body.Bytes(), &wire); err != nil {
			return nil, err
		}
		id, _ := wire["sessionId"].(string)
		if menu {
			menuID = id
		} else {
			playID = id
		}
		return wire, nil
	}
}

func (i *instance) discAccess(r *http.Request) (frontend.DiscOwner, *frontend.Viewer, error) {
	owner, v, err := i.discOwner(r)
	if err != nil {
		return owner, nil, err
	}
	id := r.PathValue("id")
	title, err := i.discs.Title(owner, id)
	if err != nil {
		return owner, v, err
	}
	item, err := ids.ParseRatingKeyGUID(title)
	if err != nil {
		return owner, v, frontend.ErrDiscNotFound
	}
	c, _ := i.discClientFor(r)
	caps, err := i.clientCapabilities(r, v, c)
	if err != nil {
		return owner, v, err
	}
	err = i.authorizeDisc(r.Context(), v, requestDevice(r), item, caps.Client)
	if err != nil {
		i.discs.Delete(r.Context(), owner, id)
	}
	return owner, v, err
}

func (i *instance) authorizeDisc(ctx context.Context, viewer *frontend.Viewer, dev frontend.Device, item frontend.RatingKey, caps frontend.ClientCaps) error {
	if policy, ok := i.discSources.(interface {
		AuthorizeDisc(context.Context, frontend.PlanRequest) error
	}); ok {
		return policy.AuthorizeDisc(ctx, frontend.PlanRequest{Viewer: viewer, Device: dev, Item: item, Caps: caps, Protocol: "vela"})
	}
	return nil
}

func (i *instance) discState(w http.ResponseWriter, r *http.Request) {
	owner, v, err := i.discAccess(r)
	if err != nil {
		i.discProblem(w, r, v, err)
		return
	}
	var after *uint64
	if raw, present := r.URL.Query()["after"]; present {
		n, err := strconv.ParseUint(raw[0], 10, 64)
		if err != nil || len(raw) != 1 {
			problem(w, 400, "request", "invalid_revision")
			return
		}
		after = &n
	}
	s, err := i.discs.Poll(r.Context(), owner, r.PathValue("id"), after)
	if err != nil {
		i.discProblem(w, r, v, err)
		return
	}
	i.projectDiscPreparationError(r, v, &s)
	send(w, http.StatusOK, s)
}

// projectDiscPreparationError preserves the exact Vela error envelope that a
// synchronous create used to return, but nests it in the terminal session
// state so an existing long-poll can deliver the failure.
func (i *instance) projectDiscPreparationError(r *http.Request, v *frontend.Viewer, s *frontend.DiscSession) {
	if s == nil || s.State.PreparationError == nil {
		return
	}
	out := httptest.NewRecorder()
	i.discProblem(out, r, v, s.State.PreparationError)
	var envelope struct {
		Error map[string]any `json:"error"`
	}
	if json.Unmarshal(out.Body.Bytes(), &envelope) != nil || envelope.Error == nil {
		envelope.Error = map[string]any{
			"class": "transient", "code": "service_unavailable", "message": "service unavailable",
			"retry": map[string]any{"allowed": false},
		}
	}
	s.State.Error = envelope.Error
	if message, ok := envelope.Error["message"].(string); ok {
		s.State.Message = message
	}
}

func (i *instance) discInput(w http.ResponseWriter, r *http.Request) {
	owner, v, err := i.discAccess(r)
	if err != nil {
		i.discProblem(w, r, v, err)
		return
	}
	var input frontend.DiscInput
	if body(r, &input) != nil {
		problem(w, 400, "request", "invalid_request")
		return
	}
	s, err := i.discs.Input(r.Context(), owner, r.PathValue("id"), input)
	if err != nil {
		i.discProblem(w, r, v, err)
		return
	}
	i.projectDiscPreparationError(r, v, &s)
	send(w, http.StatusOK, s)
}

func (i *instance) deleteDisc(w http.ResponseWriter, r *http.Request) {
	owner, _, err := i.discOwner(r)
	if err != nil {
		fail(w, err, r)
		return
	}
	i.discs.Delete(r.Context(), owner, r.PathValue("id"))
	w.WriteHeader(http.StatusNoContent)
}

func (i *instance) discAsset(w http.ResponseWriter, r *http.Request) {
	a, err := i.discs.Asset(r.Context(), r.PathValue("id"), r.PathValue("asset"), r.URL.Query().Get("sig"))
	if err != nil {
		i.discProblem(w, r, nil, err)
		return
	}
	w.Header().Set("Content-Type", a.ContentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(a.Data))
}

func (i *instance) discProblem(w http.ResponseWriter, r *http.Request, v *frontend.Viewer, err error) {
	var stale frontend.DiscStaleRevision
	var wireErr *discWireError
	switch {
	case errors.As(err, &stale):
		send(w, 409, object{"error": object{"class": "conflict", "code": "stale_revision", "message": "stale disc revision", "detail": object{"session": stale.Session}}})
	case errors.Is(err, frontend.ErrDiscNotFound):
		problem(w, 404, "not-found", "not_found")
	case errors.Is(err, frontend.ErrDiscMenuResourcesMissing):
		send(w, http.StatusForbidden, object{"error": object{
			"class": "policy", "code": "feature_unavailable", "message": "this disc's menu graphics are missing",
			"detail": object{"reason": "menu_resources_missing"}, "retry": object{"allowed": false},
		}})
	case errors.Is(err, frontend.ErrDiscNeedsBDJ):
		send(w, http.StatusForbidden, object{"error": object{
			"class": "policy", "code": "feature_unavailable", "message": "this disc needs Blu-ray Java menus",
		}})
	case errors.Is(err, frontend.ErrDiscUnsupported):
		i.unavailable(w, r)
	case errors.Is(err, frontend.ErrDiscInvalid):
		problem(w, 400, "request", "invalid_request")
	case errors.Is(err, frontend.ErrDiscCapacity):
		w.Header().Set("Retry-After", "5")
		problem(w, 503, "capacity", "disc_session_capacity")
	case errors.Is(err, context.Canceled):
		return
	case errors.As(err, &wireErr) && wireErr.status >= 400 && len(wireErr.body) > 0:
		if wireErr.retryAfter != "" {
			w.Header().Set("Retry-After", wireErr.retryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(wireErr.status)
		_, _ = w.Write(wireErr.body)
	default:
		i.failFor(w, v, err, r)
	}
}

func (i *instance) discClientFor(r *http.Request) (client, bool) {
	dev := requestDevice(r)
	c, ok := i.negotiatedClient(r, dev)
	if !ok {
		return discBaselineClient(dev), false
	}
	return normalizeDiscClient(c, dev), true
}

func discBaselineClient(dev frontend.Device) client {
	return client{
		Device:          device{ID: dev.ID, Name: dev.DeviceName, Platform: dev.Platform, AppVersion: dev.Version},
		HLS:             true,
		Containers:      []string{"mp4"},
		VideoCodecs:     []string{"h264"},
		AudioCodecs:     []string{"aac"},
		SubtitleFormats: []string{"webvtt"},
	}
}

func normalizeDiscClient(c client, dev frontend.Device) client {
	base := discBaselineClient(dev)
	if c.Device.ID == "" {
		c.Device.ID = dev.ID
	}
	if c.Device.Name == "" {
		c.Device.Name = dev.DeviceName
	}
	if c.Device.Platform == "" {
		c.Device.Platform = dev.Platform
	}
	if c.Device.AppVersion == "" {
		c.Device.AppVersion = dev.Version
	}
	if !c.HLS && !c.MSE {
		c.HLS = true
	}
	if len(c.Containers) == 0 {
		c.Containers = base.Containers
	}
	if len(c.VideoCodecs) == 0 {
		c.VideoCodecs = base.VideoCodecs
	}
	if len(c.AudioCodecs) == 0 {
		c.AudioCodecs = base.AudioCodecs
	}
	if len(c.SubtitleFormats) == 0 {
		c.SubtitleFormats = base.SubtitleFormats
	}
	return c
}

func applyDiscViewportCaps(c client, negotiated bool, vp frontend.DiscViewport) (client, bool) {
	sub1080 := vp.Height > 0 && vp.Height < 1080
	capped := false
	switch {
	case !negotiated:
		if vp.Width > 0 && (c.MaxWidth <= 0 || vp.Width < c.MaxWidth) {
			c.MaxWidth = vp.Width
		}
		if vp.Height > 0 && (c.MaxHeight <= 0 || vp.Height < c.MaxHeight) {
			c.MaxHeight = vp.Height
			capped = true
		}
	case sub1080 && isDiscTVPlatform(c.Device.Platform):
		// TV platforms render full-screen to the display sink. A sub-1080p TV
		// viewport (such as a 720p HDMI sink on an Android TV box whose
		// MediaCodec advertises 4K/HDR10 decoder limits) cannot display 4K or
		// HDR10, so bind both resolution and dynamic range to the display.
		if vp.Width > 0 && (c.MaxWidth <= 0 || vp.Width < c.MaxWidth) {
			c.MaxWidth = vp.Width
		}
		if c.MaxHeight <= 0 || vp.Height < c.MaxHeight {
			c.MaxHeight = vp.Height
			capped = true
		}
		c.HDR = nil
		c.DolbyVisionProfiles = nil
		c.DolbyVisionReshape = nil
	case sub1080 && c.MaxWidth <= 0 && c.MaxHeight <= 0:
		if vp.Width > 0 {
			c.MaxWidth = vp.Width
		}
		c.MaxHeight = vp.Height
		capped = true
	}
	return c, capped
}

func isDiscTVPlatform(platform string) bool {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "androidtv", "android-tv", "android tv",
		"tvos", "appletv", "apple-tv", "apple tv",
		"firetv", "fire-tv", "fire tv",
		"googletv", "google-tv", "google tv",
		"roku", "tizen", "webos":
		return true
	default:
		return false
	}
}

func (i *instance) serveDiscMedia(w http.ResponseWriter, r *http.Request, id, grant string) {
	if i.discs == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		http.NotFound(w, r)
		return
	}
	h, err := i.discs.Stream(r.Context(), id, grant)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	http.StripPrefix("/sessions/media/"+id+"/"+grant+"/disc", h).ServeHTTP(w, r)
}

func (i *instance) projectDisc(result object, viewer int64, item frontend.RatingKey) {
	if !i.discMenusOn() {
		return
	}
	cache, ok := i.discSources.(interface {
		CachedDisc(int64, frontend.RatingKey) (string, frontend.DiscFormat)
	})
	if !ok {
		return
	}
	format, engine := cache.CachedDisc(viewer, item)
	if format == "" {
		return
	}
	title := frontend.TitleDisc{Format: format, Menus: "none"}
	for _, f := range i.discs.Feature().Formats {
		if f == engine {
			title.Menus = "scene"
			if engine == frontend.DiscBDJ {
				title.Menus = "stream"
			}
			break
		}
	}
	result["disc"] = title
}

// projectDiscVersion consults the same cached offers as /versions. Selection
// and validation of the actual disc layout happen when the client opens it.
func (i *instance) projectDiscVersion(r *http.Request, result object, viewer *frontend.Viewer, title frontend.Title) {
	if !i.discMenusOn() || i.discSources == nil || !i.versionsAvailable() || title.Key.IsPluginKey() ||
		(title.Type != frontend.TypeMovie && title.Type != frontend.TypeEpisode) {
		return
	}
	slots, ok := i.host.Editions.(frontend.VersionSlots)
	if !ok {
		return
	}
	dev := requestDevice(r)
	c, _ := i.discClientFor(r)
	declared, err := i.clientCapabilities(r, viewer, c)
	if err != nil {
		return
	}
	caps := declared.Client
	caps.Protocol = "vela"
	caps.ClientID = frontend.PlaybackClientID("vela", dev.ID)
	scope := frontend.VersionScope{Viewer: viewer, Device: dev, Protocol: "vela", Caps: caps}
	variants, err := slots.VersionSlots(r.Context(), frontend.ResolveRequest{Title: &title, User: viewer, Client: caps}, frontend.MaxVariants, true)
	if err != nil {
		return
	}
	for _, variant := range variants {
		meta, ok := i.discVersionMeta(viewer.ID, title.Key, variant)
		if !ok {
			continue
		}
		selector := variantSelectorID(variant)
		id := i.issueVersionHandles(r.Context(), scope, title.Key, []frontend.ReleaseVariant{variant})[selector]
		if id == "" {
			continue
		}
		meta.VersionID = id
		result["disc"] = meta
		i.queueDiscPrewarm(viewer, dev, title.Key, caps, id)
		return
	}
	// Cold catalogue projections often do not yet know that an otherwise
	// ordinary release is a full disc. Let the broker's disc-only resolver do
	// that bounded discovery in the background; a later detail projection uses
	// CachedDisc without repeating it.
	i.queueDiscPrewarm(viewer, dev, title.Key, caps, "")
}

func (i *instance) queueDiscPrewarm(viewer *frontend.Viewer, dev frontend.Device, item frontend.RatingKey, caps frontend.ClientCaps, version string) {
	warmer, ok := i.discSources.(interface {
		PrewarmDisc(frontend.PlanRequest, string)
	})
	if !ok || viewer == nil {
		return
	}
	warmer.PrewarmDisc(frontend.PlanRequest{
		Protocol: "vela", Viewer: viewer, Device: dev, Item: item, Version: version, Caps: caps,
		Intent: frontend.PlayIntent{ExactVersion: true, DeclaredCaps: true, Options: frontend.DecideOptions{
			DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1,
		}},
	}, "topMenu")
}

// prewarmDiscVersion is used by the standalone versions document, which does
// not otherwise pass through projectDiscVersion. VersionSlots is a cached,
// bounded projection; the broker independently suppresses work under load.
func (i *instance) prewarmDiscVersion(r *http.Request, viewer *frontend.Viewer, title frontend.Title) {
	if !i.discMenusOn() || i.discSources == nil || !i.versionsAvailable() || viewer == nil || title.Key.IsPluginKey() {
		return
	}
	slots, ok := i.host.Editions.(frontend.VersionSlots)
	if !ok {
		return
	}
	dev := requestDevice(r)
	c, _ := i.discClientFor(r)
	declared, err := i.clientCapabilities(r, viewer, c)
	if err != nil {
		return
	}
	caps := declared.Client
	caps.Protocol = "vela"
	caps.ClientID = frontend.PlaybackClientID("vela", dev.ID)
	variants, err := slots.VersionSlots(r.Context(), frontend.ResolveRequest{Title: &title, User: viewer, Client: caps}, frontend.MaxVariants, true)
	if err != nil {
		return
	}
	scope := frontend.VersionScope{Viewer: viewer, Device: dev, Protocol: "vela", Caps: caps}
	for _, variant := range variants {
		if _, ok := i.discVersionMeta(viewer.ID, title.Key, variant); !ok {
			continue
		}
		selector := variantSelectorID(variant)
		id := i.issueVersionHandles(r.Context(), scope, title.Key, []frontend.ReleaseVariant{variant})[selector]
		i.queueDiscPrewarm(viewer, dev, title.Key, caps, id)
		return
	}
	i.queueDiscPrewarm(viewer, dev, title.Key, caps, "")
}

func (i *instance) discVersionMeta(viewer int64, item frontend.RatingKey, variant frontend.ReleaseVariant) (frontend.TitleDisc, bool) {
	if i.discs == nil || variant.DiscFormat == "" {
		return frontend.TitleDisc{}, false
	}
	meta := frontend.TitleDisc{Format: variant.DiscFormat, Menus: "scene"}
	engine := frontend.DiscHDMV
	if variant.DiscFormat == "dvd" {
		engine = frontend.DiscDVD
	}
	if cache, ok := i.discSources.(interface {
		CachedDiscRelease(int64, frontend.RatingKey, string) (string, frontend.DiscFormat)
	}); ok {
		if format, confirmed := cache.CachedDiscRelease(viewer, item, variant.Release.ID); format != "" {
			meta.Format, engine = format, confirmed
		}
	}
	if engine == frontend.DiscBDJ {
		meta.Menus = "stream"
	}
	for _, f := range i.discs.Feature().Formats {
		if engine == f {
			return meta, true
		}
	}
	return frontend.TitleDisc{}, false
}

type discWireError struct {
	status     int
	code       string
	retryAfter string
	body       []byte
	cause      error
}

func (e *discWireError) Error() string {
	if e.cause != nil {
		return e.cause.Error()
	}
	if e.code != "" {
		return e.code
	}
	return http.StatusText(e.status)
}

func (e *discWireError) Unwrap() error { return e.cause }

func discPlaybackError(out *httptest.ResponseRecorder) error {
	var wire struct {
		Error struct {
			Code          string                          `json:"code"`
			RejectedPaths []frontend.RejectedPlaybackPath `json:"rejectedPaths"`
		} `json:"error"`
	}
	_ = json.Unmarshal(out.Body.Bytes(), &wire)
	var cause error
	switch wire.Error.Code {
	case "playback_capacity", "stream_limit":
		cause = frontend.ErrStreamLimit
	case "no_compatible_path":
		cause = &frontend.NoCompatiblePathError{RejectedPaths: wire.Error.RejectedPaths}
	case "unsupported_conversion", "unsupported_transport":
		cause = frontend.ErrDownloadNeedsTranscode
	case "source_unavailable", "source_unresolved":
		cause = frontend.ErrSourceUnavailable
	case "unauthorized":
		cause = frontend.ErrUnauthorized
	case "source_gone":
		cause = frontend.ErrSourceGone
	default:
		cause = frontend.ErrNotAvailable
	}
	return &discWireError{
		status:     out.Code,
		code:       wire.Error.Code,
		retryAfter: out.Header().Get("Retry-After"),
		body:       slices.Clone(out.Body.Bytes()),
		cause:      cause,
	}
}

func isMenuBackgroundUnavailable(err error) bool {
	if err == nil {
		return false
	}
	var noPath *frontend.NoCompatiblePathError
	if errors.As(err, &noPath) {
		return true
	}
	if errors.Is(err, frontend.ErrVideoTranscodingDisabled) ||
		errors.Is(err, frontend.ErrTooManyTranscodes) ||
		errors.Is(err, frontend.ErrTranscodeCapacity) ||
		errors.Is(err, frontend.ErrStreamLimit) ||
		errors.Is(err, frontend.ErrSessionBusy) {
		return true
	}
	var wireErr *discWireError
	if errors.As(err, &wireErr) {
		switch wireErr.code {
		case "no_compatible_path", "playback_capacity", "stream_limit", "unsupported_conversion", "unsupported_transport":
			return true
		}
	}
	return false
}
