package images

import (
	"context"
	"crypto/sha256"
	"testing"
)

// A noted Digest answers only for the very slice a cache handed out: equal
// bytes elsewhere, or part of the slice, are hashed again.
func TestNotedDigestAnswersOnlyForTheSameBytes(t *testing.T) {
	data := []byte("cached image bytes, shared by every request")
	d := NewDigest(data)
	if d.Sum() != sha256.Sum256(data) {
		t.Fatal("Sum differs from sha256")
	}
	for _, ct := range []string{"image/jpeg", "image/png", "image/jpeg"} {
		if got, want := d.ETag(ct), ETag(data, ct); got != want {
			t.Fatalf("ETag(%s) = %s, want %s", ct, got, want)
		}
	}

	plain := context.Background()
	NoteDigest(plain, d)
	if TracksDigests(plain) || DigestOf(plain, data) != nil {
		t.Fatal("noted without TrackCachePolicy")
	}

	ctx := TrackCachePolicy(context.Background())
	if !TracksDigests(ctx) {
		t.Fatal("TrackCachePolicy does not track digests")
	}
	NoteDigest(ctx, d)
	NoteDigest(ctx, NewDigest(nil))
	if DigestOf(ctx, data) != d {
		t.Fatal("the noted slice is not found")
	}
	same := append([]byte(nil), data...)
	for name, b := range map[string][]byte{"copy": same, "prefix": data[:len(data)-1], "suffix": data[1:], "empty": nil} {
		if DigestOf(ctx, b) != nil {
			t.Fatalf("%s matched the noted digest", name)
		}
	}
	if SumFor(ctx, data) != sha256.Sum256(data) || SumFor(ctx, same) != sha256.Sum256(same) {
		t.Fatal("SumFor differs from sha256")
	}
	if ETagFor(ctx, data, "image/webp") != ETag(data, "image/webp") || ETagFor(ctx, same, "image/png") != ETag(same, "image/png") {
		t.Fatal("ETagFor differs from ETag")
	}
	same[0] ^= 1
	if SumFor(ctx, same) == d.Sum() || ETagFor(ctx, same, "image/jpeg") == d.ETag("image/jpeg") {
		t.Fatal("different bytes got the noted digest")
	}
	// A request keeps only its latest notes.
	for i := range maxNotedDigests {
		NoteDigest(ctx, NewDigest([]byte{byte(i)}))
	}
	if DigestOf(ctx, data) != nil {
		t.Fatal("the oldest note was kept past the bound")
	}
}
