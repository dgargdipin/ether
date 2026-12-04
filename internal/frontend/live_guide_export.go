package frontend

import (
	"context"
	"time"
)

// LiveGuideExporter reads the complete authorized lineup and guide window in
// one operation. Channels and equal-start programmes follow lineup order.
type LiveGuideExporter interface {
	ExportGuide(context.Context, *Viewer, Device, time.Time, time.Time) ([]LiveChannel, []LiveProgramme, error)
}

// GuideArtworkSigner binds a signer to an authenticated viewer. The caller
// supplies only artwork already authorized by LiveGuideExporter for that
// viewer. Serving a sealed URL still rechecks current artwork policy.
type GuideArtworkSigner interface {
	PrepareGuideArtwork(context.Context, string, int64) (func(ImageGrantRequest) (string, error), error)
}
