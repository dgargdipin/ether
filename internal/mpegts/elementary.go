package mpegts

func annexBPrefix(b []byte) int {
	if len(b) >= 3 && b[0] == 0 && b[1] == 0 {
		if b[2] == 1 {
			return 3
		}
		if len(b) >= 4 && b[2] == 0 && b[3] == 1 {
			return 4
		}
	}
	return 0
}

// AnnexBNAL splits one NAL unit and checks the supported H.264 framing.
// trimPadding preserves the rolling observer's existing trailing-zero handling.
func AnnexBNAL(b []byte, trimPadding bool) (nal, rest []byte, ok bool) {
	start := annexBPrefix(b)
	if start == 0 {
		return nil, nil, false
	}
	end := start
	for end < len(b) && annexBPrefix(b[end:]) == 0 {
		end++
	}
	nal = b[start:end]
	if trimPadding {
		for len(nal) > 0 && nal[len(nal)-1] == 0 {
			nal = nal[:len(nal)-1]
		}
	}
	if len(nal) == 0 || nal[0]&0x80 != 0 {
		return nil, nil, false
	}
	switch nal[0] & 31 {
	case 7, 8:
		ok = len(nal) >= 4 && len(nal) <= 65535
	case 1, 5:
		ok = len(nal) >= 2
	case 6, 9, 10, 11, 12:
		ok = true
	}
	return nal, b[end:], ok
}

type ADTSFrame struct {
	Size, HeaderSize                          int
	MPEGVersion, Profile, RateIndex, Channels byte
}

// ADTS checks a complete frame with one raw data block.
func ADTS(b []byte) (ADTSFrame, bool) {
	var f ADTSFrame
	if len(b) < 7 || b[0] != 0xff || b[1]&0xf6 != 0xf0 || b[6]&3 != 0 {
		return f, false
	}
	f.MPEGVersion = b[1] & 8
	f.Profile = b[2] >> 6
	f.RateIndex = (b[2] >> 2) & 15
	f.Channels = (b[2]&1)<<2 | b[3]>>6
	f.HeaderSize = 7
	if b[1]&1 == 0 {
		f.HeaderSize = 9
	}
	f.Size = int(b[3]&3)<<11 | int(b[4])<<3 | int(b[5]>>5)
	return f, f.RateIndex < 13 && f.Channels != 0 && f.Size > f.HeaderSize && f.Size <= len(b)
}
