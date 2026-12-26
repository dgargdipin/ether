package transcode

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestNativeHLSCodecAndHDRSignaling(t *testing.T) {
	for _, tc := range []struct {
		profile, compat     int
		codec, supplemental string
	}{
		{5, 0, "dvh1.05.06", ""},
		{8, 1, "hvc1.2.4.L150.90", "dvh1.08.06/db1p"},
		{8, 4, "hvc1.2.4.L150.90", "dvh1.08.06/db4h"},
	} {
		v := core.StreamInfo{Type: "video", Codec: "hevc", BitDepth: 10, DolbyVision: true, DolbyVisionProfile: tc.profile, DolbyVisionLevel: 6, DolbyVisionCompatibilityID: tc.compat, ColorTransfer: "smpte2084", Height: 2160}
		info := core.MediaInfo{Streams: []core.StreamInfo{v, {Type: "audio", Index: 1, Codec: "eac3"}}}
		dec := core.Decision{VideoCopy: true, AudioCopy: true, Container: ContainerFMP4, AudioStream: 1}
		attrs := HLSVariantAttributes(info, dec)
		if !strings.Contains(attrs, `CODECS="`+tc.codec+`,ec-3"`) {
			t.Fatal(attrs)
		}
		if tc.supplemental != "" && !strings.Contains(attrs, `SUPPLEMENTAL-CODECS="`+tc.supplemental+`"`) {
			t.Fatal(attrs)
		}
		videoRange := "PQ"
		if tc.compat == 4 {
			videoRange = "HLG"
		}
		if !strings.Contains(attrs, ",VIDEO-RANGE="+videoRange) {
			t.Fatal(attrs)
		}
		dec.VideoCopy = false
		dec.VideoCodec = "h264"
		dec.ToneMap = true
		attrs = HLSVariantAttributes(info, dec)
		if strings.Contains(attrs, "dvh1") || !strings.Contains(attrs, ",VIDEO-RANGE=SDR") {
			t.Fatal("source DV leaked into SDR transcode:", attrs)
		}
	}
}

func TestProbeCodecConfigurationHex(t *testing.T) {
	b := probeExtradata("\n00000000: 0164 0028 ffe1 0000                      .d.(....\n")
	if len(b) != 8 || b[1] != 0x64 || b[3] != 0x28 {
		t.Fatalf("extradata %x", b)
	}
	info, err := ParseProbe([]byte(`{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":1920,"height":1080,"extradata":"\n00000000: 0164 0028 ffe1 0000                      .d.(....\n"}]}`))
	if err != nil || info.Video().CodecString != "avc1.640028" {
		t.Fatalf("codec config: %+v %v", info, err)
	}
	for _, data := range [][]byte{
		{0, 0, 0, 1, 0x67, 0x64, 0x0c, 0x1f},
		{1, 0x64, 0, 0x1f, 0xff, 0xe1, 0, 4, 0x67, 0x64, 0x0c, 0x1f},
	} {
		if got := probedAVCCodec(data); got != "avc1.640c1f" {
			t.Fatalf("SPS constraint flags lost for %x: %q", data, got)
		}
	}
}

func TestAV1CopyUsesProbedConfiguration(t *testing.T) {
	info, err := ParseProbe([]byte(`{"streams":[{"index":0,"codec_type":"video","codec_name":"av1","width":3840,"height":2160,"extradata":"\n00000000: 810d c000  ....\n"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	native := core.StreamInfo{Type: "video", Codec: "av1"}
	if err := videoConfig(&native, "av1", []byte{0x81, 0x0d, 0xc0, 0}, 1, nil); err != nil {
		t.Fatal(err)
	}
	for _, v := range []core.StreamInfo{*info.Video(), native} {
		media := core.MediaInfo{Streams: []core.StreamInfo{v}}
		got := HLSVariantAttributes(media, core.Decision{VideoCopy: true, Container: ContainerFMP4})
		if !strings.Contains(got, `CODECS="av01.0.13H.10"`) {
			t.Fatalf("AV1 copy lost its advertised tier or level: %s", got)
		}
	}
}

func TestHLSAttributesDoNotAdvertiseSourceDVOnConvertedOutput(t *testing.T) {
	info := mustParse(t, "mkv_dv_p8.json")
	info.Video().CodecString = "dvh1.08.06"
	for _, tc := range []struct {
		name     string
		decision core.Decision
	}{
		{"stripped HDR10", core.Decision{VideoCopy: true, StripDolbyVision: true}},
		{"encoded HEVC", core.Decision{VideoCodec: "hevc"}},
		{"encoded H264", core.Decision{VideoCodec: "h264", ToneMap: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attrs := HLSVariantAttributes(info, tc.decision)
			if strings.Contains(attrs, "dvh1") || strings.Contains(attrs, "SUPPLEMENTAL-CODECS") {
				t.Fatal(attrs)
			}
			if tc.decision.VideoCopy && (!strings.Contains(attrs, `CODECS="hvc1.`) || !strings.Contains(attrs, "VIDEO-RANGE=PQ")) {
				t.Fatal("stripped output must advertise plain HEVC/PQ:", attrs)
			}
		})
	}
}

// A Blu-ray MPEG-TS probe carries HEVC parameter sets as Annex B. The copy's
// CODECS follow its SPS (High tier, level 5.1), not the generic Main-tier
// 5.0 estimate AVPlayer would check the variant against.
func TestProbeHEVCAnnexBCodecString(t *testing.T) {
	annexB, _ := hex.DecodeString("0000000140010c01ffff222000000300b00000030000030099148603000003000100000300185000000001420101222000000300b00000030000030099a001e020021c4db1486924294af016a1220136c200000300020000030030c4681cdc000269fa000134fd7cf1e3d0000000014401c1724d8ec900")
	var rows strings.Builder
	for off := 0; off < len(annexB); off += 16 {
		fmt.Fprintf(&rows, "\n%08x: %s  ................", off, hex.EncodeToString(annexB[off:min(off+16, len(annexB))]))
	}
	stream, _ := json.Marshal(map[string]any{"index": 0, "codec_type": "video", "codec_name": "hevc", "profile": "Main 10", "width": 3840, "height": 2160, "color_transfer": "smpte2084", "color_primaries": "bt2020", "extradata": rows.String() + "\n"})
	info, err := ParseProbe([]byte(`{"format":{"format_name":"mpegts"},"streams":[` + string(stream) + `]}`))
	if err != nil || info.Video() == nil || info.Video().CodecString != "hvc1.2.4.H153.B0" {
		t.Fatalf("Annex B HEVC codec string: %+v %v", info.Video(), err)
	}
	if attrs := HLSVariantAttributes(*info, core.Decision{VideoCopy: true}); !strings.Contains(attrs, `CODECS="hvc1.2.4.H153.B0`) {
		t.Fatalf("copy attributes = %s", attrs)
	}
}
