package core

import "context"

// ErrSampledArticlesAbsent carries a missing verdict based entirely on
// explicit absence across providers, even if the check was interrupted.
var ErrSampledArticlesAbsent error = sampledArticlesAbsent{ErrArticleMissing}

type sampledArticlesAbsent struct{ error }

func (e sampledArticlesAbsent) Unwrap() error { return e.error }

// ArticleSampleVerdict reports what the observations establish. Confirmed
// damage wins over incomplete coverage, including a canceled sample.
func ArticleSampleVerdict(ctx context.Context, planned, observed, damaged int) string {
	switch {
	case damaged > 0:
		return "sampled-damaged"
	case ctx.Err() != nil || planned == 0 || observed < planned:
		return "inconclusive"
	default:
		return "sampled-healthy"
	}
}
