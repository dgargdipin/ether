package mediabrowser

import (
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

const (
	videoHLSSegments = "/Videos/{id}/hls1/{resource...}"
	videoHLSLegacy   = "/Videos/{id}/sessions/media/{path...}"
	videoHLSJoined   = "/Videos/{id}//sessions/media/{path...}"
	videoHLSSession  = "PlaySessionId"
	videoHLSGrant    = "MediaGrant"
	videoHLSResource = "MediaResource"
)

func splitVideoMedia(value string) (session, grant, resource string, ok bool) {
	session, rest, _ := strings.Cut(value, "/")
	grant, resource, _ = strings.Cut(rest, "/")
	ok = hlsRenditionName.MatchString(session) && hlsRenditionName.MatchString(grant) && validVideoHLSResource(resource)
	return
}

func validVideoHLSResource(resource string) bool {
	if strings.HasPrefix(resource, "/") || path.Clean(resource) != resource {
		return false
	}
	dirs, name := path.Split(resource)
	for dir := range strings.SplitSeq(strings.TrimSuffix(dirs, "/"), "/") {
		if dir != "" && !hlsRenditionName.MatchString(dir) {
			return false
		}
	}
	// Live TV resources include encryption keys and init maps with no extension.
	return hlsResourceName.MatchString(name) || dirs == "live/resource/" && hlsRenditionName.MatchString(name)
}

func videoHLSItem(item frontend.RatingKey, channel string) string {
	if channel != "" {
		id, _ := ids.StringGUID(ids.Channel, channel)
		return id
	}
	return ids.RatingKeyGUID(item)
}

// Keep playlists at the item directory so both playlist-relative clients
// and clients that join every reference onto /Videos/{id}/ resolve them.
func videoHLSReference(session, grant, resource, name string, query url.Values) string {
	query.Set(videoHLSSession, session)
	query.Set(videoHLSGrant, grant)
	query.Del(videoHLSResource)
	if strings.HasSuffix(resource, ".m3u8") {
		query.Set(videoHLSResource, resource)
	} else {
		name = "hls1/" + resource
	}
	return (&url.URL{Path: name, RawQuery: query.Encode()}).String()
}

func videoHLSURL(item, mediaPath string) string {
	value, ok := strings.CutPrefix(mediaPath, "/sessions/media/")
	if !ok || item == "" {
		return mediaPath
	}
	session, grant, resource, ok := splitVideoMedia(value)
	if !ok || !strings.HasSuffix(resource, ".m3u8") {
		return mediaPath
	}
	return "/Videos/" + item + "/" + videoHLSReference(session, grant, resource, "master.m3u8", url.Values{})
}

func (i *instance) serveVideoHLS(w http.ResponseWriter, r *http.Request) {
	mediasafety.SetHeaders(w)
	query := r.URL.Query()
	var session, grant, resource string
	var ok bool
	legacy := r.PathValue("path")
	if legacy != "" {
		session, grant, resource, ok = splitVideoMedia(legacy)
	} else {
		session = singleHLSParam(query, videoHLSSession)
		grant = singleHLSParam(query, videoHLSGrant)
		resource = r.PathValue("resource")
		if resource == "" {
			resource = singleHLSParam(query, videoHLSResource)
			if !strings.HasSuffix(resource, ".m3u8") {
				http.NotFound(w, r)
				return
			}
		}
		ok = hlsRenditionName.MatchString(session) && hlsRenditionName.MatchString(grant) && validVideoHLSResource(resource)
		for key := range query {
			if slices.ContainsFunc([]string{videoHLSSession, videoHLSGrant, videoHLSResource}, func(param string) bool { return strings.EqualFold(key, param) }) {
				query.Del(key)
			}
		}
	}
	if !ok || r.PathValue("id") == "" {
		http.NotFound(w, r)
		return
	}
	if i.host.Sessions == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	i.serveScopedVideoHLS(w, r, r.PathValue("id"), session, grant, resource, query, legacy != "")
}

func singleHLSParam(query url.Values, key string) string {
	if values := route.Query(query, key); len(values) == 1 {
		return values[0]
	}
	return ""
}

// Video aliases can resolve an authenticated or peer-bound session without a
// redirect. Keep the broker's grant and item checks on the internal hop.
func (i *instance) serveAliasVideoHLS(w http.ResponseWriter, r *http.Request, item, mediaPath string, vod bool) bool {
	if item == "" || !strings.HasPrefix(strings.ToLower(r.URL.Path), "/videos/") {
		return false
	}
	value, ok := strings.CutPrefix(mediaPath, "/sessions/media/")
	if !ok {
		return false
	}
	session, grant, resource, ok := splitVideoMedia(value)
	if !ok || !strings.HasSuffix(resource, ".m3u8") {
		return false
	}
	if vod && resource == "master.m3u8" && strings.EqualFold(r.PathValue("name"), "main.m3u8") {
		resource = "base/index.m3u8"
	}
	query := url.Values{}
	for _, name := range []string{"MaxWidth", "MaxHeight", "Width", "Height", "MaxStreamingBitrate", "VideoBitrate", "Static", "AllowVideoStreamCopy", "EnableAutoStreamCopy"} {
		if value := singleHLSParam(r.URL.Query(), name); value != "" {
			query.Set(name, value)
		}
	}
	i.serveScopedVideoHLS(w, r, item, session, grant, resource, query, false)
	return true
}

func (i *instance) serveScopedVideoHLS(w http.ResponseWriter, r *http.Request, item, session, grant, resource string, query url.Values, legacy bool) {
	if !legacy {
		if path := i.introMediaPath(r, item, session, grant, resource); path != "" {
			session, grant, resource, _ = splitVideoMedia(strings.TrimPrefix(path, "/sessions/media/"))
		}
	}
	// Carry the item through the broker's media delivery hop.
	query.Set(frontend.MediaBrowserHLSItemParam, item)
	forward := r.Clone(r.Context())
	forward.URL.Path = "/sessions/media/" + session + "/" + grant + "/" + resource
	forward.URL.RawPath = ""
	forward.URL.RawQuery = query.Encode()
	if legacy {
		i.serveSessionMedia(w, forward)
		return
	}
	isPlaylist := strings.HasSuffix(resource, ".m3u8")
	if i.protocol == "jellyfin" && isPlaylist {
		w = jellyfinHLSResponse{w}
	}
	var playlistStarted time.Time
	if isPlaylist {
		playlistStarted = time.Now()
	}
	i.serveHLSPlaylist(w, forward, func(body string) string {
		base := url.URL{Path: forward.URL.Path}
		scope := "/sessions/media/" + session + "/" + grant + "/"
		return rewritePlaylistURIs(body, func(raw string) string {
			target := localPlaylistTarget(raw, &base, scope)
			if target == nil {
				return raw
			}
			resource := strings.TrimPrefix(target.Path, scope)
			if !validVideoHLSResource(resource) {
				return raw
			}
			return videoHLSReference(session, grant, resource, "main.m3u8", target.Query())
		})
	})
	if isPlaylist && i.host.Log != nil {
		playlistWait := time.Since(playlistStarted)
		i.host.Log.Info("mediabrowser playlist timing",
			"frontend", i.protocol,
			"session", session,
			"resource", resource,
			"playlist_wait_ms", playlistWait.Milliseconds(),
			"total_ms", playlistWait.Milliseconds(),
		)
	}
}

// Jellyfin 10.10 serves .m3u8 as application/x-mpegURL. Leave media segment
// types and error responses owned by the underlying delivery handler.
type jellyfinHLSResponse struct{ http.ResponseWriter }

func (w jellyfinHLSResponse) WriteHeader(status int) {
	if status == http.StatusOK && strings.EqualFold(w.Header().Get("Content-Type"), "application/vnd.apple.mpegurl") {
		w.Header().Set("Content-Type", "application/x-mpegURL")
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w jellyfinHLSResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
