package transcode

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

type HardwareVerdict struct {
	Operation   string `json:"operation"`
	Codec       string `json:"codec"`
	Profile     string `json:"profile,omitempty"`
	PixelFormat string `json:"pixelFormat,omitempty"`
	Supported   bool   `json:"supported"`
	Testing     bool   `json:"testing"`
	Reason      string `json:"reason,omitempty"`
}

func (m *Manager) decodeStatusCacheFor(st *hardwareState) *decodeProbeCache {
	if m == nil || st == nil || m.videoEncodeBlocked() {
		return nil
	}
	switch st.hw.Name {
	case AccelVAAPI, AccelQSV, AccelNVENC, AccelVideoToolbox, AccelAMF:
		cache, _ := st.feat.decode.(*decodeProbeCache)
		return cache
	}
	return nil
}

var main10DecodeSample = core.StreamInfo{Codec: "hevc", Profile: "Main 10", PixelFormat: "yuv420p10le", BitDepth: 10}

// HardwareVerdicts includes codecs encountered during playback and a baseline
// Main10 verdict even on a server that has not yet played HDR.
func (m *Manager) HardwareVerdicts() []HardwareVerdict {
	st := m.currentHardware()
	c := m.decodeStatusCacheFor(st)
	if c == nil {
		return nil
	}
	c.supports(st.hw, &main10DecodeSample)
	c.mu.Lock()
	defer c.mu.Unlock()
	var statuses []HardwareVerdict
	appendStatus := func(k decodeKey) {
		operation := k.operation
		if operation == "" {
			operation = "decode"
		}
		statuses = append(statuses, HardwareVerdict{
			Operation: operation, Codec: k.codec, Profile: k.profile, PixelFormat: k.pixel,
			Supported: c.results[k], Testing: c.pending[k] != nil, Reason: strings.TrimPrefix(c.reasons[k], "stored: "),
		})
	}
	for k := range c.results {
		appendStatus(k)
	}
	for k := range c.pending {
		if _, exists := c.results[k]; !exists {
			appendStatus(k)
		}
	}
	slices.SortFunc(statuses, func(a, b HardwareVerdict) int {
		return strings.Compare(a.Operation+" "+a.Codec+" "+a.Profile+" "+a.PixelFormat+" "+a.Reason,
			b.Operation+" "+b.Codec+" "+b.Profile+" "+b.PixelFormat+" "+b.Reason)
	})
	return statuses
}

// RetestHardware re-runs full FFmpeg and hardware encoder detection using the
// current settings and re-probes active hardware decode/tone-map verdicts.
func (m *Manager) RetestHardware() {
	if m == nil {
		return
	}
	m.mu.Lock()
	scheduled := m.scheduleHWDetectLocked(true)
	if scheduled {
		m.hwRetestEpoch.Add(1)
	}
	m.mu.Unlock()
	if scheduled {
		m.notifyChange()
	}
}

// NoGraphicsFound reports that detection saw no graphics device at all, as
// opposed to one that is unsupported, misconfigured or switched off.
func (m *Manager) NoGraphicsFound() bool {
	st := m.hardware()
	return st != nil && st.hw.Name == AccelNone && st.reason == noGraphicsDeviceReason
}
