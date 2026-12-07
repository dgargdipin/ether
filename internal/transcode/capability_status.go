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

func (m *Manager) decodeStatusCache() *decodeProbeCache {
	if m == nil || m.videoEncodeBlocked() {
		return nil
	}
	switch m.hw.Name {
	case AccelVAAPI, AccelQSV, AccelNVENC, AccelVideoToolbox, AccelAMF:
		cache, _ := m.feat.decode.(*decodeProbeCache)
		return cache
	}
	return nil
}

var main10DecodeSample = core.StreamInfo{Codec: "hevc", Profile: "Main 10", PixelFormat: "yuv420p10le", BitDepth: 10}

// HardwareVerdicts includes codecs encountered during playback and a baseline
// Main10 verdict even on a server that has not yet played HDR.
func (m *Manager) HardwareVerdicts() []HardwareVerdict {
	c := m.decodeStatusCache()
	if c == nil {
		return nil
	}
	c.supports(m.hw, &main10DecodeSample)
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

// RetestHardware queues controlled probes for this node's current verdicts.
func (m *Manager) RetestHardware() {
	if c := m.decodeStatusCache(); c != nil {
		c.retest()
		c.supports(m.hw, &main10DecodeSample)
	}
}
