package config

// Media delivery modes for direct-play file requests.
const (
	DeliveryRelay    = "relay"
	DeliveryAuto     = "auto"
	DeliveryRedirect = "redirect"
)

func (s Server) DirectMediaEnabled() bool {
	return s.MediaDelivery == DeliveryAuto || s.MediaDelivery == DeliveryRedirect
}

// migrateMediaDelivery moves a saved choice out of the Plex section and drops
// an empty server.mediaDelivery so the "auto" default takes effect.
func migrateMediaDelivery(doc map[string]any) bool {
	changed := false
	server, _ := doc["server"].(map[string]any)
	if server != nil {
		if raw, present := server["mediaDelivery"]; present {
			if current, ok := raw.(string); ok && current == "" {
				delete(server, "mediaDelivery")
				changed = true
			}
		}
	}
	plex, _ := doc["plex"].(map[string]any)
	value, ok := plex["delivery"]
	if !ok {
		return changed
	}
	delete(plex, "delivery")
	mode, _ := value.(string)
	if mode != DeliveryRelay && mode != DeliveryRedirect {
		return true
	}
	if server == nil {
		server = make(map[string]any)
		doc["server"] = server
	}
	if current, _ := server["mediaDelivery"].(string); current == "" {
		server["mediaDelivery"] = value
	}
	return true
}
