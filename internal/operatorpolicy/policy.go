// Package operatorpolicy reads the immutable policy for an Ether process.
package operatorpolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
)

const (
	FileEnv         = "ETHER_POLICY_FILE"
	DisableEnv      = "ETHER_POLICY_DISABLE"
	RequireEnv      = "ETHER_POLICY_REQUIRE"
	DebridKindsEnv  = "ETHER_POLICY_DEBRID_KINDS"
	SetupPresetsEnv = "ETHER_POLICY_SETUP_PRESETS"

	Updates                = "updates"
	Downloads              = "downloads"
	PersistentCache        = "cache.persistent"
	Marketplace            = "plugins.marketplace"
	ExternalCommands       = "external-commands"
	VideoEncode            = "video-encode"
	PluginCode             = "plugins.code"
	LiveTV                 = "livetv"
	ConsoleRequireProxyKey = "console.require-proxy-key"
	OwnerReleaseBlocklists = "release-health.owner-blocklists"
	DiscMenus              = "disc-menus"
	DiscMenusJava          = "disc-menus.java"
)

type document struct {
	Lock        map[string]json.RawMessage `json:"lock"`
	Disable     []string                   `json:"disable"`
	Require     []string                   `json:"require"`
	DebridKinds *[]string                  `json:"debridKinds"`
	Setup       struct {
		Presets *[]string `json:"presets"`
	} `json:"setup"`
}

type Policy struct {
	disabled                  map[string]bool
	consoleRequireProxyKey    bool
	debridKinds, setupPresets *[]string
}

var identifier = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func Load() (Policy, map[string]json.RawMessage, error) {
	var p Policy
	var d document
	if path, ok := os.LookupEnv(FileEnv); ok {
		f, err := os.Open(path)
		if err != nil {
			return Policy{}, nil, fmt.Errorf("%s: %w", FileEnv, err)
		}
		defer f.Close()
		const limit = 1 << 20
		b, err := io.ReadAll(io.LimitReader(f, limit+1))
		if err != nil {
			return Policy{}, nil, fmt.Errorf("%s: %w", FileEnv, err)
		}
		if len(b) > limit || !json.Valid(b) || !bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) {
			return Policy{}, nil, fmt.Errorf("%s: expected one JSON object of at most 1 MiB", FileEnv)
		}
		if err := rejectDuplicateKeys(json.NewDecoder(bytes.NewReader(b))); err != nil {
			return Policy{}, nil, fmt.Errorf("%s: %w", FileEnv, err)
		}
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&d); err != nil {
			return Policy{}, nil, fmt.Errorf("%s: invalid policy: %w", FileEnv, err)
		}
	}
	for _, capability := range append(d.Require, csvEnv(RequireEnv)...) {
		if capability != ConsoleRequireProxyKey {
			return Policy{}, nil, fmt.Errorf("operator policy: unknown required capability %q", capability)
		}
		p.consoleRequireProxyKey = true
	}
	fileDisable := slices.Clone(d.Disable)
	for _, capability := range append(fileDisable, csvEnv(DisableEnv)...) {
		switch capability {
		case Updates, Downloads, PersistentCache, Marketplace, ExternalCommands, VideoEncode, PluginCode, LiveTV, OwnerReleaseBlocklists, DiscMenus, DiscMenusJava:
		default:
			id, ok := strings.CutPrefix(capability, "frontend:")
			if !ok || !identifier.MatchString(id) {
				return Policy{}, nil, fmt.Errorf("operator policy: unknown capability %q", capability)
			}
		}
		if p.disabled == nil {
			p.disabled = make(map[string]bool)
		}
		p.disabled[capability] = true
	}
	if !p.Allows(LiveTV) {
		p.disabled["frontend:m3u"] = true
		p.disabled["frontend:xtream"] = true
	}
	var err error
	p.debridKinds, err = allowlist(d.DebridKinds, DebridKindsEnv)
	if err != nil {
		return Policy{}, nil, err
	}
	p.setupPresets, err = allowlist(d.Setup.Presets, SetupPresetsEnv)
	return p, d.Lock, err
}

// Load already checked JSON syntax. Reject ambiguous keys before decoding
// into structs or maps, since the standard decoder otherwise takes the last.
func rejectDuplicateKeys(dec *json.Decoder) error {
	token, err := dec.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		seen := map[string]bool{}
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return err
			}
			name := strings.ToLower(key.(string))
			if seen[name] {
				return fmt.Errorf("duplicate policy key %q", key)
			}
			seen[name] = true
			if err := rejectDuplicateKeys(dec); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for dec.More() {
			if err := rejectDuplicateKeys(dec); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = dec.Token()
	return err
}

func csvEnv(name string) []string {
	values := []string{}
	for _, entry := range strings.Split(os.Getenv(name), ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			values = append(values, entry)
		}
	}
	return values
}

func allowlist(file *[]string, env string) (*[]string, error) {
	list := file
	if _, ok := os.LookupEnv(env); ok {
		values := csvEnv(env)
		if file != nil {
			values = slices.DeleteFunc(values, func(s string) bool { return !slices.Contains(*file, s) })
		}
		list = &values
	}
	if list != nil {
		for _, id := range append(slices.Clone(*list), csvEnv(env)...) {
			if !identifier.MatchString(id) {
				return nil, fmt.Errorf("operator policy: invalid identifier %q in %s", id, env)
			}
		}
		if file != nil {
			for _, id := range *file {
				if !identifier.MatchString(id) {
					return nil, fmt.Errorf("operator policy: invalid identifier %q in %s", id, FileEnv)
				}
			}
		}
	}
	return list, nil
}

func (p Policy) ConsoleProxyKeyRequired() bool { return p.consoleRequireProxyKey }

func (p Policy) Allows(capability string) bool { return !p.disabled[capability] }

var ErrDisabled = errors.New("disabled by operator policy")

func (p Policy) Require(capability string) error {
	if p.Allows(capability) {
		return nil
	}
	return fmt.Errorf("%s is %w", capability, ErrDisabled)
}

func (p Policy) Capabilities() map[string]bool {
	out := make(map[string]bool, len(p.disabled))
	for capability := range p.disabled {
		out[capability] = false
	}
	if p.consoleRequireProxyKey {
		out[ConsoleRequireProxyKey] = true
	}
	return out
}

func (p Policy) AllowsDebridKind(id string) bool {
	return p.debridKinds == nil || slices.Contains(*p.debridKinds, id)
}

func (p Policy) AllowsSetupPreset(id string) bool {
	return p.setupPresets == nil || slices.Contains(*p.setupPresets, id)
}

func (p Policy) SetupPresets() *[]string { return copyList(p.setupPresets) }

func (p Policy) DebridKinds() *[]string { return copyList(p.debridKinds) }

func copyList(list *[]string) *[]string {
	if list == nil {
		return nil
	}
	copy := append([]string{}, (*list)...)
	return &copy
}
