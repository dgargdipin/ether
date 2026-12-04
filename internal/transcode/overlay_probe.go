package transcode

func vaapiOverlayProbeArgs(device, overlay string) []string {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-init_hw_device", "vaapi=va:" + device}
	base := "format=nv12,hwupload=derive_device=vaapi"
	sub := "format=bgra,hwupload=derive_device=vaapi"
	tail := "overlay_vaapi=eof_action=pass:repeatlast=0,hwdownload,format=nv12"
	if overlay == "overlay_vulkan" {
		args = append(args, "-init_hw_device", vaapiVulkanDevice, "-filter_hw_device", "vk")
		base += ",hwmap=derive_device=vulkan"
		sub = "format=bgra,hwupload=derive_device=vulkan"
		tail = "overlay_vulkan=eof_action=pass:repeatlast=0,hwmap=derive_device=vaapi,format=vaapi,scale_vaapi=format=nv12,hwdownload,format=nv12"
	} else {
		args = append(args, "-filter_hw_device", "va")
	}
	graph := "[0:v]" + base + "[base];[1:v]" + sub + "[sub];[base][sub]" + tail + "[vout]"
	return append(args,
		"-f", "lavfi", "-i", "color=c=gray:size=320x240:rate=24",
		"-f", "lavfi", "-i", "color=c=red@0.5:size=160x120:rate=24,format=rgba",
		"-frames:v", "4", "-filter_complex", graph, "-map", "[vout]", "-f", "null", "-",
	)
}

func qsvOverlayProbeArgs(device string) []string {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error"}
	if device != "" {
		args = append(args, "-init_hw_device", "vaapi=va:"+device, "-init_hw_device", "qsv=qs@va")
	} else {
		args = append(args, "-init_hw_device", "qsv=qs")
	}
	args = append(args, "-filter_hw_device", "qs")
	graph := "[0:v]format=nv12,hwupload=derive_device=qsv:extra_hw_frames=64[base];" +
		"[1:v]format=bgra,hwupload=derive_device=qsv:extra_hw_frames=64[sub];" +
		"[base][sub]overlay_qsv=eof_action=pass:repeatlast=0,hwdownload,format=nv12[vout]"
	return append(args,
		"-f", "lavfi", "-i", "color=c=gray:size=320x240:rate=24",
		"-f", "lavfi", "-i", "color=c=red@0.5:size=160x120:rate=24,format=rgba",
		"-frames:v", "4", "-filter_complex", graph, "-map", "[vout]", "-f", "null", "-",
	)
}
