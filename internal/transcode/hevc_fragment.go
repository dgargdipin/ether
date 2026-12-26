package transcode

import (
	"errors"
	"fmt"
	"os"
)

type hevcInBandTrack struct {
	id        uint32
	nalLength int
}

func (r *run) shiftFMP4Fragment(path string) error {
	if r.hevcInBand.id != 0 {
		if err := r.hevcInBand.normalizeFragmentFile(path); err != nil {
			return fmt.Errorf("fmp4: normalize in-band HEVC parameter sets: %w", err)
		}
	}
	return r.edits.shift(path)
}

func (t hevcInBandTrack) normalizeFragmentFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	changed, err := t.normalizeFragment(data)
	if err != nil || !changed {
		return err
	}
	return writeFileAtomic(path, data)
}

func (t hevcInBandTrack) normalizeFragment(data []byte) (bool, error) {
	boxes, err := readBoxes(data, 0, len(data))
	if err != nil {
		return false, err
	}
	changed := false
	for i, box := range boxes {
		if box.typ != "moof" {
			continue
		}
		if i+1 == len(boxes) || boxes[i+1].typ != "mdat" {
			return false, errors.New("fragment has no mdat after moof")
		}
		fragment, err := parseFMP4FragmentLayout(data, box, boxes[i+1], t.id)
		if err != nil {
			return false, err
		}
		for _, run := range fragment.runs {
			at := run.start
			for _, sample := range run.samples {
				edited, err := t.normalizeSample(data[at : at+sample.size])
				if err != nil {
					return false, err
				}
				changed = changed || edited
				at += sample.size
			}
		}
	}
	return changed, nil
}

func (t hevcInBandTrack) normalizeSample(sample []byte) (bool, error) {
	changed := false
	for len(sample) > 0 {
		if t.nalLength < 1 || t.nalLength > len(sample) {
			return false, errShortBox
		}
		var size uint32
		for _, b := range sample[:t.nalLength] {
			size = size<<8 | uint32(b)
		}
		sample = sample[t.nalLength:]
		if size < 2 || uint64(size) > uint64(len(sample)) {
			return false, errShortBox
		}
		nal := sample[:size]
		nalType := nal[0] >> 1 & 63
		switch nalType {
		case 32, 33:
			offset := hevcConstraintOffset(nal[2:], nalType)
			if offset < 0 {
				return false, errors.New("invalid HEVC parameter set")
			}
			if nal[2+offset]&0x20 != 0 {
				nal[2+offset] &^= 0x20
				changed = true
			}
		}
		sample = sample[size:]
	}
	return changed, nil
}
