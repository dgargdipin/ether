package mediabrowser

import (
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"net/http"
	"strconv"
	"strings"
)

func (i *instance) subtitle(w http.ResponseWriter, r *http.Request) {
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	service := i.host.Sessions
	if service == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	key, err := i.resolveItemKey(r, viewer, r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || index < 0 {
		http.NotFound(w, r)
		return
	}
	name := strings.ToLower(r.PathValue("name"))
	format := strings.TrimPrefix(name, "stream.")
	if name == format || (format != "vtt" && format != "srt" && format != "js" && format != "ass") {
		http.NotFound(w, r)
		return
	}
	if _, ok := i.authorizePlaybackItem(r, viewer, key); !ok {
		http.NotFound(w, r)
		return
	}
	vals := route.Query(r.URL.Query(), "PlaySessionId")
	explicit := len(vals) == 1 && vals[0] != ""
	access := frontend.SessionAccess{Viewer: viewer, Device: device(r), Protocol: i.protocol}
	// Infuse ignores DeliveryUrl and reads the stock Jellyfin path without a
	// PlaySessionId. As for /Videos/{id}/stream, take this device's one
	// player session of the item then.
	if !explicit && (len(vals) > 1 || access.Device.ID == "") {
		http.Error(w, "Missing session", 400)
		return
	}
	sessions, err := i.host.Sessions.Sessions(r.Context(), access)
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	sessionID := ""
	for _, s := range sessions {
		if s.Item != key || s.Protocol != i.protocol {
			continue
		}
		if explicit {
			if s.ID == vals[0] {
				sessionID = s.ID
				break
			}
			continue
		}
		if s.StaticRead || s.Channel != "" || s.Device.ID != access.Device.ID {
			continue
		}
		if sessionID != "" {
			http.Error(w, "Ambiguous session", 409)
			return
		}
		sessionID = s.ID
	}
	if sessionID == "" {
		http.NotFound(w, r)
		return
	}
	url, err := service.SubtitleURL(r.Context(), access, sessionID, index, format)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !strings.HasPrefix(url, "/sessions/media/") || strings.ContainsAny(url, "\r\n") {
		http.Error(w, "Unavailable", 503)
		return
	}
	url = clientnet.RedirectPath(requestRedirectPrefix(r, i.host.Origin), "", url)
	http.Redirect(w, r, url, http.StatusTemporaryRedirect)
}

// jellyfinTextFormat picks the format of a text track's delivery URL. Jellyfin
// for Android's native player parses the file as the track's codec, so an
// external SubRip file has to arrive as SubRip. The web player in the same app names no profile and
// reads WebVTT like every other client.
func jellyfinTextFormat(dev frontend.Device, profile caps.DeviceProfile, stream frontend.StreamInfo) string {
	const native = "Jellyfin for Android"
	if strings.EqualFold(dev.Client, native) && strings.EqualFold(profile.Name, native) && stream.External &&
		(strings.EqualFold(stream.Codec, "subrip") || strings.EqualFold(stream.Codec, "srt")) {
		return "srt"
	}
	return "vtt"
}
