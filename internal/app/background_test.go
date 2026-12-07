package app

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestAppCloseJoinsLibraryCollage(t *testing.T) {
	var a App
	started := make(chan struct{})
	finished := make(chan struct{})
	a.closers = append(a.closers, func() {
		select {
		case <-finished:
		default:
			t.Error("component closed before background work finished")
		}
	})
	surface := &surfaceExperience{
		background: &a.background,
		posters: func(ctx context.Context, _ core.MediaType, _ int) ([]core.Title, error) {
			close(started)
			<-ctx.Done()
			close(finished)
			return nil, ctx.Err()
		},
	}
	surface.startCollage("movies", "1", 1, core.TypeMovie, core.Viewer{}, core.Device{}, collageArt{})

	<-started
	a.Close()
	if a.background.start(func(context.Context) {}) {
		t.Fatal("closed app admitted background work")
	}
}
