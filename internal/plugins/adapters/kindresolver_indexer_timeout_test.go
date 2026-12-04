package adapters

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// TestKindResolverCeilingBeatsLongerIndexerTimeout proves which ceiling applies
// on the playback resolve path: the resolver's own search ceiling (30 s in
// production, shortened here) bounds an indexer even when that indexer is
// configured with a much longer request timeout.
func TestKindResolverCeilingBeatsLongerIndexerTimeout(t *testing.T) {
	const capsXML = `<?xml version="1.0" encoding="UTF-8"?><caps><searching><search available="yes" supportedParams="q"/></searching></caps>`
	searchCanceled := make(chan struct{}, 1)
	stuck := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("t") == "caps" {
			fmt.Fprint(w, capsXML)
			return
		}
		<-r.Context().Done()
		select {
		case searchCanceled <- struct{}{}:
		default:
		}
	}))
	defer stuck.Close()

	mgr := newznab.NewManager(nil, []config.Indexer{
		{ID: "slow-config", Name: "SlowConfig", URL: stuck.URL, APIKey: "k", Enabled: true, TimeoutSeconds: 120},
	}, newznab.Options{})
	defer mgr.Close()

	kr := NewKindResolver(KindResolverDeps{
		Indexer:  NewStreamSources(mgr),
		Resolver: resolver.New(NewStreamSources(mgr), nil, nil, config.Defaults(""), resolver.Options{}),
	})
	kr.streamCeiling = 300 * time.Millisecond
	defer kr.Close()

	start := time.Now()
	res, err := kr.ResolveSourcesWithResult(t.Context(), "plug.ceiling", core.SourceQuery{
		Kind:      "indexer_search",
		Query:     "Ceiling",
		TimeoutMS: 1000,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ceiling search: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("search ran %s: the resolver ceiling (300ms) must apply, not the 120s indexer timeout", elapsed)
	}
	var status core.IndexerSearchStatus
	for _, st := range res.Indexers {
		if st.IndexerID == "slow-config" {
			status = st
		}
	}
	select {
	case <-searchCanceled:
	case <-time.After(time.Second):
		t.Fatal("the resolver ceiling did not cancel the in-flight indexer request")
	}
	if status.Status != core.IndexerStatusTimedOut {
		t.Fatalf("slow-config status = %+v, want timed_out", status)
	}
}
