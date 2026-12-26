// These helpers support offline acceptance tests across package boundaries.
// Runtime callers use the production APIs in the other files.
package collections

import (
	"time"
)

// WithLiveTTL sets how long a live collection's evaluation is reused
// (default 2m).
func WithLiveTTL(d time.Duration) Option { return func(s *Service) { s.liveTTL = d } }
