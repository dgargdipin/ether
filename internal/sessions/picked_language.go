package sessions

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/langtag"
)

// audioLanguageFit scores how well a stream answers a language pick. Any main
// track beats commentary and description; then the closest regional match wins.
// Zero means the stream is not in that language.
func audioLanguageFit(stream core.StreamInfo, lang string) int {
	if stream.Type != "audio" || stream.External || stream.ExternalURL != "" || stream.Index < 0 {
		return 0
	}
	fit := langtag.BestStreamMatchRank(lang, stream.Language, stream.Title)
	if fit > langtag.RankNoMatch && langtag.TrackRole(stream.Title, stream.Commentary, stream.VisualImpaired) == langtag.RoleMain {
		fit += langtag.RankExact
	}
	return fit
}

// pickedLanguageTrack returns the stream index of the best track in the
// language the client picked (intent.AudioLanguage), or -1 when it picked none,
// named an exact track, or the source has no track in that language. An
// estimate has no real stream indices, so nothing is picked from one.
func pickedLanguageTrack(intent frontend.PlayIntent, info core.MediaInfo) int {
	if intent.AudioLanguage == "" || info.Estimated || intent.AudioSet || intent.AudioOrdinal != nil {
		return -1
	}
	index, best := -1, 0
	for _, stream := range info.Streams {
		if fit := audioLanguageFit(stream, intent.AudioLanguage); fit > best {
			index, best = stream.Index, fit
		}
	}
	return index
}

// selectInPickedLanguage runs the viewer's track rules, then holds them to the
// language the client picked. The rules' own track stands when it fits that
// language as well as any other, so a remembered or regional preference still
// decides between two tracks of one language.
func selectInPickedLanguage(intent *frontend.PlayIntent, info core.MediaInfo, audioSet bool, rules func(core.DecideOptions, bool) (core.DecideOptions, error)) error {
	picked := -1
	if !audioSet {
		picked = pickedLanguageTrack(*intent, info)
	}
	selected, err := rules(intent.Options, audioSet)
	if err != nil {
		return err
	}
	if picked >= 0 {
		want, got := 0, 0
		for _, stream := range info.Streams {
			fit := audioLanguageFit(stream, intent.AudioLanguage)
			want = max(want, fit)
			if stream.Index == selected.AudioStream {
				got = fit
			}
		}
		if got < want {
			// Run the rules again: subtitles depend on the audio language.
			intent.Options.AudioStream, intent.AudioSet = picked, true
			if selected, err = rules(intent.Options, true); err != nil {
				return err
			}
		}
	}
	intent.Options = selected
	return nil
}
