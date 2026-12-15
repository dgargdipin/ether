package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const maxDVSegment = 256 << 20

var rpuStart = []byte{0, 0, 0, 1}

// dv81Init describes the same HEVC base layer with a single-layer Dolby Vision
// configuration. FFmpeg writes the original profile 7 record as stream side
// data. The sample description stays hvc1 for HDR10 compatibility.
type dv81Init struct {
	track     uint32
	nalLength int
}

func patchDV81Init(init []byte, level int) (dv81Init, []byte, error) {
	entries, err := initSampleEntries(init)
	if err != nil {
		return dv81Init{}, nil, err
	}
	for _, entry := range entries {
		if entry.box.typ != "hvc1" {
			continue
		}
		hvcc, ok := entry.child(init, "hvcC")
		if !ok || len(hvcc.payload(init)) < 23 {
			return dv81Init{}, nil, errors.New("Dolby Vision conversion needs an HEVC configuration")
		}
		track, err := parseTrak(init, entry.path[0], entry.path[1])
		if err != nil || track.TrackID == 0 || level < 1 || level > 63 {
			return dv81Init{}, nil, errors.New("Dolby Vision conversion needs a video track and level")
		}
		config := dv81Init{track: track.TrackID, nalLength: int(hvcc.payload(init)[21]&3) + 1}
		box := makeMP4Box("dvvC", make([]byte, 24))
		p := box[8:]
		p[0], p[2], p[3], p[4] = 1, 8<<1|byte(level>>5), byte(level<<3)|5, 1<<4
		for _, typ := range []string{"dvcC", "dvvC"} {
			if original, ok := entry.child(init, typ); ok {
				updated, err := replaceBox(init, append(entry.path, entry.box), original, box)
				return config, updated, err
			}
		}
		// Raw HEVC inputs can carry RPUs without FFmpeg writing stream side data.
		end := mp4Box{start: entry.box.end, end: entry.box.end}
		updated, err := replaceBox(init, append(entry.path, entry.box), end, box)
		return config, updated, err
	}
	return dv81Init{}, nil, errors.New("Dolby Vision conversion needs an hvc1 video track")
}

func makeMP4Box(typ string, payload []byte) []byte {
	box := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(box, uint32(len(box)))
	copy(box[4:], typ)
	copy(box[8:], payload)
	return box
}

// convertRPUs sends just the metadata to dovi_tool in decode order. Its editor
// processes the list in place, so it needs neither timestamps nor a picture.
func convertRPUs(ctx context.Context, runner Runner, tool, dir string, input []byte, count int) ([][]byte, error) {
	work, err := os.MkdirTemp(dir, ".rpu-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	in, out, mode := filepath.Join(work, "input.bin"), filepath.Join(work, "output.bin"), filepath.Join(work, "mode.json")
	if err := os.WriteFile(in, input, 0600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(mode, []byte(`{"mode":2}`), 0600); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stderr := &tailWriter{}
	if err := runner.Run(ctx, Command{Path: tool, Args: []string{"editor", "-i", in, "-j", mode, "-o", out}, Stderr: stderr}); err != nil {
		return nil, fmt.Errorf("convert Dolby Vision metadata: %w (%s)", err, stderr.String())
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(data, rpuStart) {
		return nil, errors.New("invalid Dolby Vision metadata output")
	}
	units := bytes.Split(data[len(rpuStart):], rpuStart)
	if len(units) != count {
		return nil, fmt.Errorf("Dolby Vision converter returned %d of %d metadata units", len(units), count)
	}
	for i, unit := range units {
		if len(unit) < 3 || unit[0] != 0x19 {
			return nil, errors.New("Dolby Vision converter returned an invalid RPU")
		}
		// The editor uses raw RPU units without the HEVC NAL header.
		units[i] = append([]byte{0x7c, 0x01}, unit...)
	}
	return units, nil
}

// OutputDV81 describes the delivered video in manifests and client profile
// checks without changing the source facts used to build the FFmpeg command.
func OutputDV81(v *core.StreamInfo) core.StreamInfo {
	out := *v
	yes, no := true, false
	out.DolbyVisionProfile, out.DolbyVisionCompatibilityID = 8, 1
	out.ProbedDolbyVisionProfile = nil
	out.DolbyVisionConfigurationPresent = &yes
	out.DolbyVisionBLPresent, out.DolbyVisionELPresent, out.DolbyVisionRPUPresent = &yes, &no, &yes
	out.DolbyVisionBLCompatibilityIDPresent = &yes
	out.ColorTransfer, out.CodecTag = "smpte2084", "hvc1"
	if !strings.HasPrefix(out.CodecString, "hvc1.") {
		out.CodecString = ""
	}
	return out
}

func replaceDVFile(path string, write func(io.Writer) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".dovi-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	writeErr := write(tmp)
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// canConvertDV81 requires a variant declaration and honors the same player
// quirks as a native 8.1 source. A generic Dolby Vision flag or a registry's
// profile 8 alone does not identify the supported variant.
func canConvertDV81(v *core.StreamInfo, caps core.ClientCaps, opts core.DecideOptions) bool {
	if !dv7Input(v) || caps.DolbyVisionBaseOnly || caps.ExplicitNoHDR || !caps.DolbyVision ||
		(caps.DVProfilesExplicit && len(caps.DVProfiles) == 0) ||
		(len(caps.DVProfiles) > 0 && !slices.Contains(caps.DVProfiles, 8)) ||
		!opts.DirectStream || (opts.Protocol != "" && opts.Protocol != core.ProtocolHLS) || caps.Download ||
		HLSContainer(caps, "hevc", "aac") != ContainerFMP4 ||
		supportsDVStream(caps, v, true) {
		return false
	}
	declared := caps.DV81Declared
	if len(caps.DVProfileVariants) > 0 {
		declared = slices.Contains(caps.DVProfileVariants, "8.1")
	}
	if !declared {
		return false
	}
	output := OutputDV81(v)
	opts.DirectPlay = false
	caps.DVProfiles = []int{8}
	return hdr10BaseReason(&output, caps, opts) == ""
}

func dv7Input(v *core.StreamInfo) bool {
	return v != nil && v.DolbyVision && v.Codec == "hevc" && v.DolbyVisionProfile == 7 &&
		v.DolbyVisionCompatibilityID == 6 && rangeOfDVBase(v) == rangeHDR10 &&
		v.DolbyVisionLevel > 0 && v.DolbyVisionLevel <= 63 &&
		(v.DolbyVisionBLPresent == nil || *v.DolbyVisionBLPresent) &&
		(v.DolbyVisionRPUPresent == nil || *v.DolbyVisionRPUPresent)
}

// convertDVSegment edits the RPUs in copied HEVC packets. An encode would
// need converted metadata on its input frames, before the encoder runs.
func (s *Session) convertDVSegment(r *run, path string) error {
	if r.dvInit.track == 0 {
		initPath := filepath.Join(r.spec.Dir, r.spec.InitName)
		init, err := os.ReadFile(initPath)
		if err != nil {
			return err
		}
		config, updated, err := patchDV81Init(init, r.spec.Info.Video().DolbyVisionLevel)
		if err != nil {
			return err
		}
		if err := replaceDVFile(initPath, func(w io.Writer) error {
			_, err := w.Write(updated)
			return err
		}); err != nil {
			return err
		}
		r.dvInit = config
	}
	ctx, cancel := stopContext(s.encoder.cancel)
	defer cancel()
	if err := convertDV81Segment(ctx, s.m.runner, s.hardware().doviTool, path, r.dvInit); err != nil {
		return fmt.Errorf("transcode: convert Dolby Vision segment: %w", err)
	}
	return nil
}
