package newznab

import (
	"net/url"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestUniqueSearchAttemptsPreservesDifferentWireQueries(t *testing.T) {
	client := New(config.Indexer{URL: "https://example.invalid/1/api"}, nil, Options{})
	generic := url.Values{"t": {"search"}, "q": {"Show S01"}, "cat": {"5000"}}
	tv := url.Values{"t": {"tvsearch"}, "q": {"Show S01"}, "cat": {"5000"}}
	otherCat := url.Values{"t": {"search"}, "q": {"Show S01"}, "cat": {"5030"}}
	got := client.uniqueSearchAttempts([]url.Values{generic, tv, generic, otherCat}, config.Identity{})
	if len(got) != 3 || got[0].Encode() != generic.Encode() ||
		got[1].Encode() != tv.Encode() || got[2].Encode() != otherCat.Encode() {
		t.Fatalf("distinct queries in original order: got %v", got)
	}
}
