package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/mediux"
)

type mediuxAuthFixture struct {
	MediUXService
	calls int
}

func (s *mediuxAuthFixture) BeginRemote(ctx context.Context) (context.Context, func(), error) {
	return ctx, func() {}, nil
}

func (s *mediuxAuthFixture) Preview(_ context.Context, _ int64, _ MediUXPreviewRequest) (any, error) {
	s.calls++
	return nil, mediux.AmbiguousError{Types: []mediux.Kind{mediux.Show, mediux.Boxset}}
}

func TestMediUXOwnerAuthenticationAndTypedAmbiguousInput(t *testing.T) {
	s := &mediuxAuthFixture{}
	h := &Handler{deps: Deps{MediUX: s}}
	mux := http.NewServeMux()
	h.mediuxRoutes(func(pattern string, handler http.HandlerFunc) { mux.HandleFunc(pattern, handler) })

	for _, access := range []Access{{}, {OwnerID: 7}, {Owner: true, OwnerID: 7, OwnerAPIScope: "read"}} {
		r := httptest.NewRequest(http.MethodPost, "/api/artwork/mediux/preview", strings.NewReader(`{"input":"2"}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, withAccess(r, access))
		if w.Code != http.StatusForbidden || s.calls != 0 {
			t.Fatalf("restricted access reached preview: %d (%d calls)", w.Code, s.calls)
		}
	}

	r := httptest.NewRequest(http.MethodPost, "/api/artwork/mediux/preview", strings.NewReader(`{"input":"2"}`))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, withAccess(r, Access{Owner: true, OwnerID: 7}))
	if w.Code != http.StatusConflict || s.calls != 1 ||
		!strings.Contains(w.Body.String(), `"setTypes":["show","boxset"]`) {
		t.Fatalf("ambiguous input response %d: %s", w.Code, w.Body.String())
	}
}
