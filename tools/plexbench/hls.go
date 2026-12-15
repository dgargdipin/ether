package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/textclip"
)

const hlsProfileExtra = "add-transcode-target(type=videoProfile&context=all&protocol=hls&container=mpegts&videoCodec=h264,hevc&audioCodec=aac,eac3,ac3)"

type hlsSegment struct {
	URI      string
	Duration float64
}

type hlsPlaylist struct {
	InitURI  string
	Segments []hlsSegment
	EndList  bool
}

func hlsQuery(ratingKey, sessID string, offsetSec float64, maxBitrateKbps int) url.Values {
	q := url.Values{
		"path":         {"/library/metadata/" + ratingKey},
		"session":      {sessID},
		"protocol":     {"hls"},
		"directPlay":   {"0"},
		"directStream": {"1"},
		"mediaIndex":   {"0"},
		"partIndex":    {"0"},
		"offset":       {strconv.FormatFloat(offsetSec, 'f', 1, 64)},
		"location":     {"lan"},
	}
	if maxBitrateKbps > 0 {
		q.Set("maxVideoBitrate", strconv.Itoa(maxBitrateKbps))
	}
	return q
}

func runHLSStream(ctx context.Context, client *http.Client, cfg benchConfig, index int, ratingKey string, existing *streamReport) streamReport {
	var rep streamReport
	var sessID string
	if existing != nil {
		rep = *existing
		sessID = rep.SessionID
		rep.Error = ""
	} else {
		sessID = fmt.Sprintf("plexbench-%d-%s", index+1, randHex(6))
		rep = streamReport{
			StreamIndex:  index + 1,
			SessionID:    sessID,
			RatingKey:    ratingKey,
			StartedAt:    time.Now().UTC(),
			StatusCounts: map[int]int{},
		}
	}
	rep.Mode = "hls"

	curBitrate := cfg.MaxBitrateKbps

	// If not already decided (direct hls mode), run HLS decision first.
	var durMS int64
	if existing == nil {
		q := hlsQuery(ratingKey, sessID, 0, curBitrate)
		decStart := time.Now()
		var dec decisionResponse
		decStatus, err := plexJSONStatusWithProfile(ctx, client, cfg, sessID, "/video/:/transcode/universal/decision?"+q.Encode(), hlsProfileExtra, &dec)
		rep.DecisionMS = ms(time.Since(decStart))
		if decStatus > 0 {
			rep.StatusCounts[decStatus]++
		}
		if err != nil {
			rep.Error = fmt.Sprintf("hls decision: %v", err)
			return rep
		}
		if len(dec.MediaContainer.Metadata) > 0 {
			meta := dec.MediaContainer.Metadata[0]
			rep.Title = meta.Title
			durMS = meta.Duration
			if len(meta.Media) > 0 {
				rep.Resolution = meta.Media[0].VideoResolution
				rep.Container = meta.Media[0].Container
				rep.BitrateKbps = meta.Media[0].Bitrate
				if len(meta.Media[0].Part) > 0 {
					part := meta.Media[0].Part[0]
					rep.FileSizeBytes = part.Size
				}
			}
		}
		if dec.MediaContainer.GeneralDecisionCode >= 2000 {
			reason := strings.TrimSpace(dec.MediaContainer.GeneralDecisionText)
			if reason == "" {
				reason = "HLS decision rejected"
			}
			rep.Error = fmt.Sprintf("hls decision rejected (code %d): %s", dec.MediaContainer.GeneralDecisionCode, reason)
			return rep
		}
	} else {
		durMS = existing.DurationMS
	}
	rep.DurationMS = durMS

	defer stopHLSSession(client, cfg, sessID)

	startPlaylist := func(offsetSec float64, maxBitrate int) (variantURL string, pl hlsPlaylist, manifestDur time.Duration, err error) {
		t0 := time.Now()
		q := hlsQuery(ratingKey, sessID, offsetSec, maxBitrate)
		masterPath := "/video/:/transcode/universal/start.m3u8?" + q.Encode()
		masterBody, status, err := fetchText(ctx, client, cfg, sessID, masterPath, hlsProfileExtra)
		if status > 0 {
			rep.StatusCounts[status]++
		}
		if err != nil {
			return "", hlsPlaylist{}, time.Since(t0), fmt.Errorf("start.m3u8: %w", err)
		}
		variantRel := firstVariantURI(masterBody)
		if variantRel == "" {
			// Already a media playlist.
			return masterPath, parseMediaPlaylist(masterBody), time.Since(t0), nil
		}
		variantPath, err := resolveRelativePath(masterPath, variantRel)
		if err != nil {
			return "", hlsPlaylist{}, time.Since(t0), fmt.Errorf("resolve variant %q: %w", variantRel, err)
		}
		varBody, vStatus, err := fetchText(ctx, client, cfg, sessID, variantPath, hlsProfileExtra)
		if vStatus > 0 {
			rep.StatusCounts[vStatus]++
		}
		if err != nil {
			return "", hlsPlaylist{}, time.Since(t0), fmt.Errorf("variant m3u8: %w", err)
		}
		return variantPath, parseMediaPlaylist(varBody), time.Since(t0), nil
	}

	variantPath, pl, manifestDur, err := startPlaylist(0, curBitrate)
	rep.ManifestMS = ms(manifestDur)
	if err != nil {
		rep.Error = err.Error()
		return rep
	}

	var initFetched string
	fetchInit := func(varPath, initURI string) error {
		if initURI == "" || initURI == initFetched {
			return nil
		}
		p, err := resolveRelativePath(varPath, initURI)
		if err != nil {
			return err
		}
		_, _, n, st, err := fetchBytes(ctx, client, cfg, sessID, p, hlsProfileExtra)
		if st > 0 {
			rep.StatusCounts[st]++
		}
		if err != nil {
			return fmt.Errorf("init segment: %w", err)
		}
		rep.BytesRead += n
		initFetched = initURI
		return nil
	}

	if err := fetchInit(variantPath, pl.InitURI); err != nil {
		rep.Error = err.Error()
		return rep
	}

	sendTimeline(ctx, client, cfg, sessID, ratingKey, "playing", 0, durMS)
	var curPosMS int64
	defer func() {
		sendTimeline(context.Background(), client, cfg, sessID, ratingKey, "stopped", curPosMS, durMS)
	}()

	streamStart := time.Now()
	deadline := streamStart.Add(cfg.Duration)
	var chunkLatencies []float64
	var seekTTFBs []float64
	var seekLatencies []float64
	var seqBytes int64
	seenSegs := map[string]bool{}
	firstSeg := true
	seekIdx := 0
	nextSeekAt := streamStart.Add(cfg.SeekEvery)

	for time.Now().Before(deadline) && ctx.Err() == nil {
		// Execute scripted seek if due.
		if seekIdx < len(cfg.Seeks) && !time.Now().Before(nextSeekAt) {
			op := cfg.Seeks[seekIdx]
			seekIdx++
			nextSeekAt = time.Now().Add(cfg.SeekEvery)
			targetMS := applySeek(curPosMS, durMS, op)
			seekStart := time.Now()
			// Plex HLS seek: decision + start.m3u8 at new offset, then first segment.
			sq := hlsQuery(ratingKey, sessID, float64(targetMS)/1000.0, curBitrate)
			var sdec decisionResponse
			sStatus, serr := plexJSONStatusWithProfile(ctx, client, cfg, sessID, "/video/:/transcode/universal/decision?"+sq.Encode(), hlsProfileExtra, &sdec)
			if sStatus > 0 {
				rep.StatusCounts[sStatus]++
			}
			if serr != nil {
				rep.Error = fmt.Sprintf("hls seek %s decision: %v", op.Raw, serr)
				return rep
			}
			vPath, newPL, _, serr := startPlaylist(float64(targetMS)/1000.0, curBitrate)
			if serr != nil {
				rep.Error = fmt.Sprintf("hls seek %s playlist: %v", op.Raw, serr)
				return rep
			}
			variantPath = vPath
			pl = newPL
			seenSegs = map[string]bool{}
			initFetched = ""
			if serr := fetchInit(variantPath, pl.InitURI); serr != nil {
				rep.Error = fmt.Sprintf("hls seek %s: %v", op.Raw, serr)
				return rep
			}
			// A seek only counts once a media segment actually arrives; an
			// empty playlist is a failed seek.
			if len(pl.Segments) == 0 {
				rep.Error = fmt.Sprintf("hls seek %s: playlist has no media segments", op.Raw)
				return rep
			}
			seg := pl.Segments[0]
			segPath, rerr := resolveRelativePath(variantPath, seg.URI)
			if rerr != nil {
				rep.Error = fmt.Sprintf("hls seek %s seg path: %v", op.Raw, rerr)
				return rep
			}
			segStart := time.Now()
			segTTFB, _, n, st, rerr := fetchBytes(ctx, client, cfg, sessID, segPath, hlsProfileExtra)
			if st > 0 {
				rep.StatusCounts[st]++
			}
			if rerr != nil {
				rep.Error = fmt.Sprintf("hls seek %s seg read: %v", op.Raw, rerr)
				return rep
			}
			seenSegs[seg.URI] = true
			rep.ChunksOK++
			rep.BytesRead += n
			seqBytes += n
			seekTTFB := segStart.Sub(seekStart) + segTTFB
			seekTTFBs = append(seekTTFBs, ms(seekTTFB))
			seekLatencies = append(seekLatencies, ms(time.Since(seekStart)))
			rep.SeekTTFBsMS = seekTTFBs
			rep.SeekLatenciesMS = seekLatencies
			rep.SeeksOK++
			curPosMS = targetMS
			sendTimeline(ctx, client, cfg, sessID, ratingKey, "playing", curPosMS, durMS)
			continue
		}

		// Pick next unseen segment.
		var nextSeg *hlsSegment
		for i := range pl.Segments {
			if !seenSegs[pl.Segments[i].URI] {
				nextSeg = &pl.Segments[i]
				break
			}
		}
		if nextSeg == nil {
			if pl.EndList {
				break
			}
			// Poll variant playlist for new segments.
			select {
			case <-ctx.Done():
				break
			case <-time.After(250 * time.Millisecond):
			}
			varBody, vStatus, rerr := fetchText(ctx, client, cfg, sessID, variantPath, hlsProfileExtra)
			if vStatus > 0 {
				rep.StatusCounts[vStatus]++
			}
			if rerr != nil {
				rep.Error = fmt.Sprintf("refresh variant m3u8: %v", rerr)
				return rep
			}
			pl = parseMediaPlaylist(varBody)
			continue
		}

		segPath, rerr := resolveRelativePath(variantPath, nextSeg.URI)
		if rerr != nil {
			rep.Error = fmt.Sprintf("segment path %q: %v", nextSeg.URI, rerr)
			return rep
		}
		ttfb, dur, n, status, rerr := fetchBytes(ctx, client, cfg, sessID, segPath, hlsProfileExtra)
		if status > 0 {
			rep.StatusCounts[status]++
		}
		if rerr != nil {
			rep.Error = fmt.Sprintf("hls segment %s: %v", nextSeg.URI, rerr)
			return rep
		}
		if firstSeg {
			rep.TTFBMS = ms(ttfb)
			firstSeg = false
		}
		seenSegs[nextSeg.URI] = true
		rep.ChunksOK++
		rep.BytesRead += n
		seqBytes += n
		chunkLatencies = append(chunkLatencies, ms(dur))

		segPlaySec := nextSeg.Duration
		if segPlaySec <= 0 {
			segPlaySec = 2.0
		}
		curPosMS += int64(segPlaySec * 1000)

		if dur.Seconds() > segPlaySec {
			rep.Stalls++
			rep.StallMS += ms(dur) - segPlaySec*1000.0
		} else if cfg.Pace {
			sleepFor := time.Duration((segPlaySec - dur.Seconds()) * float64(time.Second))
			remaining := time.Until(deadline)
			if seekIdx < len(cfg.Seeks) {
				untilSeek := time.Until(nextSeekAt)
				if untilSeek < remaining {
					remaining = untilSeek
				}
			}
			if sleepFor > remaining {
				sleepFor = remaining
			}
			if sleepFor > 0 {
				select {
				case <-ctx.Done():
				case <-time.After(sleepFor):
				}
			}
		}
	}

	elapsed := time.Since(streamStart).Seconds()
	if elapsed > 0 && seqBytes > 0 {
		rep.AvgMbps = round2((float64(seqBytes) * 8.0) / elapsed / 1_000_000.0)
	}
	rep.ChunkP50MS = percentile(chunkLatencies, 50)
	rep.ChunkP95MS = percentile(chunkLatencies, 95)
	rep.ChunkMaxMS = percentile(chunkLatencies, 100)
	rep.SeekTTFBP50MS = seekPercentile(seekTTFBs, 50)
	rep.SeekTTFBP95MS = seekPercentile(seekTTFBs, 95)
	rep.SeekTTFBMaxMS = seekPercentile(seekTTFBs, 100)
	rep.SeekP50MS = seekPercentile(seekLatencies, 50)
	rep.SeekP95MS = seekPercentile(seekLatencies, 95)
	rep.SeekMaxMS = seekPercentile(seekLatencies, 100)
	rep.StallMS = round2(rep.StallMS)
	rep.Passed = true
	return rep
}

func stopHLSSession(client *http.Client, cfg benchConfig, sessID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q := url.Values{"session": {sessID}}
	_, _ = plexJSONStatusWithProfile(ctx, client, cfg, sessID, "/video/:/transcode/universal/stop?"+q.Encode(), hlsProfileExtra, nil)
}

func firstVariantURI(master string) string {
	lines := strings.Split(master, "\n")
	expectURI := false
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF") {
			expectURI = true
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if expectURI {
			return line
		}
	}
	return ""
}

func parseMediaPlaylist(body string) hlsPlaylist {
	var pl hlsPlaylist
	var nextDur float64
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-MAP:") {
			if idx := strings.Index(line, `URI="`); idx >= 0 {
				rest := line[idx+5:]
				if end := strings.Index(rest, `"`); end >= 0 {
					pl.InitURI = rest[:end]
				}
			}
			continue
		}
		if strings.HasPrefix(line, "#EXTINF:") {
			val := strings.TrimPrefix(line, "#EXTINF:")
			if comma := strings.Index(val, ","); comma >= 0 {
				val = val[:comma]
			}
			if d, err := strconv.ParseFloat(strings.TrimSpace(val), 64); err == nil {
				nextDur = d
			}
			continue
		}
		if line == "#EXT-X-ENDLIST" {
			pl.EndList = true
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		pl.Segments = append(pl.Segments, hlsSegment{URI: line, Duration: nextDur})
		nextDur = 0
	}
	return pl
}

func resolveRelativePath(basePath, ref string) (string, error) {
	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		u, err := url.Parse(ref)
		if err != nil {
			return "", err
		}
		return u.RequestURI(), nil
	}
	bu, err := url.Parse("http://ether.local" + basePath)
	if err != nil {
		return "", err
	}
	ru, err := bu.Parse(ref)
	if err != nil {
		return "", err
	}
	return ru.RequestURI(), nil
}

func fetchText(ctx context.Context, client *http.Client, cfg benchConfig, sessID, path, profileExtra string) (string, int, error) {
	rctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	req, err := plexRequestWithProfile(rctx, cfg, sessID, path, profileExtra)
	if err != nil {
		return "", 0, err
	}
	req.Header.Del("Accept")
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 160 {
			snippet = textclip.Bytes(snippet, 160)
		}
		return "", resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet)
	}
	return string(body), resp.StatusCode, nil
}

func fetchBytes(ctx context.Context, client *http.Client, cfg benchConfig, sessID, path, profileExtra string) (ttfb, total time.Duration, n int64, status int, err error) {
	t0 := time.Now()
	rctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	req, err := plexRequestWithProfile(rctx, cfg, sessID, path, profileExtra)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	req.Header.Del("Accept")
	resp, err := client.Do(req)
	if err != nil {
		return 0, time.Since(t0), 0, 0, err
	}
	defer resp.Body.Close()
	status = resp.StatusCode
	if status < 200 || status >= 300 {
		ttfb = time.Since(t0)
		_, _ = io.Copy(io.Discard, resp.Body)
		return ttfb, time.Since(t0), 0, status, fmt.Errorf("HTTP %d", status)
	}
	ttfb, n, err = readBodyWithTTFB(t0, resp.Body)
	if err == nil && n == 0 {
		err = fmt.Errorf("empty media segment")
	}
	return ttfb, time.Since(t0), n, status, err
}
