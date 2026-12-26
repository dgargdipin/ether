package frontend

import "testing"

func TestWideCardArtworkIdentity(t *testing.T) {
	for _, kind := range []string{ImageBackdrop, ImageThumb} {
		base := Image{Kind: kind, Path: "backdrop:source", Tag: "v1", BlurHash: "old", ThumbHash: "oldth"}
		wrapped := WideCardArtwork(base)
		if wrapped.Width != 960 || wrapped.Height != 540 || wrapped.BlurHash != "" || wrapped.ThumbHash != "" {
			t.Fatalf("wrapped %s metadata: %+v", kind, wrapped)
		}
		got, ok, err := UnwrapWideCardArtwork(wrapped)
		if err != nil || !ok || !SameImage(base, got) {
			t.Fatalf("unwrap %s: got=%+v ok=%v err=%v", kind, got, ok, err)
		}
		// Wrapping again is a no-op.
		if again := WideCardArtwork(wrapped); again != wrapped {
			t.Fatalf("double wrap mutated image: %+v != %+v", again, wrapped)
		}
	}

	// Non-backdrop/thumb, empty path, and ranked artwork are no-ops.
	poster := Image{Kind: ImagePoster, Path: "poster:1", Tag: "v1"}
	if got := WideCardArtwork(poster); got != poster {
		t.Fatalf("wrapped poster unexpectedly: %+v", got)
	}
	empty := Image{Kind: ImageBackdrop}
	if got := WideCardArtwork(empty); got != empty {
		t.Fatalf("wrapped empty path unexpectedly: %+v", got)
	}
	ranked := RankedCardThumb(poster, 1)
	if got := WideCardArtwork(ranked); got != ranked {
		t.Fatalf("wrapped ranked thumb unexpectedly: %+v", got)
	}

	// Plain image unwraps as false, nil.
	plain := Image{Kind: ImageBackdrop, Path: "plain", Tag: "v1"}
	if got, ok, err := UnwrapWideCardArtwork(plain); err != nil || ok || !SameImage(plain, got) {
		t.Fatalf("plain unwrap: got=%+v ok=%v err=%v", got, ok, err)
	}

	// Malformed or nested variants are rejected.
	for _, bad := range []Image{
		{Kind: ImageBackdrop, Path: "widecard-v1:", Tag: "widecard-v1:"},
		{Kind: ImageBackdrop, Path: "widecard-v1:widecard-v1:x", Tag: "widecard-v1:widecard-v1:x"},
		{Kind: ImageBackdrop, Path: "widecard-v1:ranked-v1:1:wide:x", Tag: "widecard-v1:ranked-v1:1:wide:x"},
		{Kind: ImageBackdrop, Path: "widecard-v1:x", Tag: "v1"},
		{Kind: ImagePoster, Path: "widecard-v1:x", Tag: "widecard-v1:x"},
	} {
		if _, _, err := UnwrapWideCardArtwork(bad); err == nil {
			t.Fatalf("accepted malformed widecard variant: %+v", bad)
		}
	}
}
