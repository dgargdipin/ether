package trackprefs

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// AutomaticSubtitleRules uses the same scoped rules, inherited language order
// and remembered choice as SelectScoped. A nil choice means no saved selection.
func (s *Service) AutomaticSubtitleRules(ctx context.Context, user int64, key core.RatingKey, original string, scope Scope) (Rules, []string, *Choice, error) {
	r, _, err := s.ScopedRules(ctx, user, scope)
	if err != nil {
		return Rules{}, nil, nil, err
	}
	choice, found, err := s.choice(ctx, user, key, "subtitle")
	if err != nil {
		return Rules{}, nil, nil, err
	}
	r = s.sharedLanguages(ctx, user, r)
	if len(r.AudioLanguages) == 0 && s.options.ProfileLanguages != nil {
		r.AudioLanguages = canonicalLanguages(s.options.ProfileLanguages(ctx, user, key))
	}
	server := s.serverLanguage()
	understood := foreignOnlyLanguages(r, server)
	r.SubtitleLanguages = subtitleOrder(r, server, original)
	if found {
		return r, understood, &choice, nil
	}
	return r, understood, nil, nil
}

// SubtitleSearchLanguages resolves the viewer/default rules, then the profile
// and server fallback, without consulting remembered playback choices.
func (s *Service) SubtitleSearchLanguages(ctx context.Context, user int64, key core.RatingKey, scope Scope) ([]string, error) {
	r, _, err := s.ScopedRules(ctx, user, scope)
	if err != nil {
		return nil, err
	}
	if len(r.SubtitleLanguages) > 0 {
		return append([]string(nil), r.SubtitleLanguages...), nil
	}
	if s.options.ProfileLanguages != nil {
		if langs := canonicalLanguages(s.options.ProfileLanguages(ctx, user, key)); len(langs) > 0 {
			return langs, nil
		}
	}
	return canonicalLanguages([]string{s.serverLanguage()}), nil
}
