package personalize

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// The Console preview reads availability as the apps do. Without it every
// stored release of every candidate is judged while the owner waits.
func TestPreviewReadsPublishedAvailability(t *testing.T) {
	asked, published := 0, 0
	h := newHarness(t, func(o *Options) {
		o.AppPageRows = func(ctx context.Context, _ *core.User, _ core.PageKey, _ core.HubContext, _ int) ([]core.HomeRow, bool, error) {
			asked++
			if core.PublishedAvailability(ctx) {
				published++
			}
			return nil, false, nil
		}
	})
	for _, viewer := range []*core.User{nil, {ID: 9, Username: "away"}} {
		if _, err := h.e.PreviewPage(context.Background(), viewer, core.PageHome, core.PagePreviewRequest{At: testNow}); err != nil {
			t.Fatal(err)
		}
	}
	if asked != 2 || published != asked {
		t.Fatalf("%d of %d previews read the published availability", published, asked)
	}
}
