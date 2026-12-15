package transcode

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/braedonsaunders/ether/internal/core"
)

var (
	errPlaybackStart    = errors.New("playback could not start: no playable source")
	errHardwareDevice   = errors.New("transcode: hardware device unavailable")
	errInputExhausted   = errors.New("transcode: input failed after bounded retries")
	errSessionExhausted = fmt.Errorf("transcode: session failure limit reached: %w", core.ErrEncoderExhausted)
	errSegmentExhausted = fmt.Errorf("transcode: segment failure limit reached: %w", core.ErrEncoderExhausted)
	errSessionStopped   = fmt.Errorf("transcode: session stopped: %w", core.ErrEncoderExhausted)
	errStartSuperseded  = errors.New("transcode: encoder start superseded")
	errStartInterrupted = errors.New("transcode: encoder start interrupted by retirement")
)

// FailPlaybackStart wakes outstanding media requests with a terminal source
// error before playback retires the encoder and its loopback input.
func (s *Session) FailPlaybackStart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startupFailed = true
	s.inputFailed = true
	s.broadcastLocked()
}

func (s *Session) writeMediaStartError(w http.ResponseWriter, resource string, track, segment int, err error) {
	status, message, retry := mediaStartErrorResponse(err)
	if s.log != nil {
		var capacity *EncoderCapacityError
		if errors.As(err, &capacity) {
			s.log.Warn("media encoder start refused", "resource", resource, "track", track, "segment", segment,
				"status", status, "retryAfter", retry, "running", capacity.Running, "err", err)
		} else {
			s.log.Warn("media encoder start failed", "resource", resource, "track", track, "segment", segment,
				"status", status, "retryAfter", retry, "err", err)
		}
	}
	if retry != "" {
		w.Header().Set("Retry-After", retry)
	}
	http.Error(w, message, status)
}

func mediaStartErrorResponse(err error) (status int, message, retry string) {
	var provider *core.ProviderConnectionCapError
	switch {
	case errors.Is(err, errNoContinuation):
		return http.StatusConflict, errNoContinuation.Error(), ""
	case errors.Is(err, errPlaybackStart):
		return http.StatusBadGateway, errPlaybackStart.Error(), ""
	case errors.Is(err, errStartInterrupted), errors.Is(err, errStartSuperseded):
		return http.StatusServiceUnavailable, "superseded by a newer request", "1"
	case errors.Is(err, errPauseDraining):
		return http.StatusServiceUnavailable, "The paused stream is still releasing its resources. Try again shortly.", "1"
	case errors.Is(err, ErrEncoderCapacity):
		return http.StatusServiceUnavailable, "The server is still releasing encoder resources. Try again shortly.", "1"
	case errors.Is(err, ErrVAAPIToneCapacity):
		return http.StatusServiceUnavailable, "The server's VAAPI tone-mapping capacity is in use. Try again shortly.", "5"
	case errors.Is(err, ErrTooManyTranscodes):
		return http.StatusServiceUnavailable, VideoEncoderCapacityText, "5"
	case errors.Is(err, errSessionStopped):
		return http.StatusGone, "session stopped", ""
	case errors.As(err, &provider):
		return http.StatusTooManyRequests, "provider_busy", "5"
	case errors.Is(err, core.ErrStreamLimit):
		return http.StatusTooManyRequests, "stream_limit", "5"
	case errors.Is(err, errInputExhausted), errors.Is(err, core.ErrEncoderExhausted):
		return http.StatusBadGateway, "source unavailable", ""
	default:
		return http.StatusInternalServerError, "transcoder failed to start", ""
	}
}
