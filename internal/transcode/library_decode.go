package transcode

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// errLibraryDecodeUnsupported refuses a source this host cannot show correctly.
var errLibraryDecodeUnsupported = errors.New("transcode: this source cannot be converted for a channel here")

// channelBaseRange is the range of the picture that is decoded: "sdr", "hdr10"
// or "hlg". For Dolby Vision that is its base layer. ok is false when there is
// no usable base, or nobody knows what it is.
func channelBaseRange(v *core.StreamInfo) (base string, ok bool) {
	if v.DolbyVision {
		base = core.DolbyVisionBaseRange(v)
		return base, base != ""
	}
	switch v.ColorTransfer {
	case "smpte2084":
		return "hdr10", true
	case "arib-std-b67":
		return "hlg", true
	}
	return "sdr", true
}

// taggedBase states the base layer's colours for a file that does not.
func taggedBase(v *core.StreamInfo, base string) string {
	switch v.ColorTransfer {
	case "", "unknown", "unspecified":
	default:
		return ""
	}
	switch base {
	case "hdr10":
		return "setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc"
	case "hlg":
		return "setparams=color_primaries=bt2020:color_trc=arib-std-b67:colorspace=bt2020nc"
	}
	return ""
}

// libraryDecode is how an indexed library source beyond the ordinary channel
// limit becomes working pictures: decoded on the GPU when it can, scaled into
// the working size without changing its shape, and converted from HDR to SDR.
type libraryDecode struct {
	graph   liveDecodeGraph // empty input: software decoding
	route   string          // "cpu" or the hardware decoder used
	filter  string          // everything up to the frame-rate conversion
	threads int
}

func planLibraryDecode(st *hardwareState, r DecoderRequest) (libraryDecode, error) {
	v := r.InputVideo
	if v == nil {
		return libraryDecode{}, errLibraryDecodeUnsupported
	}
	base, ok := channelBaseRange(v)
	if !ok {
		return libraryDecode{}, errLibraryDecodeUnsupported
	}
	hdr := base != "sdr"
	plan := libraryDecode{route: AccelNone, threads: softwareThreadBudget(v.Width, v.Height, max(1, int(cpuCoresAllowed())))}
	if st.hw.Name != "" && st.hw.Name != AccelNone && !r.SoftwareDecode {
		if route := liveDecodeRouteFor(st, v); route != "" {
			if graph := liveHardwareGraph(st.hw, st.feat, r, route); len(graph.input) > 0 {
				// Bars are added after the download. A padding filter with nothing
				// to do hands on another filter's surfaces, which hwdownload refuses.
				graph.filters = slices.DeleteFunc(slices.Clone(graph.filters), func(filter string) bool { return strings.HasPrefix(filter, "pad_") })
				graph.gpuPad = false
				plan.graph, plan.route = graph, route
			}
		}
	}
	tone := ""
	if hdr {
		var ok bool
		if len(plan.graph.input) > 0 && !st.hw.NoGPUTonemap {
			plan.graph.filters, ok = gpuLibraryTone(st.feat, plan.route, plan.graph.filters)
		}
		if !ok {
			if tone, ok = softwareLibraryTone(st.feat); !ok {
				return libraryDecode{}, errLibraryDecodeUnsupported
			}
		}
	}
	var chain []string
	if tags := taggedBase(v, base); tags != "" && hdr {
		chain = append(chain, tags)
	}
	chain = append(chain, plan.graph.filters...)
	if len(plan.graph.input) == 0 || plan.graph.cpuScale {
		w, h := liveFit(r.Format)
		chain = append(chain, "scale=w="+w+":h="+h)
	}
	if tone != "" {
		chain = append(chain, tone) // after scaling, on as few pixels as possible
	}
	chain = append(chain, "setsar=1")
	if !plan.graph.gpuPad {
		chain = append(chain, livePad("pad", r.Format)+":color=black")
	}
	plan.filter = strings.Join(chain, ",")
	return plan, nil
}

// gpuLibraryTone converts HDR on the GPU, before the frames are downloaded.
// VAAPI is left to the processor: the filter exists on drivers that refuse HDR.
func gpuLibraryTone(f features, route string, filters []string) ([]string, bool) {
	tone := ""
	switch {
	case route == AccelVideoToolbox && f.hasFilter("tonemap_videotoolbox"):
		tone = "tonemap_videotoolbox=tonemap=hable:format=nv12:t=bt709:m=bt709:p=bt709"
	case route == "cuda" && f.hasFilter("tonemap_cuda"):
		tone = "tonemap_cuda=tonemap=hable:format=nv12:t=bt709:m=bt709:p=bt709"
	case route == AccelQSV && f.vppQSVTonemap && f.qsvToneMap != nil && len(filters) > 0 && strings.HasPrefix(filters[0], "vpp_qsv="):
	default:
		return filters, false
	}
	out := make([]string, 0, len(filters)+1)
	if tone != "" {
		out = append(out, tone)
	}
	for _, filter := range filters {
		if tone == "" && strings.HasPrefix(filter, "vpp_qsv=") {
			filter += ":tonemap=1"
		}
		out = append(out, strings.ReplaceAll(filter, "p010le", "nv12"))
	}
	return out, true
}

// softwareLibraryTone prefers the vectorised filter: zscale's float path costs
// several cores at 4K.
func softwareLibraryTone(f features) (string, bool) {
	if f.hasFilter("tonemapx") {
		return "format=yuv420p10le,tonemapx=tonemap=hable:desat=0:t=bt709:m=bt709:p=bt709:format=yuv420p", true
	}
	return cpuToneMap(f)
}

func (p libraryDecode) args(r DecoderRequest) (input []string, video string) {
	if len(p.graph.input) > 0 {
		input = p.graph.input
	} else {
		input = []string{"-threads", strconv.Itoa(p.threads)}
	}
	return input, p.filter + fmt.Sprintf(",fps=%d/%d,", r.Format.FPSNum, r.Format.FPSDen)
}
