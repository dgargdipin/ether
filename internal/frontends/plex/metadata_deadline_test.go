package plex

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPublicationWaitAfterRequestCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	handler := boundedMetadataReads(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := core.DuringPublicationWait(r.Context(), func() error {
			cancel()
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("first wait = %v, want cancellation", err)
		}
		err = core.DuringPublicationWait(r.Context(), func() error {
			t.Error("canceled request entered a second wait")
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("second wait = %v, want cancellation", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/library/metadata/123/children", nil))
	if w.Code != http.StatusNoContent {
		t.Errorf("status = %d, want %d", w.Code, http.StatusNoContent)
	}
}
