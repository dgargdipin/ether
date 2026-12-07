package caps

import (
	"slices"
	"testing"
)

func TestRokuStereoHLSTargetNeedsDeclaredDecoder(t *testing.T) {
	for _, tc := range []struct {
		name, product, directAudio, channels string
		codecProfiles                        []CodecProfile
		want                                 []string
	}{
		{"stereo without Dolby", "Jellyfin Roku", "mp3,aac", "2", nil, []string{"mp3", "aac"}},
		{"forced conversion with codec profiles", "Jellyfin Roku", "", "2", []CodecProfile{{Type: "VideoAudio", Codec: "aac"}}, []string{"mp3", "aac"}},
		{"receiver", "Jellyfin Roku", "ac3,aac", "6", nil, []string{"ac3", "mp3"}},
		{"stereo with Dolby", "Jellyfin Roku", "ac3,aac", "2", nil, []string{"ac3", "mp3"}},
		{"no AAC evidence", "Jellyfin Roku", "mp3", "2", nil, []string{"ac3", "mp3"}},
		{"other client", "Jellyfin Android TV", "aac", "2", nil, []string{"ac3", "mp3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := DeviceProfile{
				CodecProfiles: tc.codecProfiles,
				TranscodingProfiles: []TranscodingProfile{
					{Type: "Video", Container: "ts", Protocol: "hls", AudioCodec: "AC3,mp3", MaxAudioChannels: tc.channels},
					{Type: "Video", Container: "mp4", Protocol: "hls", AudioCodec: "AC3,mp3", MaxAudioChannels: tc.channels},
					{Type: "Audio", Container: "aac", Protocol: "http", AudioCodec: "aac", MaxAudioChannels: "2"},
				},
			}
			if tc.directAudio != "" {
				profile.DirectPlayProfiles = []DirectPlayProfile{{Type: "Video", Container: "ts", AudioCodec: tc.directAudio}}
			}
			c, err := (Builder{}).Build(t.Context(), DeviceInfo{Protocol: "jellyfin", Product: tc.product}, profile, nil, "")
			if err != nil {
				t.Fatal(err)
			}
			for _, got := range c.Profiles.Transcoding[:2] {
				if !slices.Equal(got.AudioCodecs, tc.want) {
					t.Fatalf("%s audio codecs = %v, want %v", got.Containers, got.AudioCodecs, tc.want)
				}
			}
			if got := c.Profiles.Transcoding[2].AudioCodecs; !slices.Equal(got, []string{"aac"}) {
				t.Fatalf("audio-only targets changed to %v", got)
			}
		})
	}
}
