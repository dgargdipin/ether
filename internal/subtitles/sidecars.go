package subtitles

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// explicitSelections is shared by detail, release and manually requested
// listings. Uploads coexist with manually picked tracks of the same language.
func explicitSelections(all []indexedSelection) (manual, uploads map[string]selection) {
	manual, uploads = make(map[string]selection), make(map[string]selection)
	for _, e := range all {
		switch e.sig {
		case manualSig:
			manual[e.lang] = e.sel
		case uploadSig:
			uploads[e.lang] = e.sel
		}
	}
	return manual, uploads
}

type automaticSidecar func(lang string) (selection, bool)

// mergeSidecars applies viewer coverage before selecting automatic tracks,
// then assigns source indexes to distinct tracks from all admitted sources.
func mergeSidecars(ctx context.Context, user *core.User, existing, source []core.StreamInfo, all []indexedSelection, pref Preferences, automatic automaticSidecar) ([]core.StreamInfo, error) {
	manual, uploads := explicitSelections(all)
	var candidates []core.StreamInfo
	if automatic != nil {
		for _, lang := range missingForPreferences(user, slices.Concat(existing, source), pref) {
			if err := ctx.Err(); err != nil {
				return core.MergeSidecars(existing, source, candidates), err
			}
			if sel, ok := manual[lang]; ok {
				candidates = append(candidates, sidecarStream(0, sel.languageOr(lang), sel))
				delete(manual, lang)
			} else if sel, ok := automatic(lang); ok {
				candidates = append(candidates, sidecarStream(0, sel.languageOr(lang), sel))
			}
		}
	}
	for _, lang := range sortedLanguages(manual) {
		candidates = append(candidates, sidecarStream(0, manual[lang].languageOr(lang), manual[lang]))
	}
	for _, lang := range sortedLanguages(uploads) {
		candidates = append(candidates, sidecarStream(0, uploads[lang].languageOr(lang), uploads[lang]))
	}
	return core.MergeSidecars(existing, source, candidates), nil
}

// MergeCachedSidecars also admits cached explicit tracks without a configured
// provider. An unbound detail surface may use the newest automatic match.
func (s *Service) MergeCachedSidecars(ctx context.Context, title *core.Title, user *core.User, existing, source []core.StreamInfo, pref Preferences) []core.StreamInfo {
	if s == nil || title == nil {
		return core.MergeSidecars(existing, source)
	}
	enabled := s.Enabled()
	all := s.readTitleSelections(title.Key, !enabled)
	var automatic automaticSidecar
	if enabled {
		newest := map[string]selection{}
		for _, e := range all {
			if e.sig == manualSig || e.sig == uploadSig {
				continue
			}
			if e.sel.Preference != prefSig(pref) && !((e.sel.Preference == "" || e.sel.Preference == prefSig(Preferences{})) && selectionSatisfies(e.sel, pref)) {
				continue
			}
			if cur, ok := newest[e.lang]; !ok || e.sel.At.After(cur.At) {
				newest[e.lang] = e.sel
			}
		}
		automatic = func(lang string) (selection, bool) {
			sel, ok := newest[lang]
			return sel, ok
		}
	}
	out, _ := mergeSidecars(ctx, user, existing, source, all, pref, automatic)
	return out
}

// MergeReleaseSidecars admits automatic tracks cached for the specified release
// and hash. Explicit tracks are independent of the provider and release.
func (s *Service) MergeReleaseSidecars(ctx context.Context, title *core.Title, user *core.User, existing, source []core.StreamInfo, release, hash string, pref Preferences) ([]core.StreamInfo, error) {
	if s == nil || title == nil {
		return core.MergeSidecars(existing, source), nil
	}
	var automatic automaticSidecar
	if s.Enabled() {
		cacheRelease := subtitleCacheRelease(release, hash)
		automatic = func(lang string) (selection, bool) {
			sel, ok := s.loadSelection(title, lang, cacheRelease, pref)
			return sel, ok && (sel.Preference == prefSig(pref) || selectionSatisfies(sel, pref))
		}
	}
	return mergeSidecars(ctx, user, existing, source, s.readTitleSelections(title.Key, true), pref, automatic)
}
