package plex

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/logredact"
)

type playAttemptKey struct{}

type playAttempt struct {
	reported      atomic.Bool
	signInRefused bool
}

func isPlayAttemptRequest(r *http.Request) bool {
	path := strings.TrimSuffix(r.URL.Path, "/")
	if r.Method == http.MethodPost {
		return path == "/playQueues"
	}
	if r.Method != http.MethodGet {
		return false
	}
	kind, operation, ok := strings.Cut(strings.TrimPrefix(path, "/"), "/:/transcode/universal/")
	if !ok || (kind != "video" && kind != "music" && kind != "audio") {
		return false
	}
	switch operation {
	case "decision", "start", "start.m3u8", "start.mpd", "start.mkv", "start.mp3", "start.aac", "start.m4a", "start.flac", "start.opus", "start.ogg", "start.wav", "start.mp4":
		return true
	}
	return false
}

func refusePlexSignIn(w http.ResponseWriter, r *http.Request) {
	if attempt, _ := r.Context().Value(playAttemptKey{}).(*playAttempt); attempt != nil {
		attempt.signInRefused = true
	}
	writeHTTPError(w, http.StatusUnauthorized)
}

func plexDiagnosticField(token, value string) string {
	if token != "" {
		value = strings.ReplaceAll(value, token, "[redacted]")
	}
	return logredact.String(value)
}

func (s *Server) reportPlayResponseFailure(r *http.Request, status int, header http.Header, attempt *playAttempt) {
	if attempt.reported.Load() || status < 400 || r.Context().Err() != nil {
		return
	}
	// Roku can probe seeking while the original progressive response plays.
	if status == http.StatusRequestedRangeNotSatisfiable && header.Get("X-Ether-Media-Error") == "range_while_streaming" {
		return
	}
	switch header.Get("X-Ether-Media-Error") {
	case "preparing", "preparation_pending", "encoder_pending", "jobs_busy":
		return
	}
	pr := FromContext(r.Context())
	var reason error
	switch {
	case status == http.StatusUnauthorized && (attempt.signInRefused || pr.User == nil):
		reason = frontend.ErrPlexSignInRejected
	case pr.User == nil:
		return
	case status == http.StatusBadRequest:
		reason = errors.New("The app sent an invalid playback request")
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		reason = frontend.ErrUnauthorized
	case status == http.StatusNotFound:
		reason = frontend.ErrNotFound
	default:
		reason = errors.New(frontend.PlaybackUnavailableMessage())
	}
	s.reportEarlyPlayFailure(r, reason)
}

func (s *Server) reportEarlyPlayFailure(r *http.Request, reason error) {
	if !isPlayAttemptRequest(r) {
		return
	}
	pr := FromContext(r.Context())
	q := r.URL.Query()
	source, _ := uriPath(q.Get("uri"))
	key := cmp.Or(keyFromPath(q.Get("path")), keyFromPath(q.Get("key")),
		keyFromPath(q.Get("ratingKey")), keyFromPath(source), keyFromPath(q.Get("playlistID")))
	if key == 0 {
		path, _, _ := strings.Cut(source, "?")
		if parts := reCollectionPath.FindStringSubmatch(path); len(parts) > 0 {
			key, _ = frontend.ParseRatingKey(parts[1])
		} else if parts := rePlaylistPath.FindStringSubmatch(path); len(parts) > 0 {
			key, _ = frontend.ParseRatingKey(parts[1])
		}
	}
	caps := pr.ClientCaps(0)
	caps.ClientID = plexDiagnosticField(pr.Token, cmp.Or(caps.ClientID, pr.RemoteIP.String()))
	caps.Product = plexDiagnosticField(pr.Token, caps.Product)
	caps.Platform = plexDiagnosticField(pr.Token, caps.Platform)
	caps.Device = plexDiagnosticField(pr.Token, caps.Device)
	caps.DeviceName = plexDiagnosticField(pr.Token, caps.DeviceName)
	caps.Version = plexDiagnosticField(pr.Token, caps.Version)
	caps.ClientAttemptID = sanitizeSessionID(plexDiagnosticField(pr.Token, cmp.Or(pr.SessionID, q.Get("session"))))
	if caps.ClientAttemptID == "" {
		caps.ClientAttemptID = sanitizeSessionID(caps.ClientID + "-" + key.String())
	}
	s.reportPlaybackFailure(r.Context(), pr, &playRequest{key: key, caps: caps}, nil, reason)
}

func markPlayAttemptReported(ctx context.Context) {
	if attempt, _ := ctx.Value(playAttemptKey{}).(*playAttempt); attempt != nil {
		attempt.reported.Store(true)
	}
}
