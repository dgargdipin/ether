package adapters

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/pluginitems"
)

var (
	sceneWord       = regexp.MustCompile(`[\pL\pN]+`)
	sceneYear       = regexp.MustCompile(`^(?:19|20)[0-9]{2}$`)
	sceneFormatWord = regexp.MustCompile(`(?i)^(?:[0-9]{3,4}p|mp4|mkv|avi|web|dl|webrip|h26[45]|x26[45]|hevc|av1|aac|hdr|uhd)$`)
	sceneFileWord   = regexp.MustCompile(`(?i)^(?:mp4|mkv|avi)$`)
	sceneShortTag   = regexp.MustCompile(`^[A-Z]{3}$`)
	sceneGroup      = regexp.MustCompile(`-[A-Za-z0-9]+$`)
)

func sceneWords(text string) []string {
	return sceneWord.FindAllString(strings.ToLower(text), -1)
}

// sceneNameMatches accepts an optional site name or abbreviation ahead of
// both ordered title components. A date in the filename must agree with the
// known date, but a complete title can establish identity without a date.
func sceneNameMatches(item core.KindItem, name string) bool {
	performer, scene, ok := strings.Cut(item.Title, ",")
	personWords, titleWords := sceneWords(performer), sceneWords(scene)
	if !ok || len(personWords) == 0 || len(titleWords) == 0 || strings.Contains(scene, ",") {
		return false
	}
	want := append(personWords, titleWords...)
	matches := sceneWord.FindAllStringIndex(name, -1)
	words := sceneWords(name)
	date := time.Unix(item.Released, 0).UTC()
	year := item.Year
	if item.Released > 0 {
		year = date.Year()
	}
	for start := 0; start <= 6 && start+len(want) <= len(words); start++ {
		end := start + len(want)
		if !slices.Equal(words[start:end], want) || !sceneVideoSuffix(name[matches[end-1][1]:]) {
			continue
		}
		for i, word := range words[:start] {
			if !sceneYear.MatchString(word) {
				continue
			}
			releaseYear, _ := strconv.Atoi(word)
			if year > 0 && releaseYear != year {
				return false
			}
			if i+2 < start && len(words[i+1]) <= 2 && len(words[i+2]) <= 2 {
				month, monthErr := strconv.Atoi(words[i+1])
				day, dayErr := strconv.Atoi(words[i+2])
				if monthErr == nil && dayErr == nil &&
					(item.Released <= 0 || month != int(date.Month()) || day != date.Day()) {
					return false
				}
			}
		}
		return true
	}
	return false
}

func sceneVideoSuffix(suffix string) bool {
	suffix = strings.TrimSpace(suffix)
	if suffix == "" {
		return true
	}
	words := sceneWord.FindAllString(sceneGroup.ReplaceAllString(suffix, ""), -1)
	if len(words) == 0 {
		return false
	}
	for i, word := range words {
		if sceneFormatWord.MatchString(word) {
			continue
		}
		if !sceneShortTag.MatchString(word) || i+1 == len(words) || !sceneFileWord.MatchString(words[i+1]) {
			return false
		}
	}
	return true
}

// recoverSceneCandidates is limited to a plugin's explicit scene-date
// rejection and the opaque Usenet references that search supplied to that
// plugin. It never recovers a specifically picked source or a multi-part item.
func (r *KindResolver) recoverSceneCandidates(ctx context.Context, rec pluginitems.KindRecord, item core.KindItem, part *int, state *resolveSearchState, rejection *kindDecisionError) []core.PlayableSource {
	if rejection.playbackReason != core.PlaybackRejectionSceneDateMismatch || part != nil || !item.Playable ||
		len(core.ExtractKindItemPartsFromItem(item)) > 0 || r.pluginNZBs == nil || r.mgr == nil ||
		ResolveKindMediaClass(rec.Decl, rec.Decl.Present) != core.MediaClassVideo {
		return nil
	}
	plugin, err := r.mgr.Get(ctx, rec.PluginID)
	if err != nil || plugin.Manifest.EffectiveEther().Permissions.Sources != "acquire" {
		return nil
	}
	state.mu.Lock()
	var candidates []core.SourceCandidate
	for _, c := range state.searchCandidates {
		if c.NZBRef != "" && sceneNameMatches(item, c.Title) {
			candidates = append(candidates, c)
		}
	}
	state.mu.Unlock()
	slices.SortFunc(candidates, func(a, b core.SourceCandidate) int {
		score := func(c core.SourceCandidate) int {
			if c.Score != nil {
				return *c.Score
			}
			return 0
		}
		return cmp.Or(cmp.Compare(score(b), score(a)), cmp.Compare(a.NZBRef, b.NZBRef))
	})
	duration := extractItemDuration(item, rec.Decl).Seconds()
	var sources []core.PlayableSource
	for _, c := range candidates {
		sources = append(sources, core.PlayableSource{
			ID: fmt.Sprintf("scene:%s", c.NZBRef), Label: c.Title, Pattern: kindstream.PatternRelease,
			MIME: "video/mp4", DurationSec: duration, DurationToleranceSec: max(60, duration/10),
			Release: &core.ReleaseHint{Candidate: &c},
		})
	}
	return sources
}
