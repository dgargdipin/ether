package resolver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestConsoleTitleBlockQueuesScopedSwitches(t *testing.T) {
	title := matrixTitle()
	s := New(&fakeIndexer{}, fakeHealth{}, openTestDB(t), testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	wakes := 0
	handler := s.ConsoleHandler(ConsoleDeps{
		Catalog: fakeCatalog{titles: map[core.RatingKey]*core.Title{title.Key: title}},
		TitleBlockSwitchNodes: func(context.Context) ([]string, error) {
			return []string{"local", "peer"}, nil
		},
		WakeTitleBlockSwitches: func() { wakes++ },
	})
	put := func(body string) {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/title-blocks/"+title.Key.String(), strings.NewReader(body)))
		if response.Code != http.StatusNoContent || response.Body.Len() != 0 {
			t.Fatalf("title block status %d, body %s", response.Code, response.Body.String())
		}
	}
	take := func(node string) []TitleBlockSwitch {
		t.Helper()
		jobs, err := s.TakeTitleBlockSwitches(t.Context(), node, 2)
		if err != nil {
			t.Fatal(err)
		}
		return jobs
	}

	put(`{"releaseId":"shared","blocked":true}`)
	if wakes != 1 || !s.titleReleaseBlocked(title.Key, "shared") {
		t.Fatalf("block did not persist and wake the worker: wakes=%d", wakes)
	}
	if local := take("local"); len(local) != 1 || local[0] != (TitleBlockSwitch{TitleKey: title.Key, ReleaseID: "shared"}) {
		t.Fatalf("unexpected local switch jobs: %+v", local)
	}
	if local := take("local"); len(local) != 0 {
		t.Fatalf("claimed local switch was dispatched again: %+v", local)
	}

	put(`{"releaseId":"shared","blocked":false}`)
	if wakes != 1 || s.titleReleaseBlocked(title.Key, "shared") {
		t.Fatalf("unblock changed worker wakes or left the block in place: wakes=%d", wakes)
	}
	if peer := take("peer"); len(peer) != 0 {
		t.Fatalf("unblock left pending peer switch jobs: %+v", peer)
	}
}
