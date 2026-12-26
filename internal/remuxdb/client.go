// Package remuxdb reads probed media facts for torrent files from RemuxDB, a
// shared database that media servers fill with what they probe during
// playback.
package remuxdb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/httpclient"
)

// BaseURL is the public instance.
const BaseURL = "https://remuxdb.1632022.xyz"

// maxBody bounds one answer. A popular film lists hundreds of probed files
// with their chapter lists, a few MiB in all.
const maxBody = 32 << 20

// Version is one probed file and every source known to hold it.
type Version struct {
	ContentHash string   `json:"content_hash"`
	Container   string   `json:"container"`
	Duration    float64  `json:"duration"` // seconds
	Size        int64    `json:"size"`
	Bitrate     int64    `json:"bitrate"` // bits per second
	Sources     []Source `json:"sources"`
	Tracks      []Track  `json:"tracks"`
}

// Source names where a probed file came from. Usenet sources carry an
// indexer name and release id instead of a torrent.
type Source struct {
	Kind            string `json:"kind"`
	Filename        string `json:"filename"`
	TorrentInfoHash string `json:"torrent_info_hash"`
	TorrentFileIdx  *int   `json:"torrent_file_idx"`
}

// Track is one stream as ffprobe reported it.
type Track struct {
	Kind              string  `json:"kind"` // video, audio, subtitle
	Idx               int     `json:"idx"`
	IsDefault         bool    `json:"is_default"`
	IsForced          bool    `json:"is_forced"`
	IsHearingImpaired bool    `json:"is_hearing_impaired"`
	IsExternal        bool    `json:"is_external"`
	HDR10PlusPresent  bool    `json:"hdr10_plus_present"`
	Codec             string  `json:"codec"`
	Language          string  `json:"language"`
	Title             string  `json:"title"`
	Profile           string  `json:"profile"`
	Level             int     `json:"level"`
	BitRate           int64   `json:"bit_rate"`
	BitDepth          int     `json:"bit_depth"`
	PixelFormat       string  `json:"pixel_format"`
	Width             int     `json:"width"`
	Height            int     `json:"height"`
	FPS               float64 `json:"fps"`
	AspectRatio       string  `json:"aspect_ratio"`
	ColorPrimaries    string  `json:"color_primaries"`
	ColorRange        string  `json:"color_range"`
	ColorSpace        string  `json:"color_space"`
	ColorTransfer     string  `json:"color_transfer"`
	DVProfile         int     `json:"dv_profile"`
	Channels          int     `json:"channels"`
	SampleRate        int     `json:"sample_rate"`
	ChannelLayout     string  `json:"channel_layout"`
}

// TitleID is the id RemuxDB files a title under: the IMDb id for a movie,
// the show's IMDb id plus season and episode for an episode. Season zero
// can match when the service has that special under the same number.
func TitleID(t *core.Title) string {
	if t == nil {
		return ""
	}
	switch t.Type {
	case core.TypeMovie:
		return imdbID(t.IDs.IMDB)
	case core.TypeEpisode:
		show := imdbID(t.ShowIDs.IMDB)
		if show == "" || t.Season < 0 || t.Episode <= 0 {
			return ""
		}
		return show + ":" + strconv.Itoa(t.Season) + ":" + strconv.Itoa(t.Episode)
	}
	return ""
}

func imdbID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) < 3 || !strings.HasPrefix(id, "tt") {
		return ""
	}
	for _, r := range id[2:] {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return id
}

// Fetch lists the probed files RemuxDB holds for id. RemuxDB requires a
// client id; a 404 means it has none.
func Fetch(ctx context.Context, client *http.Client, baseURL, clientID, id string) ([]Version, error) {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		baseURL = BaseURL
	}
	endpoint := strings.TrimRight(baseURL, "/") + "/api/media/" + url.PathEscape(id) + "/versions"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", httpclient.UserAgent())
	req.Header.Set("X-Client-Id", clientID)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("remuxdb: HTTP %d", resp.StatusCode)
	}
	lr := &io.LimitedReader{R: resp.Body, N: maxBody + 1}
	decoder := json.NewDecoder(lr)
	var out []Version
	err = decoder.Decode(&out)
	if err == nil && out != nil {
		var extra json.RawMessage
		if trailing := decoder.Decode(&extra); trailing != io.EOF {
			err = fmt.Errorf("unexpected data after versions array")
		}
	}
	if lr.N <= 0 {
		return nil, fmt.Errorf("remuxdb: response exceeds %d bytes", maxBody)
	}
	if err != nil {
		return nil, fmt.Errorf("remuxdb: decode: %w", err)
	}
	if out == nil {
		return nil, fmt.Errorf("remuxdb: expected a versions array")
	}
	return out, nil
}
