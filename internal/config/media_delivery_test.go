package config

import (
	"encoding/json"
	"testing"
)

func TestMigrateMediaDeliveryHandlesEmptyValue(t *testing.T) {
	t.Run("migrates plex.delivery when server.mediaDelivery is empty", func(t *testing.T) {
		doc := map[string]any{
			"server": map[string]any{"mediaDelivery": ""},
			"plex":   map[string]any{"delivery": DeliveryRedirect},
		}
		if !migrateMediaDelivery(doc) {
			t.Fatal("migrateMediaDelivery = false, want true")
		}
		server := doc["server"].(map[string]any)
		if got := server["mediaDelivery"]; got != DeliveryRedirect {
			t.Fatalf("server.mediaDelivery = %v, want %q", got, DeliveryRedirect)
		}
		if _, left := doc["plex"].(map[string]any)["delivery"]; left {
			t.Fatal("plex.delivery was not removed")
		}
	})

	t.Run("drops empty server.mediaDelivery so auto default applies", func(t *testing.T) {
		doc := map[string]any{
			"server": map[string]any{"mediaDelivery": ""},
		}
		if !migrateMediaDelivery(doc) {
			t.Fatal("migrateMediaDelivery = false, want true")
		}
		if _, present := doc["server"].(map[string]any)["mediaDelivery"]; present {
			t.Fatal("empty server.mediaDelivery was not cleared")
		}
	})

	t.Run("preserves explicit server.mediaDelivery over legacy plex.delivery", func(t *testing.T) {
		doc := map[string]any{
			"server": map[string]any{"mediaDelivery": DeliveryRelay},
			"plex":   map[string]any{"delivery": DeliveryRedirect},
		}
		if !migrateMediaDelivery(doc) {
			t.Fatal("migrateMediaDelivery = false, want true")
		}
		if got := doc["server"].(map[string]any)["mediaDelivery"]; got != DeliveryRelay {
			t.Fatalf("server.mediaDelivery = %v, want %q", got, DeliveryRelay)
		}
	})
}

func TestOperatorPolicyValidatesMediaDelivery(t *testing.T) {
	for _, valid := range []string{DeliveryRelay, DeliveryAuto, DeliveryRedirect} {
		raw, _ := json.Marshal(valid)
		if _, err := compileSettingLock("server.mediaDelivery", raw); err != nil {
			t.Errorf("compileSettingLock(%q) unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "bogus", "direct"} {
		raw, _ := json.Marshal(invalid)
		if _, err := compileSettingLock("server.mediaDelivery", raw); err == nil {
			t.Errorf("compileSettingLock(%q) succeeded, want error", invalid)
		}
	}
}
