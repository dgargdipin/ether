package clientreg

import (
	"slices"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// Device classes group clients for quality rules.
const (
	ClassTV       = "tv"
	ClassMobile   = "mobile"
	ClassComputer = "computer"
)

// ClassInfo names one device class. Aliases are other words an owner may
// search for (the device picker matches them).
type ClassInfo struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Aliases []string `json:"aliases,omitempty"`
}

// Classes lists the device classes in display order.
func Classes() []ClassInfo {
	return []ClassInfo{
		{ID: ClassTV, Name: "TVs & streaming boxes", Aliases: []string{"TV", "Streaming box", "Smart TV", "Apple TV", "Android TV", "Google TV", "Shield", "Fire TV", "Roku", "Chromecast", "Console", "VR headset", "Meta Quest"}},
		{ID: ClassMobile, Name: "Phones & tablets", Aliases: []string{"Phone", "Tablet", "Mobile", "iPhone", "iPad", "Android phone", "Android tablet", "Findroid", "Swiftfin", "Streamyfin"}},
		{ID: ClassComputer, Name: "Computers & browsers", Aliases: []string{"Computer", "Browser", "Desktop", "Laptop", "Mac", "Windows", "Linux", "HTPC", "Kodi", "Web"}},
	}
}

func isFireTVIdentity(id Identity) bool {
	return core.IsFireTV(id.Product, id.Device) || core.IsFireTV("", id.Model)
}

// Class is the device class of a client: the registry's class record (apps
// that span device kinds, or report no platform), else the playback
// record's class, else one read from the platform, else the policy
// record's; "" when the client cannot be placed.
func Class(id Identity) string {
	if c := first("class", id).Class; c != "" {
		return c
	}
	if c := first("playback", id).Class; c != "" {
		// Fire TV apps that report plain Android (such as Plezy or Plex for
		// Android with an AFT* model code) match the generic Android playback
		// record, but the hardware is a TV box rather than a phone or tablet.
		if c == ClassMobile && isFireTVIdentity(id) {
			return ClassTV
		}
		return c
	}
	switch strings.ToLower(strings.TrimSpace(id.Platform)) {
	case "tvos", "roku", "webos", "tizen", "xbox", "playstation",
		"android tv", "androidtv", "android-tv", "google tv", "googletv", "google-tv", "fire tv", "firetv", "fire-tv":
		return ClassTV
	case "ios", "ipados":
		return ClassMobile
	case "macos", "windows", "linux", "desktop", "web":
		return ClassComputer
	}
	if isFireTVIdentity(id) {
		return ClassTV
	}
	return first("policy", id).Class
}

// Mobile reports whether streaming caps identify a phone or tablet.
func Mobile(caps core.ClientCaps) bool {
	// Cross-device apps can match the generic Android policy even when
	// their platform explicitly identifies a television.
	platform := strings.ToLower(strings.TrimSpace(caps.Platform))
	switch platform {
	case "android tv", "androidtv", "android-tv", "google tv", "googletv", "google-tv", "fire tv", "firetv", "fire-tv":
		return false
	}
	if core.IsFireTV(caps.Product, caps.Device) || core.IsFireTV("", caps.Model) {
		return false
	}
	return Class(Identity{Product: caps.Product, Platform: caps.Platform, Device: caps.Device, DeviceName: caps.DeviceName, Model: caps.Model, Version: caps.Version}) == ClassMobile
}

// DeviceTypeInfo is one registry device type a rule can name.
type DeviceTypeInfo struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Group   string   `json:"group"`
	Aliases []string `json:"aliases,omitempty"`
}

type deviceSignature struct {
	id, name, policy, class, parent string
	aliases                         []string
	// words name the device type in a client's identity ("playstation"),
	// so types sharing a policy record ("console") can be told apart.
	words []string
}

var deviceSignatures = sync.OnceValue(func() []deviceSignature {
	out := make([]deviceSignature, 0, len(loaded.Devices))
	for _, d := range loaded.Devices {
		words := []string{strings.ToLower(d.Name)}
		for _, a := range d.Aliases {
			words = append(words, strings.ToLower(a))
		}
		out = append(out, deviceSignature{id: d.TypeID(), name: d.Name, parent: d.Parent, policy: first("policy", d.Identity).ID, class: Class(d.Identity), aliases: d.Aliases, words: words})
	}
	return out
})

// DeviceTypes lists the registry device types (the catalogue devices),
// each with its class. The id is the registry device name.
func DeviceTypes() []DeviceTypeInfo {
	sigs := deviceSignatures()
	out := make([]DeviceTypeInfo, 0, len(sigs))
	for _, s := range sigs {
		out = append(out, DeviceTypeInfo{ID: s.id, Name: s.name, Group: s.class, Aliases: slices.Clone(s.aliases)})
	}
	return out
}

// DeviceAliases are the search words for a registry device type ("iPad"
// for iOS); nil when the type has none.
func DeviceAliases(name string) []string {
	for _, s := range deviceSignatures() {
		if s.id == name || s.name == name {
			return slices.Clone(s.aliases)
		}
	}
	return nil
}

// DeviceType is the registry device type a client is, by its policy
// record and class, or "" when none fits. Fire TV is recognised by its
// model codes, which no catalogue identity carries.
func DeviceType(id Identity) string {
	if isFireTVIdentity(id) {
		return "Fire TV"
	}
	policy, class := first("policy", id).ID, Class(id)
	// Several types can share a policy record (Xbox and PlayStation are
	// both "console"): prefer the one the identity names. A type with the
	// generic record (Mac) is only ever recognised by name.
	identity := strings.ToLower(id.Product + " " + id.Platform + " " + id.Device)
	found := ""
	for _, s := range deviceSignatures() {
		if s.policy != policy || (class != "" && s.class != "" && s.class != class) {
			continue
		}
		if slices.ContainsFunc(s.words, func(w string) bool { return strings.Contains(identity, w) }) {
			return s.id
		}
		if found == "" && policy != "generic" {
			found = s.id
		}
	}
	return found
}

// MetaQuest reports whether the client identity matches the Quest playback profile.
func MetaQuest(caps core.ClientCaps) bool {
	return first("playback", Identity{Product: caps.Product, Platform: caps.Platform, Device: caps.Device, DeviceName: caps.DeviceName, Model: caps.Model, Version: caps.Version}).ID == "meta-quest"
}

// DeviceTypeMatches reports whether a client of device type have fits a
// rule naming device type want: the same type, or a type that narrows it
// (an "Apple TV" rule covers "Apple TV HD").
func DeviceTypeMatches(have, want string) bool {
	if have == "" || want == "" {
		return false
	}
	for seen := 0; have != "" && seen < 8; seen++ {
		if have == want {
			return true
		}
		parent := ""
		for _, s := range deviceSignatures() {
			if s.id == have {
				parent = s.parent
				break
			}
		}
		have = parent
	}
	return false
}

// AppID is the opaque id a quality rule uses for a registry app:
// "<protocol>:<name>".
func AppID(a App) string { return a.Protocol + ":" + a.Name }

// InfuseJellyfin identifies the products Firecore documents for Jellyfin,
// including the recorded conformance client.
func InfuseJellyfin(product string) bool {
	switch strings.ToLower(strings.TrimSpace(product)) {
	case "infuse", "infuse-direct", "infuse-library", "infuse-download", "infuse-jellyfin":
		return true
	default:
		return false
	}
}

// AppFor is the registry app a client is, by protocol and product, or ""
// when the registry does not list it.
func AppFor(protocol string, id Identity) string {
	product := strings.TrimSpace(id.Product)
	if product == "" {
		return ""
	}
	for _, a := range loaded.Apps {
		if protocol != "" && !strings.EqualFold(a.Protocol, protocol) {
			continue
		}
		for _, p := range a.AllProducts() {
			if strings.EqualFold(p, product) {
				return AppID(a)
			}
		}
	}
	return ""
}

// AndroidMobile reports whether the Android phone and tablet fallback applies.
func AndroidMobile(caps core.ClientCaps) bool {
	return Mobile(caps) && HasQuirk(Identity{Product: caps.Product, Platform: caps.Platform, Device: caps.Device, Model: caps.Model, Version: caps.Version}, "android-mobile-ceiling")
}

// UHDDecoder identifies codecs whose unrestricted direct-play declaration
// is used as UHD evidence for a mobile client.
func UHDDecoder(codec string) bool {
	switch codec {
	case "hevc", "h265", "vp9", "av1":
		return true
	default:
		return false
	}
}

// DecoderLevelHeight estimates a standard video height from a codec level.
// HEVC uses general_level_idc (level 4.0 = 120, level 5.0 = 150).
func DecoderLevelHeight(codec string, level int) int {
	if level <= 0 {
		return 0
	}
	switch codec {
	case "h264":
		switch {
		case level <= 30:
			return 480
		case level <= 32:
			return 720
		case level <= 42:
			return 1080
		default:
			return 2160
		}
	case "hevc", "h265":
		switch {
		case level < 90:
			return 480
		case level < 120:
			return 720
		case level < 150:
			return 1080
		default:
			return 2160
		}
	default:
		return 0
	}
}
