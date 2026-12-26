package debrid

import (
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/lru"
)

const (
	maxAdaptiveSpan = 64 << 20
	spanSampleTTL   = 5 * time.Minute
	// On fast edges the request overhead is small even if the local
	// connection can transfer a whole small range even faster.
	minAdaptiveStartup = 250 * time.Millisecond
)

type hostSpanSample struct {
	at       time.Time
	startup  float64 // seconds to the first media byte, after connection admission
	bodyRate float64 // bytes per second after the first byte
	clip     int64   // longest range the host served, 0 if it never cut one short
}

type hostSpans struct {
	mu    sync.Mutex
	hosts *lru.Cache[string, hostSpanSample]
}

func (s *hostSpans) record(host string, now time.Time, startup, transfer time.Duration, bytes int64) {
	if startup <= 0 || transfer <= 0 || bytes < defaultBlockSize {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hosts == nil {
		s.hosts = lru.New(lru.Options[string, hostSpanSample]{MaxEntries: 256})
	}
	host = strings.ToLower(host)
	prev, ok := s.hosts.Get(host)
	fresh := ok && now.Sub(prev.at) < spanSampleTTL
	first := !fresh || prev.bodyRate == 0
	next := hostSpanSample{
		at: now, startup: ewma(prev.startup, startup.Seconds(), first),
		bodyRate: ewma(prev.bodyRate, float64(bytes)/transfer.Seconds(), first),
	}
	if fresh {
		next.clip = prev.clip
	}
	s.hosts.Add(host, next)
}

// clip records that host answered a longer range with only bytes of it.
// Its span stays within that until the sample expires.
func (s *hostSpans) clip(host string, now time.Time, bytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if bytes <= 0 || host == "" {
		return
	}
	if s.hosts == nil {
		s.hosts = lru.New(lru.Options[string, hostSpanSample]{MaxEntries: 256})
	}
	host = strings.ToLower(host)
	sample, ok := s.hosts.Get(host)
	if !ok || now.Sub(sample.at) >= spanSampleTTL {
		sample = hostSpanSample{at: now}
	}
	if sample.clip == 0 || bytes < sample.clip {
		sample.clip = bytes
		s.hosts.Add(host, sample)
	}
}

func (s *hostSpans) span(host string, now time.Time, base int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hosts == nil {
		return base
	}
	sample, ok := s.hosts.Get(strings.ToLower(host))
	if !ok || now.Sub(sample.at) >= spanSampleTTL || sample.startup < minAdaptiveStartup.Seconds() {
		return base
	}
	// Aim to spend at least as long transferring the body as waiting for
	// it. Step through sizes to avoid jitter from small timing changes.
	target := sample.startup * sample.bodyRate
	span := int64(defaultMaxRunBytes)
	for span < maxAdaptiveSpan && target > float64(span) {
		span *= 2
	}
	if sample.clip > 0 {
		// Within what the host served and the plain limit, so a span never
		// meets a second clip.
		span = min(span, sample.clip, defaultMaxRunBytes)
	}
	return max(base, span)
}

func (f *remoteFile) readAheadSpan(maxRun int64) int64 {
	base := min(maxRun, freshRunBlocks)
	f.mu.Lock()
	host := urlHost(f.pl.URL)
	if f.spanHost != "" && f.spanGen == f.gen {
		host = f.spanHost
	}
	f.mu.Unlock()
	return min(f.e.spanLimit(maxRun), f.e.spans.span(host, f.e.now(), base*f.e.block)/f.e.block)
}

// limitLargeRun applies a learned short-range limit even on a fast host.
func (f *remoteFile) limitLargeRun(blocks int64) int64 {
	f.mu.Lock()
	host := urlHost(f.pl.URL)
	if f.spanHost != "" && f.spanGen == f.gen {
		host = f.spanHost
	}
	f.mu.Unlock()
	spans := &f.e.spans
	spans.mu.Lock()
	defer spans.mu.Unlock()
	if spans.hosts != nil {
		if sample, ok := spans.hosts.Get(strings.ToLower(host)); ok && sample.clip > 0 && f.e.now().Sub(sample.at) < spanSampleTTL {
			blocks = min(blocks, max(1, sample.clip/f.e.block))
		}
	}
	return blocks
}
