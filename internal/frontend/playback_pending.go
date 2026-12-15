package frontend

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"golang.org/x/text/language"
)

var playbackPendingText = [...]string{
	"Getting playback ready…",
	"Wiedergabe wird vorbereitet…",
	"Preparando la reproducción…",
	"Préparation de la lecture…",
	"Preparazione della riproduzione…",
	"再生を準備中…",
	"재생을 준비하는 중…",
	"Afspelen wordt voorbereid…",
	"Gjør klart for avspilling…",
	"Przygotowywanie odtwarzania…",
	"Preparando a reprodução…",
	"Подготовка к воспроизведению…",
	"Förbereder uppspelning…",
	"Oynatma hazırlanıyor…",
	"Підготовка до відтворення…",
	"正在准备播放…",
	"正在準備播放…",
	"Gør klar til afspilning…",
	"Valmistellaan toistoa…",
	"Připravuje se přehrávání…",
}

// PlaybackPending describes a retryable media open while a source is being
// found, downloaded or prepared for playback.
func PlaybackPending(err error, languages ...string) (code, message string, seconds int) {
	queued := errors.Is(err, core.ErrDownloadQueued)
	gettingReady := errors.Is(err, core.ErrPrepareSlow)
	switch {
	case queued, errors.Is(err, core.ErrPreparing):
		code, seconds = "preparing", core.PreparingRetrySeconds(err, 5)
	case gettingReady:
		// HTTP Retry-After carries whole seconds.
		code, seconds = "preparation_pending", 1
	case errors.Is(err, core.ErrEncoderPending):
		return "encoder_pending", "Waiting for the previous stream to stop…", 1
	default:
		return "", "", 0
	}
	var override interface{ PlaybackPendingCode() string }
	if errors.As(err, &override) {
		code = override.PlaybackPendingCode()
	}
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	return code, playbackPendingText[locale], seconds
}

// SetPlaybackRetry sets the media retry headers without choosing a response body.
func SetPlaybackRetry(w http.ResponseWriter, code string, seconds int) {
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	w.Header().Set("X-Ether-Media-Error", code)
	w.Header().Set("Cache-Control", "no-store")
}

func WritePlaybackPending(w http.ResponseWriter, err error, languages ...string) bool {
	code, msg, seconds := PlaybackPending(err, languages...)
	if seconds == 0 {
		return false
	}
	SetPlaybackRetry(w, code, seconds)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": msg}})
	return true
}
