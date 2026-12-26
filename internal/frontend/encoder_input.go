package frontend

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// ReservePlaybackEncoderInput reserves a producer scope on the exact playback
// source. Backends without scoped encoder input keep their existing behavior.
func ReservePlaybackEncoderInput(ctx context.Context, playback Playback, playID string) (core.EncoderInputLease, error) {
	inputs, ok := playback.(core.PlaybackEncoderInputs)
	if !ok {
		return nil, nil
	}
	owned, ok := playback.(core.OwnedSourcePlayback)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	source, ok := owned.SourceRetirement(playID)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return inputs.ReserveEncoderInput(ctx, playID, source)
}
