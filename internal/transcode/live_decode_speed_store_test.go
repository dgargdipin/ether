package transcode

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestLiveDecodeSpeedPersistsForMatchingHardwareAndBuild(t *testing.T) {
	db := store.OpenTest(t)
	device := core.HWAccel{Name: AccelQSV, Device: "gpu0"}
	state := func(identity, build string) (*hardwareState, *decodeProbeCache) {
		cache := newDecodeProbeCache(nil, "", "", "", nil)
		cache.db, cache.node = db, "encoder-a"
		cache.identity = func(context.Context) string { return identity }
		cache.buildOnce.Do(func() { cache.deviceIdentity, cache.build = identity, build })
		t.Cleanup(cache.close)
		return &hardwareState{hw: device, feat: features{decode: cache}}, cache
	}
	request := DecoderRequest{InputVideo: &core.StreamInfo{Codec: "mpeg2video", Width: 1920, Height: 1080, FieldOrder: "tt"}}
	original, cache := state("gpu-a:driver-a", "ffmpeg-a")
	var speeds liveDecodeSpeeds
	started := time.Now()
	speeds.remember(liveSpeedKey(original, request))
	cache.wg.Wait()

	for _, tc := range []struct {
		name, identity, build string
		expired, want         bool
	}{
		{name: "restart", identity: "gpu-a:driver-a", build: "ffmpeg-a", want: true},
		{name: "driver change", identity: "gpu-a:driver-b", build: "ffmpeg-a"},
		{name: "GPU change", identity: "gpu-b:driver-a", build: "ffmpeg-a"},
		{name: "build change", identity: "gpu-a:driver-a", build: "ffmpeg-b"},
		{name: "expired", identity: "gpu-a:driver-a", build: "ffmpeg-a", expired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.want {
				// Restore the original row after a previous case invalidated it.
				speeds.remember(liveSpeedKey(original, request))
				cache.wg.Wait()
			}
			if tc.expired {
				if _, err := db.ExecContext(t.Context(), `UPDATE transcode_live_decode_speed SET expires_at=?`, time.Now().Add(-time.Second).UnixNano()); err != nil {
					t.Fatal(err)
				}
			}
			restarted, restartedCache := state(tc.identity, tc.build)
			var restored liveDecodeSpeeds
			if err := restored.load(t.Context(), restarted, restartedCache); err != nil {
				t.Fatal(err)
			}
			key := liveSpeedKey(restarted, request)
			if got := restored.wasSlow(key); got != tc.want {
				t.Fatalf("restored slow decision = %v, want %v", got, tc.want)
			}
			if tc.want {
				until := time.Unix(0, restored.expiry(key))
				if until.Before(started.Add(7*24*time.Hour)) || until.After(time.Now().Add(7*24*time.Hour)) {
					t.Fatalf("slow decision expires at %v, want seven days after recording", until)
				}
			}
		})
	}
}
