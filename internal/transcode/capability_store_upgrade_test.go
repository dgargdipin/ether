package transcode

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func legacyCapabilityKey(t *testing.T, cache *decodeProbeCache, key decodeKey, host, version, boot string) string {
	t.Helper()
	raw, err := json.Marshal([]any{4, cache.node, host, version, cache.deviceIdentity + ":" + boot,
		key.operation, key.variant, key.accel, key.device, key.codec, key.profile, key.pixel, key.depth})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestCapabilityKeySurvivesHostReleaseAndBootChange(t *testing.T) {
	cache := decodeProbeCache{node: "encoder-a", deviceIdentity: "0x8086:0x4680:i915:abc:Intel iHD 25.1"}
	key := sourceDecodeKey(core.HWAccel{Name: AccelVAAPI, Device: DefaultVAAPIDevice}, &main10DecodeSample)
	want := cache.storeKey(key)
	for i, boot := range []string{"428a1c54-8189-43cb-aff3-84d05829072f", "d15ada19-2231-494f-9db3-0c47e73a1f04", ""} {
		old := legacyCapabilityKey(t, &cache, key, fmt.Sprint(i), fmt.Sprintf("0.4.%d", i), boot)
		if got, ok := stableLegacyCapabilityKey(old); !ok || got != want {
			t.Fatalf("legacy key %s became %s, want %s", old, got, want)
		}
	}
	cache.deviceIdentity = "0x8086:0x4680:i915:abc:Intel iHD 25.2"
	if cache.storeKey(key) == want {
		t.Fatal("changed driver reused the old key")
	}
}

func TestCapabilityUpgradeAdoptsNewestDecodeAndToneSpeedRows(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE (component='transcode' AND version=6) OR component='"+capabilityKeysBackfill+"'"); err != nil {
		t.Fatal(err)
	}
	hw := core.HWAccel{Name: AccelVAAPI, Device: DefaultVAAPIDevice}
	cache := decodeProbeCache{ctx: ctx, db: db, build: "ffmpeg-a", node: "encoder-a",
		deviceIdentity: "0x8086:0x4680:i915:abc:Intel iHD 25.1"}
	sourceKey := sourceDecodeKey(hw, &main10DecodeSample)
	toneKey := decodeKey{operation: "tone-speed", variant: "v2", accel: hw.Name, device: hw.Device}
	boot := "428a1c54-8189-43cb-aff3-84d05829072f"
	// More than one migration batch. Release order deliberately disagrees
	// with insertion order, as can happen when switching between local builds.
	for i := range 130 {
		host := fmt.Sprintf("container-%d", i)
		release := fmt.Sprintf("0.4.1-beta.%d", 130-i)
		decodeScope := legacyCapabilityKey(t, &cache, sourceKey, host, release, boot)
		if _, err := db.ExecContext(ctx, `INSERT INTO transcode_decode_caps(build, source, supported, reason)
			VALUES (?, ?, 1, ?)`, cache.build, decodeScope, host); err != nil {
			t.Fatal(err)
		}
		toneScope := legacyCapabilityKey(t, &cache, toneKey, host, release, boot)
		if _, err := db.ExecContext(ctx, `INSERT INTO transcode_tone_speed (
			build, device_scope, source_range, encoder, ten_bit, full_range, input_height, output_height, fps,
			gpu_method, cpu_factor, gpu_factor, software_decode, hardware_scale)
			VALUES (?, ?, 'hdr10', 'hevc_vaapi', false, false, 2160, 1080, 0, 'vaapi', 1.3, ?, false, false)`,
			cache.build, toneScope, float64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, reason, _, ok := cache.loadResult(sourceKey); !ok || reason != "stored: container-129" {
		t.Fatalf("latest decode result missing: %t %q", ok, reason)
	}
	cache.build = "ffmpeg-b"
	if _, _, _, ok := cache.loadResult(sourceKey); ok {
		t.Fatal("changed FFmpeg build reused a stored result")
	}
	var rows int
	var gpu float64
	if err := db.QueryRowContext(ctx, `SELECT count(*), max(gpu_factor) FROM transcode_tone_speed
		WHERE device_scope=?`, toneSpeedScope(&cache, hw, features{})).Scan(&rows, &gpu); err != nil || rows != 1 || gpu != 129 {
		t.Fatalf("latest tone-map measurement missing: rows=%d factor=%v err=%v", rows, gpu, err)
	}
	for _, table := range []string{"transcode_decode_caps", "transcode_tone_speed"} {
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&rows); err != nil || rows != 1 {
			t.Fatalf("%s: duplicates remain, rows=%d err=%v", table, rows, err)
		}
	}
}
