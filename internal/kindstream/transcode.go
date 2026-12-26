package kindstream

import (
	"context"
)

// OpenFunc opens one kindstream ByteSource. It is the leaf-level opener a
// resolver hands to the transcode bridge: called lazily, once per open, with
// the session's context so cancellation and stream-limit accounting apply.
type OpenFunc func(ctx context.Context) (ByteSource, error)
