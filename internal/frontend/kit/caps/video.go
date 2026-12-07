package caps

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/clientreg"
	"github.com/braedonsaunders/ether/internal/core"
)

// deriveVideo evaluates the advertised direct-play alternatives before release
// selection. Detailed codec predicates remain attached for playback planning.
func deriveVideo(c *core.ClientCaps, p DeviceProfile, android bool) {
	declared := false
	profileDV := false
	profileDVEnhancement := false
	height := 0
	heightCond := ""
	explicit := false
	var decoderHeights map[string]int
	if android {
		decoderHeights = make(map[string]int)
	}
	for _, dp := range p.DirectPlayProfiles {
		if !strings.EqualFold(dp.Type, "video") && dp.Type != "" {
			continue
		}
		for _, codec := range add(nil, dp.VideoCodec) {
			declared = true
			limit := 0
			limitCond := ""
			dvDeclared := false
			hdrDeclared := false
			ranges := map[string]bool{"SDR": true, "HDR10": true, "HDR10PLUS": true, "HLG": true, "DOVI": true, "DOVIWITHHDR10": true, "DOVIWITHHLG": true, "DOVIWITHSDR": true, "DOVIWITHEL": true, "DOVIWITHELHDR10PLUS": true}
			for _, cp := range p.CodecProfiles {
				if !strings.EqualFold(cp.Type, "video") || len(cp.ApplyConditions) > 0 {
					continue
				}
				if cp.Container != "" {
					containerMatch := false
					for _, container := range add(nil, cp.Container) {
						for _, direct := range add(nil, dp.Container) {
							if container == direct {
								containerMatch = true
							}
						}
					}
					if !containerMatch {
						continue
					}
				}
				matches := cp.Codec == ""
				for _, name := range add(nil, cp.Codec) {
					if name == codec || (name == "h265" && codec == "hevc") {
						matches = true
					}
				}
				if !matches {
					continue
				}
				for _, cond := range cp.Conditions {
					prop, op := strings.ToLower(cond.Property), strings.ToLower(cond.Condition)
					if android && (prop == "videolevel" || prop == "level") && (op == "lessthanequal" || op == "equals") {
						level, _ := strconv.Atoi(cond.Value)
						if h := clientreg.DecoderLevelHeight(codec, level); h > 0 && (limit == 0 || h < limit) {
							limit = h
							limitCond = fmt.Sprintf("%s %s %s", cond.Property, cond.Condition, cond.Value)
						}
					}
					if (prop == "height" || prop == "videoheight" || prop == "width" || prop == "videowidth") && (op == "lessthanequal" || op == "equals") {
						n, _ := strconv.Atoi(cond.Value)
						if prop == "width" || prop == "videowidth" {
							n = n * 9 / 16
						}
						if n > 0 && (limit == 0 || n < limit) {
							limit = n
							limitCond = fmt.Sprintf("%s %s %s", cond.Property, cond.Condition, cond.Value)
						}
					}
					if prop == "videoprofile" && (op == "equals" || op == "equalsany") && (codec == "hevc" || codec == "h265") && !strings.Contains(strings.ToLower(cond.Value), "main 10") && !strings.Contains(strings.ToLower(cond.Value), "main10") {
						for r := range ranges {
							if r != "SDR" {
								ranges[r] = false
							}
						}
					}
					if prop == "videobitdepth" && (op == "lessthanequal" || op == "equals") {
						if depth, err := strconv.Atoi(cond.Value); err == nil && depth < 10 {
							for r := range ranges {
								if r != "SDR" {
									ranges[r] = false
								}
							}
						}
					}
					if prop != "videorangetype" && prop != "videorange" {
						continue
					}
					hdrDeclared = hdrDeclared || op == "equals" || op == "equalsany" || op == "notequals"
					if op == "equals" || op == "equalsany" {
						dvDeclared = dvDeclared || strings.Contains(strings.ToUpper(cond.Value), "DOVI")
					}
					for r := range ranges {
						match := false
						for _, v := range strings.FieldsFunc(strings.ToUpper(cond.Value), func(r rune) bool { return r == '|' || r == ',' }) {
							if strings.TrimSpace(v) == r || (prop == "videorange" && strings.TrimSpace(v) == "HDR" && r != "SDR") {
								match = true
							}
						}
						switch op {
						case "equals", "equalsany":
							ranges[r] = ranges[r] && match
						case "notequals":
							ranges[r] = ranges[r] && !match
						}
					}
				}
			}
			if android {
				name := codec
				if name == "h265" {
					name = "hevc"
				}
				if previous, seen := decoderHeights[name]; !seen || (previous > 0 && (limit == 0 || limit > previous)) {
					decoderHeights[name] = limit
				}
				explicit = explicit || limit > 0
				if limit == 0 {
					limit, limitCond = 1080, "Android mobile fallback"
					if clientreg.UHDDecoder(codec) {
						limit, limitCond = 2160, "direct-play decoder declaration"
					}
				}
			}
			// An unrestricted alternative makes the aggregate height unrestricted.
			if limit == 0 {
				height = -1
				heightCond = ""
			} else if height >= 0 && limit > height {
				height = limit
				heightCond = limitCond
			}
			if clientreg.UHDDecoder(codec) && (!android || hdrDeclared) {
				c.HDR10 = c.HDR10 || ranges["HDR10"] || ranges["HDR10PLUS"] || ranges["HLG"] || (dvDeclared && (ranges["DOVIWITHHDR10"] || ranges["DOVIWITHHLG"]))
				if codec == "hevc" || codec == "h265" {
					profileDV = profileDV || (dvDeclared && (ranges["DOVI"] || ranges["DOVIWITHHDR10"] || ranges["DOVIWITHHLG"] || ranges["DOVIWITHSDR"] || ranges["DOVIWITHEL"] || ranges["DOVIWITHELHDR10PLUS"]))
					profileDVEnhancement = profileDVEnhancement || (dvDeclared && (ranges["DOVIWITHEL"] || ranges["DOVIWITHELHDR10PLUS"]))
				}
			}
		}
	}
	for codec, limit := range decoderHeights {
		if limit > 0 {
			if c.VideoMaxHeights == nil {
				c.VideoMaxHeights = make(map[string]int)
			}
			c.VideoMaxHeights[codec] = limit
		}
	}
	c.DolbyVision = c.DolbyVision || profileDV
	if profileDV && len(c.DVProfiles) == 0 {
		// Single-layer Dolby Vision evidence does not advertise Blu-ray's
		// enhancement layer. An HDR10-capable client can instead copy its
		// profile-7 base layer with the Dolby Vision signalling stripped.
		c.DVProfiles = []int{5, 8}
		if profileDVEnhancement {
			c.DVProfiles = append(c.DVProfiles, 7)
		}
	}
	if declared {
		c.ExplicitMaxHeight = c.ExplicitMaxHeight || !android || (explicit && height <= 1080)
		if height > 0 && (c.MaxHeight == 0 || height < c.MaxHeight) {
			c.MaxHeight = height
			if heightCond != "" {
				c.MaxHeightSource = fmt.Sprintf("DeviceProfile CodecProfiles (%s)", heightCond)
			} else {
				c.MaxHeightSource = "DeviceProfile CodecProfiles"
			}
		}
	}
}
