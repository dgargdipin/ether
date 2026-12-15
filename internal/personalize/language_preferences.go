package personalize

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
)

func preferredLanguageKey(code string) string {
	if normalized := langtag.Normalize(code); normalized != "" {
		return normalized
	}
	// Keep accepting every code the preference editor previously allowed.
	return strings.ToLower(strings.TrimSpace(code))
}

func preferredLanguages(overrides []core.TasteOverride) []string {
	codes := []string{}
	seen := map[string]bool{}
	for _, override := range overrides {
		if override.Kind == preferredLanguageKind {
			key := preferredLanguageKey(override.Value)
			if !seen[key] {
				codes = append(codes, override.Value)
				seen[key] = true
			}
		}
	}
	return codes
}

func preferredLanguageSet(overrides []core.TasteOverride) map[string]bool {
	var set map[string]bool
	for _, code := range preferredLanguages(overrides) {
		if set == nil {
			set = make(map[string]bool)
		}
		set[preferredLanguageKey(code)] = true
	}
	return set
}

func (e *Engine) PreferredLanguages(ctx context.Context, userID int64) ([]string, error) {
	overrides, err := e.store.overrides(ctx, userID)
	if err != nil {
		return nil, err
	}
	return preferredLanguages(overrides), nil
}

// SetPreferredLanguages saves equal-weight preferences and queues the normal
// model rebuild. The serving path reads the resulting scores from the model.
func (e *Engine) SetPreferredLanguages(ctx context.Context, user *core.User, codes []string) ([]string, error) {
	ve := &ValidationError{}
	if len(codes) > 250 {
		ve.add("languages", "Choose up to 250 languages")
		return nil, ve
	}
	var overrides []core.TasteOverride
	seen := map[string]bool{}
	for i, code := range codes {
		code = strings.ToLower(strings.TrimSpace(code))
		if len(code) < 2 || len(code) > 3 || strings.ContainsFunc(code, func(r rune) bool { return r < 'a' || r > 'z' }) {
			ve.add(fmt.Sprintf("languages[%d]", i), "Choose a language")
			continue
		}
		key := preferredLanguageKey(code)
		if !seen[key] {
			seen[key] = true
			overrides = append(overrides, core.TasteOverride{Kind: preferredLanguageKind, Value: code, Weight: 1})
		}
	}
	if err := ve.orNil(); err != nil {
		return nil, err
	}
	if err := e.store.replaceOverrides(ctx, user.ID, overrides, e.now(), true); err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.users[user.ID] = *user
	e.mu.Unlock()
	e.requestModel(user.ID, true)
	go e.notify("overrides:" + strconv.FormatInt(user.ID, 10))
	return preferredLanguages(overrides), nil
}
