package mediabrowser

import "slices"

// Jellyfin Android 2.7.3 counts non-external DTOs to find an Embed track
// in Media3's currentTracks. Media3 1.8 orders these groups by renderer:
// video, muxed audio, subtitle renditions, then optional ID3 metadata.
// The HLS master supplies one video group and at most one muxed audio
// group. The app restarts the transcode for audio changes, so all original
// audio choices retain their source indexes.
func jellyfinAndroidHLSStreams(streams []any, muxedAudio bool) []any {
	lastIndex, firstRendition := -1, -1
	for _, raw := range streams {
		stream := raw.(map[string]any)
		index := stream["Index"].(int)
		// Avoid unbounded padding for a malformed probe.
		if index < 0 || index > len(streams)+1024 {
			return streams
		}
		lastIndex = max(lastIndex, index)
		if stream["DeliveryMethod"] == "Hls" && (firstRendition < 0 || index < firstRendition) {
			firstRendition = index
		}
	}
	if firstRendition < 0 {
		return streams
	}
	ordered := make([]any, lastIndex+1)
	for _, raw := range streams {
		index := raw.(map[string]any)["Index"].(int)
		if ordered[index] != nil {
			return streams
		}
		ordered[index] = raw
	}
	// The app also uses every Index as a list offset, including when
	// switching subtitles or restarting with a different audio index.
	for index, raw := range ordered {
		if raw == nil {
			ordered[index] = map[string]any{"Index": index, "Type": "Data", "IsExternal": false}
		}
	}
	groupsBeforeText := 1
	if muxedAudio {
		groupsBeforeText++
	}
	// Reserve one slot for each A/V group before the first rendition. Use
	// source A/V entries first, then gaps left by omitted container data.
	var groupSlots []int
	for index := 0; index < firstRendition && len(groupSlots) < groupsBeforeText; index++ {
		stream := ordered[index].(map[string]any)
		if stream["Type"] == "Video" || stream["Type"] == "Audio" {
			groupSlots = append(groupSlots, index)
		}
	}
	for index := 0; index < firstRendition && len(groupSlots) < groupsBeforeText; index++ {
		if ordered[index].(map[string]any)["Type"] == "Data" {
			groupSlots = append(groupSlots, index)
		}
	}
	if len(groupSlots) < groupsBeforeText {
		// The source index precedes the A/V group it would have to follow.
		// Keep standard HLS delivery, including the manifest defaults.
		return ordered
	}
	for index, raw := range ordered {
		stream := raw.(map[string]any)
		if stream["DeliveryMethod"] == "Hls" {
			stream["DeliveryMethod"] = "Embed"
			stream["IsExternal"] = false
			continue
		}
		stream["IsExternal"] = !slices.Contains(groupSlots, index)
	}
	return ordered
}
