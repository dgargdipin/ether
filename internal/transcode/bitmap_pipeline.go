package transcode

import (
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// bitmapPipeline reuses the non-burn hardware tone mapper, but ends at an
// output-sized overlay. The returned overlay tail includes any encoder upload.
// Profile 5 still needs the validated RPU-aware software mapper.
func bitmapPipeline(s runSpec, v *core.StreamInfo, pic picturePlan, accel string, swFmt string) (input, chain []string, overlay, subUpload string, ok bool) {
	f := s.Features
	if pic.tenBit || v.Interlaced || (pic.tonemap && v.DolbyVision && v.DolbyVisionProfile == 5) || s.PictureCrop != nil || pic.pad || pic.convert != "" || pic.setSAR != "" || pic.w <= 0 || pic.h <= 0 {
		return
	}
	if !f.hasFilter("scale") || !f.hasFilter("format") {
		return
	}
	switch accel {
	case AccelVideoToolbox, AccelNVENC, AccelQSV, AccelAMF:
		input, chain, ok = gpuPipeline(s, accel, pic.w, pic.h, true, false, false)
		if !pic.tonemap {
			input, chain, ok = gpuPipeline(s, accel, pic.w, pic.h, false, false, false)
		}
	case AccelVAAPI:
		if pic.tonemap {
			method := s.vaapiToneMethod(v, pic)
			if method == "" {
				return
			}
			if method == vaapiToneVulkanDirect {
				method = vaapiToneVulkanVPP // Bitmap overlay has its own surface and interop probes.
			}
			input, chain, _ = vaapiToneGraph(method, vaapiDevice(s.Accel), pic.w, pic.h, s.canGPUDecode(), false, false)
			ok = true
		} else if s.canGPUDecode() && !s.Accel.NoGPUScale && f.hasFilter("scale_vaapi") {
			input = []string{"-vaapi_device", vaapiDevice(s.Accel), "-filter_hw_device", vaapiDeviceName, "-hwaccel", "vaapi", "-hwaccel_device", vaapiDeviceName, "-hwaccel_output_format", "vaapi"}
			chain = []string{vaapiScale(pic.w, pic.h, "nv12")}
			ok = true
		}
	}
	if ok {
		// Windows QSV D3D11/OpenCL-upload tone-map chains already end with
		// hwdownload,format=nv12; keep them on software overlay instead of
		// feeding system-memory frames to overlay_qsv or downloading twice.
		alreadyDownloaded := accel == AccelQSV && slices.Contains(chain, "hwdownload")
		switch {
		case accel == AccelNVENC && f.hasFilter("overlay_cuda") && f.hasFilter("hwupload_cuda"):
			// NV12 overlay_cuda cannot carry subtitle alpha. Convert the main
			// surface to planar 4:2:0 and upload a matching alpha-bearing canvas.
			chain[len(chain)-1] = strings.ReplaceAll(chain[len(chain)-1], "format=nv12", "format=yuv420p")
			return input, chain, "overlay_cuda=eof_action=pass:repeatlast=0", ",format=yuva420p,hwupload_cuda", true
		case accel == AccelVAAPI && s.Accel.BitmapOverlay == "overlay_vaapi":
			return input, chain, "overlay_vaapi=eof_action=pass:repeatlast=0", ",format=bgra,hwupload=derive_device=vaapi", true
		case accel == AccelVAAPI && s.Accel.BitmapOverlay == "overlay_vulkan" && f.hwaccels["vulkan"] && f.hasFilter("hwmap") && f.hasFilter("scale_vaapi"):
			// Keep the encoder on VAAPI while using the Vulkan overlay when this
			// FFmpeg/driver pair lacks overlay_vaapi. Both inputs are derived from
			// the selected render node, then the composed surface maps back to VAAPI.
			if !contains(input, vaapiVulkanDevice) {
				for i := 0; i+1 < len(input); i++ {
					if input[i] == "-filter_hw_device" {
						input = append(input[:i], input[i+2:]...)
						break
					}
				}
				input = append(input, "-init_hw_device", vaapiVulkanDevice, "-filter_hw_device", "vk")
			}
			chain = append(chain, "hwmap=derive_device=vulkan")
			return input, chain,
				"overlay_vulkan=eof_action=pass:repeatlast=0,hwmap=derive_device=vaapi,format=vaapi,scale_vaapi=format=nv12",
				",format=bgra,hwupload=derive_device=vulkan", true
		case accel == AccelQSV && !alreadyDownloaded && s.Accel.BitmapOverlay == "overlay_qsv":
			return input, chain, "overlay_qsv=eof_action=pass:repeatlast=0", ",format=bgra,hwupload=derive_device=qsv:extra_hw_frames=64", true
		case accel == AccelAMF && s.Accel.AMFOverlay == "overlay_d3d11":
			return input, chain, "overlay_d3d11=eof_action=pass:repeatlast=0", ",format=bgra,hwupload=derive_device=d3d11va:extra_hw_frames=16", true
		}
		if (!alreadyDownloaded && !f.hasFilter("hwdownload")) || !f.hasFilter("overlay") {
			return nil, nil, "", "", false
		}
		if !alreadyDownloaded {
			chain = append(chain, "hwdownload", "format=nv12")
		}
		if accel == AccelVAAPI {
			upload := "hwupload"
			if contains(input, vaapiVulkanDevice) {
				upload = "hwupload=derive_device=vaapi"
			}
			return input, chain, "overlay=eof_action=pass,format=" + swFmt + "," + upload, "", true
		}
		overlay = "overlay=eof_action=pass,format=" + swFmt
		return input, chain, overlay, "", true
	}
	// QSV's VPP HDR mapper is intentionally not enabled by the non-burn
	// pipeline: its driver support has not been validated. OpenCL can map
	// downloaded decoder frames when that device and filter are available.
	if !pic.tonemap || accel == AccelVAAPI || !f.hasFilter("hwupload") || !f.hasFilter("hwdownload") || !f.hasFilter("overlay") || !f.canOpenCLToneMap() {
		return nil, nil, "", "", false
	}
	input = []string{"-init_hw_device", openCLDevice, "-filter_hw_device", "ocl"}
	var download []string
	switch accel {
	case AccelVideoToolbox:
		if s.canGPUDecode() {
			input = append(input, "-hwaccel", "videotoolbox")
		}
	case AccelNVENC:
		if v.Codec == "h264" && v.BitDepth > 8 {
			return nil, nil, "", "", false
		}
		if s.canGPUDecode() {
			input = append(input, "-hwaccel", "cuda")
		}
	case AccelQSV:
		if f.hwaccels["qsv"] && s.canGPUDecode() {
			route := s.gpuDecodeRoute(v)
			if s.Accel.Device != "" && route != "d3d11va" {
				input = append([]string{"-qsv_device", s.Accel.Device}, input...)
			}
			var qsvInput []string
			qsvInput, download = qsvSoftwareFilterInput(route, hwDownloadFormat(sourceDecodeKey(s.Accel, v)))
			input = append(input, qsvInput...)
		}
	case AccelAMF:
		if s.canGPUDecode() && s.gpuDecodeRoute(v) == "d3d11va" {
			input = append(input, "-hwaccel", "d3d11va")
		}
	}
	chain = []string{"format=p010le", "hwupload", "tonemap_opencl=tonemap=hable:desat=0:format=nv12:t=bt709:m=bt709:p=bt709", "hwdownload", "format=nv12", fmt.Sprintf("scale=%d:%d", pic.w, pic.h)}
	if len(download) > 0 {
		if download[len(download)-1] == chain[0] {
			chain = chain[1:]
		}
		chain = append(download, chain...)
	}
	return input, chain, "overlay=eof_action=pass,format=" + swFmt, "", true
}
