package sessions

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type offerRevisionPlayback struct{ *localRevisionPlayback }

func (p *offerRevisionPlayback) PrepareSurface(ctx context.Context, viewer *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	if exact && release != "local:test" {
		return nil, core.ErrNotAvailable
	}
	ps, err := p.fakePlayback.Prepare(ctx, viewer, key, caps)
	if err == nil {
		ps.Source = p.source
		ps.Resolution = &core.Resolution{Release: core.Release{ID: "local:test"}}
		ps.Info = core.MediaInfo{Container: "mp4", Duration: 10 * time.Minute}
	}
	return ps, err
}
