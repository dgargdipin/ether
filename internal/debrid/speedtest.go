package debrid

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/speedtest"
)

type playbackSpeedSample struct {
	at time.Time
	id string
	p  Payload
}

func (e *entry) rememberSpeedSample(at time.Time, id string, p Payload) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p.Provider == e.config().ID && !p.IsDirect() && !p.IsPluginProvider() && !at.Before(e.lastSpeedSample.at) {
		e.lastSpeedSample = playbackSpeedSample{at: at, id: id, p: p}
	}
}

// SpeedTest reads one range from a previously played file through the
// existing CDN transport and admission gate. It never adds a torrent.
func (e *Engine) SpeedTest(ctx context.Context, id string, playback bool, expected ...config.DebridProvider) speedtest.Result {
	r := speedtest.Result{Status: "unavailable", SpareOnly: playback}
	account := e.svc.entryByID(id)
	if account == nil || (len(expected) > 0 && account.config() != expected[0]) {
		return r
	}
	if account.blocked(e.now()) != nil {
		r.Status = "paused"
		return r
	}
	account.mu.Lock()
	sample := account.lastSpeedSample
	account.mu.Unlock()
	if sample.at.IsZero() || e.now().Sub(sample.at) > 7*24*time.Hour {
		r.Status = "no_recent_file"
		return r
	}

	p := sample.p
	// Reuse the active file's current link and connection budget, if it
	// still represents the same file on the same account.
	e.mu.Lock()
	f := e.files[sample.id]
	e.mu.Unlock()
	if f != nil {
		current, _ := f.payload()
		if current.Provider != id || current.InfoHash != p.InfoHash || current.fileTag() != p.fileTag() {
			f = nil
		} else {
			p = current
		}
	}
	if p.URL == "" || !e.svc.safeProviderPayloadLinks(p) || (!p.Expires.IsZero() && p.Expires.Before(e.now().Add(speedtest.Duration))) {
		if !account.sem.tryAcquire(0) {
			r.Status, r.SpareOnly = "busy", true
			return r
		}
		refresh, cancel := context.WithTimeout(ctx, 4*time.Second)
		dl, err := account.link(refresh, p.handle())
		if err == nil || refresh.Err() == nil {
			e.svc.observe(account, err)
		}
		cancel()
		account.release()
		if err != nil {
			if errors.Is(err, ErrGone) || errors.Is(err, ErrBlocked) {
				r.Status = "no_recent_file"
			}
			return r
		}
		p.URL, p.OnReplayEdge, p.Redirectable = dl.URL, false, dl.redirectable
		p.TorBoxTokenHost = dl.torBoxTokenHost
		e.svc.attestProviderLink(account.p, &p)
	}

	start := time.Now()
	deadline := start.Add(speedtest.Duration)
	test, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	// Finalization and playback preemption claim this flag once.
	var stopped atomic.Bool
	stopForPlayback := context.CancelFunc(func() {
		if !stopped.Swap(true) {
			cancel()
		}
	})
	if f != nil {
		r.SpareOnly = r.SpareOnly || f.playback.Load() > 0 || len(f.conns) > 0
		if _, loaded := e.speedChecks.LoadOrStore(f.conns, stopForPlayback); loaded {
			r.Status, r.SpareOnly = "busy", true
			return r
		}
		defer e.speedChecks.Delete(f.conns)
		select {
		case f.conns <- struct{}{}:
			defer func() { <-f.conns }()
		default:
			r.Status, r.SpareOnly = "busy", true
			return r
		}
	}
	reserve := 0
	if r.SpareOnly {
		reserve = 1
	}
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	admitted := make(map[string]bool)
	admit := func(raw string) bool {
		addr := dialAddr(raw)
		if addr == "" {
			return false
		}
		if e.checkMediaPause(id, raw) != nil || e.backoff.down(urlHost(raw)) {
			r.Status = "paused"
			return false
		}
		if admitted[addr] {
			return true
		}
		release, spare := e.gate.trySpeedTest(addr, stopForPlayback, reserve)
		r.SpareOnly = r.SpareOnly || spare
		if release == nil {
			r.Status = "busy"
			return false
		}
		releases = append(releases, release)
		admitted[addr] = true
		return true
	}
	if !admit(p.URL) {
		return r
	}
	client := *e.hc
	redirectPolicy := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if p.OnReplayEdge || len(via) > 3 {
			return http.ErrUseLastResponse
		}
		if req.URL.User != nil || (req.URL.Scheme != "https" && req.URL.Scheme != "http") ||
			(via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https") {
			return http.ErrUseLastResponse
		}
		if redirectPolicy != nil {
			if err := redirectPolicy(req, via); err != nil {
				return err
			}
		}
		if !admit(req.URL.String()) {
			return http.ErrUseLastResponse
		}
		// A signed playback URL can appear as Go's default Referer.
		req.Header.Del("Referer")
		return nil
	}
	test = e.providerMediaContext(test, id, p.URL)
	test = e.svc.withProviderLinkDNS(test, p, p.URL)
	test = context.WithValue(test, speedDialKey{}, true)
	test = context.WithValue(test, fetchModeKey{}, fetchSpeedProbe)

	var traceMu sync.Mutex
	opened := make(map[net.Conn]struct{})
	test = httptrace.WithClientTrace(test, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if !info.Reused {
				traceMu.Lock()
				opened[info.Conn] = struct{}{}
				traceMu.Unlock()
			}
		},
	})
	fileSize := p.streamSize()
	from, to, size := p.wireRange(fileSize/8, fileSize-1)
	resp, _, err := e.send(test, &client, p.URL, from, to, nil)
	var bytes int64
	var readers int
	var hostThrottle *torBoxHostThrottle
	switch {
	case err != nil:
		if errors.Is(err, errSpeedDialBusy) {
			r.Status, r.SpareOnly = "busy", true
		} else if errors.As(err, &hostThrottle) {
			r.Status, r.Refused = "paused", 1
		} else if isConnRefused(err) {
			r.Refused = 1
		}
	case resp.StatusCode == http.StatusPartialContent && checkContentRange(resp.Header.Get("Content-Range"), from, to, size) == nil:
		want := to - from + 1
		if resp.ContentLength < 0 || resp.ContentLength == want {
			bytes, err = io.Copy(io.Discard, io.LimitReader(resp.Body, want+1))
			if (err == nil && bytes == want) ||
				(bytes <= want && speedtest.ReachedDeadline(test, deadline, err)) {
				r.Status = "ok"
				// Only the final range response can supply sample bytes.
				readers = 1
			}
		}
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable:
		wait := retryAfter(resp.Header.Get("Retry-After"))
		if resp.StatusCode == http.StatusTooManyRequests {
			r.Refused = 1
			e.reduceHostCap(resp.Request.URL.String())
		}
		if wait > 0 || resp.StatusCode == http.StatusTooManyRequests {
			e.recordMediaPause(id, resp.Request.URL.String(), resp.StatusCode, wait)
			r.Status = "paused"
		}
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		r.Status = "no_recent_file"
	}
	if resp != nil {
		resp.Body.Close()
	}
	e.discardRange(test, bytes)
	e.logRangeTraffic(test, fetchSpeedProbe)
	elapsed := time.Since(start)
	traceMu.Lock()
	r.Opened = len(opened)
	traceMu.Unlock()
	if stopped.Swap(true) {
		r.Status, r.SpareOnly = "busy", true
		r.Seconds = elapsed.Seconds()
		return r
	}
	if ctx.Err() != nil && r.Status == "ok" {
		r.Status = "unavailable"
	}
	r.FinishTransfer(r.Status, bytes, elapsed, readers)
	return r
}
