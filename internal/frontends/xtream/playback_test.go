package xtream

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestXtreamLiveTSRequestsMPEGTSContainer(t *testing.T) {
	host, _ := testHost(t)
	host.Capabilities = frontendtest.Capabilities{}
	lazy := &testLazy{t: t}
	host.LazyStreams = lazy
	h := mount(t, host)

	id, err := host.IDs.Compact(context.Background(), "xtream", "channel", "allowed")
	if err != nil {
		t.Fatal(err)
	}

	tsReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/xtream/live/%s/eg1_test/%d.ts", frontend.XtreamUsername("eg1_test"), id), nil)
	tsW := httptest.NewRecorder()
	h.ServeHTTP(tsW, tsReq)
	if tsW.Code != http.StatusTemporaryRedirect {
		t.Fatalf("live .ts status = %d, want 307", tsW.Code)
	}
	if !slices.Equal(lazy.got.Caps.HLSContainers, []string{"mpegts"}) {
		t.Fatalf("live .ts HLSContainers = %v, want [mpegts]", lazy.got.Caps.HLSContainers)
	}

	hlsReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/xtream/live/%s/eg1_test/%d.m3u8", frontend.XtreamUsername("eg1_test"), id), nil)
	hlsW := httptest.NewRecorder()
	h.ServeHTTP(hlsW, hlsReq)
	if hlsW.Code != http.StatusTemporaryRedirect {
		t.Fatalf("live .m3u8 status = %d, want 307", hlsW.Code)
	}
	if slices.Equal(lazy.got.Caps.HLSContainers, []string{"mpegts"}) {
		t.Fatalf("live .m3u8 unexpectedly forced mpegts-only HLSContainers: %v", lazy.got.Caps.HLSContainers)
	}
}
