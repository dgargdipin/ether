package personalize

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type layoutErrCollections struct {
	errs map[string]error
}

func (l *layoutErrCollections) LayoutRow(_ context.Context, _ *core.User, _ core.HubContext, id string) (*core.CollectionRow, error) {
	if err, ok := l.errs[id]; ok {
		return nil, err
	}
	return nil, core.ErrNotFound
}

func TestDisabledLayoutCollectionDoesNotLogUnavailable(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cols := &layoutErrCollections{
		errs: map[string]error{
			"289": core.ErrNotFound,
			"288": context.DeadlineExceeded,
		},
	}
	h := newHarness(t, func(o *Options) {
		o.Collections = cols
		o.Logger = logger
	})
	ctx := context.Background()
	mustSavePage(t, h.e, rpage(core.PageHome,
		prow(KindCollectionPrefix+"289", core.PlacementPinned, 1),
		prow(KindCollectionPrefix+"288", core.PlacementPinned, 2)))
	u := core.User{ID: 1, IsOwner: true}
	h.rebuild(u)
	if _, err := h.e.HomeHubsFor(ctx, &u, hubContext(testNow, core.DeviceDesktop), 12); err != nil {
		t.Fatal(err)
	}
	if idle := h.e.BackgroundIdle(); idle != nil {
		<-idle
	}
	logs := buf.String()
	if strings.Contains(logs, "id=289") {
		t.Fatalf("disabled/missing collection ErrNotFound should not log unavailable: %s", logs)
	}
	if !strings.Contains(logs, "id=288") {
		t.Fatalf("transient LayoutRow error should still log at debug: %s", logs)
	}
}
