package vela

import (
	"context"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type audioShapingCapabilities struct {
	NightMode     bool `json:"nightMode"`
	DialogueBoost bool `json:"dialogueBoost"`
	Loudness      bool `json:"loudness"`
}

type dialogueBoost string

const (
	dialogueOff  dialogueBoost = "off"
	dialogueLow  dialogueBoost = "low"
	dialogueHigh dialogueBoost = "high"
)

func (d dialogueBoost) valid() bool {
	return d == dialogueOff || d == dialogueLow || d == dialogueHigh
}

type audioShapingOverride struct {
	NightMode     *bool          `json:"nightMode,omitempty"`
	DialogueBoost *dialogueBoost `json:"dialogueBoost,omitempty"`
	Loudness      *bool          `json:"loudness,omitempty"`
}

func (a audioShapingOverride) valid() bool {
	return a.DialogueBoost == nil || a.DialogueBoost.valid()
}

func (a audioShapingOverride) processing(c audioShapingCapabilities) frontend.AudioProcessing {
	disabled := false
	p := frontend.AudioProcessing{NightMode: a.NightMode, Loudness: a.Loudness}
	if a.DialogueBoost != nil {
		// Ether has one server-side dialogue boost setting.
		enabled := *a.DialogueBoost != dialogueOff
		p.Dialogue = &enabled
	}
	if c.NightMode {
		p.NightMode = &disabled
	}
	if c.DialogueBoost {
		p.Dialogue = &disabled
	}
	if c.Loudness {
		p.Loudness = &disabled
	}
	return p
}

type audioShapingDefaults struct {
	NightMode     bool          `json:"nightMode"`
	DialogueBoost dialogueBoost `json:"dialogueBoost"`
	Loudness      bool          `json:"loudness"`
}

func (i *instance) audioDefaults(ctx context.Context, v *frontend.Viewer) audioShapingDefaults {
	defaults := audioShapingDefaults{DialogueBoost: dialogueOff}
	if i.host.TrackPreferences != nil {
		rules, err := i.host.TrackPreferences.GetRules(frontend.WithCatalogViewer(ctx, v), v.ID)
		if err == nil {
			defaults.NightMode = rules.NightMode
			defaults.Loudness = rules.Loudness
			if rules.DialogueBoost {
				defaults.DialogueBoost = dialogueLow
			}
		}
	}
	return defaults
}

func observedAudioShaping(raw json.RawMessage) (*frontend.AudioShapingState, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	var report struct {
		audioShapingOverride
		AppliedBy string `json:"appliedBy"`
	}
	if json.Unmarshal(raw, &report) != nil || report.NightMode == nil || report.DialogueBoost == nil ||
		!report.DialogueBoost.valid() || report.Loudness == nil || (report.AppliedBy != "client" && report.AppliedBy != "server") {
		return nil, false
	}
	return &frontend.AudioShapingState{NightMode: *report.NightMode, DialogueBoost: string(*report.DialogueBoost), Loudness: *report.Loudness, AppliedBy: report.AppliedBy}, true
}
