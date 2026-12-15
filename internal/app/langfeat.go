package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langfeat"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/speech"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func (a *App) languageGates() langfeat.Gates {
	var g langfeat.Gates
	if a.watchlist != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		st, err := a.watchlist.FeatureSettings(ctx)
		cancel()
		if err == nil {
			g.SubtitleTranslate = st.SubtitleTranslate
			g.SpeechToText = st.SpeechToText
			g.OverviewTranslate = st.OverviewTranslate
		}
	}
	if a.cfg != nil {
		c := a.cfg.Get().LLM.Effective()
		_, base := c.Endpoint()
		g.TextReady = c.Enabled && strings.TrimSpace(c.Model) != "" && base != ""
		g.SpeechReady = strings.TrimSpace(c.SpeechBaseURL) != "" && strings.TrimSpace(c.SpeechModel) != ""
	}
	return g
}

func (a *App) languageChat(ctx context.Context, system, user string) (string, error) {
	if a.llm == nil {
		return "", errors.New("language model is off")
	}
	return a.llm.Chat(ctx, system, user)
}

func (a *App) languageTranscribe(ctx context.Context, wavPath, language string) (string, error) {
	if a.cfg == nil {
		return "", errors.New("speech-to-text is not set up")
	}
	c := a.cfg.Get().LLM
	client := speech.Client{BaseURL: c.SpeechBaseURL, APIKey: c.SpeechAPIKey, Model: c.SpeechModel}
	return client.TranscribeFile(ctx, wavPath, language)
}

func (a *App) languageAudioSource(user *core.User, title *core.Title, clientID string) (string, func(context.Context) (string, func(), error)) {
	sess := a.playSession(user, title, clientID)
	if sess == nil || a.transcoder == nil {
		return "", nil
	}
	input := a.playback.InputURL(sess.ID)
	if input == "" {
		return "", nil
	}
	sourceRevision := core.SourceRevision(sess)
	current, ok := a.playback.Session(sess.ID)
	if !ok || core.SourceRevision(current) != sourceRevision || a.playback.InputURL(sess.ID) != input {
		return "", nil
	}
	revision := sourceRevision
	if revision == "" {
		// The input URL identifies the playback generation even when the
		// upstream source does not expose a stable revision.
		revision = fmt.Sprintf("input-%x", sha256.Sum256([]byte(input)))
	}
	return revision, func(ctx context.Context) (string, func(), error) {
		current, ok := a.playback.Session(sess.ID)
		if !ok || core.SourceRevision(current) != sourceRevision || a.playback.InputURL(sess.ID) != input {
			return "", nil, core.ErrNotAvailable
		}
		path, cleanup, err := speech.ExtractWAV(ctx, a.transcoder.FFmpegPath(), input)
		if err != nil {
			return "", nil, core.ErrNotAvailable
		}
		return path, cleanup, nil
	}
}

func (a *App) languageSourceRelease(user *core.User, title *core.Title, clientID string) string {
	sess := a.playSession(user, title, clientID)
	if sess != nil && sess.Source != nil {
		return sess.Source.ReleaseID()
	}
	return sess.SourceReleaseID()
}

func (a *App) languageSourceText(ctx context.Context, user *core.User, title *core.Title, except, clientID string) (string, string, error) {
	sess := a.playSession(user, title, clientID)
	if sess == nil || a.playback == nil || a.transcoder == nil {
		return "", "", errors.New("play the title, then ask for subtitles")
	}
	input := a.playback.InputURL(sess.ID)
	if input == "" {
		return "", "", errors.New("play the title, then ask for subtitles")
	}
	var candidates []subtitles.TranslationCandidate
	for _, st := range sess.Info.Streams {
		if st.Type != "subtitle" || st.External || transcode.IsImageSubtitle(st.Codec) {
			continue
		}
		if langtag.Normalize(st.Language) == "" {
			st.Language = "en"
		}
		candidates = append(candidates, subtitles.TranslationCandidate{Stream: st, Read: func(ctx context.Context) string {
			var buf bytes.Buffer
			if a.transcoder.ExtractSubtitle(ctx, input, st.Index, st.Codec, &buf) != nil {
				return ""
			}
			return buf.String()
		}})
	}
	if lang, text, ok := subtitles.SelectTranslationSource(ctx, candidates, except, ""); ok {
		return lang, text, nil
	}
	return "", "", errors.New("this title has no subtitle track to translate yet")
}

func (a *App) translateOverview(w http.ResponseWriter, r *http.Request) {
	if a.lang == nil || a.catalog == nil {
		http.Error(w, "Translation is unavailable", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Key      string `json:"key"`
		Language string `json:"language"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body) != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}
	key, err := core.ParseRatingKey(body.Key)
	if err != nil {
		http.Error(w, "Unknown title", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	title, err := a.catalog.Get(ctx, key)
	if err != nil || title == nil {
		http.Error(w, "Unknown title", http.StatusNotFound)
		return
	}
	doc, err := a.lang.Queue(ctx, title, body.Language)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"summary": doc.Summary, "tagline": doc.Tagline})
}

// playingSubtitleText prefers a full English track among the exact release's
// usable streams. An external track must already be in Ether's local cache.
func (a *App) playingSubtitleText(ctx context.Context, title *core.Title, lease *playback.SubtitleSource, existing []core.StreamInfo, to, style string) (string, string, error) {
	ctx = transcode.WithSubtitleReader(transcode.WithSubtitleSource(ctx, lease.Session.Source.ReleaseID()), lease.Hold)
	var candidates []subtitles.TranslationCandidate
	add := func(streams []core.StreamInfo) {
		for _, st := range streams {
			candidates = append(candidates, subtitles.TranslationCandidate{Stream: st, Read: func(ctx context.Context) string {
				if st.External {
					return a.subtitles.EffectiveSourceText(st.ExternalURL, lease.Session.Source.ReleaseID())
				}
				if a.transcoder != nil && transcode.IsTextSubtitle(strings.ToLower(st.Codec)) {
					var buf bytes.Buffer
					if a.transcoder.ExtractSubtitle(ctx, lease.InputURL, st.Index, st.Codec, &buf) == nil {
						return buf.String()
					}
				}
				return ""
			}})
		}
	}
	add(existing)
	add(a.subtitles.ManualSidecars(title, existing))
	if from, text, ok := subtitles.SelectTranslationSource(ctx, candidates, to, style); ok {
		return from, text, nil
	}
	return "", "", core.ErrNotAvailable
}
