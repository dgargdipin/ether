// Package langfeat runs the owner's language-model features that a viewer
// or admin asks for explicitly: translating an existing subtitle, writing
// subtitles from audio, and translating an overview and tagline.
// Nothing here runs on a timer, and a search or a library row never calls
// a model.
package langfeat

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/textclip"
)

const (
	// Legacy IDs remain reserved for in-flight picks from older clients.
	TranslateOfferID  int64 = 9000000000000001
	TranscribeOfferID int64 = 9000000000000002

	offerTTL                     = time.Hour
	translationOfferBase   int64 = 1 << 52
	transcriptionOfferBase int64 = translationOfferBase + 1<<51
	subtitleOfferMask      int64 = (1 << 51) - 1
	maxPendingOffers             = 1024
)

// Gates are the switches and whether each requirement is configured.
type Gates struct {
	SubtitleTranslate bool
	SpeechToText      bool
	OverviewTranslate bool
	TextReady         bool
	SpeechReady       bool
}

// Offer is one subtitle choice shown in a viewer's search. Building the
// list does not call a model.
type Offer struct {
	ID       int64
	Language string
	Title    string
	Provider string
}

// Options build a Service.
type Options struct {
	Dir   string
	Gates func() Gates
	// Translate is one language-model call. system and user are the prompt.
	Translate func(ctx context.Context, system, user string) (string, error)
	// Transcribe reads a 16 kHz mono wav and returns timed subtitle text.
	Transcribe func(ctx context.Context, wavPath, language string) (string, error)
	Subtitles  *subtitles.Service
	// AudioSource resolves the current audio revision and returns a lazy
	// extractor bound to that source. Search never calls the extractor.
	AudioSource func(user *core.User, title *core.Title, clientID string) (revision string, extract func(context.Context) (string, func(), error))
	// Audio provides a title-scoped source when playback does not supply one.
	Audio func(ctx context.Context, user *core.User, title *core.Title) (wavPath string, cleanup func(), err error)
	// SourceRelease gives cached sidecars the same release timing as playback.
	SourceRelease func(user *core.User, title *core.Title, clientID string) string
	// SourceText reads an embedded subtitle when nothing is cached yet.
	// It runs only when a viewer picks the translated track.
	SourceText func(ctx context.Context, user *core.User, title *core.Title, exceptLang, clientID string) (lang, text string, err error)
	Now        func() time.Time
}

// Service caches translations and transcripts under Dir.
type Service struct {
	o  Options
	mu sync.Mutex
	// pending remembers the language a search offered, so the later pick
	// knows what the viewer asked for.
	pending   map[pendingKey]pendingOffer
	gateCache Gates
	gatesAt   time.Time
	jobs      translationJobs
}

type pendingKey struct {
	title core.RatingKey
	id    int64
}

type pendingOffer struct {
	request subtitleRequest
	at      time.Time
}

type overviewDoc struct {
	Summary string `json:"summary"`
	Tagline string `json:"tagline"`
}

// New builds a Service.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Gates == nil {
		o.Gates = func() Gates { return Gates{} }
	}
	s := &Service{o: o, pending: map[pendingKey]pendingOffer{}}
	s.initTranslationJobs()
	return s
}

// ResetGates drops the short-lived copy of Gates. Tests use it after a save.
func (s *Service) ResetGates() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.gatesAt = time.Time{}
	s.mu.Unlock()
}

func (s *Service) gates() Gates {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.gatesAt.IsZero() && s.o.Now().Sub(s.gatesAt) < 2*time.Second {
		return s.gateCache
	}
	s.gateCache = s.o.Gates()
	s.gatesAt = s.o.Now()
	return s.gateCache
}

func (s *Service) note(request subtitleRequest) int64 {
	now := s.o.Now()
	id := request.offerID()
	key := pendingKey{request.Title, id}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, known := s.pending[key]; !known && len(s.pending) >= maxPendingOffers {
		var oldest pendingKey
		var oldestAt time.Time
		for k, v := range s.pending {
			if now.Sub(v.at) >= offerTTL {
				delete(s.pending, k)
			} else if oldestAt.IsZero() || v.at.Before(oldestAt) {
				oldest, oldestAt = k, v.at
			}
		}
		if len(s.pending) >= maxPendingOffers {
			delete(s.pending, oldest)
		}
	}
	s.pending[key] = pendingOffer{request: request, at: now}
	return id
}

func (s *Service) noted(title core.RatingKey, id int64) (subtitleRequest, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.pending[pendingKey{title, id}]
	return v.request, ok && s.o.Now().Sub(v.at) < offerTTL
}

// IsReserved reports whether id belongs to a language feature offer.
func IsReserved(id int64) bool {
	return IsTranslationOffer(id) || id == TranscribeOfferID ||
		(id >= transcriptionOfferBase && id <= transcriptionOfferBase+subtitleOfferMask)
}

// IsTranslationOffer identifies a manual offer without relying on its TTL.
func IsTranslationOffer(id int64) bool {
	return id == TranslateOfferID || (id >= translationOfferBase && id < transcriptionOfferBase)
}

// Offers lists tracks for a caller using a title-scoped audio source.
func (s *Service) Offers(title *core.Title, lang string) []Offer {
	return s.OffersForViewer(title, lang, nil, "")
}

// OffersForViewer lists the tracks a viewer may ask for. It does not translate,
// transcribe, or read media bytes. A translation offer binds its text at pick time.
func (s *Service) OffersForViewer(title *core.Title, lang string, user *core.User, clientID string) []Offer {
	if s == nil || title == nil {
		return nil
	}
	lang = langtag.Normalize(lang)
	if lang == "" {
		return nil
	}
	g := s.gates()
	var out []Offer
	if g.SubtitleTranslate && g.TextReady {
		id := s.note(newSubtitleRequest(translateSubtitle, title.Key, "", lang, ""))
		out = append(out, Offer{
			ID: id, Language: lang,
			Title: "Translated from the existing subtitles", Provider: "Ether",
		})
	}
	if g.SpeechToText && g.SpeechReady {
		var revision string
		if s.o.AudioSource != nil {
			revision, _ = s.o.AudioSource(user, title, clientID)
		}
		id := s.note(newSubtitleRequest(transcribeAudio, title.Key, revision, lang, ""))
		out = append(out, Offer{
			ID: id, Language: lang,
			Title: "Created from the audio", Provider: "Ether",
		})
	}
	return out
}

// Fulfill builds the track a viewer picked. A cached track is returned
// without calling a model.
func (s *Service) Fulfill(ctx context.Context, user *core.User, title *core.Title, id int64, clientID string) (core.StreamInfo, error) {
	if s == nil || title == nil || s.o.Subtitles == nil {
		return core.StreamInfo{}, core.ErrNotFound
	}
	request, offered := s.noted(title.Key, id)
	if !offered {
		return core.StreamInfo{}, core.ErrNotFound
	}
	switch request.Operation {
	case translateSubtitle:
		return s.waitTranslation(ctx, user, title, request, clientID)
	case transcribeAudio:
		return s.transcribeTrack(ctx, user, title, request, clientID)
	default:
		return core.StreamInfo{}, core.ErrNotFound
	}
}

func (s *Service) translateText(ctx context.Context, from, lang, text string) (string, error) {
	cues, err := subtitles.ParseCues(text)
	if err != nil {
		return "", err
	}
	translated, err := translateCues(ctx, s.o.Translate, cues, from, lang)
	if err != nil {
		return "", err
	}
	return subtitles.RenderSRT(translated), nil
}

func (s *Service) transcribeTrack(ctx context.Context, user *core.User, title *core.Title, request subtitleRequest, clientID string) (core.StreamInfo, error) {
	const label = "Created from the audio"
	var extract func(context.Context) (string, func(), error)
	if s.o.AudioSource != nil {
		revision, read := s.o.AudioSource(user, title, clientID)
		if read == nil {
			return core.StreamInfo{}, errors.New("play the title, then ask for subtitles")
		}
		if request.Revision != "" && request.Revision != revision {
			return core.StreamInfo{}, core.ErrNotAvailable
		}
		request.Revision, extract = revision, read
	} else if s.o.Audio != nil {
		extract = func(ctx context.Context) (string, func(), error) { return s.o.Audio(ctx, user, title) }
	}
	if extract == nil || s.o.Transcribe == nil {
		return core.StreamInfo{}, errors.New("speech-to-text is not set up")
	}
	g := s.gates()
	if !g.SpeechReady || !g.SpeechToText {
		return core.StreamInfo{}, core.ErrNotAvailable
	}
	if _, ok := s.o.Subtitles.GeneratedText(title, request.Language, label, request.fileID()); ok {
		return s.o.Subtitles.StoreText(title, request.Language, label, "", request.fileID())
	}
	wav, cleanup, err := extract(ctx)
	if err != nil {
		return core.StreamInfo{}, err
	}
	if cleanup != nil {
		defer cleanup()
	}
	text, err := s.o.Transcribe(ctx, wav, request.Language)
	if err != nil {
		return core.StreamInfo{}, err
	}
	return s.o.Subtitles.StoreText(title, request.Language, label, text, request.fileID())
}

type overviewSource struct {
	lang string
	text overviewDoc
	path string
}

// Overview returns cached copy and schedules a bounded background translation
// on a detail miss. A library row only reads the cache.
func (s *Service) Overview(_ context.Context, title *core.Title, lang string, detail bool) (summary, tagline string, ok bool) {
	src, doc, hit, err := s.lookupOverview(title, lang)
	if err != nil {
		return "", "", false
	}
	if hit {
		return doc.Summary, doc.Tagline, true
	}
	if detail {
		s.startOverview(src)
	}
	return "", "", false
}

func (s *Service) startOverview(src overviewSource) {
	j := &s.jobs
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.ctx.Err() != nil || len(j.overviews) >= maxTranslationJobs || j.overviews[src.path] {
		return
	}
	j.overviews[src.path] = true
	j.wg.Go(func() {
		defer func() {
			j.mu.Lock()
			delete(j.overviews, src.path)
			j.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(j.ctx, 2*time.Minute)
		defer cancel()
		if _, hit := src.cached(); !hit {
			_, _ = s.writeOverview(ctx, src)
		}
	})
}

// Queue translates one title for an admin and surfaces any error.
func (s *Service) Queue(ctx context.Context, title *core.Title, lang string) (overviewDoc, error) {
	src, doc, hit, err := s.lookupOverview(title, lang)
	if err != nil || hit {
		return doc, err
	}
	return s.writeOverview(ctx, src)
}

func (s *Service) lookupOverview(title *core.Title, lang string) (overviewSource, overviewDoc, bool, error) {
	if s == nil || title == nil {
		return overviewSource{}, overviewDoc{}, false, errors.New("missing title")
	}
	g := s.gates()
	if !g.OverviewTranslate {
		return overviewSource{}, overviewDoc{}, false, errors.New("turn on description translation first")
	}
	if !g.TextReady || s.o.Translate == nil {
		return overviewSource{}, overviewDoc{}, false, errors.New("connect a language model first")
	}
	lang = langtag.Normalize(lang)
	if lang == "" {
		return overviewSource{}, overviewDoc{}, false, errors.New("use a language code such as fr")
	}
	text := overviewDoc{Summary: strings.TrimSpace(title.Summary), Tagline: strings.TrimSpace(title.Tagline)}
	if text.Summary == "" && text.Tagline == "" {
		return overviewSource{}, overviewDoc{}, false, errors.New("this title has no overview or tagline to translate")
	}
	if (text.Summary == "" || lang == langtag.Normalize(title.SummaryLanguage)) &&
		(text.Tagline == "" || lang == langtag.Normalize(title.TaglineLanguage)) {
		return overviewSource{}, overviewDoc{}, false, errors.New("that title is already in this language")
	}
	if s.o.Dir == "" {
		return overviewSource{}, overviewDoc{}, false, errors.New("translation cache unavailable")
	}
	input, _ := json.Marshal(text)
	digest := sha256.Sum256(input)
	// Each source revision has its own destination. An older completion
	// cannot overwrite the translation of a newer revision.
	src := overviewSource{lang: lang, text: text,
		path: filepath.Join(s.o.Dir, fmt.Sprintf("%d.%s.%x.json", title.Key, lang, digest))}
	doc, hit := src.cached()
	return src, doc, hit, nil
}

var errOverviewReply = errors.New("language model did not return a translation")

func (s *Service) writeOverview(ctx context.Context, src overviewSource) (overviewDoc, error) {
	in, _ := json.Marshal(src.text)
	system := "You translate catalogue descriptions. Reply with JSON {\"overview\":\"\",\"tagline\":\"\"} only. Do not add facts. Keep people's names. If a field is empty, return it empty."
	user := fmt.Sprintf("Translate into %s.\n%s", src.lang, in)
	var doc overviewDoc
	for range 2 {
		raw, err := s.o.Translate(ctx, system, user)
		if err != nil {
			return overviewDoc{}, errOverviewReply
		}
		var parsed struct {
			Overview string `json:"overview"`
			Tagline  string `json:"tagline"`
			Summary  string `json:"summary"`
		}
		if json.Unmarshal(extractJSON(raw), &parsed) != nil {
			continue
		}
		doc = overviewDoc{}
		if src.text.Summary != "" {
			doc.Summary = clip(parsed.Overview, 8000)
			if doc.Summary == "" {
				doc.Summary = clip(parsed.Summary, 8000)
			}
		}
		if src.text.Tagline != "" {
			doc.Tagline = clip(parsed.Tagline, 500)
		}
		if src.complete(doc) {
			if err := writeJSON(src.path, doc, 0o755, 0o644); err != nil {
				return overviewDoc{}, errors.New("translation cache unavailable")
			}
			return doc, nil
		}
	}
	return overviewDoc{}, errOverviewReply
}

func (src overviewSource) complete(doc overviewDoc) bool {
	return (src.text.Summary != "") == (strings.TrimSpace(doc.Summary) != "") &&
		(src.text.Tagline != "") == (strings.TrimSpace(doc.Tagline) != "")
}

func (src overviewSource) cached() (overviewDoc, bool) {
	b, err := os.ReadFile(src.path)
	if err != nil || len(b) == 0 || len(b) > 64<<10 {
		return overviewDoc{}, false
	}
	var doc overviewDoc
	if json.Unmarshal(b, &doc) != nil || !src.complete(doc) {
		return overviewDoc{}, false
	}
	return doc, true
}

func translateCues(ctx context.Context, tr func(context.Context, string, string) (string, error), cues []subtitles.Cue, from, to string) ([]subtitles.Cue, error) {
	const batch = 40
	out := append([]subtitles.Cue(nil), cues...)
	system := "You translate subtitle cue text. The user message contains a JSON array of strings. Reply with a JSON array of the same length and order. Do not add timestamps, numbers, or commentary. Leave a line unchanged when it is only a sound effect."
	for i := 0; i < len(cues); i += batch {
		j := i + batch
		if j > len(cues) {
			j = len(cues)
		}
		lines := make([]string, j-i)
		for k := i; k < j; k++ {
			lines[k-i] = cues[k].Text
		}
		payload, _ := json.Marshal(lines)
		user := fmt.Sprintf("Translate into %s. Source language: %s.\n%s", to, from, payload)
		var parsed []string
		var replyErr error
		for range 2 {
			raw, err := tr(ctx, system, user)
			if err != nil {
				return nil, err
			}
			parsed, replyErr = decodeCueReply(raw, len(lines))
			if replyErr == nil {
				break
			}
		}
		if replyErr != nil {
			return nil, replyErr
		}
		for k, line := range parsed {
			out[i+k].Text = line
		}
	}
	return out, nil
}

func decodeCueReply(raw string, want int) ([]string, error) {
	data := extractJSON(raw)
	var lines []string
	if err := json.Unmarshal(data, &lines); err != nil {
		var wrapped struct {
			Lines []string `json:"lines"`
		}
		if err := json.Unmarshal(data, &wrapped); err != nil {
			return nil, errors.New("the language model did not return subtitle lines")
		}
		lines = wrapped.Lines
	}
	if len(lines) != want {
		return nil, fmt.Errorf("translation returned %d lines, want %d", len(lines), want)
	}
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
		if lines[i] == "" {
			return nil, errors.New("the language model left subtitle lines blank")
		}
	}
	return lines, nil
}

func extractJSON(s string) []byte {
	out := llm.ExtractJSON(s)
	if out == "" {
		return []byte(strings.TrimSpace(s))
	}
	return []byte(out)
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return textclip.Bytes(s, n)
	}
	return s
}
