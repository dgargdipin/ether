package livetv

import (
	"cmp"
	"slices"
	"strings"
)

type programmeKey struct {
	channel string
	start   int64
}

func guideProgrammeKey(p Programme) programmeKey {
	return programmeKey{p.ChannelID, p.Start.UnixMilli()}
}

// dedupeProgrammes resolves each stored slot in feed order, keeping the
// position of its first entry. Later supplied values take precedence. An
// incompatible listing replaces the slot, so its facts cannot leak into the
// replacement or any subsequent sparse listing.
func dedupeProgrammes(ps []Programme) []Programme {
	seen := make(map[programmeKey]int, len(ps))
	out := ps[:0]
	for _, p := range ps {
		key := guideProgrammeKey(p)
		if i, ok := seen[key]; ok {
			out[i] = mergeGuideSlot(out[i], p)
			continue
		}
		seen[key] = len(out)
		out = append(out, p)
	}
	return out
}

func sameGuideIdentity(a, b Item) bool {
	conflict := func(a, b string) bool {
		a, b = strings.TrimSpace(a), strings.TrimSpace(b)
		return a != "" && b != "" && !strings.EqualFold(a, b)
	}
	if conflict(a.MediaType, b.MediaType) || conflict(a.ShowGUID, b.ShowGUID) {
		return false
	}
	if a.GUID != "" && b.GUID != "" {
		return a.GUID == b.GUID
	}
	if a.Key != 0 && b.Key != 0 {
		return a.Key == b.Key
	}
	if a.Episode > 0 && b.Episode > 0 && (a.Episode != b.Episode ||
		(a.Season != 0 && b.Season != 0 && a.Season != b.Season)) {
		return false
	}
	if conflict(a.Title, b.Title) && (a.ShowGUID == "" || a.ShowGUID != b.ShowGUID ||
		a.Episode == 0 || b.Episode == 0) {
		return false
	}
	if a.Episode == 0 || b.Episode == 0 {
		if conflict(a.EpisodeTitle, b.EpisodeTitle) {
			return false
		}
	}
	return a.Year == 0 || b.Year == 0 || a.Year == b.Year
}

func mergeGuideSlot(previous, next Programme) Programme {
	a, b := previous.Item, &next.Item
	if !sameGuideIdentity(a, *b) {
		return next
	}
	if next.End.IsZero() || (next.guideInferredStop && !previous.guideInferredStop && !previous.End.IsZero()) {
		next.End, next.guideInferredStop = previous.End, previous.guideInferredStop
		b.DurationMS = a.DurationMS
	}
	if !b.Premiere && !next.GuideRepeat {
		b.Premiere, next.GuideRepeat = a.Premiere, previous.GuideRepeat
	}
	next.xmltvFacts = mergeXMLTVFacts(previous.xmltvFacts, next.xmltvFacts)
	b.Title = cmp.Or(b.Title, a.Title)
	b.ShowTitle = cmp.Or(b.ShowTitle, a.ShowTitle)
	b.EpisodeTitle = cmp.Or(b.EpisodeTitle, a.EpisodeTitle)
	b.Summary = cmp.Or(b.Summary, a.Summary)
	b.Rating = cmp.Or(b.Rating, a.Rating)
	b.Thumb = cmp.Or(b.Thumb, a.Thumb)
	b.Art = cmp.Or(b.Art, a.Art)
	b.Key = cmp.Or(b.Key, a.Key)
	b.ShowKey = cmp.Or(b.ShowKey, a.ShowKey)
	b.GUID = cmp.Or(b.GUID, a.GUID)
	b.ShowGUID = cmp.Or(b.ShowGUID, a.ShowGUID)
	b.MediaType = cmp.Or(b.MediaType, a.MediaType)
	b.Year = cmp.Or(b.Year, a.Year)
	b.ReleasedMS = cmp.Or(b.ReleasedMS, a.ReleasedMS)
	b.DurationMS = cmp.Or(b.DurationMS, a.DurationMS)
	b.Live = b.Live || a.Live
	if b.Episode == 0 {
		b.Season, b.Episode = a.Season, a.Episode
	}
	if len(b.Genres) == 0 {
		b.Genres = a.Genres
	}
	return next
}

func mergeXMLTVFacts(previous, next *xmlProgrammeFacts) *xmlProgrammeFacts {
	if previous == nil {
		return next
	}
	if next == nil {
		return previous
	}
	out := *next
	out.Date = cmp.Or(next.Date, previous.Date)
	out.Live = cmp.Or(next.Live, previous.Live)
	if next.New == nil && next.Premiere == nil && next.PreviouslyShown == nil {
		out.New, out.Premiere, out.PreviouslyShown = previous.New, previous.Premiere, previous.PreviouslyShown
	}
	// Keep alternate raw episode-number systems in uploads. When the later
	// listing supplies coordinates, an older structured number must not
	// override a correction expressed in onscreen form on the next parse.
	var latest Item
	applyXMLTVEpisode(&latest, xmlProgramme{xmlProgrammeFacts: *next})
	for _, number := range previous.EpisodeNum {
		var older Item
		applyXMLTVEpisode(&older, xmlProgramme{xmlProgrammeFacts: xmlProgrammeFacts{EpisodeNum: []xmlEpisodeNum{number}}})
		if (latest.Episode != 0 && older.Episode != 0) || (latest.GUID != "" && older.GUID != "") ||
			slices.Contains(out.EpisodeNum, number) {
			continue
		}
		if len(out.EpisodeNum) == len(next.EpisodeNum) {
			out.EpisodeNum = slices.Clip(next.EpisodeNum)
		}
		out.EpisodeNum = append(out.EpisodeNum, number)
	}
	return &out
}
