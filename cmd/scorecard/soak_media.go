package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/bits"
	"net/http"
	"net/url"
	"strings"
)

func mediaResponse(status int) bool {
	return status == http.StatusOK || status == http.StatusPartialContent
}

func isPlaylist(body []byte) bool {
	line, _, _ := bytes.Cut(body, []byte("\n"))
	return bytes.Equal(bytes.TrimSuffix(line, []byte("\r")), []byte("#EXTM3U"))
}

// mediaDelivery reports the transport and whether the response itself contains
// media. A playlist has to be followed before its payload can be verified.
func mediaDelivery(status int, body []byte) (string, bool) {
	if !mediaResponse(status) {
		return "", false
	}
	if isPlaylist(body) {
		return "hls", false
	}
	if mediaBytes(body, false) {
		return "direct", true
	}
	return "", false
}

func verifyMedia(ctx context.Context, current string, status int, body []byte, get func(string) ([]byte, int, error)) (string, error) {
	delivery, ok := mediaDelivery(status, body)
	if ok {
		return delivery, nil
	}
	if delivery == "hls" {
		return delivery, readPlaylist(ctx, current, string(body), get)
	}
	return delivery, fmt.Errorf("no media in response (HTTP %d)", status)
}

func mediaBytes(body []byte, segment bool) bool {
	return transportSample(body, 188, 0) || transportSample(body, 192, 4) ||
		mp4Sample(body, segment) || matroskaSample(body)
}

// Check packet framing and look for the start of a media PES payload.
func transportSample(body []byte, stride, sync int) bool {
	if len(body) < 3*stride {
		return false
	}
	found := false
	for start := 0; start+stride <= len(body); start += stride {
		packet := body[start+sync : start+stride]
		control := (packet[3] >> 4) & 3
		if packet[0] != 0x47 || packet[1]&0x80 != 0 || control == 0 {
			return false
		}
		if control&1 == 0 || packet[1]&0x40 == 0 {
			continue
		}
		at := 4
		if control == 3 {
			at += 1 + int(packet[4])
		}
		if at+6 < len(packet) && bytes.Equal(packet[at:at+3], []byte{0, 0, 1}) {
			id := packet[at+3]
			found = found || id == 0xbd || id >= 0xc0 && id <= 0xef
		}
	}
	return found
}

func mp4Sample(body []byte, segment bool) bool {
	fileType, fragment := false, false
	for len(body) >= 8 {
		size := uint64(binary.BigEndian.Uint32(body[:4]))
		header := uint64(8)
		switch size {
		case 0:
			size = uint64(len(body))
		case 1:
			if len(body) < 16 {
				return false
			}
			size = binary.BigEndian.Uint64(body[8:16])
			header = 16
		}
		if size < header {
			return false
		}
		available := min(size, uint64(len(body))) - header
		switch string(body[4:8]) {
		case "ftyp":
			fileType = size <= uint64(len(body)) && available >= 8 && available%4 == 0
		case "moof":
			fragment = size <= uint64(len(body)) && validMP4Fragment(body[header:size])
		case "mdat":
			// The HTTP read may end inside a large media-data box.
			if available >= 16 && (fragment || fileType && !segment) {
				return true
			}
		}
		if size > uint64(len(body)) {
			return false
		}
		body = body[size:]
	}
	return false
}

func validMP4Fragment(body []byte) bool {
	for len(body) >= 8 {
		size := int(binary.BigEndian.Uint32(body[:4]))
		if size < 8 || size > len(body) {
			return false
		}
		if string(body[4:8]) == "traf" && fragmentHasSamples(body[8:size]) {
			return true
		}
		body = body[size:]
	}
	return false
}

func fragmentHasSamples(body []byte) bool {
	track := false
	for len(body) >= 8 {
		size := int(binary.BigEndian.Uint32(body[:4]))
		if size < 8 || size > len(body) {
			return false
		}
		if size >= 16 {
			switch string(body[4:8]) {
			case "tfhd":
				track = binary.BigEndian.Uint32(body[12:16]) != 0
			case "trun":
				if track && binary.BigEndian.Uint32(body[12:16]) > 0 {
					return true
				}
			}
		}
		body = body[size:]
	}
	return false
}

func matroskaSample(body []byte) bool {
	id, size, header := ebmlHeader(body)
	if id != 0x1a45dfa3 || size > uint64(len(body)-header) {
		return false
	}
	body = body[header+int(size):]
	id, size, header = ebmlHeader(body)
	if id != 0x18538067 {
		return false
	}
	return matroskaBlocks(body[header:header+int(min(size, uint64(len(body)-header)))], 0)
}

func matroskaBlocks(body []byte, depth int) bool {
	for len(body) > 0 {
		id, size, header := ebmlHeader(body)
		if header == 0 {
			return false
		}
		payload := body[header : header+int(min(size, uint64(len(body)-header)))]
		if (depth == 1 && id == 0xa3 || depth == 2 && id == 0xa1) && len(payload) > 4 {
			return true
		}
		if (depth == 0 && id == 0x1f43b675 || depth == 1 && id == 0xa0) && matroskaBlocks(payload, depth+1) {
			return true
		}
		if size > uint64(len(body)-header) {
			return false
		}
		body = body[header+int(size):]
	}
	return false
}

func ebmlHeader(body []byte) (id, size uint64, header int) {
	if len(body) == 0 {
		return 0, 0, 0
	}
	idWidth := bits.LeadingZeros8(body[0]) + 1
	if idWidth > 4 || idWidth >= len(body) {
		return 0, 0, 0
	}
	for _, b := range body[:idWidth] {
		id = id<<8 | uint64(b)
	}
	body = body[idWidth:]
	sizeWidth := bits.LeadingZeros8(body[0]) + 1
	if sizeWidth > 8 || sizeWidth > len(body) {
		return 0, 0, 0
	}
	size = uint64(body[0] & (0xff >> sizeWidth))
	for _, b := range body[1:sizeWidth] {
		size = size<<8 | uint64(b)
	}
	if size == (uint64(1)<<(7*sizeWidth))-1 {
		size = ^uint64(0) // Unknown segment or cluster length.
	}
	return id, size, idWidth + sizeWidth
}
func readPlaylist(ctx context.Context, current, already string, get func(string) ([]byte, int, error)) error {
	for depth := 0; depth < 4; depth++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		data := []byte(already)
		if depth > 0 || already == "" {
			var status int
			var err error
			data, status, err = get(current)
			if err != nil || !mediaResponse(status) || len(data) == 0 {
				return fmt.Errorf("hls %d %v", status, err)
			}
		}
		if !isPlaylist(data) {
			if mediaBytes(data, true) {
				return nil
			}
			return fmt.Errorf("playlist did not lead to a media segment")
		}
		next := ""
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				next = line
				break
			}
		}
		if next == "" {
			return fmt.Errorf("empty playlist")
		}
		base, err := url.Parse(current)
		if err != nil {
			return err
		}
		ref, err := url.Parse(next)
		if err != nil {
			return err
		}
		resolved := base.ResolveReference(ref)
		if resolved.Host != base.Host || resolved.Scheme != base.Scheme {
			return fmt.Errorf("segment left the server")
		}
		current = resolved.String()
		already = ""
	}
	return fmt.Errorf("playlist too deep")
}
