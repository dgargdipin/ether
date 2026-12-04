package artwork

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"
)

// A DNS resolver that answers 127.0.0.1 for a blocked image host sends every
// poster fetch back to this server. The host must show as failing, with the
// loopback address named, until a fetch from it succeeds again.
func TestFailingHostsReportsLoopbackDialUntilRecovery(t *testing.T) {
	now := time.Date(2026, 12, 3, 7, 0, 0, 0, time.UTC)
	im := NewImages(ImagesOptions{Dir: t.TempDir(), Now: func() time.Time { return now }})
	defer im.Close()
	ctx := context.Background()
	refused := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443}, Err: errors.New("connect: connection refused")}

	im.noteHost(ctx, "image.tmdb.org", fetchResult{status: http.StatusOK})
	if got := im.FailingHosts(); len(got) != 0 {
		t.Fatalf("healthy host listed: %+v", got)
	}
	for range 3 {
		im.noteHost(ctx, "image.tmdb.org", fetchResult{err: refused})
	}
	got := im.FailingHosts()
	if len(got) != 1 || got[0].Host != "image.tmdb.org" || got[0].Failures != 3 || got[0].Loopback != "127.0.0.1" {
		t.Fatalf("failing host = %+v, want image.tmdb.org with 3 failures to 127.0.0.1", got)
	}

	// A 404 is an answer: the host is reachable even if that image is gone.
	im.noteHost(ctx, "image.tmdb.org", fetchResult{status: http.StatusNotFound, permanent: true, err: ErrNotFound})
	if got := im.FailingHosts(); len(got) != 0 {
		t.Fatalf("host still failing after it answered: %+v", got)
	}
}

func TestFailingHostsIgnoresPausesCancelsAndOldFailures(t *testing.T) {
	now := time.Date(2026, 12, 3, 7, 0, 0, 0, time.UTC)
	im := NewImages(ImagesOptions{Dir: t.TempDir(), Now: func() time.Time { return now }})
	defer im.Close()
	ctx := context.Background()

	im.noteHost(ctx, "a.example", fetchResult{hostPaused: true, err: errors.New("paused")})
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	im.noteHost(cancelled, "b.example", fetchResult{err: context.Canceled})
	if got := im.FailingHosts(); len(got) != 0 {
		t.Fatalf("pause or abandoned fetch counted as a failure: %+v", got)
	}

	im.noteHost(ctx, "c.example", fetchResult{err: errors.New("dial tcp: i/o timeout")})
	if got := im.FailingHosts(); len(got) != 1 || got[0].Loopback != "" {
		t.Fatalf("timeout = %+v, want one failing host without a loopback address", got)
	}
	now = now.Add(hostFailingWindow + time.Minute)
	if got := im.FailingHosts(); len(got) != 0 {
		t.Fatalf("failure older than the window still listed: %+v", got)
	}
}

func TestLoopbackDial(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv6loopback, Port: 443}, Err: errors.New("refused")}, "::1"},
		{&net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4zero, Port: 443}, Err: errors.New("refused")}, "0.0.0.0"},
		{&net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(185, 93, 2, 245), Port: 443}, Err: errors.New("timeout")}, ""},
		{errors.New("no such host"), ""},
	} {
		if got := loopbackDial(tc.err); got != tc.want {
			t.Errorf("loopbackDial(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}
