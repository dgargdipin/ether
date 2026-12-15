package playbackbuffer

const (
	tsH264 = 0x1b
	tsAAC  = 0x0f // ADTS AAC
)

// SupportsMPEGTSCodecs checks whether the buffer can inspect the selected
// codecs. Empty codec names denote absent tracks.
func SupportsMPEGTSCodecs(video, audio string) bool {
	return (video == "" || video == "h264") && (audio == "" || audio == "aac")
}
