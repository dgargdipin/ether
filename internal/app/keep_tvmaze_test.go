package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/core"
)

type keepTransport func(*http.Request) (*http.Response, error)

func (f keepTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestKeepTVmaze(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := tvmazeHTTP
		defer func() { tvmazeHTTP = old }()
		offline := errors.New("offline")
		release := make(chan struct{})
		tvmazeHTTP = &http.Client{Transport: keepTransport(func(r *http.Request) (*http.Response, error) {
			if core.KeepWork(r.Context()) {
				<-release
				return nil, offline
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(raisingDionTVmaze))}, nil
		})}
		var v tvmazeVerification
		verify := func(ctx context.Context) error {
			return v.verify(ctx, "https://fixture.invalid", 335985, 93392, "tt7826108", nil)
		}
		keep := core.WithKeptBackground(t.Context())
		play := core.WithExplicitPlay(t.Context())
		keepResult := make(chan error, 1)
		go func() { keepResult <- verify(keep) }()
		synctest.Wait()
		done := false
		go func() { done = verify(play) == nil }()
		synctest.Wait()
		if !done {
			t.Error("Play joined Keep's TVmaze lookup")
		}
		close(release)
		synctest.Wait()
		if err := <-keepResult; !errors.Is(err, offline) {
			t.Fatalf("Keep failure = %v", err)
		}
		if err := verify(play); err != nil {
			t.Errorf("inherited Keep failure: %v", err)
		}
	})
}

func TestKeepNoTVDBFallback(t *testing.T) {
	var v tvmazeVerification
	src := &officialTVDBFixture{configured: true, ids: core.IDs{TVDB: 335985, TMDB: 93392}}
	err := v.verify(core.WithKeptBackground(t.Context()), "https://fixture.invalid", 335985, 93392, "", src)
	if err == nil || src.lookups != 0 {
		t.Fatal("Keep started official lookup", err)
	}
}
