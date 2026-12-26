package livetv

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// TuneInputFailure retains a safe per-input startup diagnosis.
type TuneInputFailure struct {
	Input          string `json:"input"`
	Code           string `json:"code"`
	Stage          string `json:"stage"`
	UpstreamStatus int    `json:"upstream_status,omitempty"`
	BlockedHost    string `json:"blocked_host,omitempty"`
}

func inputFailure(id string, err error) TuneInputFailure {
	d := Diagnose("source_start", err)
	return TuneInputFailure{Input: id, Code: d.Code, Stage: d.Stage, UpstreamStatus: d.UpstreamStatus, BlockedHost: d.BlockedHost}
}

// TuneError retains machine-readable evidence without provider URLs, bodies or
// headers. Unwrap preserves cancellation, availability and stream-limit handling.
type TuneError struct {
	Inputs      []TuneInputFailure
	BlockedHost string
	// PlaybackCDN marks a blocked public host the owner can allow with the
	// source's Playback CDN domains.
	PlaybackCDN    bool
	Code           string
	Stage          string
	UpstreamStatus int
	RetryAfter     time.Duration
	cause          error
	ownerCause     error
}

func WorkerUnavailable() error {
	return &TuneError{Code: "live_tv_worker_unavailable", Stage: "placement", cause: core.ErrNotAvailable}
}

type playbackFailureObservationKey struct{}

// WithPlaybackFailureObservation lets a relay report whether the worker
// already submitted the terminal failure to Activity History.
func WithPlaybackFailureObservation(ctx context.Context) (context.Context, func() bool) {
	var observed atomic.Bool
	return context.WithValue(ctx, playbackFailureObservationKey{}, &observed), observed.Load
}

func (s *Service) observePlaybackFailure(ctx context.Context, view *core.PlaySession, problem string) {
	if s.o.ObserveSession == nil {
		return
	}
	if observed, ok := ctx.Value(playbackFailureObservationKey{}).(*atomic.Bool); ok {
		observed.Store(true)
	}
	s.observeSession(view, true, problem)
}

// RecordTunePlaybackFailure records a play that could not reach local tune
// admission. Local and relayed errors use the same history observations.
func (s *Service) RecordTunePlaybackFailure(ctx context.Context, viewer *core.User, caps core.ClientCaps, channelID, title string, err error) {
	if viewer == nil || err == nil || errors.Is(err, context.Canceled) ||
		errors.Is(err, core.ErrPreparing) || errors.Is(err, core.ErrPrepareSlow) {
		return
	}
	if title == "" {
		title = "Live TV"
	}
	id := liveSessionID()
	view := core.PlaySession{
		ID: id, PlaybackGroup: id, UserID: viewer.ID, Username: viewer.Username,
		ClientID: caps.ClientID, Client: caps, TitleName: title, StartedAt: s.clockNow(), Origin: "Live TV",
	}
	if channelID != "" {
		view.LiveChannel = &core.LiveChannel{ID: channelID, Name: title}
	}
	s.recordTuneFailure(ctx, &view, err)
}

func (s *Service) recordTuneFailure(ctx context.Context, view *core.PlaySession, err error) {
	if view.Client.NoPlaybackTelemetry || core.IsBackgroundAnalysis(ctx) || core.IsPlaybackProbe(ctx) {
		return
	}
	detail := Diagnose("tune", err)
	problem := detail.Error()
	if detail.UpstreamStatus >= 300 {
		view.AttemptOutcome = core.AttemptOutcome{State: core.AttemptFailed, Code: detail.Code,
			Stage: detail.Stage, Detail: fmt.Sprintf("Provider HTTP %d (%s)", detail.UpstreamStatus, detail.Stage)}
	}
	view.ViewerState = ""
	view.Experience = &core.PlayExperience{Requested: true, RequestedAt: view.StartedAt, StartFailure: problem}
	s.observePlaybackFailure(ctx, view, problem)
}

func ownedStartError(code string, err, first error) *TuneError {
	var upstream *TuneError
	if errors.As(first, &upstream) && upstream.UpstreamStatus >= 300 {
		return upstream
	}
	if first != nil {
		err = errors.Join(err, first)
	}
	return &TuneError{Code: code, Stage: "owned_start", cause: err, ownerCause: first}
}

func (e *TuneError) Unwrap() error { return e.cause }
func (e *TuneError) Error() string {
	if message := frontend.LiveTVPlaybackMessage(e.Code, e.Stage); message != "" {
		return message
	}
	if e.UpstreamStatus > 0 {
		return fmt.Sprintf("The channel source isn't responding (HTTP %d from the provider).", e.UpstreamStatus)
	}
	switch e.Code {
	case "plugin_network_denied":
		return frontend.LiveTVNetworkDeniedMessage(e.BlockedHost)
	case "provider_busy":
		return "All connections allowed by this Live TV provider are in use."
	case "provider_account_inactive":
		return "The Live TV provider reports this account as disabled or expired."
	case "provider_paced":
		return "This Live TV source has reached its configured stream-start limit."
	case "source_cooldown":
		return "This Live TV source is cooling down after a failed connection."
	case "provider_auth":
		return "The Live TV provider rejected the stream credentials or access."
	case "provider_rate_limited":
		return "The Live TV provider is limiting stream requests."
	case "provider_http":
		return "The Live TV provider returned an unsuccessful stream response."
	case "timeout":
		if e.Stage == "input_sniff" {
			return "The provider did not deliver the start of the stream before the timeout."
		}
		if e.Stage == "probe" {
			return "The stream opened, but identifying its audio and video took too long."
		}
		return "The channel source isn't responding (the provider took too long)."
	case "cancelled":
		return "The Live TV request was cancelled."
	case "dns":
		return "The Live TV provider address could not be resolved."
	case "network":
		return "The connection to the Live TV provider failed."
	case "stream_limit":
		return "The viewer has reached their simultaneous stream limit."
	case "video_transcoding_off":
		return frontend.MsgVideoTranscodingOff
	case "playback_capacity":
		return "The server has reached its concurrent transcode capacity."
	case "forbidden":
		return "The viewer is not allowed to play this live channel."
	case "not_found":
		return "This live channel or session is no longer available."
	case "no_video":
		return "The Live TV source did not provide a usable video stream."
	case "unsupported":
		return "The Live TV source returned an unsupported stream format."
	default:
		if e.Stage == "probe" {
			return "The stream opened, but Ether could not identify its audio and video."
		}
		return "The live channel could not be started."
	}
}

var providerHTTPFailure = regexp.MustCompile(`(?:HTTP error |Server returned )([1-5][0-9]{2})\b`)

// Diagnose never copies an upstream error's text: net/url and ffmpeg errors
// commonly include credentials in path components, not just query parameters.
func Diagnose(stage string, err error) *TuneError {
	var existing *TuneError
	if errors.As(err, &existing) {
		return existing
	}
	e := &TuneError{Code: "source_unavailable", Stage: stage, cause: err}
	var dns *net.DNSError
	var network net.Error
	switch {
	case errors.Is(err, context.Canceled):
		e.Code = "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		e.Code, e.RetryAfter = "timeout", time.Second
	case errors.Is(err, errStreamDestination):
		e.Code = "plugin_network_denied"
	case errors.Is(err, ErrProviderAccountInactive):
		e.Code = "provider_account_inactive"
	case errors.Is(err, ErrProviderBusy):
		e.Code, e.RetryAfter = "provider_busy", 5*time.Second
	case errors.Is(err, ErrProviderPaced):
		e.Code = "provider_paced"
	case errors.Is(err, core.ErrStreamLimit):
		e.Code, e.RetryAfter = "stream_limit", 5*time.Second
	case errors.Is(err, core.ErrVideoTranscodingDisabled):
		e.Code = "video_transcoding_off"
	case errors.Is(err, transcode.ErrTooManyTranscodes):
		e.Code, e.RetryAfter = "playback_capacity", 5*time.Second
	case errors.Is(err, core.ErrUnauthorized):
		e.Code = "forbidden"
	case errors.Is(err, core.ErrNotFound):
		e.Code = "not_found"
	case errors.As(err, &dns):
		e.Code = "dns"
	case errors.As(err, &network):
		e.Code = "network"
		if network.Timeout() {
			e.Code = "timeout"
		}
	case errors.Is(err, errRelayUnsupported):
		e.Code = "unsupported"
	default:
		// ffmpeg reports transport errors as text. Extract only a known status
		// number or classification; never retain its URLs, headers or stderr.
		if err != nil {
			if match := providerHTTPFailure.FindStringSubmatch(err.Error()); len(match) == 2 {
				status, _ := strconv.Atoi(match[1])
				e = providerResponseError(status)
				e.Stage, e.cause = stage, err
			} else {
				text := strings.ToLower(err.Error())
				if strings.Contains(text, "timed out") {
					e.Code = "timeout"
				} else if strings.Contains(text, "connection refused") {
					e.Code = "network"
				}
			}
		}
	}
	return e
}

func providerResponseError(status int) *TuneError {
	e := &TuneError{Code: "provider_http", Stage: "upstream_headers", UpstreamStatus: status, cause: core.ErrNotAvailable}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		e.Code = "provider_auth"
	case http.StatusNotFound, http.StatusGone:
		e.Code = "provider_channel_missing"
	case http.StatusTooManyRequests:
		e.Code = "provider_rate_limited"
	}
	return e
}

func (e *TuneError) LogAttrs() []any {
	attrs := []any{"failure_code", e.Code, "stage", e.Stage, "upstream_status", e.UpstreamStatus, "retry_after", e.RetryAfter, "inputs", e.Inputs, "blocked_host", e.BlockedHost}
	if e.ownerCause != nil {
		attrs = append(attrs, "opening_error", e.ownerCause)
	}
	if e.PlaybackCDN {
		attrs = append(attrs, "owner_fix", "add the blocked host to this Live TV source's Playback CDN domains")
	}
	return attrs
}

func (s *Service) logger() *slog.Logger {
	if s.o.Logger != nil {
		return s.o.Logger
	}
	return slog.Default().With("component", "livetv")
}

func (s *Service) sessionLog(ss *session) *slog.Logger {
	return s.logger().With("session", ss.info.ID, "channel", ss.info.Channel.ID,
		"source", ss.info.Channel.SourceID, "client", ss.caps.ClientID, "product", ss.caps.Product)
}

// manifestDelivery observes delegated playlist output without recording playback.
type manifestDelivery struct {
	http.ResponseWriter
	status  int
	hasBody bool
	failed  bool
}

func (w *manifestDelivery) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *manifestDelivery) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *manifestDelivery) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.hasBody = w.hasBody || n > 0
	w.failed = w.failed || err != nil || n != len(p)
	return n, err
}

func (w *manifestDelivery) delivered() bool {
	return w.status >= 200 && w.status < 300 && w.hasBody && !w.failed
}

// mediaObservation forwards streaming writes without buffering and records the
// first successful delivery. It warns at most once per session every five seconds.
type mediaObservation struct {
	requestCtx context.Context
	http.ResponseWriter
	s           *Service
	ss          *session
	started     time.Time
	status      int
	bytes       int
	credited    int
	writeFailed bool
	continuous  bool
	head        bool
	shortWrite  bool
}

func (w *mediaObservation) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *mediaObservation) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
		w.ResponseWriter.WriteHeader(status)
	}
}
func (w *mediaObservation) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	if w.bytes == 0 && n > 0 && err == nil {
		w.ss.mu.Lock()
		first := !w.ss.firstMediaByte
		w.ss.firstMediaByte = true
		started := w.ss.tuneStartedAt
		w.ss.mu.Unlock()
		if first && !started.IsZero() {
			w.s.sessionLog(w.ss).Debug("live first media byte delivered", "sinceTune", time.Since(started), "requestElapsed", time.Since(w.started))
		}
	}
	w.bytes += n
	w.writeFailed = w.writeFailed || err != nil
	w.shortWrite = w.shortWrite || n != len(p)
	if n > 0 && err == nil && w.status >= 200 && w.status < 300 {
		var firstContinuous bool
		var snap core.PlaySession
		obsNow := w.s.clockNow()
		w.ss.mu.Lock()
		w.ss.bytesServed += int64(n)
		w.credited += n
		if w.continuous {
			w.ss.last = obsNow
			w.ss.mediaStarted = true
			if !w.ss.closed && !w.ss.firstMediaDelivered {
				w.ss.firstMediaDelivered = true
				w.ss.firstDeliveredAt = obsNow
				firstContinuous = true
				snap = w.s.sessionSnapshotLocked(w.ss, obsNow)
			}
		}
		w.ss.mu.Unlock()
		if firstContinuous {
			w.s.sessionLog(w.ss).Info("live first media response delivered", "status", w.status, "bytes", w.bytes, "elapsed", time.Since(w.started), "write_failed", w.writeFailed)
			w.s.observeSession(&snap, false, "")
		}
	}
	return n, err
}
func (w *mediaObservation) Flush() {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}
func (s *Service) observeMedia(w http.ResponseWriter, ss *session) *mediaObservation {
	return &mediaObservation{ResponseWriter: w, s: s, ss: ss, started: time.Now()}
}
func (s *Service) observeRequestedMedia(w http.ResponseWriter, r *http.Request, ss *session) *mediaObservation {
	observation := s.observeMedia(w, ss)
	observation.requestCtx = r.Context()
	observation.head = r.Method == http.MethodHead
	return observation
}

func (s *Service) observeContinuousMedia(w http.ResponseWriter, ss *session) *mediaObservation {
	return &mediaObservation{ResponseWriter: w, s: s, ss: ss, started: time.Now(), continuous: true}
}
func (w *mediaObservation) done() {
	ss := w.ss
	success := w.status >= 200 && w.status < 300 && w.bytes > 0 && !w.writeFailed
	failed := w.status >= 400 || w.writeFailed
	now := time.Now()
	var snap core.PlaySession
	ss.mu.Lock()
	if success && !w.shortWrite && !w.head && w.requestCtx != nil && w.requestCtx.Err() == nil {
		w.s.renewViewerLeaseLocked(ss)
	}
	if rem := w.bytes - w.credited; rem > 0 {
		ss.bytesServed += int64(rem)
		w.credited = w.bytes
	}
	first := success && !ss.closed && !ss.firstMediaDelivered
	if !success && w.requestCtx != nil && errors.Is(w.requestCtx.Err(), context.Canceled) {
		ss.clientMediaCancelled = true
	}
	if first {
		obsNow := w.s.clockNow()
		ss.firstMediaDelivered = true
		ss.firstDeliveredAt = obsNow
		snap = w.s.sessionSnapshotLocked(ss, obsNow)
	}
	warn := failed && (ss.lastMediaWarning.IsZero() || now.Sub(ss.lastMediaWarning) >= 5*time.Second)
	if warn {
		ss.lastMediaWarning = now
	}
	ss.mu.Unlock()
	attrs := []any{"status", w.status, "bytes", w.bytes, "elapsed", time.Since(w.started), "write_failed", w.writeFailed}
	if first {
		w.s.sessionLog(ss).Info("live first media response delivered", attrs...)
		w.s.observeSession(&snap, false, "")
	}
	if warn {
		w.s.sessionLog(ss).Warn("live media response failed", attrs...)
	}
}
