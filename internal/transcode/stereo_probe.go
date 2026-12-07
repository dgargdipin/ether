package transcode

import (
	"encoding/json"
	"strconv"
	"strings"
)

func stereoProbe(s ffprobeStream) string {
	viewID, _ := optionalProbeInt(s.ViewID)
	if viewID > 0 || multipleProbeViews(s.ViewIDsAvailable) || s.CodecTagString == "mvc1" || s.CodecTagString == "mvc2" {
		return "MVC"
	}
	for _, side := range s.SideDataList {
		if id, _ := side["view_id"].(float64); id > 0 {
			return "MVC"
		}
		switch side["side_data_type"] {
		case "Stereo 3D", "Stereo3D":
			mode, _ := side["type"].(string)
			if layout := stereoProbeMode(mode); layout != "" {
				return layout
			}
			return "3D"
		case "3D Reference Displays Information":
			return "3D"
		}
	}
	if layout := stereoProbeMode(s.StereoMode); layout != "" {
		return layout
	}
	return stereoProbeMode(tag(s.Tags, "stereo_mode"))
}

func multipleProbeViews(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var ids []int
	if json.Unmarshal(raw, &ids) == nil {
		return len(ids) > 1
	}
	// ffprobe often writes the list as a string, including an empty
	// string for ordinary video. Only count actual IDs.
	var list string
	if json.Unmarshal(raw, &list) != nil {
		return false
	}
	count := 0
	for _, field := range strings.FieldsFunc(list, func(r rune) bool {
		return r == ',' || r == ' ' || r == '[' || r == ']'
	}) {
		if _, err := strconv.Atoi(field); err == nil {
			count++
		}
	}
	return count > 1
}

func stereoProbeMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "mono", "2d", "monoscopic":
		return "2D"
	case "left_right", "right_left", "side by side", "side by side (inverted)", "side by side (quincunx)", "sbs":
		return "SBS"
	case "top_bottom", "bottom_top", "top and bottom", "top and bottom (inverted)", "over under":
		return "TAB"
	case "frame alternate", "frame_sequence", "block_lr", "block_rl", "checkerboard", "checkerboard_rl", "checkerboard_lr",
		"row_interleaved_lr", "row_interleaved_rl", "col_interleaved_lr", "col_interleaved_rl", "anaglyph_cyan_red",
		"anaglyph_green_magenta", "interleaved lines", "interleaved columns", "lines", "columns", "3d":
		return "3D"
	case "mvc", "multiview":
		return "MVC"
	default:
		return ""
	}
}
