package config

import "encoding/json"

// Older stored backfill accounts already had the last-resort throughput
// policy. Keep it until the owner explicitly changes the new setting.
func migrateUsenetMetered(doc map[string]any) bool {
	usenet, _ := doc["usenet"].(map[string]any)
	providers, _ := usenet["providers"].([]any)
	changed := false
	for _, raw := range providers {
		provider, _ := raw.(map[string]any)
		if _, set := provider["metered"]; !set && provider["backfill"] == true {
			provider["metered"] = true
			changed = true
		}
	}
	return changed
}

// Missing enabled fields in older configuration mean enabled.
func (p *UsenetProvider) UnmarshalJSON(b []byte) error {
	type plain UsenetProvider
	v := plain{Enabled: true}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*p = UsenetProvider(v)
	return nil
}
func (p *Indexer) UnmarshalJSON(b []byte) error {
	type plain Indexer
	v := plain{Enabled: true}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*p = Indexer(v)
	return nil
}
func (p *DebridProvider) UnmarshalJSON(b []byte) error {
	type plain DebridProvider
	v := plain{Enabled: true}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*p = DebridProvider(v)
	return nil
}
