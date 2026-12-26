package transcode

import "fmt"

// gpuPipeline keeps decoded pictures on the accelerator until the encoder
// consumes them. Merely selecting a hardware encoder does not do this: a
// software scale/format filter downloads every picture and the encoder uploads
// it again. Return false when the installed FFmpeg lacks the complete graph;
// planVideo then retains the software-filter path (including subtitle burn-in).
func gpuPipeline(s runSpec, accel string, w, h int, toneMap, tenBit, burn bool) (input, filters []string, ok bool) {
	decodeOK := s.canGPUDecode()
	if burn || (!decodeOK && !(accel == AccelQSV && toneMap)) || w <= 0 || h <= 0 {
		return nil, nil, false
	}
	format := "nv12"
	if tenBit {
		format = "p010le"
	}
	switch accel {
	case AccelNVENC:
		if toneMap && tenBit && !s.Features.cudaP010ToneMap {
			return nil, nil, false
		}
		if !s.Features.hwaccels["cuda"] || !s.Features.hasFilter("scale_cuda") || (toneMap && !s.Features.hasFilter("tonemap_cuda")) {
			return nil, nil, false
		}
		input = []string{"-hwaccel", "cuda", "-hwaccel_output_format", "cuda"}
		if toneMap {
			filters = append(filters, "tonemap_cuda=tonemap=hable:format="+format+":t=bt709:m=bt709:p=bt709")
		}
		filters = append(filters, fmt.Sprintf("scale_cuda=w=%d:h=%d:format=%s", w, h, format))
	case AccelVideoToolbox:
		if !s.Features.hwaccels["videotoolbox"] || !s.Features.hasFilter("scale_vt") || (toneMap && !s.Features.hasFilter("tonemap_videotoolbox")) {
			return nil, nil, false
		}
		input = []string{"-hwaccel", "videotoolbox", "-hwaccel_output_format", "videotoolbox_vld"}
		if toneMap {
			filter := "tonemap_videotoolbox=tonemap=hable:format=nv12:t=bt709:m=bt709:p=bt709"
			if v := s.Info.Video(); v != nil && v.DolbyVision && v.DolbyVisionProfile == 5 {
				filter += ":apply_dovi=1"
			}
			filters = append(filters, filter)
		}
		scale := fmt.Sprintf("scale_vt=w=%d:h=%d", w, h)
		if s.Features.scaleVTFormat {
			scale += ":format=" + format
		} else if v := s.Info.Video(); v != nil && (v.BitDepth > 8) != tenBit && !toneMap {
			// Older scale_vt can resize but cannot change bit depth: 10-bit
			// SDR to the H.264 encoder's 8-bit surfaces, or 8-bit to a
			// 10-bit contract.
			return nil, nil, false
		}
		filters = append(filters, scale)
	case AccelQSV:
		if !s.Features.hwaccels["qsv"] || !s.Features.hasFilter("vpp_qsv") {
			return nil, nil, false
		}
		if v := s.Info.Video(); v != nil && v.Interlaced {
			if !s.Accel.QSVDeinterlace {
				return nil, nil, false
			}
			filters = append(filters, "deinterlace_qsv=mode=advanced")
		}
		if toneMap {
			if tenBit || s.Accel.NoGPUTonemap || s.Features.qsvToneMap == nil {
				return nil, nil, false
			}
			v := s.Info.Video()
			if v == nil || encodedRange(v) != rangeHDR10 || pictureOf(v).full || v.Interlaced {
				return nil, nil, false
			}
			if d := s.vaapiToneDecision; d != nil && d.Route == "cpu" {
				return nil, nil, false
			}
			hw := s.Accel
			if encoder, hardware := s.videoEncoder(); hardware {
				hw.Encoders = []string{encoder}
			} else if s.startupAVCHybrid() {
				hw.Encoders = []string{"h264_qsv"}
			}
			method := qsvToneMethodAt(s.Features, hw, s.waitDecode, max(v.Height, v.Width*9/16))
			if d := s.vaapiToneDecision; d != nil && d.Route == "gpu" && qsvToneMapMethod(d.method) != method {
				return nil, nil, false
			}
			if method != qsvToneMapOpenCLUpload {
				verifiedD3D11 := method == qsvToneMapD3D11 && !s.SoftwareDecode && v.Codec == "hevc" && v.BitDepth == 10
				if !decodeOK && !verifiedD3D11 {
					return nil, nil, false
				}
			}
			qsvInput, qsvFilters, qsvOK := qsvToneMapGraph(method, s.Accel.Device, w, h)
			return qsvInput, append(filters, qsvFilters...), qsvOK
		}
		if v := s.Info.Video(); v != nil && s.gpuDecodeRoute(v) != "qsv" {
			return nil, nil, false
		}
		input = []string{"-hwaccel", "qsv", "-hwaccel_output_format", "qsv"}
		filters = append(filters, fmt.Sprintf("vpp_qsv=w=%d:h=%d:format=%s", w, h, format))
	case AccelAMF:
		v := s.Info.Video()
		if v == nil || s.gpuDecodeRoute(v) != "d3d11va" || s.Accel.AMFScale == "" {
			return nil, nil, false
		}
		if toneMap && (tenBit || s.Accel.AMFToneMap == "" || (v.DolbyVision && v.DolbyVisionProfile == 5)) {
			return nil, nil, false
		}
		input = []string{"-hwaccel", "d3d11va", "-hwaccel_output_format", "d3d11"}
		if v.Interlaced {
			deinterlace := amfDeinterlaceFilter(s.Accel.AMFDeinterlace)
			if deinterlace == "" {
				return nil, nil, false
			}
			filters = append(filters, deinterlace)
		}
		if toneMap {
			filters = append(filters, "tonemap_d3d11=tonemap=hable:format=nv12:t=bt709:m=bt709:p=bt709:r=tv")
		}
		filters = append(filters, amfScaleFilter(s.Accel.AMFScale, w, h, format))
	default:
		return nil, nil, false
	}
	return input, filters, true
}
