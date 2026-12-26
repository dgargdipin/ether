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
	"github.com/braedonsaunders/ether/internal/perftrace"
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
	req.ClientID = dev.ID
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
		if !slices.Contains(i.discs.Feature().Formats, frontend.DiscBDJ) {
			if cache, ok := i.discSources.(interface {
				CachedDiscStart(int64, frontend.RatingKey, string, string) (string, frontend.DiscFormat)
			}); ok {
				release := i.discVersionTarget(ctx, v, dev, item, req.VersionID, declared.Client)
				if release != "" {
					if _, engine := cache.CachedDiscStart(v.ID, item, release, req.Start); engine == frontend.DiscBDJ {
						if err := i.authorizeDisc(ctx, v, dev, item, declared.Client); err != nil {
							return frontend.DiscBinding{}, err
						}
						return frontend.DiscBinding{}, frontend.ErrDiscNeedsBDJ
					}
				}
			}
		}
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
		opened, err := waitForDiscSource(ctx, func() (frontend.DiscSource, error) {
			return i.discSources.OpenDisc(ctx, lifetime, frontend.PlanRequest{
				Protocol: "vela", Viewer: v, Device: dev, Item: item, Version: req.VersionID, Caps: declared.Client,
				Intent: intent,
			}, req.Start)
		})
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
					next, retryErr := waitForDiscSource(retryCtx, func() (frontend.DiscSource, error) {
						return retry(retryCtx, retryLifetime)
					})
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
	i.watchDiscProfile(owner, dev, s.ID)
	i.projectDiscPreparationError(r, v, &s)
	send(w, http.StatusOK, s)
}

// Keep the preparing scene and admission while the provider prepares a copy.
func waitForDiscSource(ctx context.Context, open func() (frontend.DiscSource, error)) (frontend.DiscSource, error) {
	const maxWait = 20 * time.Minute
	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()
	var pending error
	for {
		source, err := open()
		_, _, seconds := frontend.PlaybackPending(err)
		if seconds == 0 && pending != nil && (errors.Is(err, frontend.ErrVersionUnavailable) || errors.Is(err, frontend.ErrSourceUnavailable)) {
			// A rediscovery miss says nothing about the download already queued.
			err = pending
			_, _, seconds = frontend.PlaybackPending(err)
		}
		if seconds == 0 {
			return source, err
		}
		pending = err
		if source.Close != nil {
			source.Close()
		}
		delay := time.NewTimer(time.Duration(min(seconds, 30)) * time.Second)
		select {
		case <-ctx.Done():
			delay.Stop()
			return frontend.DiscSource{}, ctx.Err()
		case <-deadline.C:
			delay.Stop()
			return frontend.DiscSource{}, err
		case <-delay.C:
		}
	}
}

func (i *instance) discVersionTarget(ctx context.Context, viewer *frontend.Viewer, dev frontend.Device, item frontend.RatingKey, version string, caps frontend.ClientCaps) string {
	if viewer == nil || version == "" || i.host.VersionHandles == nil {
		return ""
	}
	scope := frontend.VersionScope{Viewer: viewer, Device: dev, Protocol: "vela", Caps: caps}
	lookup := i.host.VersionHandles.Resolve
	if stored, ok := i.host.VersionHandles.(frontend.StoredVersionLookup); ok {
		lookup = stored.LookupStoredVersion
	}
	target, err := lookup(ctx, scope, version)
	if errors.Is(err, frontend.ErrVersionNotStored) {
		if listed, ok := i.host.VersionHandles.(frontend.ListedVersionHandles); ok {
			target, err = listed.ResolveListed(ctx, scope, item, version)
		}
	}
	if err != nil || target.Item != item {
		return ""
	}
	return target.Release
}

func (i *instance) discSessionFormatHint(ctx context.Context, viewer *frontend.Viewer, dev frontend.Device, item frontend.RatingKey, version string, caps frontend.ClientCaps) frontend.DiscFormat {
	cache, ok := i.discSources.(interface {
		CachedDisc(int64, frontend.RatingKey) (string, frontend.DiscFormat)
	})
	if release := i.discVersionTarget(ctx, viewer, dev, item, version, caps); release != "" {
		if releaseCache, cached := i.discSources.(interface {
			CachedDiscRelease(int64, frontend.RatingKey, string) (string, frontend.DiscFormat)
		}); cached {
			if format, engine := releaseCache.CachedDiscRelease(viewer.ID, item, release); format != "" {
				return discEngineFormat(format, engine)
			}
		}
		// A freshly issued handle can precede layout discovery. Recover its
		// declared disc format from the same bounded slots used to issue it,
		// rather than inheriting an unrelated cached title-level offer.
		if slots, available := i.host.Editions.(frontend.VersionSlots); available && i.host.Experience != nil {
			if detail, detailErr := i.host.Experience.Item(frontend.WithColdDetail(ctx, item), frontend.ItemRequest{Viewer: viewer, Device: dev, Key: item}); detailErr == nil {
				variants, slotErr := slots.VersionSlots(frontend.WithLocalResponse(ctx), frontend.ResolveRequest{Title: &detail.Title, User: viewer, Client: caps}, frontend.MaxVariants, true)
				if slotErr == nil {
					for _, variant := range variants {
						if variant.Release.ID != release {
							continue
						}
						if meta, menu := i.discVersionMeta(viewer.ID, item, variant); menu {
							return discEngineFormat(meta.Format, meta.MenuFormat)
						}
					}
				}
			}
		}
	}
	if ok && viewer != nil && version == "" {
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
	s, err := i.discs.Poll(perftrace.WithIntentionalWaits(r.Context()), owner, r.PathValue("id"), after)
	if err != nil {
		i.discProblem(w, r, v, err)
		return
	}
	i.projectDiscPreparationError(r, v, &s)
	send(w, http.StatusOK, s)
}

// Vela exits its long poll on an ended session. It retries most HTTP errors,
// so project terminal preparation failures into the session's error envelope.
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
	detail, ok := envelope.Error["detail"].(map[string]any)
	if !ok {
		detail = make(map[string]any)
		if message, ok := envelope.Error["detail"].(string); ok && message != "" {
			detail["message"] = message
		}
		envelope.Error["detail"] = detail
	}
	if _, ok := detail["reason"]; !ok {
		switch {
		case errors.Is(s.State.PreparationError, context.DeadlineExceeded):
			detail["reason"] = "preparation_timeout"
		case errors.Is(s.State.PreparationError, frontend.ErrDiscBackgroundUnavailable):
			detail["reason"] = "menu_background_unavailable"
		case errors.Is(s.State.PreparationError, frontend.ErrVideoTranscodingDisabled):
			detail["reason"] = "video_conversion_disabled"
		case envelope.Error["reason"] != nil:
			detail["reason"] = envelope.Error["reason"]
		case envelope.Error["code"] != "service_unavailable":
			detail["reason"] = envelope.Error["code"]
		default:
			detail["reason"] = "disc_preparation_failed"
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
	var notReady frontend.DiscNavigationNotReady
	var warmMenuUnavailable frontend.DiscWarmMenuUnavailable
	var wireErr *discWireError
	if code, message, seconds := frontend.PlaybackPending(err, requestDevice(r).Language); seconds > 0 {
		seconds = min(seconds, 30)
		frontend.SetPlaybackRetry(w, code, seconds)
		send(w, http.StatusServiceUnavailable, object{"error": object{
			"class": "source", "code": code, "message": message,
			"retry": object{"allowed": true, "afterSeconds": seconds, "maxAttempts": 40},
		}})
		return
	}
	switch {
	case errors.As(err, &stale):
		send(w, 409, object{"error": object{"class": "conflict", "code": "stale_revision", "message": "stale disc revision", "detail": object{"session": stale.Session}}})
	case errors.As(err, &notReady):
		w.Header().Set("Retry-After", "1")
		send(w, http.StatusTooEarly, object{"error": object{
			"class": "conflict", "code": "navigation_not_ready", "message": "Disc navigation is still starting.",
			"retry": object{"allowed": true},
		}})
	case errors.As(err, &warmMenuUnavailable):
		send(w, http.StatusConflict, object{"error": object{
			"class": "conflict", "code": "warm_menu_unavailable",
			"message": "The disc menu did not open during playback. Reopen the disc menu.",
		}})
	case errors.Is(err, frontend.ErrDiscNotFound):
		problem(w, 404, "not-found", "not_found")
	case errors.Is(err, frontend.ErrDiscMenuResourcesMissing):
		send(w, http.StatusForbidden, object{"error": object{
			"class": "policy", "code": "feature_unavailable", "message": "this disc's menu graphics are missing",
			"detail": object{"reason": "menu_resources_missing"}, "retry": object{"allowed": false},
		}})
	case errors.Is(err, frontend.ErrDiscNeedsBDJ):
		send(w, http.StatusUnprocessableEntity, object{"error": object{
			"class": "source", "code": "feature_unavailable", "message": "this disc needs Blu-ray Java menus",
			"detail": object{"reason": "bdj_runtime_missing"}, "retry": object{"allowed": false},
		}})
	case errors.Is(err, frontend.ErrDiscUnsupported):
		send(w, http.StatusForbidden, object{"error": object{
			"class": "policy", "code": "feature_unavailable", "message": "feature unavailable",
			"detail": object{"reason": "disc_source_unsupported"}, "retry": object{"allowed": false},
		}})
	case errors.Is(err, frontend.ErrDiscInvalid):
		problem(w, 400, "request", "invalid_request")
	case errors.Is(err, frontend.ErrDiscViewerCapacity):
		// Not a server limit: this viewer already has its disc menus open on
		// other devices. Closing one frees the slot immediately.
		send(w, http.StatusConflict, object{"error": object{
			"class": "capacity", "code": "disc_session_viewer_limit",
			"message": "You already have the maximum number of disc menus open on other devices. Close one to open this disc.",
			"retry":   object{"allowed": false},
		}})
	case errors.Is(err, frontend.ErrDiscCapacity):
		w.Header().Set("Retry-After", "5")
		problem(w, 503, "capacity", "disc_session_capacity")
	case errors.Is(err, context.Canceled):
		return
	case errors.Is(err, frontend.ErrVersionUnavailable):
		i.failFor(w, v, frontend.ErrSourceUnavailable, r)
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

func discMediaGrant(tail string) (string, bool) {
	grant, resource, ok := strings.Cut(tail, "/")
	return grant, ok && strings.HasPrefix(resource, "disc/")
}

func (i *instance) serveDiscMedia(w http.ResponseWriter, r *http.Request, id, grant string) (string, bool) {
	if i.discs == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		http.NotFound(w, r)
		return "", false
	}
	h, clientID, err := i.discs.Stream(r.Context(), id, grant)
	if err != nil {
		http.NotFound(w, r)
		return "", false
	}
	http.StripPrefix("/sessions/media/"+id+"/"+grant+"/disc", h).ServeHTTP(w, r)
	return clientID, true
}

func (i *instance) projectCachedDisc(r *http.Request, result object, viewer *frontend.Viewer, title frontend.Title) {
	if !i.discMenusOn() {
		return
	}
	if cache, ok := i.discSources.(interface {
		CachedDisc(int64, frontend.RatingKey) (string, frontend.DiscFormat)
	}); ok {
		if format, _ := cache.CachedDisc(viewer.ID, title.Key); format != "" {
			i.projectDiscVersion(r, result, viewer, title, false)
		}
	}
}

// calendarDiscs projects one concrete disc handle per card using observed
// menus and published offers. Capability negotiation and release verification
// are shared by the page.
func (i *instance) calendarDiscs(r *http.Request, viewer *frontend.Viewer, titles []frontend.Title) map[frontend.RatingKey]frontend.TitleDisc {
	if !i.discMenusOn() || !i.versionsAvailable() {
		return nil
	}
	cache, ok := i.discSources.(interface {
		CachedDiscCopies(int64, []frontend.RatingKey) map[frontend.RatingKey]frontend.ReleaseVariant
	})
	resolver, batch := i.host.Editions.(interface {
		CachedDiscVariants(context.Context, map[frontend.RatingKey]frontend.ReleaseVariant) map[frontend.RatingKey][]frontend.ReleaseVariant
	})
	signer, sign := i.host.VersionHandles.(frontend.ProjectedVersionHandles)
	if !ok || !batch || !sign {
		return nil
	}
	var keys []frontend.RatingKey
	for _, title := range titles {
		if !title.Key.IsPluginKey() && !title.Key.IsLocalPersonalKey() && (title.Type == frontend.TypeMovie || title.Type == frontend.TypeEpisode) {
			keys = append(keys, title.Key)
		}
	}
	copies := cache.CachedDiscCopies(viewer.ID, keys)
	if len(copies) == 0 {
		return nil
	}
	dev := requestDevice(r)
	client, _ := i.discClientFor(r)
	declared, err := i.clientCapabilities(r, viewer, client)
	if err != nil {
		return nil
	}
	caps := declared.Client
	caps.Protocol = "vela"
	caps.ClientID = frontend.PlaybackClientID("vela", dev.ID)
	scope := frontend.VersionScope{Viewer: viewer, Device: dev, Protocol: "vela", Caps: caps}
	out := make(map[frontend.RatingKey]frontend.TitleDisc, len(copies))
	for key, variants := range resolver.CachedDiscVariants(r.Context(), copies) {
		var selected frontend.TitleDisc
		var release string
		for _, variant := range variants {
			meta, ok := i.discVersionMeta(viewer.ID, key, variant)
			if ok && (release == "" || meta.Menus != "none") {
				selected, release = meta, variant.Release.ID
				if meta.Menus != "none" {
					break
				}
			}
		}
		if release == "" {
			continue
		}
		handles, err := signer.IssueProjectedVersions(r.Context(), scope, key, []string{release})
		if err == nil && handles[release] != "" {
			selected.VersionID = handles[release]
			out[key] = selected
		}
	}
	return out
}

// projectDiscVersion consults the same cached offers as /versions. Selection
// and validation of the actual disc layout happen when the client opens it.
func (i *instance) projectDiscVersion(r *http.Request, result object, viewer *frontend.Viewer, title frontend.Title, probe bool) {
	if !i.discMenusOn() || i.discSources == nil || !i.versionsAvailable() || title.Key.IsPluginKey() || title.Key.IsLocalPersonalKey() ||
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
	variants, err := slots.VersionSlots(frontend.WithLocalResponse(frontend.WithColdDetail(r.Context(), title.Key)), frontend.ResolveRequest{Title: &title, User: viewer, Client: caps}, frontend.MaxVariants, true)
	if err != nil {
		return
	}
	var selected frontend.TitleDisc
	var selectedRelease string
	var unverified []frontend.ReleaseVariant
	for _, variant := range variants {
		meta, ok := i.discVersionMeta(viewer.ID, title.Key, variant)
		if !ok {
			continue
		}
		if selectedRelease == "" || selected.Menus == "none" && meta.Menus != "none" {
			selected, selectedRelease = meta, variant.Release.ID
		}
		if probe && meta.MenuFormat == "" && i.cachedDiscRelease(viewer.ID, title.Key, variant.Release.ID).Format == "" {
			unverified = append(unverified, frontend.ReleaseVariant{ID: variant.Release.ID})
		}
		if !probe && selected.Menus != "none" {
			break
		}
	}
	// Issue concrete handles, including when a playback slot also refers to
	// the same release. The menu and its engine facts belong to that copy.
	copies := make([]frontend.ReleaseVariant, 0, len(unverified)+1)
	if selectedRelease != "" {
		copies = append(copies, frontend.ReleaseVariant{ID: selectedRelease})
	}
	copies = append(copies, unverified...)
	handles := i.issueVersionHandles(r.Context(), scope, title.Key, copies)
	if selected.VersionID = handles[selectedRelease]; selected.VersionID != "" {
		result["disc"] = selected
	}
	if warmer, ok := i.discSources.(interface {
		PrewarmDisc(frontend.PlanRequest, string)
	}); ok {
		for _, candidate := range unverified {
			handle := handles[candidate.ID]
			if handle == "" {
				continue
			}
			warmer.PrewarmDisc(frontend.PlanRequest{
				Protocol: "vela", Viewer: viewer, Device: dev, Item: title.Key, Version: handle, Caps: caps,
				Intent: frontend.PlayIntent{ExactVersion: true, DeclaredCaps: true, Options: frontend.DecideOptions{
					DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1,
				}},
			}, "topMenu")
		}
	}
}

func (i *instance) cachedDiscRelease(viewer int64, item frontend.RatingKey, release string) frontend.TitleDisc {
	if cache, ok := i.discSources.(interface {
		CachedDiscRelease(int64, frontend.RatingKey, string) (string, frontend.DiscFormat)
	}); ok {
		format, engine := cache.CachedDiscRelease(viewer, item, release)
		return frontend.TitleDisc{Format: format, MenuFormat: engine}
	}
	return frontend.TitleDisc{}
}

func (i *instance) discVersionMeta(viewer int64, item frontend.RatingKey, variant frontend.ReleaseVariant) (frontend.TitleDisc, bool) {
	if !i.discMenusOn() || variant.DiscFormat == "" || variant.Release.ID == "" || variant.Availability == frontend.VersionUnavailable {
		return frontend.TitleDisc{}, false
	}
	meta := frontend.TitleDisc{Format: variant.DiscFormat, Menus: "none"}
	if cached := i.cachedDiscRelease(viewer, item, variant.Release.ID); cached.Format != "" {
		meta.Format, meta.MenuFormat = cached.Format, cached.MenuFormat
	}
	if slices.Contains(i.discs.Feature().Formats, meta.MenuFormat) {
		meta.Menus = "scene"
		if meta.MenuFormat == frontend.DiscBDJ {
			meta.Menus = "stream"
		}
	}
	return meta, true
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
