package frontend

// HideEstimatedAudioTracks reports whether the audio rows would present
// release-level hints as container track identities. An anonymous, single
// codec placeholder is useful for client compatibility. Language and track
// order require a probe, so a guessed track list stays off the wire.
func HideEstimatedAudioTracks(info MediaInfo) bool {
	if !info.Estimated {
		return false
	}
	seenAudio := false
	for _, stream := range info.Streams {
		if stream.Type != "audio" {
			continue
		}
		if seenAudio || stream.Language != "" || stream.ImplicitLanguage != "" || stream.Title != "" {
			return true
		}
		seenAudio = true
	}
	return false
}
