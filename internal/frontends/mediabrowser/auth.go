package mediabrowser

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

// errViewerScope means the request named a viewer other than the grant holder.
var errViewerScope = errors.New("viewer mismatch")

// jsonReply encodes before writing the status, so an unencodable value is a
// 500, never an empty 200.
func jsonReply(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	status := http.StatusOK
	if err != nil {
		slog.Error("encode response", "component", "mediabrowser", "err", err)
		b, status = []byte(`{"error":{"code":"encode_failed","message":"the server could not encode this response"}}`), http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}
func decode(r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(v)
}
func (i *instance) identityContext(r *http.Request) context.Context {
	if i.host.ClientIP != nil {
		if ip, ok := i.host.ClientIP(r); ok {
			return frontend.WithClientIP(r.Context(), ip)
		}
	}
	return r.Context()
}

type verifiedDeviceKey struct{}

func device(r *http.Request) frontend.Device {
	p, _ := authhdr.MediaBrowser(r.Header.Get("Authorization"))
	if len(p) == 0 {
		p, _ = authhdr.MediaBrowser(r.Header.Get("X-Emby-Authorization"))
	}
	get := func(key, header string) string {
		if value := p[key]; value != "" {
			return value
		}
		if value := r.Header.Get(header); value != "" {
			return value
		}
		if values := route.Query(r.URL.Query(), key); len(values) == 1 {
			return values[0]
		}
		// Emby Web sends its X-Emby-* fields as query parameters.
		if values := route.Query(r.URL.Query(), header); len(values) == 1 {
			return values[0]
		}
		return ""
	}
	culture := cmp.Or(get("Culture", "X-Emby-Language"), r.Header.Get("X-MediaBrowser-Language"), r.Header.Get("Accept-Language"))
	if stored, ok := r.Context().Value(verifiedDeviceKey{}).(frontend.Device); ok {
		stored.Language = cmp.Or(culture, stored.Language)
		return stored
	}
	client := get("Client", "X-Emby-Client")
	name := get("Device", "X-Emby-Device-Name")
	platform := platformFromRequest(client, r.UserAgent())
	if platform == "" || platform == "Android" {
		switch reported := platformFromRequest("", name); reported {
		case "Android TV", "Fire TV", "tvOS", "iOS", "iPadOS", "macOS":
			platform = reported
		default:
			if platform == "" && strings.EqualFold(name, "Android") {
				platform = "Android"
			}
		}
	}
	return frontend.Device{
		ID:         get("DeviceId", "X-Emby-Device-Id"),
		Client:     client,
		Product:    client,
		Version:    get("Version", "X-Emby-Client-Version"),
		DeviceName: name,
		Platform:   platform,
		Language:   culture,
	}
}

func isDesktopMediaBrowserClient(client string) bool {
	c := strings.ToLower(strings.TrimSpace(client))
	return c == "jmp" || strings.Contains(c, "jellyfin media player") || strings.Contains(c, "jellyfin desktop") ||
		strings.Contains(c, "emby theater") || strings.Contains(c, "emby theatre")
}

// platformFromRequest supplies platform clues missing from MediaBrowser
// authorization. Desktop WebView shells (QtWebEngine, Electron) stay Desktop
// rather than Web so browser rules do not apply to native desktop players.
func platformFromRequest(client, userAgent string) string {
	ua := strings.ToLower(userAgent)
	switch {
	case strings.Contains(ua, "tvos"), strings.Contains(ua, "apple tv"), strings.Contains(ua, "appletv"), strings.Contains(ua, "apple-tv"):
		return "tvOS"
	case strings.Contains(ua, "fire tv"), strings.Contains(ua, "firetv"), strings.Contains(ua, "fire-tv"):
		return "Fire TV"
	case strings.Contains(ua, "android tv"), strings.Contains(ua, "androidtv"), strings.Contains(ua, "android-tv"),
		strings.Contains(ua, "google tv"), strings.Contains(ua, "googletv"), strings.Contains(ua, "google-tv"):
		return "Android TV"
	case strings.Contains(ua, "roku"):
		return "Roku"
	case strings.Contains(ua, "tizen"):
		return "Tizen"
	case strings.Contains(ua, "webos"):
		return "webOS"
	case strings.Contains(ua, "qtwebengine"), strings.Contains(ua, "electron"),
		strings.Contains(ua, "jellyfinmediaplayer"), strings.Contains(ua, "embytheater"):
		return "Desktop"
	case strings.HasPrefix(ua, "mozilla/") && !strings.Contains(ua, "; wv"):
		if isDesktopMediaBrowserClient(client) {
			return "Desktop"
		}
		return "Web"
	case strings.Contains(ua, "ipad"):
		return "iPadOS"
	case strings.Contains(ua, "iphone"), strings.Contains(ua, "ios"):
		return "iOS"
	case strings.Contains(ua, "android"),
		strings.EqualFold(strings.TrimSpace(client), "Findroid"),
		strings.EqualFold(strings.TrimSpace(client), "Streamyfin") && strings.HasPrefix(ua, "okhttp/"):
		return "Android"
	case strings.Contains(ua, "mac os"), strings.Contains(ua, "macos"), strings.Contains(ua, "macintosh"):
		return "macOS"
	case strings.Contains(ua, "windows"), strings.Contains(ua, "win64"), strings.Contains(ua, "win32"):
		return "Windows"
	case strings.Contains(ua, "linux"):
		return "Linux"
	default:
		return ""
	}
}

func isJellyfinRoku(dev frontend.Device) bool {
	return strings.EqualFold(dev.Client, "Jellyfin Roku") || strings.EqualFold(dev.Client, "Jellyfin for Roku")
}

type principalKey struct{}
type principal struct {
	viewer *frontend.Viewer
	token  string
	apiKey bool
}

func (i *instance) authenticate(r *http.Request) (*frontend.Viewer, string, error) {
	token := authhdr.MediaBrowserToken(r)
	if token == "" {
		return nil, "", errors.New("missing credential")
	}
	if frontend.IsAPIKeyCredential(token) {
		apiKeys, ok := i.host.Identity.(frontend.APIKeyIdentity)
		if !ok {
			return nil, "", errors.New("api keys unavailable")
		}
		v, info, err := apiKeys.ResolveAPIKey(r.Context(), token)
		if err != nil || v == nil || !v.IsOwner || v.Delegated {
			i.logIdentityFailure("api-key", err)
			return nil, "", errors.New("invalid api key")
		}
		dev := device(r)
		if dev.Client == "" {
			dev.Client = info.AppName
			dev.Product = info.AppName
		}
		if dev.ID == "" {
			dev.ID = "apikey:" + info.Handle
		}
		*r = *r.WithContext(context.WithValue(r.Context(), verifiedDeviceKey{}, dev))
		return v, token, nil
	}
	v, err := i.host.Identity.Resolve(r.Context(), token)
	if err == nil && v != nil {
		if grants, ok := i.host.Identity.(frontend.GrantDeviceIdentity); ok {
			claim := device(r)
			boundViewer, stored, _, bindingErr := grants.ResolveGrantDevice(r.Context(), token, claim.ID)
			if temporaryIdentityFailure(bindingErr) {
				i.logIdentityFailure("device-binding", bindingErr)
				return nil, "", bindingErr
			}
			// Device ids are form-decoded ("+" is a space, as Jellyfin does).
			// A grant issued before that stored the literal "+" form.
			if legacy := strings.ReplaceAll(claim.ID, " ", "+"); bindingErr != nil && legacy != claim.ID {
				if bv, st, _, e := grants.ResolveGrantDevice(r.Context(), token, legacy); e == nil {
					boundViewer, stored, bindingErr, claim.ID = bv, st, nil, legacy
				} else if temporaryIdentityFailure(e) {
					i.logIdentityFailure("device-binding", e)
					return nil, "", e
				}
			}
			// Jellyfin for Android's native player signs requests with the
			// web layer's device id followed by the user's id as a dashed UUID.
			if base, ok := userScopedDeviceID(claim.ID, v.ID); bindingErr != nil && ok {
				if bv, st, _, e := grants.ResolveGrantDevice(r.Context(), token, base); e == nil {
					boundViewer, stored, bindingErr, claim.ID = bv, st, nil, base
				} else if temporaryIdentityFailure(e) {
					i.logIdentityFailure("device-binding", e)
					return nil, "", e
				}
			}
			// Roku appends the sanitized User.Name from the sign-in response
			// to its channel ID on authenticated calls. Validate the exact
			// underlying grant and keep its ID for downstream session scope.
			if bindingErr != nil && i.protocol == "jellyfin" && (claim.Client == "" || isJellyfinRoku(claim)) {
				if base, ok := rokuBaseDeviceID(claim.ID, frontend.ViewerDisplayName(v)); ok {
					if bv, st, _, e := grants.ResolveGrantDevice(r.Context(), token, base); e == nil && isJellyfinRoku(st) {
						boundViewer, stored, bindingErr, claim.ID = bv, st, nil, base
					} else if temporaryIdentityFailure(e) {
						i.logIdentityFailure("device-binding", e)
						return nil, "", e
					}
				}
			}
			// Android TV hashes installation+username for sign-in, then
			// installation+user UUID for authenticated calls (and a random
			// UUID for Quick Connect). These hashes cannot be correlated.
			// Treat its token as a bearer credential, as Jellyfin does, but
			// retain the stored device for every downstream capability.
			if bindingErr != nil && i.protocol == "jellyfin" && frontend.JellyfinAndroidTVClient(claim.Client) {
				if bv, st, _, e := grants.ResolveGrantDevice(r.Context(), token, ""); e == nil && frontend.JellyfinAndroidTVClient(st.Client) {
					boundViewer, stored, bindingErr, claim.ID = bv, st, nil, st.ID
				} else if temporaryIdentityFailure(e) {
					i.logIdentityFailure("device-binding", e)
					return nil, "", e
				}
			}
			if bindingErr != nil || boundViewer == nil || boundViewer.ID != v.ID || stored.ID == "" || (claim.ID != "" && claim.ID != stored.ID) {
				i.logIdentityFailure("device-binding", frontend.ErrNotFound)
				return nil, "", errors.New("invalid device grant")
			}
			// Device ID is authoritative from the grant; client metadata is
			// descriptive and may change as the application is upgraded.
			if claim.Client != "" {
				stored.Client, stored.Product = claim.Client, claim.Product
			}
			if claim.Version != "" {
				stored.Version = claim.Version
			}
			if claim.Platform != "" {
				stored.Platform = claim.Platform
			}
			stored.DeviceName, stored.Language = claim.DeviceName, claim.Language
			*r = *r.WithContext(context.WithValue(r.Context(), verifiedDeviceKey{}, stored))
			v = boundViewer
		}
	}
	return v, token, err
}

// userScopedDeviceID strips a trailing user id from a device id when it is
// exactly this viewer's id as a dashed UUID ("<device><uuid>").
func userScopedDeviceID(claim string, viewerID int64) (string, bool) {
	guid, err := ids.GUID(ids.User, viewerID)
	if err != nil || len(guid) != 32 {
		return "", false
	}
	dashed := guid[:8] + "-" + guid[8:12] + "-" + guid[12:16] + "-" + guid[16:20] + "-" + guid[20:]
	if len(claim) <= len(dashed) || !strings.EqualFold(claim[len(claim)-len(dashed):], dashed) {
		return "", false
	}
	return claim[:len(claim)-len(dashed)], true
}

func rokuBaseDeviceID(claim, viewerName string) (string, bool) {
	// Match Jellyfin Roku's SetServerDeviceName and its ASCII-only
	// friendlyName. An empty suffix must never change the claim.
	suffix := strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return -1
	}, viewerName)
	if suffix == "" {
		return "", false
	}
	base, ok := strings.CutSuffix(claim, suffix)
	return base, ok && base != ""
}

func (i *instance) viewer(r *http.Request) (*frontend.Viewer, string, error) {
	return requestViewer(r)
}

func requestViewer(r *http.Request) (*frontend.Viewer, string, error) {
	p, ok := r.Context().Value(principalKey{}).(principal)
	if !ok || p.viewer == nil {
		return nil, "", errors.New("missing credential")
	}
	v, token := p.viewer, p.token
	scoped := r.PathValue("userId")
	if scoped == "" {
		values := route.Query(r.URL.Query(), "userId")
		if len(values) > 1 {
			return nil, "", errors.New("ambiguous user")
		}
		if len(values) == 1 {
			scoped = values[0]
		}
	}
	if scoped != "" {
		id, e := ids.ParseGUID(ids.User, scoped)
		if e != nil || id != v.ID {
			return nil, "", errViewerScope
		}
	}
	return v, token, nil
}
func (i *instance) syncPlayAccess() string {
	if i.protocol == "jellyfin" && i.host.WatchParty != nil {
		return "CreateAndJoinGroups"
	}
	return "None"
}

func (i *instance) userDTO(r *http.Request, v *frontend.Viewer) map[string]any {
	result, policy, configuration := i.baseUserDTO(v)
	if i.protocol == "emby" {
		defer i.embyUserDTO(result)
	}
	if len(v.AudioLanguages) > 0 {
		configuration["AudioLanguagePreference"] = v.AudioLanguages[0]
		configuration["PlayDefaultAudioTrack"] = false
	}
	if len(v.SubtitleLanguages) > 0 {
		configuration["SubtitleLanguagePreference"] = v.SubtitleLanguages[0]
	}
	if i.host.TrackPreferences != nil {
		if prefs, err := i.host.TrackPreferences.Get(r.Context(), v); err == nil {
			if len(prefs.SubtitleLanguages) > 0 {
				configuration["SubtitleLanguagePreference"] = prefs.SubtitleLanguages[0]
			}
			if mode, ok := jellyfinSubtitleMode(prefs.SubtitleMode); ok {
				configuration["SubtitleMode"] = mode
			}
		}
	}
	i.applyOrderedViews(r, v, configuration)
	if i.protocol == "jellyfin" {
		policy["EnableCollectionManagement"] = v.IsOwner && !v.Delegated
	}
	liveAccess := i.liveTVEnabled(r.Context(), v)
	policy["EnableLiveTvAccess"] = liveAccess
	if i.protocol == "emby" && !v.CreatedAt.IsZero() {
		result["DateCreated"] = wireTime(v.CreatedAt)
	}
	if i.host.ViewerCapabilities == nil {
		return result
	}
	var ip netip.Addr
	if i.host.ClientIP != nil {
		ip, _ = i.host.ClientIP(r)
	}
	caps, err := i.host.ViewerCapabilities(r.Context(), v, device(r), ip)
	if err != nil {
		return result
	}
	if caps.IsOwner != nil {
		policy["IsAdministrator"] = *caps.IsOwner
	}
	if caps.CanPlayRemote != nil {
		policy["EnableRemoteAccess"] = *caps.CanPlayRemote
	}
	if caps.CanPlay != nil {
		policy["EnableMediaPlayback"] = *caps.CanPlay
	}
	if caps.CanUseLiveTV != nil {
		policy["EnableLiveTvAccess"] = *caps.CanUseLiveTV && (i.host.LiveTV == nil || liveAccess)
	}
	if caps.CanTranscode != nil {
		policy["EnableVideoPlaybackTranscoding"] = *caps.CanTranscode
		policy["EnableAudioPlaybackTranscoding"] = *caps.CanTranscode
	}
	if caps.CanTranscodeAudio != nil {
		policy["EnableAudioPlaybackTranscoding"] = *caps.CanTranscodeAudio
	}
	if caps.CanTranscodeVideo != nil {
		policy["EnableVideoPlaybackTranscoding"] = *caps.CanTranscodeVideo
	}
	if caps.CanRemux != nil {
		policy["EnablePlaybackRemuxing"] = *caps.CanRemux
	}
	if caps.MaxActiveSessions != nil {
		if i.protocol == "emby" {
			policy["SimultaneousStreamLimit"] = *caps.MaxActiveSessions
		} else {
			policy["MaxActiveSessions"] = *caps.MaxActiveSessions
		}
	}
	if caps.BlockedTags != nil {
		policy["BlockedTags"] = *caps.BlockedTags
	}
	if caps.MaxRating != nil && *caps.MaxRating != "" {
		// Ether's cap compares age levels, which are Jellyfin's parental
		// scores for US ratings (PG 10, PG-13 13), and hides unrated titles.
		if level := contentrating.LevelOf(*caps.MaxRating); level != contentrating.Unrated {
			policy["MaxParentalRating"] = level.Age()
		}
		policy["BlockUnratedItems"] = []string{"Movie", "Series"}
	}
	if caps.RemoteBitrateKbps != nil {
		policy["RemoteClientBitrateLimit"] = *caps.RemoteBitrateKbps * 1000
	}
	if caps.HasLocalPassword != nil {
		result["HasPassword"] = *caps.HasLocalPassword
		result["HasConfiguredPassword"] = *caps.HasLocalPassword
		if i.host.Config != nil {
			if enabled, ok := i.host.Config()["publicViewerPicker"].(bool); ok && enabled && *caps.HasLocalPassword && !v.Hidden {
				policy["IsHidden"] = false
			}
		}
	}
	if len(v.AllowedLibraries) == 0 {
		policy["EnableAllFolders"] = true
		policy["EnabledFolders"] = []string{}
	} else if caps.AllowedLibraries != nil {
		folders := make([]string, 0, len(*caps.AllowedLibraries))
		for _, view := range *caps.AllowedLibraries {
			n, e := ids.ParseDecimal(view.ID)
			if e != nil {
				continue
			}
			guid, e := ids.GUID(ids.View, n)
			if e == nil {
				folders = append(folders, guid)
			}
		}
		policy["EnableAllFolders"] = false
		policy["EnabledFolders"] = folders
	} else {
		folders := make([]string, 0, len(v.AllowedLibraries))
		for _, libID := range v.AllowedLibraries {
			if guid, e := ids.GUID(ids.View, int64(libID)); e == nil {
				folders = append(folders, guid)
			}
		}
		policy["EnableAllFolders"] = false
		policy["EnabledFolders"] = folders
	}
	return result
}

// jellyfinMediaTypes and jellyfinCommands are Jellyfin's MediaType and
// GeneralCommandType enums. The broker lists sessions from every surface, and
// jellyfin-sdk-kotlin rejects a whole session list when one entry carries an
// Emby- or Plex-only value, so a Jellyfin answer keeps only these.
var (
	jellyfinMediaTypes = map[string]bool{"Unknown": true, "Video": true, "Audio": true, "Photo": true, "Book": true}
	jellyfinCommands   = map[string]bool{
		"MoveUp": true, "MoveDown": true, "MoveLeft": true, "MoveRight": true, "PageUp": true, "PageDown": true,
		"PreviousLetter": true, "NextLetter": true, "ToggleOsd": true, "ToggleContextMenu": true, "Select": true, "Back": true,
		"TakeScreenshot": true, "SendKey": true, "SendString": true, "GoHome": true, "GoToSettings": true, "VolumeUp": true,
		"VolumeDown": true, "Mute": true, "Unmute": true, "ToggleMute": true, "SetVolume": true, "SetAudioStreamIndex": true,
		"SetSubtitleStreamIndex": true, "ToggleFullscreen": true, "DisplayContent": true, "GoToSearch": true, "DisplayMessage": true,
		"SetRepeatMode": true, "ChannelUp": true, "ChannelDown": true, "Guide": true, "ToggleStats": true, "PlayMediaSource": true,
		"PlayTrailers": true, "SetShuffleQueue": true, "PlayState": true, "PlayNext": true, "ToggleOsdMenu": true, "Play": true,
		"SetMaxStreamingBitrate": true, "SetPlaybackOrder": true,
	}
)

func (i *instance) sessionCapabilitiesDTO(c frontend.SessionCapabilities) map[string]any {
	mediaTypes, commands := c.PlayableMediaTypes, c.SupportedCommands
	if i.protocol == "jellyfin" {
		mediaTypes, commands = knownValues(mediaTypes, jellyfinMediaTypes), knownValues(commands, jellyfinCommands)
	}
	if mediaTypes == nil {
		mediaTypes = []string{}
	}
	if commands == nil {
		commands = []string{}
	}
	m := map[string]any{"PlayableMediaTypes": mediaTypes, "SupportedCommands": commands, "SupportsMediaControl": false, "SupportsPersistentIdentifier": false}
	if c.SupportsMediaControl != nil {
		m["SupportsMediaControl"] = *c.SupportsMediaControl
	}
	if c.SupportsPersistentIdentifier != nil {
		m["SupportsPersistentIdentifier"] = *c.SupportsPersistentIdentifier
	}
	if len(c.DeviceProfile) > 0 {
		m["DeviceProfile"] = c.DeviceProfile
	}
	if c.AppStoreURL != "" {
		m["AppStoreUrl"] = c.AppStoreURL
	}
	if c.IconURL != "" {
		m["IconUrl"] = c.IconURL
	}
	return m
}

// knownValues returns the members of values found in known, in order.
func knownValues(values []string, known map[string]bool) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if known[value] {
			out = append(out, value)
		}
	}
	return out
}

// fastResult answers a sign-in with the token and a small user. Home rows,
// stored viewer timestamps, session capability lookups and path warming wait
// until the bytes are written. Swiftfin cancels Quick Connect at about half a
// second. Jellyfin stamps the sign-in itself as the last login and activity,
// and its Quick Connect session carries no remote endpoint.
func (i *instance) fastResult(w http.ResponseWriter, r *http.Request, token string, quickConnect bool) {
	v, err := i.host.Identity.Resolve(frontend.WithQuietIdentity(r.Context()), token)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	user, session := i.authUserDTO(v), i.authSessionDTO(r, v)
	i.attachViewerAvatarTag(r, user, v, token)
	if i.protocol == "jellyfin" {
		now := wireTime(time.Now())
		user["LastLoginDate"], user["LastActivityDate"] = now, now
		if quickConnect {
			delete(session, "RemoteEndPoint")
		}
	}
	jsonReply(w, map[string]any{"AccessToken": token, "ServerId": i.info.ID, "User": user, "SessionInfo": session})
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	if note, ok := i.host.Identity.(interface {
		NoteSignIn(context.Context, int64) error
	}); ok {
		viewerID := v.ID
		i.startBackground(func(ctx context.Context) {
			_ = note.NoteSignIn(ctx, viewerID)
		})
	}
}

func (i *instance) attachViewerAvatarTag(r *http.Request, user map[string]any, v *frontend.Viewer, credential string) {
	if i.host.ImageGrants == nil || credential == "" {
		return
	}
	img, ok := frontend.ViewerAvatarImage(v)
	if !ok {
		return
	}
	secret, err := i.host.ImageGrants.Issue(r.Context(), frontend.ImageGrantRequest{
		Credential: credential,
		Device:     device(r),
		Image:      img,
	})
	if err == nil && secret != "" {
		user["PrimaryImageTag"] = secret
	}
}

// authUserDTO is the sign-in user: static keys only. Preferences, home order
// and capabilities are read on later user requests so sign-in does not walk
// the catalogue.
func (i *instance) authUserDTO(v *frontend.Viewer) map[string]any {
	user, _, _ := i.baseUserDTO(v)
	if i.protocol == "emby" {
		i.embyUserDTO(user)
	}
	return user
}

// baseUserDTO builds the user, its policy and its configuration from facts
// the viewer record already carries. For Jellyfin it holds every key that
// jellyfin-sdk-kotlin (Jellyfin Android TV, Wholphin, Findroid) declares
// non-null without a default, even where the OpenAPI schema says nullable: a
// missing one fails the whole response, and a sign-in then ends with the
// client dropping the connection after a 200. Unsupported features are false;
// the broker and host remain authoritative for every actual operation.
// HasPassword stays true until a capability lookup says otherwise, so a
// picker asks for a password rather than trying an empty one.
func (i *instance) baseUserDTO(v *frontend.Viewer) (user, policy, configuration map[string]any) {
	id, _ := ids.GUID(ids.User, v.ID)
	policy = map[string]any{
		"IsAdministrator": v.IsOwner && !v.Delegated, "IsHidden": true, "IsDisabled": false,
		"EnableCollectionManagement": false, "EnableSubtitleManagement": false, "EnableLyricManagement": false,
		"EnableUserPreferenceAccess": i.host.Preferences != nil, "EnableRemoteControlOfOtherUsers": false,
		"EnableSharedDeviceControl": false, "EnableRemoteAccess": false, "EnableLiveTvManagement": false, "EnableLiveTvAccess": false,
		"EnableMediaPlayback": i.host.Sessions != nil, "EnablePlaybackRemuxing": i.host.Sessions != nil,
		// The host's configured playback policy overrides these defaults in userDTO.
		"EnableAudioPlaybackTranscoding": i.host.Sessions != nil, "EnableVideoPlaybackTranscoding": i.host.Sessions != nil,
		"ForceRemoteSourceTranscoding": false, "EnableContentDeletion": false, "EnableContentDownloading": i.allowDownloads(v),
		"EnableSyncTranscoding": false, "EnableMediaConversion": false, "EnableAllDevices": true, "EnableAllChannels": true,
		"EnabledDevices": []string{}, "EnabledChannels": []string{}, "EnableContentDeletionFromFolders": []string{}, "AllowedTags": []string{}, "BlockedTags": []string{},
		"EnableAllFolders": len(v.AllowedLibraries) == 0, "InvalidLoginAttemptCount": 0, "LoginAttemptsBeforeLockout": -1,
		"MaxActiveSessions": v.StreamLimit, "EnablePublicSharing": false, "RemoteClientBitrateLimit": 0,
		"AuthenticationProviderId": "Ether", "PasswordResetProviderId": "Ether", "SyncPlayAccess": i.syncPlayAccess(),
	}
	// Presentation defaults mirror Jellyfin's UserConfiguration constructor.
	configuration = map[string]any{"PlayDefaultAudioTrack": true, "DisplayMissingEpisodes": false, "GroupedFolders": []string{}, "SubtitleMode": "Default", "DisplayCollectionsView": false, "EnableLocalPassword": false, "OrderedViews": []string{}, "LatestItemsExcludes": []string{}, "MyMediaExcludes": []string{}, "HidePlayedInLatest": true, "RememberAudioSelections": true, "RememberSubtitleSelections": true, "EnableNextEpisodeAutoPlay": true}
	user = map[string]any{"Id": id, "Name": frontend.ViewerDisplayName(v), "ServerId": i.info.ID, "HasPassword": true, "Policy": policy, "Configuration": configuration}
	switch i.protocol {
	case "emby":
		for _, key := range []string{"AllowedTags", "EnableCollectionManagement", "EnableLyricManagement", "ForceRemoteSourceTranscoding", "LoginAttemptsBeforeLockout", "MaxActiveSessions", "PasswordResetProviderId", "SyncPlayAccess"} {
			delete(policy, key)
		}
		policy["SimultaneousStreamLimit"] = v.StreamLimit
		delete(configuration, "DisplayCollectionsView")
		delete(configuration, "GroupedFolders")
	case "jellyfin":
		// These keys are always present on a Jellyfin UserDto. Empty values are
		// facts: Ether has no Chromecast receiver, easy password, auto-login,
		// access schedule, or blocked channel/folder list.
		configuration["SubtitleLanguagePreference"] = ""
		configuration["CastReceiverId"] = ""
		user["HasConfiguredPassword"] = true
		user["HasConfiguredEasyPassword"] = false
		user["EnableAutoLogin"] = false
		policy["AccessSchedules"] = []any{}
		policy["BlockUnratedItems"] = []any{}
		policy["BlockedChannels"] = []any{}
		policy["BlockedMediaFolders"] = []any{}
		policy["EnabledFolders"] = []string{}
	}
	return user, policy, configuration
}

func (i *instance) authSessionDTO(r *http.Request, v *frontend.Viewer) map[string]any {
	d := device(r)
	userID, _ := ids.GUID(ids.User, v.ID)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%s", i.protocol, v.ID, d.ID)))
	now := time.Now().UTC()
	state := map[string]any{"CanSeek": false, "IsPaused": false, "IsMuted": false, "RepeatMode": "RepeatNone"}
	session := map[string]any{"Id": hex.EncodeToString(sum[:16]), "UserId": userID, "UserName": frontend.ViewerDisplayName(v), "ServerId": i.info.ID, "Client": d.Client, "DeviceId": d.ID, "DeviceName": d.DeviceName, "ApplicationVersion": d.Version, "LastActivityDate": wireTime(now), "RemoteEndPoint": "", "AdditionalUsers": []any{}, "PlayableMediaTypes": []any{}, "SupportedCommands": []any{}, "SupportsRemoteControl": false, "PlayState": state}
	if i.protocol == "jellyfin" {
		session["LastPlaybackCheckIn"] = wireTime(time.Time{})
		state["PlaybackOrder"] = "Default"
		session["IsActive"] = true
		session["HasCustomDeviceName"] = false
		session["SupportsMediaControl"] = false
		session["NowPlayingQueue"] = []any{}
		session["Capabilities"] = map[string]any{"PlayableMediaTypes": []any{}, "SupportedCommands": []any{}, "SupportsMediaControl": false, "SupportsPersistentIdentifier": d.ID != ""}
	} else {
		state["PlaybackRate"] = 1
		state["Shuffle"] = false
		state["SleepTimerMode"] = "None"
		state["SubtitleOffset"] = 0
		session["Protocol"] = r.Proto
		session["PlaylistIndex"] = 0
		session["PlaylistLength"] = 0
	}
	return session
}
func identityError(w http.ResponseWriter, err error) {
	if errors.Is(err, frontend.ErrIdentityUnavailable) {
		http.Error(w, "Sign-in is temporarily unavailable. Try again later.", http.StatusServiceUnavailable)
	} else if errors.Is(err, frontend.ErrRateLimited) {
		http.Error(w, "Too Many Requests", 429)
	} else {
		http.Error(w, "Unauthorized", 401)
	}
}

// Log only fixed stage/reason values: exported diagnostics must never carry
// the submitted name, password, device identifier, code, or polling secret.
func (i *instance) logIdentityFailure(stage string, err error) {
	if i.host.Log == nil {
		return
	}
	reason := "rejected"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = "timed-out"
	case errors.Is(err, context.Canceled):
		reason = "canceled"
	case errors.Is(err, frontend.ErrRateLimited):
		reason = "rate-limited"
	case temporaryIdentityFailure(err):
		reason = "unavailable"
	}
	i.host.Log.Debug("MediaBrowser authentication failed", "stage", stage, "reason", reason)
}

func (i *instance) quickEnabled() bool {
	if i.host.Config != nil {
		if value, ok := i.host.Config()["quickConnect"].(bool); ok {
			return value
		}
	}
	return true
}
func (i *instance) routes() error {
	add := func(method, path string, h http.HandlerFunc) error { return i.router.Handle(method, path, h) }
	routes := []struct {
		m, p string
		h    http.HandlerFunc
	}{
		{"GET", "/Sessions", i.sessionList},
		{"GET", "/System/Info", func(w http.ResponseWriter, r *http.Request) {
			v, _, err := i.viewer(r)
			if err != nil || v == nil {
				http.Error(w, "Unauthorized", 401)
				return
			}
			jsonReply(w, i.systemInfoDTO(r))
		}},
		{"POST", "/Sessions/Capabilities", i.capabilitiesQuery},
		{"POST", "/Sessions/Capabilities/Full", func(w http.ResponseWriter, r *http.Request) {
			v, _, err := i.viewer(r)
			if err != nil || v == nil {
				http.Error(w, "Unauthorized", 401)
				return
			}
			if i.host.Sessions == nil {
				http.Error(w, "Unavailable", 503)
				return
			}
			var body struct {
				PlayableMediaTypes           []string
				SupportedCommands            []string
				SupportsMediaControl         *bool
				SupportsPersistentIdentifier *bool
				SupportsRemoteControl        *bool
				DeviceProfile                json.RawMessage
				AppStoreURL                  string `json:"AppStoreUrl"`
				IconURL                      string `json:"IconUrl"`
			}
			if decode(r, &body) != nil {
				http.Error(w, "Bad Request", 400)
				return
			}
			caps := frontend.SessionCapabilities{PlayableMediaTypes: body.PlayableMediaTypes, SupportedCommands: body.SupportedCommands, SupportsMediaControl: body.SupportsMediaControl, SupportsPersistentIdentifier: body.SupportsPersistentIdentifier, SupportsRemoteControl: body.SupportsRemoteControl, DeviceProfile: body.DeviceProfile, AppStoreURL: body.AppStoreURL, IconURL: body.IconURL}
			if err := i.host.Sessions.UpdateCapabilities(r.Context(), frontend.SessionAccess{Viewer: v, Device: device(r), Protocol: i.protocol}, caps); err != nil {
				http.Error(w, "Unavailable", 503)
				return
			}
			w.WriteHeader(204)
		}},
		{"GET", "/socket", i.socket},
		{"GET", "/embywebsocket", i.socket},
		{"POST", "/Users/AuthenticateByName", func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Username, Pw string }
			mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if i.protocol == "emby" && mediaType == "application/x-www-form-urlencoded" {
				r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
				if err := r.ParseForm(); err != nil {
					http.Error(w, "Bad Request", 400)
					return
				}
				// Only Pw is plaintext. Password and PasswordMd5 in legacy
				// clients are hashes and cannot verify Ether's password hashes.
				var usernameSeen, pwSeen bool
				for key, values := range r.PostForm {
					switch {
					case strings.EqualFold(key, "username"):
						if usernameSeen || len(values) != 1 {
							http.Error(w, "Bad Request", 400)
							return
						}
						usernameSeen, body.Username = true, values[0]
					case strings.EqualFold(key, "pw"):
						if pwSeen || len(values) != 1 {
							http.Error(w, "Bad Request", 400)
							return
						}
						pwSeen, body.Pw = true, values[0]
					}
				}
				if !pwSeen {
					http.Error(w, "Unauthorized", 401)
					return
				}
			} else if decode(r, &body) != nil {
				http.Error(w, "Bad Request", 400)
				return
			}
			token, err := i.host.Identity.SignIn(i.identityContext(r), body.Username, body.Pw, device(r))
			if err != nil {
				i.logIdentityFailure("password", err)
				identityError(w, err)
				return
			}
			i.fastResult(w, r, token, false)
		}},
		{"POST", "/Users/{userId}/Configuration", i.saveUserConfiguration},
		{"GET", "/Users/Me", func(w http.ResponseWriter, r *http.Request) {
			v, token, err := i.viewer(r)
			if err != nil || v == nil {
				http.Error(w, "Unauthorized", 401)
				return
			}
			jsonReply(w, i.userDTOWithTimes(r, v, token))
		}},
		{"GET", "/Users/{userId}", i.getUserByID},
		{"POST", "/Sessions/Logout", func(w http.ResponseWriter, r *http.Request) {
			_, token, err := i.viewer(r)
			if err == nil {
				i.keyReveals.forgetCreator(token)
				if !frontend.IsAPIKeyCredential(token) {
					err = i.host.Identity.Revoke(r.Context(), token)
				}
			}
			if err != nil {
				identityError(w, err)
				return
			}
			w.WriteHeader(204)
		}},
		{"GET", "/QuickConnect/Enabled", func(w http.ResponseWriter, r *http.Request) { jsonReply(w, i.quickEnabled()) }},
		{"POST", "/QuickConnect/Initiate", func(w http.ResponseWriter, r *http.Request) {
			if !i.quickEnabled() {
				http.Error(w, "Quick Connect disabled", 401)
				return
			}
			dev := device(r)
			code, secret, err := i.host.Identity.QuickConnectInitiate(i.identityContext(r), dev)
			if err != nil {
				identityError(w, err)
				return
			}
			response := map[string]any{"Code": code, "Secret": secret, "Authenticated": false, "DeviceId": dev.ID, "DeviceName": dev.DeviceName, "AppName": dev.Client, "AppVersion": dev.Version, "DateAdded": wireTime(time.Now())}
			if i.host.ViewerPortalURL != nil {
				if portal, err := i.host.ViewerPortalURL(r.Context(), r); err == nil && portal != "" {
					response["VerificationUrl"] = portal
				}
			}
			jsonReply(w, response)
		}},
		{"GET", "/QuickConnect/Connect", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			secret := route.Query(r.URL.Query(), "secret")
			if len(secret) != 1 || secret[0] == "" {
				http.Error(w, "Bad Request", 400)
				return
			}
			details, err := i.host.Identity.QuickConnectDetails(i.identityContext(r), secret[0])
			if err != nil {
				i.logIdentityFailure("quick-connect-poll", err)
				identityError(w, err)
				return
			}
			jsonReply(w, map[string]any{"Authenticated": details.Approved, "Secret": details.Secret, "Code": details.Code, "DeviceId": details.Device.ID, "DeviceName": details.Device.DeviceName, "AppName": details.Device.Client, "AppVersion": details.Device.Version, "DateAdded": wireTime(details.CreatedAt)})
		}},
		{"POST", "/QuickConnect/Authorize", func(w http.ResponseWriter, r *http.Request) {
			v, _, err := i.viewer(r)
			if err != nil || v == nil {
				http.Error(w, "Unauthorized", 401)
				return
			}
			user := route.Query(r.URL.Query(), "userId")
			if len(user) > 0 {
				id, e := ids.ParseGUID(ids.User, user[0])
				if e != nil || id != v.ID {
					http.Error(w, "Forbidden", 403)
					return
				}
			}
			code := route.Query(r.URL.Query(), "code")
			if len(code) != 1 {
				http.Error(w, "Bad Request", 400)
				return
			}
			if err = i.host.Identity.QuickConnectApprove(i.identityContext(r), v, code[0]); err != nil {
				identityError(w, err)
				return
			}
			jsonReply(w, true)
		}},
		{"POST", "/Users/AuthenticateWithQuickConnect", func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Secret string }
			if decode(r, &body) != nil || body.Secret == "" {
				http.Error(w, "Bad Request", 400)
				return
			}
			dev := device(r)
			var token string
			var err error
			if poller, ok := i.host.Identity.(interface {
				QuickConnectPollDevice(context.Context, string, frontend.Device) (string, error)
			}); ok {
				token, err = poller.QuickConnectPollDevice(i.identityContext(r), body.Secret, dev)
			} else {
				token, err = i.host.Identity.QuickConnectPoll(i.identityContext(r), body.Secret)
			}
			if err != nil {
				i.logIdentityFailure("quick-connect-redemption", err)
				identityError(w, err)
				return
			}
			i.fastResult(w, r, token, true)
		}},
	}
	for _, r := range routes {
		if err := add(r.m, r.p, r.h); err != nil {
			return err
		}
	}
	return nil
}

func (i *instance) publicViewers(w http.ResponseWriter, r *http.Request) {
	viewers, err := i.host.Identity.PublicViewers(i.identityContext(r))
	if err != nil {
		identityError(w, err)
		return
	}
	items := make([]any, 0, len(viewers))
	for _, viewer := range viewers {
		id, e := ids.GUID(ids.User, viewer.ID)
		if e != nil {
			continue
		}
		item := map[string]any{"Id": id, "Name": viewer.Name, "ServerId": i.info.ID}
		if i.protocol == "emby" {
			if prefix := embyPrefix(viewer.Name); prefix != "" {
				item["Prefix"] = prefix
			}
		}
		if i.protocol == "jellyfin" {
			// jellyfin-sdk-kotlin needs all three password flags on every
			// listed user; one entry without them fails the whole picker. An
			// unknown state asks for a password, as baseUserDTO does.
			item["HasPassword"], item["HasConfiguredPassword"], item["HasConfiguredEasyPassword"] = true, true, false
		}
		if viewer.HasConfiguredPassword != nil {
			item["HasPassword"] = *viewer.HasConfiguredPassword
			item["HasConfiguredPassword"] = *viewer.HasConfiguredPassword
		}
		items = append(items, item)
	}
	jsonReply(w, items)
}
