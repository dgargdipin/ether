package transcode

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type headerBudgetReader struct {
	r          *bytes.Reader
	bytesRead  atomic.Int64
	maxOffset  atomic.Int64
	readCalled atomic.Int64
}

func TestCompleteMatroskaSubtitleTracksAfterPartialProbe(t *testing.T) {
	tracks := el(mkvTracks,
		// No native video timing or decoder config. FFprobe supplied the
		// playable audio and video facts, but omitted the picture subtitles.
		el(mkvTrackEntry, elU(mkvTrackNumber, 1), elU(mkvTrackType, 1), elS(mkvCodecID, "V_MPEGH/ISO/HEVC")),
		el(mkvTrackEntry, elU(mkvTrackNumber, 2), elU(mkvTrackType, 2), elS(mkvCodecID, "A_TRUEHD")),
		el(mkvTrackEntry, elU(mkvTrackNumber, 7), elU(mkvTrackType, 0x11), elS(mkvCodecID, "S_HDMV/PGS"), elS(mkvLanguage, "eng"), elU(mkvFlagForced, 1)),
		el(mkvTrackEntry, elU(mkvTrackNumber, 8), elU(mkvTrackType, 0x11), elS(mkvCodecID, "S_VOBSUB")),
		el(mkvTrackEntry, elU(mkvTrackNumber, 9), elU(mkvTrackType, 0x11), elS(mkvCodecID, "S_DVBSUB")),
		el(mkvTrackEntry, elU(mkvTrackNumber, 10), elU(mkvTrackType, 0x11), elS(mkvCodecID, "S_TEXT/UTF8")),
	)
	file := append(el(mkvEBML, elS(mkvDocType, "matroska")), el(mkvSegment, tracks)...)
	ctx := context.Background()
	info := core.MediaInfo{Container: "mkv", Duration: time.Hour, StreamListIncomplete: true, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160},
		{Index: 1, Type: "audio", Codec: "truehd", Channels: 8, SampleRate: 48000},
		{Index: 3, Type: "subtitle", Codec: "unknown"},
		{Index: 5, Type: "subtitle", Codec: "subrip", Title: "Existing text"},
	}}
	header := ReadMatroskaTracks(ctx, bytes.NewReader(file), int64(len(file)))
	wrong := core.CloneMediaInfo(info)
	wrong.Streams[2].Index = 0 // mismatched index is unsafe to supplement
	CompleteMatroskaSubtitleTracks(&wrong, header)
	if !wrong.StreamListIncomplete || len(wrong.Streams) != 4 {
		t.Fatal("merged tracks with contradictory indexes")
	}
	if !NeedsMatroskaSubtitleTracks(&info) {
		t.Fatal("did not identify an unknown subtitle codec")
	}
	CompleteMatroskaSubtitleTracks(&info, header)
	if len(info.Streams) != 6 || info.StreamListIncomplete || info.Streams[1].Codec != "truehd" || info.Streams[5].Title != "Existing text" {
		t.Fatalf("unexpected completed probe: %+v", info)
	}
	for i, codec := range []string{"pgs", "vobsub", "dvbsub"} {
		index := i + 2
		st := info.Streams[index]
		if st.Type != "subtitle" || st.Codec != codec || st.Index != index || st.ContainerTrackID != i+7 || st.External {
			t.Fatalf("subtitle %d: %+v", i, st)
		}
	}
	if st := info.Streams[2]; st.Language != "eng" || !st.Forced {
		t.Fatalf("PGS track lost its declaration: %+v", st)
	}
	if NeedsMatroskaSubtitleTracks(&info) {
		t.Fatal("known subtitle codecs should skip completion")
	}
	info.Streams = info.Streams[:2]
	CompleteMatroskaSubtitleTracks(&info, nil)
	if !info.StreamListIncomplete {
		t.Fatal("an unavailable header cannot confirm an empty subtitle list")
	}
	CompleteMatroskaSubtitleTracks(&info, header[:2])
	if info.StreamListIncomplete {
		t.Fatal("a matching header can confirm an empty subtitle list")
	}
}

func (r *headerBudgetReader) ReadMetadataAtContext(_ context.Context, p []byte, off int64) (int, error) {
	r.readCalled.Add(1)
	n, err := r.r.ReadAt(p, off)
	r.bytesRead.Add(int64(n))
	end := off + int64(n)
	for {
		cur := r.maxOffset.Load()
		if end <= cur || r.maxOffset.CompareAndSwap(cur, end) {
			break
		}
	}
	return n, err
}

func (r *headerBudgetReader) ReadAt(p []byte, off int64) (int, error) {
	return r.ReadMetadataAtContext(context.Background(), p, off)
}

func TestProbeHeaderReadsContainerHeaderOnlyWithinBudget(t *testing.T) {
	avcc := fixturePrivate(t, "h264_aac_srt_chapters.mkv", "V_MPEG4/ISO/AVC")
	tracks := el(mkvTracks,
		el(mkvTrackEntry,
			elU(mkvTrackNumber, 1), elU(mkvTrackType, 1), elS(mkvCodecID, "V_MPEG4/ISO/AVC"),
			el(mkvCodecPrivate, avcc), elU(mkvDefaultDur, 41708333),
			el(mkvVideo, elU(mkvPixelWidth, 1920), elU(mkvPixelHeight, 1080))),
		el(mkvTrackEntry,
			elU(mkvTrackNumber, 2), elU(mkvTrackType, 2), elS(mkvCodecID, "A_EAC3"),
			elU(mkvFlagDefault, 1), elS(mkvLanguage, "jpn"),
			el(mkvAudio, elF(mkvSampling, 48000), elU(mkvChannels, 6))),
		el(mkvTrackEntry,
			elU(mkvTrackNumber, 3), elU(mkvTrackType, 2), elS(mkvCodecID, "A_EAC3"),
			elU(mkvFlagDefault, 0), elS(mkvLanguage, "eng"),
			el(mkvAudio, elF(mkvSampling, 48000), elU(mkvChannels, 6))),
	)
	info := el(mkvInfo, elU(mkvTimecodeScl, 1000000), elF(mkvDuration, 5_400_000))
	// Large cluster payload well past the header budget to confirm ProbeHeader
	// never walks media clusters or tail tags.
	cluster := el(mkvCluster, make([]byte, 3<<20))
	body := bytes.Join([][]byte{info, tracks, cluster}, nil)
	file := append(el(mkvEBML, elS(mkvDocType, "matroska")), elUnknown(mkvSegment, body)...)

	src := &headerBudgetReader{r: bytes.NewReader(file)}
	budget := 512 << 10
	got, err := ProbeHeader(context.Background(), src, int64(len(file)), budget)
	if err != nil {
		t.Fatalf("ProbeHeader: %v", err)
	}
	if got.Video() == nil || got.Video().Height != 1080 {
		t.Fatalf("video = %+v, want 1080p", got.Video())
	}
	var langs []string
	for _, st := range got.Streams {
		if st.Type == "audio" {
			langs = append(langs, st.Language)
		}
	}
	if len(langs) != 2 || langs[0] != "jpn" || langs[1] != "eng" {
		t.Fatalf("audio languages = %v, want [jpn eng]", langs)
	}
	if read := src.bytesRead.Load(); read > int64(budget) {
		t.Fatalf("read %d bytes, exceeds budget %d", read, budget)
	}
	if maxOff := src.maxOffset.Load(); maxOff > int64(budget) {
		t.Fatalf("read up to offset %d, expected header-only read <= %d", maxOff, budget)
	}

	// A budget too small to hold the Tracks element fails cleanly with ErrProbeIncomplete.
	tiny := &headerBudgetReader{r: bytes.NewReader(file)}
	if _, err := ProbeHeader(context.Background(), tiny, int64(len(file)), 64); !errors.Is(err, ErrProbeIncomplete) {
		t.Fatalf("tiny budget err = %v, want ErrProbeIncomplete", err)
	}
}

func TestMatroskaHeaderSuppliesOnlyMatchingExplicitAudioTags(t *testing.T) {
	tracks := el(mkvTracks,
		el(mkvTrackEntry, elU(mkvTrackNumber, 1), elU(mkvTrackType, 1), elS(mkvCodecID, "V_MPEGH/ISO/HEVC")),
		el(mkvTrackEntry, elU(mkvTrackNumber, 3), elU(mkvTrackType, 2), elS(mkvCodecID, "A_EAC3"), elS(mkvLanguage, "jpn")),
		el(mkvTrackEntry, elU(mkvTrackNumber, 5), elU(mkvTrackType, 2), elS(mkvCodecID, "A_AAC"), elS(mkvLanguageBCP, "pt-BR")),
		el(mkvTrackEntry, elU(mkvTrackNumber, 6), elU(mkvTrackType, 2), elS(mkvCodecID, "A_AAC")),
		el(mkvTrackEntry, elU(mkvTrackNumber, 7), elU(mkvTrackType, 2), elS(mkvCodecID, "A_AAC"), elS(mkvLanguage, "fra")),
	)
	file := append(el(mkvEBML, elS(mkvDocType, "matroska")), el(mkvSegment, tracks)...)
	header := ReadMatroskaTracks(t.Context(), bytes.NewReader(file), int64(len(file)))
	original := core.MediaInfo{Container: "mkv", Duration: time.Hour, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Width: 1920, Height: 1080},
		{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, SampleRate: 48000},
		{Index: 2, Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000},
		{Index: 3, Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000},
		{Index: 4, Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "deu"},
	}}
	info := original
	CompleteMatroskaSubtitleTracks(&info, header)
	if info.StreamListIncomplete || len(info.Streams) != 5 || info.Streams[1].Language != "jpn" || info.Streams[2].Language != "pt-br" || info.Streams[3].Language != "" || info.Streams[4].Language != "deu" || original.Streams[1].Language != "" {
		t.Fatalf("audio facts: %+v", info.Streams)
	}
	header[4].Type = "video"
	info = original
	CompleteMatroskaSubtitleTracks(&info, header)
	if !info.StreamListIncomplete || info.Streams[1].Language != "" {
		t.Fatal("mismatched header supplied a language")
	}
}
