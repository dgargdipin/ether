package livetv

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// LiveCaptionMediaParam requests the media playlist at the same scoped URL
// as its caption master. Keeping the path preserves relative segment URLs
// through the Plex, Jellyfin, and Vela adapters.
const LiveCaptionMediaParam = "caption-media"

type captionPlaylistKind uint8

const (
	captionPlaylistUnset captionPlaylistKind = iota
	captionPlaylistMedia
	captionPlaylistMaster
)

// The registered T.35 A/53 header is identical inside Annex B and fMP4
// video samples. Confirm the caption-data flag and a valid caption packet,
// so a GA94 provider identifier alone cannot advertise a caption track.
func a53CaptionPackets(data []byte) bool {
	header := []byte{0xb5, 0x00, 0x31, 'G', 'A', '9', '4', 0x03}
	for {
		at := bytes.Index(data, header)
		if at < 0 {
			return false
		}
		data = data[at+len(header):]
		if len(data) < 2 {
			return false
		}
		count := int(data[0] & 0x1f)
		if data[0]&0x40 == 0 || len(data) < 2+3*count {
			continue
		}
		for packet := range count {
			if data[2+3*packet]&0xfc == 0xfc {
				return true
			}
		}
	}
}

func serveLiveCaptionMaster(w http.ResponseWriter, r *http.Request, ss *session, tl *ownedTimeline, prefix string) bool {
	switch ss.caps.Protocol {
	case "vela", "plex", "jellyfin", "emby":
	default:
		return false
	}
	query := r.URL.Query()
	if query.Get(LiveCaptionMediaParam) == "1" {
		return false
	}
	tl.mu.Lock()
	hasCaptions := tl.hasA53Captions
	bandwidth := int64(1_000_000)
	if hasCaptions {
		for _, seg := range tl.window {
			if seg.dur > 0 {
				bandwidth = max(bandwidth, int64(len(seg.data))*8*int64(time.Second)/int64(seg.dur))
			}
		}
	}
	tl.mu.Unlock()

	ss.mu.Lock()
	if ss.captionPlaylist == captionPlaylistUnset {
		ss.captionPlaylist = captionPlaylistMedia
		if hasCaptions {
			ss.captionPlaylist = captionPlaylistMaster
		}
	}
	master := ss.captionPlaylist == captionPlaylistMaster
	ss.mu.Unlock()
	if !master {
		return false
	}

	child := url.Values{LiveCaptionMediaParam: {"1"}}
	if offset := query.Get("offset"); offset != "" {
		child.Set("offset", offset)
	}
	codecAttribute := captionVariantCodecAttribute(tl)
	media := withAuth(prefix+"index.m3u8?"+child.Encode(), ss.streamGrant)
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodHead {
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:7\n"+
			"#EXT-X-MEDIA:TYPE=CLOSED-CAPTIONS,GROUP-ID=\"cc\",NAME=\"CC1\",INSTREAM-ID=\"CC1\",DEFAULT=NO,AUTOSELECT=YES\n"+
			"#EXT-X-STREAM-INF:BANDWIDTH=%d%s,CLOSED-CAPTIONS=\"cc\"\n%s\n", bandwidth, codecAttribute, media)
	}
	return true
}

// Media3 uses the variant's codecs to prepare declared caption tracks before
// it reads the media. Read the actual fMP4 init so an encoded variant describes
// the output rather than the provider's input codecs.
func captionVariantCodecAttribute(tl *ownedTimeline) string {
	_, tracks, ok := tl.dashInit("")
	if !ok {
		return ""
	}
	var video, audio string
	for _, track := range tracks {
		if track.Codec == "" || strings.ContainsAny(track.Codec, "\",\r\n") {
			return ""
		}
		switch track.Kind {
		case "video":
			if video != "" {
				return ""
			}
			video = track.Codec
		case "audio":
			if audio != "" {
				return ""
			}
			audio = track.Codec
		}
	}
	if video == "" {
		return ""
	}
	if audio != "" {
		video += "," + audio
	}
	return `,CODECS="` + video + `"`
}
