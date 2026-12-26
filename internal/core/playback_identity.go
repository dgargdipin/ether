package core

import "context"

type playbackIdentityCheckKey struct{}

// WithPlaybackIdentityCheck lets candidate validation apply the same identity
// rules as playback before it spends time checking the media. A nil payload
// checks release metadata alone.
func WithPlaybackIdentityCheck(ctx context.Context, check func(context.Context, *Title, Release, []byte) error) context.Context {
	return context.WithValue(ctx, playbackIdentityCheckKey{}, check)
}

func HasPlaybackIdentityCheck(ctx context.Context) bool {
	return ctx.Value(playbackIdentityCheckKey{}) != nil
}

func CheckPlaybackIdentity(ctx context.Context, title *Title, rel Release, payload []byte) error {
	check, _ := ctx.Value(playbackIdentityCheckKey{}).(func(context.Context, *Title, Release, []byte) error)
	if check == nil || title == nil || IsOwnerPinnedRelease(ctx, rel.ID) {
		return nil
	}
	return check(ctx, title, rel, payload)
}
