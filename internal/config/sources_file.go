package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

const SourcesFileEnv = "ETHER_SOURCES_FILE"

// Defined types preserve the console fields without inheriting their JSON
// methods, which would consume the secret-file fields embedded beside them.
type sourceFileUsenetProvider UsenetProvider
type sourceFileDebridProvider DebridProvider

type arrSourceEntry struct {
	ArrIntegration
	APIKeyFile *string `json:"apiKeyFile"`
}

type sourcesFile struct {
	ArrIntegrations []arrSourceEntry `json:"arrIntegrations"`
	Usenet          struct {
		Providers []struct {
			sourceFileUsenetProvider
			Enabled      *bool   `json:"enabled"`
			PasswordFile *string `json:"passwordFile"`
		} `json:"providers"`
	} `json:"usenet"`
	Debrid struct {
		Providers []struct {
			sourceFileDebridProvider
			Enabled    *bool   `json:"enabled"`
			APIKeyFile *string `json:"apiKeyFile"`
		} `json:"providers"`
	} `json:"debrid"`
	Indexers []struct {
		ID              string  `json:"id"`
		Name            string  `json:"name"`
		URL             string  `json:"url"`
		APIKey          string  `json:"apiKey"`
		APIKeyFile      *string `json:"apiKeyFile"`
		DailyLimit      int     `json:"dailyLimit"`
		DailyGrabs      int     `json:"dailyGrabs"`
		Priority        int     `json:"priority"`
		Enabled         *bool   `json:"enabled"`
		MovieCategories []int   `json:"movieCategories"`
		TVCategories    []int   `json:"tvCategories"`
		Protocol        string  `json:"protocol"`
		Kind            string  `json:"kind"`
		Language        string  `json:"language"`
		TimeoutSeconds  int     `json:"timeoutSeconds"`
	} `json:"indexers"`
}

// SourceFileLocks identifies effective rows by ID, independently of list order.
type SourceFileLocks struct {
	ArrIntegrations []string `json:"arrIntegrations,omitempty"`
	Usenet          []string `json:"usenet,omitempty"`
	Debrid          []string `json:"debrid,omitempty"`
	Indexers        []string `json:"indexers,omitempty"`
}

var secretEnvPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

func expandSourceEnv(value string) (string, error) {
	var err error
	out := secretEnvPattern.ReplaceAllStringFunc(value, func(ref string) string {
		value, ok := os.LookupEnv(ref[2 : len(ref)-1])
		if !ok {
			err = errors.New("referenced environment variable is unset")
		}
		return value
	})
	return out, err
}

func sourceSecret(value string, fromFile *string, dir string) (string, error) {
	if fromFile == nil {
		return expandSourceEnv(value)
	}
	if value != "" {
		return "", errors.New("supply either the secret or its file")
	}
	path, err := expandSourceEnv(*fromFile)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", errors.New("secret file path is empty")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", errors.New("could not read secret file")
	}
	return strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r"), nil
}

func loadSourcesFile(locks []settingLock) (Config, error) {
	path := strings.TrimSpace(os.Getenv(SourcesFileEnv))
	var cfg Config
	if path != "" {
		var err error
		cfg, err = readSourcesFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", SourcesFileEnv, err)
		}
	}
	if raw := strings.TrimSpace(os.Getenv(ArrIntegrationsEnv)); raw != "" {
		var entries []arrSourceEntry
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		if dec.Decode(&entries) != nil || dec.Decode(new(json.RawMessage)) != io.EOF || entries == nil {
			return Config{}, fmt.Errorf("%s: expected a JSON array of connections", ArrIntegrationsEnv)
		}
		rows, err := readArrSourceEntries(entries, "")
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", ArrIntegrationsEnv, err)
		}
		if cfg.sourceFileLocks == nil {
			cfg.sourceFileLocks = &SourceFileLocks{}
		}
		cfg.ArrIntegrations = append(cfg.ArrIntegrations, rows...)
		if err := normalizeArrIntegrations(cfg.ArrIntegrations); err != nil {
			return Config{}, err
		}
		for _, row := range rows {
			cfg.sourceFileLocks.ArrIntegrations = append(cfg.sourceFileLocks.ArrIntegrations, row.ID)
		}
	}
	for _, lock := range locks {
		if (lock.path == "usenet.providers" && len(cfg.Usenet.Providers) > 0) ||
			(lock.path == "debrid.providers" && len(cfg.Debrid.Providers) > 0) {
			return Config{}, fmt.Errorf("%s: %s conflicts with an operator policy lock on the whole list", SourcesFileEnv, lock.path)
		}
	}
	return cfg, nil
}

func readSourcesFile(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	var file *sourcesFile
	if err := dec.Decode(&file); err != nil || file == nil {
		return Config{}, errors.New("expected a JSON sources object with supported source fields")
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return Config{}, errors.New("expected exactly one JSON sources object")
	}
	var cfg Config
	dir := filepath.Dir(path)
	enabled := func(value *bool) bool { return value == nil || *value }
	for i, entry := range file.Usenet.Providers {
		p := UsenetProvider(entry.sourceFileUsenetProvider)
		p.Enabled = enabled(entry.Enabled)
		p.Password, err = sourceSecret(p.Password, entry.PasswordFile, dir)
		if err != nil {
			return Config{}, fmt.Errorf("usenet.providers[%d].password: %w", i, err)
		}
		cfg.Usenet.Providers = append(cfg.Usenet.Providers, p)
	}
	for i, entry := range file.Debrid.Providers {
		p := DebridProvider(entry.sourceFileDebridProvider)
		p.Enabled = enabled(entry.Enabled)
		p.APIKey, err = sourceSecret(p.APIKey, entry.APIKeyFile, dir)
		if err != nil {
			return Config{}, fmt.Errorf("debrid.providers[%d].apiKey: %w", i, err)
		}
		cfg.Debrid.Providers = append(cfg.Debrid.Providers, p)
	}
	for i, p := range file.Indexers {
		if p.Kind != "" && p.Kind != IndexerKindNewznab {
			return Config{}, fmt.Errorf("indexers[%d].kind: must be newznab", i)
		}
		if problem := IndexerTimeoutProblem(p.TimeoutSeconds); problem != "" {
			return Config{}, fmt.Errorf("indexers[%d].timeoutSeconds: %s", i, problem)
		}
		key, err := sourceSecret(p.APIKey, p.APIKeyFile, dir)
		if err != nil {
			return Config{}, fmt.Errorf("indexers[%d].apiKey: %w", i, err)
		}
		cfg.Indexers = append(cfg.Indexers, Indexer{
			ID: p.ID, Name: p.Name, URL: p.URL, APIKey: key, Kind: p.Kind, Protocol: p.Protocol,
			Priority: p.Priority, Enabled: enabled(p.Enabled), MovieCategories: p.MovieCategories,
			TVCategories: p.TVCategories, DailyLimit: p.DailyLimit, DailyGrabs: p.DailyGrabs, Language: p.Language,
			TimeoutSeconds: p.TimeoutSeconds,
		})
	}
	cfg.ArrIntegrations, err = readArrSourceEntries(file.ArrIntegrations, dir)
	if err != nil {
		return Config{}, err
	}
	cfg.sourceFileLocks = &SourceFileLocks{}
	for _, row := range cfg.ArrIntegrations {
		cfg.sourceFileLocks.ArrIntegrations = append(cfg.sourceFileLocks.ArrIntegrations, row.ID)
	}
	for _, p := range cfg.Usenet.Providers {
		cfg.sourceFileLocks.Usenet = append(cfg.sourceFileLocks.Usenet, p.ID)
	}
	for _, p := range cfg.Debrid.Providers {
		cfg.sourceFileLocks.Debrid = append(cfg.sourceFileLocks.Debrid, p.ID)
	}
	for _, p := range cfg.Indexers {
		cfg.sourceFileLocks.Indexers = append(cfg.sourceFileLocks.Indexers, p.ID)
	}
	for _, list := range []struct {
		section string
		ids     []string
	}{
		{"usenet.providers", cfg.sourceFileLocks.Usenet},
		{"debrid.providers", cfg.sourceFileLocks.Debrid},
		{"indexers", cfg.sourceFileLocks.Indexers},
	} {
		seen := make(map[string]bool, len(list.ids))
		for i, id := range list.ids {
			if problem := SourceIDProblem(id, list.section == "indexers"); problem != "" {
				return Config{}, fmt.Errorf("%s[%d].id: %s", list.section, i, problem)
			}
			if seen[id] {
				return Config{}, fmt.Errorf("%s[%d].id: must be unique", list.section, i)
			}
			seen[id] = true
		}
	}
	return cfg, nil
}

// SourceIDProblem checks new owner and file entries. Existing saved entries
// may predate explicit IDs or belong to an integration-managed namespace.
func SourceIDProblem(id string, indexer bool) string {
	if id == "" || strings.TrimSpace(id) != id {
		return "must be nonempty and have no surrounding whitespace"
	}
	if indexer && (strings.HasPrefix(id, PluginIndexerPrefix) || strings.HasPrefix(id, "prowlarr-")) {
		return "reserved for plugin or Prowlarr sources"
	}
	return ""
}

func (s *Store) DeclaredSources() Config { return clone(s.sources) }

func (c Config) SourceFileLocks() SourceFileLocks {
	if c.sourceFileLocks == nil {
		return SourceFileLocks{}
	}
	return *c.sourceFileLocks
}

// Overlay rows by ID and keep file rows in declaration order for priority ties.
func overlaySourceRows[T any](raw, declared []T, id func(T) string) []T {
	if len(declared) == 0 {
		return raw
	}
	locked := make(map[string]bool, len(declared))
	for _, row := range declared {
		locked[id(row)] = true
	}
	out := make([]T, 0, len(raw)+len(declared))
	for _, row := range raw {
		if !locked[id(row)] {
			out = append(out, row)
		}
	}
	return append(out, declared...)
}

type SourceFileLockError struct{ Section string }

func (e *SourceFileLockError) Error() string {
	return e.Section + " contains an entry set by the sources file"
}

func restoreSourceRows[T any](next, raw, declared []T, id func(T) string, section string) ([]T, error) {
	if len(declared) == 0 {
		return next, nil
	}
	locked := make(map[string]T, len(declared))
	for _, row := range declared {
		locked[id(row)] = row
	}
	seen := make(map[string]bool, len(locked))
	out := make([]T, 0, len(next))
	for _, row := range next {
		key := id(row)
		if want, ok := locked[key]; ok {
			if seen[key] || !reflect.DeepEqual(row, want) {
				return nil, &SourceFileLockError{section}
			}
			seen[key] = true
		} else {
			out = append(out, row)
		}
	}
	if len(seen) != len(locked) {
		return nil, &SourceFileLockError{section}
	}
	for i, row := range raw {
		if _, ok := locked[id(row)]; ok {
			out = slices.Insert(out, min(i, len(out)), row)
		}
	}
	return out, nil
}

func usenetSourceID(p UsenetProvider) string { return p.ID }
func debridSourceID(p DebridProvider) string { return p.ID }
func indexerSourceID(p Indexer) string       { return p.ID }

func readArrSourceEntries(entries []arrSourceEntry, dir string) ([]ArrIntegration, error) {
	var rows []ArrIntegration
	for i, entry := range entries {
		row := entry.ArrIntegration
		key, err := sourceSecret(row.APIKey, entry.APIKeyFile, dir)
		if err != nil {
			return nil, fmt.Errorf("arrIntegrations[%d].apiKey: %w", i, err)
		}
		row.APIKey = key
		rows = append(rows, row)
	}
	return rows, normalizeArrIntegrations(rows)
}

func arrSourceID(a ArrIntegration) string { return a.ID }

func (s *Store) restoreSources(next *Config, raw Config) error {
	var err error
	next.ArrIntegrations, err = restoreSourceRows(next.ArrIntegrations, raw.ArrIntegrations, s.sources.ArrIntegrations, arrSourceID, "arrIntegrations")
	if err != nil {
		return err
	}
	next.Usenet.Providers, err = restoreSourceRows(next.Usenet.Providers, raw.Usenet.Providers, s.sources.Usenet.Providers, usenetSourceID, "usenet.providers")
	if err != nil {
		return err
	}
	next.Debrid.Providers, err = restoreSourceRows(next.Debrid.Providers, raw.Debrid.Providers, s.sources.Debrid.Providers, debridSourceID, "debrid.providers")
	if err != nil {
		return err
	}
	next.Indexers, err = restoreSourceRows(next.Indexers, raw.Indexers, s.sources.Indexers, indexerSourceID, "indexers")
	next.sourceFileLocks = nil
	return err
}
