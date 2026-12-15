package app

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type testArrDownloadSTRM struct {
	t *testing.T
}

func (f testArrDownloadSTRM) ResolveArrDownloadSTRM(_ context.Context, id string, link *url.URL) (core.Release, error) {
	f.t.Helper()
	if id != "radarr" || link.Host != "127.0.0.1:32400" || link.Query().Get("token") != "signed-link" {
		return core.Release{}, core.ErrSourceUnavailable
	}
	return core.Release{ID: "pinned", Protocol: core.ProtocolTorrent, Target: &core.ReleaseTarget{ExactFile: "movie.mkv"}}, nil
}

func TestArrOwnSTRMUsesExactGrabbedRelease(t *testing.T) {
	link, err := readArrSTRM(strings.NewReader("\ufeff#EXTM3U\n\nhttp://127.0.0.1:32400/arr-download/radarr/stream/id/0?token=signed-link\nhttp://other.local/ignored"))
	if err != nil {
		t.Fatal(err)
	}
	resolved, owned, err := resolveArrSTRM(context.Background(), testArrDownloadSTRM{t}, "radarr", link)
	if err != nil || !owned || resolved.ID != "pinned" || resolved.Target.ExactFile != "movie.mkv" {
		t.Fatalf("not the exact grabbed release: %+v %t %v", resolved, owned, err)
	}
	link.RawQuery = "token=invalid"
	if _, own, err := resolveArrSTRM(context.Background(), testArrDownloadSTRM{t}, "radarr", link); !own || err == nil {
		t.Fatal("an invalid Ether link was allowed to become an HTTP source")
	}
	if _, own, err := resolveArrSTRM(context.Background(), struct{}{}, "radarr", link); !own || err == nil {
		t.Fatal("an Ether link was allowed without the internal resolver")
	}
}
