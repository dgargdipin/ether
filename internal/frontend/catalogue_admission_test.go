package frontend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/sync/semaphore"

	"github.com/braedonsaunders/ether/internal/core"
)

// A request waiting on a plugin to publish gives its viewer's slot to the
// viewer's other pages and takes it back before reading (#1566).
func TestCatalogueViewerYieldsDuringPublicationWait(t *testing.T) {
	slots := semaphore.NewWeighted(1)
	acquires := 0
	ctx := WithCatalogueViewerAdmission(context.Background(), func(ctx context.Context, _ int64) (func(), error) {
		acquires++
		if err := slots.Acquire(ctx, 1); err != nil {
			return nil, err
		}
		return func() { slots.Release(1) }, nil
	})
	r := httptest.NewRequest(http.MethodGet, "/library/metadata/1/children", nil).WithContext(ctx)
	ServeCatalogueViewer(httptest.NewRecorder(), r, 7, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if slots.TryAcquire(1) {
			t.Fatal("request did not hold its viewer's slot")
		}
		err := core.DuringPublicationWait(r.Context(), func() error {
			if !slots.TryAcquire(1) {
				t.Fatal("slot held while waiting on publication")
			}
			slots.Release(1)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if slots.TryAcquire(1) {
			t.Fatal("slot not taken back before reading")
		}
		ReleaseCatalogueViewer(r.Context())
		if err := core.DuringPublicationWait(r.Context(), func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}))
	if acquires != 2 {
		t.Fatalf("acquired %d times, want the request and its return after the wait", acquires)
	}
	if !slots.TryAcquire(1) {
		t.Fatal("slot still held after the request")
	}
}
