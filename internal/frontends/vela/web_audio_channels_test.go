package vela

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// The codecs are the ones a Chromium browser declares: Opus and FLAC must not
// take over once AAC is limited to stereo.
func TestVelaWebConvertsSurroundForItsSpeakers(t *testing.T) {
	i := newCapHarness().i
	const lg = "Mozilla/5.0 (Web0S; Linux/SmartTV) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/94.0.4606.128 Safari/537.36 WebAppManager"
	for _, tc := range []struct {
		name, client, source string
		channels             int
		codec                string
		want                 int
		copied               bool
		userAgent            string
	}{
		{"web, 5.1", `"device":{"platform":"web"}`, "eac3", 6, "aac", 2, false, ""},
		{"web, 7.1", `"device":{"platform":"web"}`, "truehd", 8, "aac", 2, false, ""},
		{"web, unknown count", `"device":{"platform":"web"},"audioOutput":{"maxChannels":0}`, "truehd", 8, "aac", 2, false, ""},
		{"web, six speakers", `"device":{"platform":"web"},"audioOutput":{"maxChannels":6}`, "truehd", 8, "aac", 6, false, ""},
		{"web, surround AAC in the file", `"device":{"platform":"web"}`, "aac", 6, "aac", 0, true, ""},
		{"LG TV", `"device":{"platform":"web"}`, "truehd", 8, "aac", 8, false, lg},
		{"LG TV, stated count", `"device":{"platform":"web"},"audioOutput":{"maxChannels":2}`, "truehd", 8, "aac", 2, false, lg},
		{"android", `"device":{"platform":"android"}`, "truehd", 8, "aac", 8, false, ""},
		{"android, stated count", `"device":{"platform":"android"},"audioOutput":{"maxChannels":2}`, "truehd", 8, "aac", 8, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c client
			if err := json.Unmarshal([]byte(`{"mse":true,"containers":["mp4","webm"],"videoCodecs":["h264"],"audioCodecs":["aac","opus","flac","mp3","vorbis","pcm"],`+tc.client+`}`), &c); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("POST", "/", nil)
			r.Header.Set("User-Agent", tc.userAgent)
			result, err := i.clientCapabilities(r, nil, c)
			if err != nil {
				t.Fatal(err)
			}
			media := frontend.MediaInfo{Container: "mkv", Streams: []frontend.StreamInfo{
				{Type: "video", Index: 0, Codec: "h264", Width: 1920, Height: 1080},
				{Type: "audio", Index: 1, Codec: tc.source, Channels: tc.channels},
			}}
			d := frontend.DecideTranscode(media, result.Client, frontend.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}, frontend.TranscodePolicy{})
			if !d.VideoCopy || d.AudioCopy != tc.copied || d.AudioCodec != tc.codec || (!tc.copied && d.AudioChannels != tc.want) {
				t.Fatalf("got %s copy=%v %dch, want %s copy=%v %dch (%s)", d.AudioCodec, d.AudioCopy, d.AudioChannels, tc.codec, tc.copied, tc.want, d.Reason)
			}
		})
	}
}
