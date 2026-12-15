package subtitles

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
)

// StoreText saves subtitle text the server produced (a translation or a
// transcript) and remembers it as the viewer's pick for that language.
// A later call with the same title, language and file ID returns the cached
// track and does not rewrite it. It never contacts a provider.
func (s *Service) StoreText(title *core.Title, lang, label, text string, fileID int64) (core.StreamInfo, error) {
	return s.storeGeneratedPick(title, lang, label, text, fileID, nil)
}

// StoreTranslation remembers a generated pick and the cached source it depended on.
func (s *Service) StoreTranslation(title *core.Title, lang, label, text string, fileID int64, input *TranslationSourceBinding) (core.StreamInfo, error) {
	return s.storeGeneratedPick(title, lang, label, text, fileID, input)
}

func (s *Service) storeGeneratedPick(title *core.Title, lang, label, text string, fileID int64, input *TranslationSourceBinding) (core.StreamInfo, error) {
	st, err := s.cacheGeneratedText(title, lang, label, text, fileID, input)
	if err != nil {
		return core.StreamInfo{}, err
	}
	lang = st.Language
	sel := selection{ID: cacheID(title, lang, fileID), FileID: fileID, Language: lang, Release: label, At: s.now().UTC()}
	p := s.manualPath(title.Key, lang)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return core.StreamInfo{}, err
	}
	b, err := json.Marshal(sel)
	if err != nil {
		return core.StreamInfo{}, err
	}
	s.pickMu.Lock()
	defer s.pickMu.Unlock()
	if input != nil && !s.translationSourceCurrent(input) {
		return core.StreamInfo{}, core.ErrNotAvailable
	}
	err = s.writeIndexFile(p, b)
	return st, err
}

// GeneratedText looks up a generated track by its exact language and cache ID.
func (s *Service) GeneratedText(title *core.Title, lang, label string, fileID int64) (core.StreamInfo, bool) {
	lang = langtag.Normalize(lang)
	if s == nil || title == nil || s.dir == "" || lang == "" {
		return core.StreamInfo{}, false
	}
	id := cacheID(title, lang, fileID)
	if !s.cached(id, "srt") || !s.cached(id, "vtt") {
		return core.StreamInfo{}, false
	}
	return generatedStream(id, lang, label), true
}

// CacheGeneratedText writes both formats without changing any viewer's selection.
func (s *Service) CacheGeneratedText(title *core.Title, lang, label, text string, fileID int64) (core.StreamInfo, error) {
	return s.cacheGeneratedText(title, lang, label, text, fileID, nil)
}

func (s *Service) cacheGeneratedText(title *core.Title, lang, label, text string, fileID int64, input *TranslationSourceBinding) (core.StreamInfo, error) {
	if title == nil || s == nil || s.dir == "" {
		return core.StreamInfo{}, fmt.Errorf("subtitle cache unavailable")
	}
	lang = langtag.Normalize(lang)
	if lang == "" {
		return core.StreamInfo{}, fmt.Errorf("subtitle language is required")
	}
	if fileID == 0 {
		return core.StreamInfo{}, fmt.Errorf("subtitle file id is required")
	}
	id := cacheID(title, lang, fileID)
	if !(s.cached(id, "srt") && s.cached(id, "vtt")) {
		srt, vtt, err := NormalizeLang([]byte(text), lang)
		if err != nil {
			return core.StreamInfo{}, err
		}
		if err := os.MkdirAll(s.dir, 0o755); err != nil {
			return core.StreamInfo{}, err
		}
		meta, _ := json.Marshal(map[string]any{
			"titleKey": title.Key.String(), "fileId": fileID, "language": lang,
			"release": label, "fetchedAt": s.now().UTC(), "generated": true, "translationSource": input,
		})
		for _, w := range []struct{ name, data string }{
			{id + ".json", string(meta)},
			{id + ".vtt", vtt},
			{id + ".srt", srt},
		} {
			if err := writeFileAtomic(filepath.Join(s.dir, w.name), []byte(w.data)); err != nil {
				return core.StreamInfo{}, err
			}
		}
	}
	return generatedStream(id, lang, label), nil
}

func generatedStream(id, lang, label string) core.StreamInfo {
	return core.StreamInfo{Type: "subtitle", Codec: "srt", Language: lang, Title: label, External: true, ExternalURL: URLPrefix + id}
}

// StreamByFileID returns a generated or picked sidecar already on disk.
// It does not download anything.
func (s *Service) StreamByFileID(title *core.Title, fileID int64) (core.StreamInfo, bool) {
	if s == nil || title == nil || s.dir == "" || fileID == 0 {
		return core.StreamInfo{}, false
	}
	for _, e := range s.titleSelections(title.Key) {
		if e.sel.FileID == fileID {
			return sidecarStream(0, e.sel.languageOr(e.lang), e.sel), true
		}
	}
	return core.StreamInfo{}, false
}

// SourceText selects a full cached subtitle and reads its effective cues.
func (s *Service) SourceText(key core.RatingKey, except string) (lang, text string, ok bool) {
	lang, text, input := s.TranslationSource(context.Background(), key, except, "")
	return lang, text, input != nil
}

// TranslationSourceBinding ties a generated subtitle to the indexed track and
// effective subtitle text used to produce it.
type TranslationSourceBinding struct {
	Index, ID, Release string
	Digest             [32]byte
}

func (s *Service) TranslationSource(ctx context.Context, key core.RatingKey, except, source string) (lang, text string, input *TranslationSourceBinding) {
	if s == nil || s.dir == "" {
		return "", "", nil
	}
	var candidates []TranslationCandidate
	var selected *TranslationSourceBinding
	for _, e := range s.titleSelections(key) {
		st := sidecarStream(0, e.sel.languageOr(e.lang), e.sel)
		candidates = append(candidates, TranslationCandidate{Stream: st, Read: func(context.Context) string {
			text := s.EffectiveSourceText(st.ExternalURL, source)
			selected = &TranslationSourceBinding{
				Index: fmt.Sprintf("%d.%s.%s.json", key, e.lang, e.sig),
				ID:    e.sel.ID, Release: source, Digest: sha256.Sum256([]byte(text)),
			}
			return text
		}})
	}
	lang, text, ok := SelectTranslationSource(ctx, candidates, except, "")
	if !ok {
		return "", "", nil
	}
	return lang, text, selected
}

func (s *Service) translationSourceCurrent(input *TranslationSourceBinding) bool {
	if _, ok := parseIndexFileKey(input.Index); !ok || filepath.Base(input.Index) != input.Index {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(s.dir, "index", input.Index))
	var sel selection
	if err != nil || json.Unmarshal(raw, &sel) != nil || sel.ID != input.ID {
		return false
	}
	text := s.EffectiveSourceText(URLPrefix+input.ID, input.Release)
	return text != "" && sha256.Sum256([]byte(text)) == input.Digest
}

func (s *Service) generatedSourceCurrent(id string) bool {
	raw, err := os.ReadFile(filepath.Join(s.dir, id+".json"))
	if err != nil {
		return true
	}
	var meta struct{ TranslationSource *TranslationSourceBinding }
	return json.Unmarshal(raw, &meta) != nil || meta.TranslationSource == nil ||
		s.translationSourceCurrent(meta.TranslationSource)
}

// EffectiveSourceText reads a cached sidecar using the playback timing rules.
func (s *Service) EffectiveSourceText(url, source string) string {
	id, ok := strings.CutPrefix(url, URLPrefix)
	if !ok || len(id) != 20 || strings.Trim(id, "0123456789abcdef") != "" {
		return ""
	}
	const max = 2 << 20
	path := filepath.Join(s.dir, id+".srt")
	st, err := os.Stat(path)
	if err != nil || st.Size() > max {
		return ""
	}
	r, _, err := s.openStoredFormat(id, "srt", source, 0)
	if err != nil {
		return ""
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil || len(b) > max {
		return ""
	}
	return string(b)
}

// ManualSidecars lists viewer-picked and uploaded tracks already on disk,
// including translations and transcriptions. No provider is required.
func (s *Service) ManualSidecars(title *core.Title, embedded []core.StreamInfo) []core.StreamInfo {
	if s == nil || title == nil || s.dir == "" {
		return nil
	}
	out, _ := mergeSidecars(context.Background(), nil, embedded, nil, s.readTitleSelections(title.Key, true), Preferences{}, nil)
	return out
}

// CachedSourceText reads original cue timings from a local sidecar. It never
// fetches an add-on URL or uses a correction made for another release.
func (s *Service) CachedSourceText(url string) []byte {
	id, ok := strings.CutPrefix(url, URLPrefix)
	if !ok || len(id) != 20 || strings.Trim(id, "0123456789abcdef") != "" {
		return nil
	}
	path := filepath.Join(s.dir, id+".srt")
	st, err := os.Stat(path)
	if err != nil || st.Size() > 2<<20 {
		return nil
	}
	b, _ := os.ReadFile(path)
	return b
}
