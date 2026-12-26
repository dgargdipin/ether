package transcode

import "testing"

func TestLargePicturesWaitInShortQueues(t *testing.T) {
	for _, tc := range []struct {
		width, height               int
		live                        bool
		reading, assembled, encoder int
	}{
		{3840, 2160, false, 4, 2, 3},
		{3840, 2160, true, 4, 0, 3},
		{1920, 1080, false, 8, 8, 8},
		{1920, 1088, true, 8, 0, 8},
		{1280, 720, false, 8, 8, 8},
	} {
		f := RawFormat{Width: tc.width, Height: tc.height, FPSNum: 30, FPSDen: 1}
		reading, assembled := decoderLookahead(f, tc.live)
		if encoder := encoderLookahead(f); reading != tc.reading || assembled != tc.assembled || encoder != tc.encoder {
			t.Errorf("%dx%d live=%v: decoder %d and %d, encoder %d, want %d, %d and %d", tc.width, tc.height, tc.live, reading, assembled, encoder, tc.reading, tc.assembled, tc.encoder)
		}
	}
}
