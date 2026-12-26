package core

import "fmt"

// ValidClientThroughput checks a measured client download rate in bits/s.
func ValidClientThroughput(bps float64) bool {
	return bps > 0 && bps <= 10_000_000_000
}

// ClientDeliveryEstimator keeps last-mile measurements separate from provider
// reads. Its advisory budget requires fresh samples and a recent device stall.
type ClientDeliveryEstimator interface {
	ObserveClientThroughput(viewerID int64, caps ClientCaps, bps float64)
	ObserveClientStall(viewerID int64, caps ClientCaps)
	ClientDeliveryBudgetKbps(viewerID int64, caps ClientCaps) int
}

type AutoSelectionReason string

const (
	AutoConnectionEstimate AutoSelectionReason = "connection_estimate"
	AutoSourceDelivery     AutoSelectionReason = "source_delivery"
	AutoResumeSource       AutoSelectionReason = "resume_source"
	AutoSourceSelection    AutoSelectionReason = "source_selection"
	AutoVersionUnavailable AutoSelectionReason = "version_unavailable"
	AutoSourceBelow4K      AutoSelectionReason = "source_below_4k"
	AutoEncoderBusy        AutoSelectionReason = "encoder_busy"
	AutoEncoderDisabled    AutoSelectionReason = "encoder_disabled"
)

// MinUploadBudgetKbps is the minimum video bitrate under an upload budget.
// The total encoder allowance also includes the selected audio track.
const MinUploadBudgetKbps = 300

// UploadBudgetReason identifies the configured per-stream allowance.
func UploadBudgetReason(kbps int) string {
	return fmt.Sprintf("upload budget %.1f Mbps (configured)", float64(kbps)/1000)
}

func (c ClientCaps) BitrateLimitReason(sourceKbps, limitKbps int) string {
	switch {
	case c.UploadBudgetCapKbps == limitKbps:
		return fmt.Sprintf("bitrate %d kbps exceeds %s", sourceKbps, UploadBudgetReason(limitKbps))
	case c.QualityRuleMaxBitrateKbps == limitKbps:
		return fmt.Sprintf("bitrate %d kbps exceeds %d kbps quality rule limit", sourceKbps, limitKbps)
	case c.Remote:
		return fmt.Sprintf("bitrate %d kbps exceeds %d kbps client limit", sourceKbps, limitKbps)
	default:
		return fmt.Sprintf("bitrate %d kbps exceeds %d kbps limit", sourceKbps, limitKbps)
	}
}

// PlaybackBitrateLimit identifies the effective limit on original-file delivery.
type PlaybackBitrateLimit struct {
	Kbps            int
	Source          PlaybackBitrateLimitSource
	RejectsOriginal bool
}

type PlaybackBitrateLimitSource string

const (
	PlaybackBitrateRequest      PlaybackBitrateLimitSource = "request"
	PlaybackBitrateCapabilities PlaybackBitrateLimitSource = "capabilities"
	PlaybackBitrateRemote       PlaybackBitrateLimitSource = "remote_limit"
	PlaybackBitrateQualityRule  PlaybackBitrateLimitSource = "quality_rule"
	PlaybackBitrateUploadBudget PlaybackBitrateLimitSource = "upload_budget"
)
