package sessions

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type explainingRemote struct {
	DistributedHLS
	reason string
}

func (r explainingRemote) Supports(core.HLSRequest) bool            { return r.reason == "" }
func (r explainingRemote) UnsupportedReason(core.HLSRequest) string { return r.reason }

type plainRemote struct {
	DistributedHLS
	ok bool
}

func (r plainRemote) Supports(core.HLSRequest) bool { return r.ok }

func TestLocalConversionIsExplained(t *testing.T) {
	video := core.MediaInfo{Streams: []core.StreamInfo{{Type: "video"}}}
	conv := core.HLSRequest{Info: video, Decision: core.Decision{Kind: core.DecisionTranscode, SubtitleStream: -1}}
	var buf bytes.Buffer
	b := &Broker{deps: BrokerDeps{Logger: slog.New(slog.NewTextHandler(&buf, nil))}}
	logged := func() string {
		defer buf.Reset()
		return buf.String()
	}

	b.logLocalConversion("s1", explainingRemote{reason: "audio filters"}, conv, true)
	if out := logged(); !strings.Contains(out, `msg="video conversion kept on this node"`) || !strings.Contains(out, `reason="audio filters"`) || !strings.Contains(out, "session=s1") {
		t.Fatalf("missing explanation: %s", out)
	}
	subs := conv
	subs.TextSubtitleStreams = []int{2}
	b.logLocalConversion("s2", explainingRemote{}, subs, true)
	if out := logged(); !strings.Contains(out, `reason="text subtitles"`) {
		t.Fatalf("text subtitles not named: %s", out)
	}
	rungs := conv
	rungs.QualityRungs = true
	b.logLocalConversion("s3", explainingRemote{}, rungs, true)
	if out := logged(); !strings.Contains(out, `reason="adaptive quality ladder"`) {
		t.Fatalf("quality ladder not named: %s", out)
	}
	// The Plex path does not keep ladders local, so a ladder alone is no reason.
	b.logLocalConversion("s4", explainingRemote{}, rungs, false)
	if out := logged(); out != "" {
		t.Fatalf("supported ladder logged on the Plex path: %s", out)
	}
	b.logLocalConversion("s5", plainRemote{}, conv, true)
	if out := logged(); !strings.Contains(out, `reason="not supported by remote encoders"`) {
		t.Fatalf("fallback reason missing: %s", out)
	}

	// Nothing is logged without a cluster path, for copies, or for audio-only.
	b.logLocalConversion("s6", nil, conv, true)
	copyReq := conv
	copyReq.Decision.VideoCopy = true
	b.logLocalConversion("s7", explainingRemote{reason: "audio filters"}, copyReq, true)
	audio := conv
	audio.Info = core.MediaInfo{Streams: []core.StreamInfo{{Type: "audio"}}}
	b.logLocalConversion("s8", explainingRemote{reason: "audio filters"}, audio, true)
	if out := logged(); out != "" {
		t.Fatalf("logged a non-conversion: %s", out)
	}
}
