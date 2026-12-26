package transcode

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hoststat"
)

func TestAutomaticEncoderLimit(t *testing.T) {
	check := func(backend string, allowance, speed, cores float64, sessions int) *ChannelCapability {
		return &ChannelCapability{Cores: allowance, Sessions: sessions, Tiers: []ChannelTier{{Codec: "h264", Height: 1080, Backend: backend, Speed: speed, Cores: cores}}}
	}
	const gb = int64(1) << 30
	for _, tc := range []struct {
		name     string
		c        *ChannelCapability
		cores    float64
		memory   int64
		want     int
		measured bool
	}{
		{"not checked yet", nil, 16, 64 * gb, 2, false},
		{"M5 Max graphics", check(AccelVideoToolbox, 18, 9.2, 0.13, 0), 18, 64 * gb, 7, true},
		{"M5 Max processor", check(AccelNone, 18, 13.5, 0.47, 0), 18, 64 * gb, 10, true},
		{"RTX 4080", check(AccelNVENC, 24, 5.62, 0.01, 16), 24, 64 * gb, 4, true},
		{"older Quick Sync", check(AccelQSV, 4, 1.7, 0.03, 0), 4, 16 * gb, 2, true},
		{"fast card, driver allows 3", check(AccelNVENC, 12, 20, 0.2, 3), 12, 32 * gb, 3, true},
		{"fast card, driver unmeasured", check(AccelNVENC, 12, 20, 0.2, 0), 12, 32 * gb, 2, false},
		{"fast card, no driver limit found", check(AccelNVENC, 12, 40, 0.2, 16), 12, 64 * gb, 16, true},
		{"little memory", check(AccelVideoToolbox, 8, 9.2, 0.13, 0), 8, 2 * gb, 2, true},
		{"a computed limit below two uses the floor", check(AccelVideoToolbox, 8, 9.2, 0.13, 0), 8, gb / 2, 2, true},
		{"few cores beside a fast card", check(AccelNVENC, 2, 20, 0.4, 8), 2, 16 * gb, 3, true},
		{"implausible result", check(AccelNVENC, 12, 0.3, 0.2, 8), 12, 32 * gb, 2, false},
		{"container shrank since the check", check(AccelNone, 18, 13.5, 0.47, 0), 4, 64 * gb, 2, false},
	} {
		m, _, _ := ledgerManager(tc.cores)
		fakeIdentity(m, channelIdentity{hardware: "checked hardware"})
		if tc.c != nil {
			m.channelCheck.result.Store(&verifiedCapability{"checked hardware", *tc.c})
		}
		if got, measured := m.automaticEncoderLimit(hoststat.CPULimit{Cores: tc.cores, Complete: true}, tc.memory); got != tc.want || measured != tc.measured {
			t.Errorf("%s: %d (measured=%v), want %d (measured=%v)", tc.name, got, measured, tc.want, tc.measured)
		}
	}
	m, _, _ := ledgerManager(8)
	for chosen, want := range map[int]int{0: 0, 1: 1, 2: 2, 12: 12} {
		m.cfg.MaxTranscodes = chosen
		if got := m.VideoEncoderLimit(); got != want {
			t.Errorf("owner chose %d: limit %d", chosen, got)
		}
		if got := m.EncoderLimitStatus(); got != (EncoderLimitStatus{Effective: want}) {
			t.Errorf("owner chose %d: status %+v", chosen, got)
		}
	}
	m.cfg.MaxTranscodes = config.AutomaticTranscodes
	if got := m.EncoderLimitStatus(); got != (EncoderLimitStatus{Effective: 2, Automatic: true}) {
		t.Errorf("automatic fallback status = %+v", got)
	}
}

func TestEncoderLimitNVENCSessionsNeedASuccessfulProbe(t *testing.T) {
	for _, driverLimit := range []int{0, 2, 5} {
		t.Run(fmt.Sprint(driverLimit), func(t *testing.T) {
			m, _, _ := ledgerManager(8)
			m.editTestState(func(st *hardwareState) { st.hw = core.HWAccel{Name: AccelNVENC} })
			m.runner = &fakeRunner{runFunc: func(_ context.Context, cmd Command) error {
				var sessions int
				for _, arg := range cmd.Args {
					if arg == "h264_nvenc" {
						sessions++
					}
				}
				if sessions > driverLimit {
					return errors.New("the driver refused another encoder")
				}
				return nil
			}}
			if got := m.measureEncoderSessions(t.Context(), AccelNVENC); got != driverLimit {
				t.Fatalf("measured %d sessions, want %d", got, driverLimit)
			}
		})
	}
}

func TestEncoderLimitReadsOnlyCompatibleMeasuredResults(t *testing.T) {
	m, _, _ := ledgerManager(8)
	m.cfg.MaxTranscodes = config.AutomaticTranscodes
	original := channelIdentity{hardware: "original card", check: "previous Ether release"}
	setIdentity := fakeIdentity(m, original)
	path := filepath.Join(t.TempDir(), "channel-capability.json")
	key := fmt.Sprintf("%s/channel-%d", original.hardware, channelCheckVersion)
	if err := WriteCapabilityCache(path, channelCheckFormat, key, storedCheck(8.4, original.check)); err != nil {
		t.Fatal(err)
	}
	if !m.settleChannelCheck(t.Context(), path, original, false) {
		t.Fatal("the verified cached result did not settle")
	}

	for _, id := range []channelIdentity{
		{},
		{hardware: "replacement card", check: "current release"},
		{hardware: "original card", check: "current release"},
		{},
	} {
		setIdentity(id)
		status := m.EncoderLimitStatus()
		wantMeasured := id.hardware == "original card"
		if !status.Automatic || status.Measured != wantMeasured || status.Effective < 2 {
			t.Fatalf("identity %+v gave %+v, want Automatic with measured = %v and a limit of at least 2", id, status, wantMeasured)
		}
		if !wantMeasured && status.Effective != 2 {
			t.Fatalf("incompatible measurement set limit %d; want fallback 2", status.Effective)
		}
		if got := m.VideoEncoderLimit(); got != status.Effective {
			t.Fatalf("admission enforces %d, status reports %d", got, status.Effective)
		}
	}
	if got := m.channelCheck.runs.Load(); got != 0 {
		t.Fatalf("reading encoder capacity started %d hardware checks", got)
	}
}
