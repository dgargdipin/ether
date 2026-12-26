package xtream

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
)

func (i *instance) active(r *http.Request, l login) int {
	if status, ok := i.host.LazyStreams.(frontend.AppConnectionStatus); ok {
		if n, err := status.AppConnections(r.Context(), l.credential); err == nil {
			return n
		}
	}
	ss, err := i.host.Sessions.Sessions(r.Context(), frontend.SessionAccess{Viewer: l.viewer, Device: l.device, Protocol: "xtream"})
	if err != nil {
		return 0
	}
	n := 0
	for _, s := range ss {
		if s.Device.ID == l.device.ID {
			n++
		}
	}
	return n
}
func (i *instance) play(w http.ResponseWriter, r *http.Request, l login) {
	if i.host.Capabilities == nil || i.host.LazyStreams == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	file := r.PathValue("file")
	id, ext, ok := strings.Cut(file, ".")
	if file != r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:] || !ok || (ext != "ts" && ext != "m3u8" && ext != "mkv" && ext != "mp4") {
		http.NotFound(w, r)
		return
	}
	ip, ok := i.host.ClientIP(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	// One broker device per peer and item permits multi-view and reuses ranges.
	kind, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	sum := sha256.Sum256([]byte(l.device.ID + "/" + ip.String() + "/" + kind + "/" + id))
	l.device.ID += "-" + hex.EncodeToString(sum[:12])
	ctx := frontend.WithClientIP(r.Context(), ip)
	profile, err := i.host.Capabilities.Build(ctx, frontend.CapabilityRequest{Viewer: l.viewer, Device: caps.DeviceInfo{Protocol: "xtream", ClientID: l.device.ID, Product: l.device.Product, VideoCodecs: []string{"h264", "hevc", "mpeg2video", "av1", "vp9"}, AudioCodecs: []string{"aac", "ac3", "eac3", "dts", "truehd", "flac", "mp3", "opus"}, Containers: []string{"mkv", "mp4", "mpegts", "ts"}, MaxHeight: 4320, HDR10: true}, UserAgent: r.UserAgent()})
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	if kind == "live" && ext == "ts" {
		// Keep HEVC eligible for video copy on continuous MPEG-TS.
		profile.Client.HLSContainers = []string{"mpegts"}
	}
	req := frontend.PlanRequest{Viewer: l.viewer, Device: l.device, Protocol: "xtream", Caps: profile.Client, Intent: frontend.PlayIntent{Options: frontend.DecideOptions{DirectPlay: true, DirectStream: true, Protocol: frontend.ProtocolHTTP}}}
	if kind == "live" {
		c, err := i.findChannel(r, l, id)
		if err != nil {
			writeChannelLookupError(w, r, err)
			return
		}
		req.Channel = c.ID
	} else {
		key, err := i.resolveItem(r, id)
		if err != nil || key <= 0 {
			http.NotFound(w, r)
			return
		}
		// Play opens the item directly, as VOD info does: a title the catalogue
		// no longer stores (tier migration, kept id) is fetched and stored first.
		detail, err := i.host.Experience.Item(frontend.WithColdDetail(ctx, key), frontend.ItemRequest{Viewer: l.viewer, Device: l.device, Key: frontend.RatingKey(key)})
		if err != nil || kind == "movie" && detail.Title.Type != "movie" || kind == "series" && detail.Title.Type != "episode" && !frontend.RatingKey(key).IsLocalFileKey() {
			http.NotFound(w, r)
			return
		}
		req.Item = detail.Title.Key
	}
	redirect := req.Channel != "" || ext == "m3u8"
	if redirect {
		req.Intent.Options.Protocol = "" // The broker or channel service owns HLS output.
	} else {
		req.Intent.Options.HTTPContainer = map[string]string{"mp4": "fmp4", "ts": "mpegts"}[ext]
	}
	deferred, canDefer := i.host.LazyStreams.(interface{ DefersAppConnectionAdmission() bool })
	if r.Method != http.MethodHead && !(canDefer && deferred.DefersAppConnectionAdmission()) {
		if !i.admit(w, r.WithContext(ctx), l, req) {
			return
		}
	}
	if redirect {
		base := i.base(r)
		var path string
		switch issuer, ok := i.host.LazyStreams.(frontend.LazyHLSStreams); {
		case req.Channel != "":
			path, err = i.host.LazyStreams.Issue(ctx, l.credential, req)
			if ext == "ts" && strings.HasPrefix(path, "/sessions/lazy/") {
				path = strings.TrimSuffix(path, "index.m3u8") + "stream.ts"
			}
		case ok && base != "":
			path, err = issuer.IssueHLS(ctx, l.credential, req, frontend.StreamRequest{Format: frontend.StreamHLS})
		}
		if err == nil && base != "" && strings.HasPrefix(path, "/sessions/lazy/") {
			http.Redirect(w, r, base+path, http.StatusTemporaryRedirect)
		} else if !frontend.WritePlaybackSourceProblem(w, err, r.Header.Get("Accept-Language")) {
			http.Error(w, "Unavailable", 503)
		}
		return
	}
	lazy, ok := i.host.LazyStreams.(frontend.AuthenticatedLazyStreams)
	if !ok {
		http.Error(w, "Unavailable", 503)
		return
	}
	// The broker preserves original file ranges when the source matches the client.
	lazy.ServeAuthenticated(w, r.WithContext(ctx), l.credential, req)
}

func (i *instance) admit(w http.ResponseWriter, r *http.Request, l login, req frontend.PlanRequest) bool {
	if admission, ok := i.host.LazyStreams.(frontend.AppConnectionAdmission); ok {
		if err := admission.PrepareAppConnection(r, l.credential, req); err != nil {
			frontend.WriteAppConnectionError(w, r, err)
			return false
		}
	}
	return true
}

func (i *instance) connectionLimit(r *http.Request, l login) int {
	if limits, ok := i.host.LazyStreams.(frontend.AppConnectionLimits); ok {
		n, err := limits.AppConnectionLimit(r.Context(), l.credential)
		if err != nil {
			return 1
		}
		if n > 0 {
			return n
		}
		return 1000
	}
	if l.viewer.StreamLimit > 0 {
		return l.viewer.StreamLimit
	}
	return 1000
}
