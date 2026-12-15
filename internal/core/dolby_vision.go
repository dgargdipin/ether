package core

// DolbyVisionBaseRange classifies the base picture using the reported
// compatibility ID before falling back to transfer metadata on older probes.
// An empty result means the base is absent or its range is unknown.
func DolbyVisionBaseRange(v *StreamInfo) string {
	if v == nil || v.DolbyVisionBLPresent != nil && !*v.DolbyVisionBLPresent {
		return ""
	}
	profile := EffectiveDolbyVisionProfile(v)
	compatibilityReported := v.DolbyVisionBLCompatibilityIDPresent != nil && *v.DolbyVisionBLCompatibilityIDPresent
	switch profile {
	case 5:
		return ""
	case 7:
		switch v.DolbyVisionCompatibilityID {
		case 6:
			return "hdr10"
		case 0:
			if compatibilityReported {
				return ""
			}
			// Profile 7 has an HDR10 base. Older probes may report the
			// profile without its compatibility ID or transfer metadata.
			switch v.ColorTransfer {
			case "", "unknown", "unspecified":
				return "hdr10"
			}
		default:
			return ""
		}
	case 8, 10:
		switch v.DolbyVisionCompatibilityID {
		case 1:
			return "hdr10"
		case 2:
			return "sdr"
		case 4:
			return "hlg"
		case 6:
			// Some Blu-ray remuxes retain ID 6; use their transfer signal.
			if profile != 8 {
				return ""
			}
		case 0:
			if compatibilityReported || profile == 10 {
				return ""
			}
		default:
			return ""
		}
	}
	switch v.ColorTransfer {
	case "smpte2084":
		return "hdr10"
	case "arib-std-b67":
		return "hlg"
	case "bt709", "bt470bg", "smpte170m", "bt2020-10", "bt2020-12", "iec61966-2-1", "gamma22", "gamma28":
		return "sdr"
	}
	return ""
}

// EffectiveDolbyVisionProfile returns the profile used by the playback
// pipeline, with the raw probe value as a fallback for older stream records.
func EffectiveDolbyVisionProfile(v *StreamInfo) int {
	if v.DolbyVisionProfile > 0 {
		return v.DolbyVisionProfile
	}
	if v.ProbedDolbyVisionProfile != nil {
		return *v.ProbedDolbyVisionProfile
	}
	return 0
}
