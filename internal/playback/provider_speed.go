package playback

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/speedtest"
)

type throughputSample struct {
	key      core.RatingKey
	protocol string
	release  string
	speedtest.Observation
}

func (m *Manager) observeThroughput(key core.RatingKey, protocol, release string, at time.Time, readBps, mediaBps float64) {
	if protocol != core.ProtocolUsenet && protocol != core.ProtocolTorrent && protocol != core.ProtocolHTTP {
		return
	}
	m.throughputMu.Lock()
	defer m.throughputMu.Unlock()
	set := &m.throughputSamples
	for i, previous := range *set {
		if previous.key == key && previous.protocol == protocol && previous.release == release {
			if at.Before(previous.At) {
				return
			}
			*set = slices.Delete(*set, i, i+1)
			break
		}
	}
	const maxSamples = 32
	if len(*set) == maxSamples {
		*set = slices.Delete(*set, 0, 1)
	}
	*set = append(*set, throughputSample{
		key:      key,
		protocol: protocol,
		release:  release,
		Observation: speedtest.Observation{
			At:            at,
			SourceReadBps: int64(readBps),
			MediaBps:      int64(mediaBps),
		},
	})
}

// playbackDeliveryRelease keeps the resolved identity and adds the account
// actually delivering it. An open source can switch accounts after preparation.
func playbackDeliveryRelease(res *core.Resolution, src core.MediaSource) core.Release {
	r := res.Release
	if r.Protocol != core.ProtocolTorrent {
		return r
	}
	if observed, ok := src.(interface{ PlaybackProvider() string }); ok {
		r.PlaybackProvider = observed.PlaybackProvider()
	} else if payload, err := debrid.DecodePayload(res.NZB); err == nil {
		r.PlaybackProvider = payload.Provider
	}
	return r
}

func (m *Manager) rememberedSourceSlow(ctx context.Context, key core.RatingKey, release core.Release) bool {
	if history, ok := m.deps.Resolver.(interface {
		PlaybackSourceWasSlow(context.Context, core.RatingKey, core.Release) bool
	}); ok {
		return history.PlaybackSourceWasSlow(ctx, key, release)
	}
	return false
}

// ProviderSpeedEvidence reuses the playback rate estimator's bounded window
// of recent titles. The median is a recent-playback baseline for the console.
func (m *Manager) ProviderSpeedEvidence() (typicalMbps float64, usenet []speedtest.Observation) {
	if m == nil {
		return 0, nil
	}
	m.throughputMu.Lock()
	defer m.throughputMu.Unlock()
	var rates []int64
	torrentTitles := make(map[core.RatingKey]bool)
	now := m.now()
	for _, sample := range slices.Backward(m.throughputSamples) {
		age := now.Sub(sample.At)
		switch sample.protocol {
		case core.ProtocolTorrent:
			if age <= 24*time.Hour && !torrentTitles[sample.key] {
				rates = append(rates, sample.MediaBps)
				torrentTitles[sample.key] = true
			}
		case core.ProtocolUsenet:
			if age <= 24*time.Hour {
				rates = append(rates, sample.MediaBps)
			}
			if age <= time.Hour {
				usenet = append(usenet, sample.Observation)
			}
		}
	}
	slices.Reverse(usenet)
	if len(rates) > 0 {
		slices.Sort(rates)
		n := len(rates)
		typicalMbps = (float64(rates[(n-1)/2]) + float64(rates[n/2])) * 4 / 1e6
	}
	return
}

type playbackDeliveryVerdict struct {
	mu       sync.Mutex
	at       time.Time
	provider string
	slow     bool
}

// Confirmed fast observations often recur on every speed tick. Write once
// per state and account, and refresh a sustained slow verdict periodically.
func (g *generation) observePlaybackSpeed(observer core.PlaybackSourceSpeedObserver, title core.RatingKey, now time.Time, slow bool) {
	release := playbackDeliveryRelease(g.res, g.src)
	verdict := &g.deliveryVerdict
	verdict.mu.Lock()
	defer verdict.mu.Unlock()
	same := !verdict.at.IsZero() && verdict.slow == slow && verdict.provider == release.PlaybackProvider
	if same && (!slow || now.Sub(verdict.at) < 15*time.Minute) {
		return
	}
	verdict.at = now
	verdict.provider = release.PlaybackProvider
	verdict.slow = slow
	if slow {
		observer.ObserveSlowPlaybackSource(title, release)
	} else {
		observer.ObserveRecoveredPlaybackSource(title, release)
	}
}
