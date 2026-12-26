package playback

import (
	"context"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// plexTapHeaders opens a read-only probe handle for the ranked lead while
// the resolver continues its normal health race and source preparation.
type plexTapHeaders struct {
	mu        sync.Mutex
	lead      string
	payloads  map[string]tapHeaderPayload
	active    string
	completed string
	changed   chan struct{}
	facts     *probeCache
	stopped   bool
}

type tapHeaderPayload struct {
	release core.Release
	data    []byte
}

func (p *plexTapHeaders) hooks(ctx context.Context, m *Manager, key core.RatingKey) core.PlexTapCandidateHooks {
	var start func()
	start = func() {
		payload, ok := p.payloads[p.lead]
		if p.stopped || p.active != "" || p.completed == p.lead || !ok || ctx.Err() != nil {
			return
		}
		p.active = p.lead
		delete(p.payloads, p.lead)
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return
		}
		m.wg.Add(1)
		m.mu.Unlock()
		go func() {
			defer m.wg.Done()
			facts, release := m.readPlexTapHeaders(ctx, payload)
			if release != nil {
				defer release()
			}
			if facts != nil && ctx.Err() == nil {
				m.noteSelectionProbe(key, &core.Resolution{Release: payload.release, NZB: payload.data}, facts.info)
			}
			p.mu.Lock()
			if !p.stopped && p.lead == payload.release.ID && ctx.Err() == nil {
				p.facts, p.completed = facts, payload.release.ID
			}
			p.active = ""
			close(p.changed)
			p.changed = make(chan struct{})
			// If ranking moved on during the probe, start the new lead
			// as soon as its payload is available.
			if p.lead != payload.release.ID {
				start()
			}
			p.mu.Unlock()
		}()
	}
	return core.PlexTapCandidateHooks{
		Choose: func(rel core.Release) {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.stopped {
				return
			}
			if p.lead != rel.ID {
				p.lead, p.facts, p.completed = rel.ID, nil, ""
				close(p.changed)
				p.changed = make(chan struct{})
			}
			start()
		},
		Payload: func(rel core.Release, payload []byte) {
			p.mu.Lock()
			defer p.mu.Unlock()
			// Speculative discovery can deliver a payload before ranking
			// chooses it. Retain only a small number of those descriptors.
			if p.stopped || len(payload) == 0 || (rel.ID != p.lead && len(p.payloads) >= 8) || rel.ID == p.active || rel.ID == p.completed {
				return
			}
			p.payloads[rel.ID] = tapHeaderPayload{rel, payload}
			start()
		},
	}
}

func (p *plexTapHeaders) skip(releaseID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lead, p.completed, p.facts = releaseID, releaseID, nil
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *plexTapHeaders) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	p.payloads, p.facts = nil, nil
}

// probeFor lets preparation reuse the header read it started for this
// candidate. A failed read leaves the ordinary playback probe available.
func (p *plexTapHeaders) probeFor(ctx context.Context, releaseID string) *probeCache {
	for {
		p.mu.Lock()
		facts, changed := p.facts, p.changed
		matching := p.lead == releaseID && !p.stopped
		running := p.active == releaseID
		p.mu.Unlock()
		if !matching {
			return nil
		}
		if facts != nil || !running {
			return facts
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil
		}
	}
}

func (m *Manager) readPlexTapHeaders(ctx context.Context, payload tapHeaderPayload) (*probeCache, func()) {
	ctx, cancel := context.WithTimeout(core.WithAwaitedProbe(core.WithPlaybackProbe(ctx)), maxPlayProbeMetadataWait)
	defer cancel()
	var src core.MediaSource
	var err error
	if opener, ok := m.deps.Engine.(core.NZBProbeOpener); ok {
		src, err = opener.OpenForProbe(ctx, payload.release.ID, payload.data)
	} else {
		// Engines without a dedicated probe opener still use a separate,
		// bounded reader, with no playback session or source admission.
		src, err = m.deps.Engine.Open(ctx, payload.release.ID, payload.data)
	}
	if src == nil {
		return nil, nil
	}
	release := func() { _ = src.Close() }
	if err != nil {
		return nil, release
	}
	var info *core.MediaInfo
	if cached, ok := m.cachedReleaseProbeForPayload(ctx, payload.release, payload.data, src.Size(), "plex"); ok {
		info, err = &cached, nil
	} else {
		info, err = transcode.ProbeHeader(ctx, src, src.Size(), transcode.DefaultHeaderProbeBudget)
		if err != nil && m.deps.NativeProbe != nil {
			info, err = m.deps.NativeProbe(ctx, src)
		}
	}
	if err != nil || info == nil || info.Estimated || info.StreamListIncomplete || !info.HasPlayableMedia() {
		return nil, release
	}
	return &probeCache{
		releaseID: payload.release.ID, info: *info, needsAugment: true,
		nzbHash: nzbHash(payload.data), fileScope: encodeFileScope(payload.release.SelectedFileScope()),
	}, release
}
