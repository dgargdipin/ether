package frontend

import (
	"context"
	"net/http"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

type catalogueViewerAdmissionKey struct{}
type catalogueViewerReleaseKey struct{}

// WithCatalogueViewerAdmission installs the listener's admission policy.
// Protocol middleware calls it after authenticating the viewer.
func WithCatalogueViewerAdmission(ctx context.Context, acquire func(context.Context, int64) (func(), error)) context.Context {
	return context.WithValue(ctx, catalogueViewerAdmissionKey{}, acquire)
}

// ServeCatalogueViewer holds the viewer's admission for the request. While
// the request waits on a plugin or provider to publish (core.DuringPublicationWait),
// the admission is given back and taken again before the request reads what
// was published, so one slow open never holds the viewer's other pages.
func ServeCatalogueViewer(w http.ResponseWriter, r *http.Request, viewerID int64, next http.Handler) {
	if acquire, ok := r.Context().Value(catalogueViewerAdmissionKey{}).(func(context.Context, int64) (func(), error)); ok {
		release, err := acquire(r.Context(), viewerID)
		if err != nil {
			w.Header().Set("Retry-After", "1")
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return
		}
		a := &viewerAdmission{release: release}
		defer a.end()
		r = r.WithContext(a.context(r.Context(), viewerID, acquire))
	}
	next.ServeHTTP(w, r)
}

// AdmitCatalogueViewer gives work that can outlive its request an admission of
// its own, under the same limits. ctx is the work's, with the request's values.
// The request must have given its admission back (ReleaseCatalogueViewer), or
// the two would wait for each other.
func AdmitCatalogueViewer(ctx context.Context, viewerID int64) (context.Context, func(), error) {
	ctx = core.WithoutPublicationWaitScope(ctx)
	acquire, ok := ctx.Value(catalogueViewerAdmissionKey{}).(func(context.Context, int64) (func(), error))
	if !ok {
		return ctx, func() {}, nil
	}
	release, err := acquire(ctx, viewerID)
	if err != nil {
		return ctx, func() {}, err
	}
	a := &viewerAdmission{release: release}
	return a.context(ctx, viewerID, acquire), a.end, nil
}

// viewerAdmission is one request's hold on its viewer's admission.
type viewerAdmission struct {
	mu      sync.Mutex
	release func()
	ended   bool
}

// context lets the holder give a back early, and gives it back by itself during
// a publication wait.
func (a *viewerAdmission) context(holder context.Context, viewerID int64, acquire func(context.Context, int64) (func(), error)) context.Context {
	ctx := context.WithValue(holder, catalogueViewerReleaseKey{}, a.end)
	return core.WithPublicationWaitScope(ctx, func(wait func() error) error {
		if !a.yield() {
			return wait()
		}
		perftrace.CataloguePhase(holder, "publication_wait")
		err := wait()
		if cerr := holder.Err(); cerr != nil {
			return cerr
		}
		again, aerr := acquire(holder, viewerID)
		if aerr != nil {
			return aerr
		}
		a.resume(again)
		perftrace.CataloguePhase(holder, "handler")
		return err
	})
}

// yield gives the admission back for a wait. It reports false when the
// request holds none.
func (a *viewerAdmission) yield() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.release == nil {
		return false
	}
	a.release()
	a.release = nil
	return true
}

func (a *viewerAdmission) resume(release func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ended {
		release()
		return
	}
	a.release = release
}

// end gives the admission back for the rest of the request.
func (a *viewerAdmission) end() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ended = true
	if a.release != nil {
		a.release()
		a.release = nil
	}
}

// ReleaseCatalogueViewer ends request admission after the viewer and scope
// have been resolved, before waiting on a separately admitted Home worker.
func ReleaseCatalogueViewer(ctx context.Context) {
	if release, ok := ctx.Value(catalogueViewerReleaseKey{}).(func()); ok {
		release()
	}
}
