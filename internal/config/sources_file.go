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

const (
	SourcesFileEnv     = "ETHER_SOURCES_FILE"
	UsenetProvidersEnv = "ETHER_USENET_PROVIDERS"
	DebridProvidersEnv = "ETHER_DEBRID_PROVIDERS"
)

// Defined types preserve the console fields without inheriting their JSON
// methods, which would consume the secret-file fields embedded beside them.
type sourceFileUsenetProvider UsenetProvider
type sourceFileDebridProvider DebridProvider

type arrSourceEntry struct {
	ArrIntegration
	APIKeyFile *string `json:"apiKeyFile"`
}

type usenetSourceEntry struct {
	sourceFileUsenetProvider
	Enabled      *bool   `json:"enabled"`
	Metered      *bool   `json:"metered"`
	PasswordFile *string `json:"passwordFile"`
}

type debridSourceEntry struct {
	sourceFileDebridProvider
	Enabled    *bool   `json:"enabled"`
	APIKeyFile *string `json:"apiKeyFile"`
}

type sourcesFile struct {
	ArrIntegrations []arrSourceEntry `json:"arrIntegrations"`
	Usenet          struct {
		Providers []usenetSourceEntry `json:"providers"`
	} `json:"usenet"`
	Debrid struct {
		Providers []debridSourceEntry `json:"providers"`
	} `json:"debrid"`
	Indexers []struct {
		ID                  string           `json:"id"`
		Name                string           `json:"name"`
		URL                 string           `json:"url"`
		APIKey              string           `json:"apiKey"`
		APIKeyFile          *string          `json:"apiKeyFile"`
		DailyLimit          int              `json:"dailyLimit"`
		UnlimitedDailyLimit bool             `json:"unlimitedDailyLimit,omitempty"`
		DailyGrabs          int              `json:"dailyGrabs"`
		Priority            int              `json:"priority"`
		Enabled             *bool            `json:"enabled"`
		MovieCategories     []int            `json:"movieCategories"`
		TVCategories        []int            `json:"tvCategories"`
		KindCategories      map[string][]int `json:"kindCategories"`
		Protocol            string           `json:"protocol"`
		Kind                string           `json:"kind"`
		Language            string           `json:"language"`
		TimeoutSeconds      int              `json:"timeoutSeconds"`
	} `json:"indexers"`
}

// SourceFileLocks identifies declared rows by ID, independently of list order.
// The environment subsets identify which provider rows override the file.
type SourceFileLocks struct {
	ArrIntegrations   []string `json:"arrIntegrations,omitempty"`
	ArrEnvironment    []string `json:"arrEnvironment,omitempty"`
	Usenet            []string `json:"usenet,omitempty"`
	Debrid            []string `json:"debrid,omitempty"`
	Indexers          []string `json:"indexers,omitempty"`
	UsenetEnvironment []string `json:"usenetEnvironment,omitempty"`
	DebridEnvironment []string `json:"debridEnvironment,omitempty"`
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
	rows, err := environmentSourceRows(ArrIntegrationsEnv, readArrSourceEntries)
	if err != nil {
		return Config{}, err
	}
	if len(rows) > 0 {
		if cfg.sourceFileLocks == nil {
			cfg.sourceFileLocks = &SourceFileLocks{}
		}
		cfg.ArrIntegrations = append(cfg.ArrIntegrations, rows...)
		if err := normalizeArrIntegrations(cfg.ArrIntegrations); err != nil {
			return Config{}, err
		}
		for _, row := range rows {
			cfg.sourceFileLocks.ArrIntegrations = append(cfg.sourceFileLocks.ArrIntegrations, row.ID)
			cfg.sourceFileLocks.ArrEnvironment = append(cfg.sourceFileLocks.ArrEnvironment, row.ID)
		}
	}
	if err := loadEnvironmentProviders(&cfg); err != nil {
		return Config{}, err
	}
	for _, lock := range locks {
		if (lock.path == "usenet.providers" && len(cfg.Usenet.Providers) > 0) ||
			(lock.path == "debrid.providers" && len(cfg.Debrid.Providers) > 0) {
			return Config{}, fmt.Errorf("%s conflicts with an operator policy lock on the whole list", lock.path)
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
	cfg.Usenet.Providers, err = readUsenetSourceEntries(file.Usenet.Providers, dir)
	if err != nil {
		return Config{}, err
	}
	cfg.Debrid.Providers, err = readDebridSourceEntries(file.Debrid.Providers, dir)
	if err != nil {
		return Config{}, err
	}
	for i, p := range file.Indexers {
		if p.Kind != "" && p.Kind != IndexerKindNewznab {
			return Config{}, fmt.Errorf("indexers[%d].kind: must be newznab", i)
		}
		if p.DailyLimit < 0 {
			return Config{}, fmt.Errorf("indexers[%d].dailyLimit: must be >= 0", i)
		}
		if p.UnlimitedDailyLimit && p.DailyLimit > 0 {
			return Config{}, fmt.Errorf("indexers[%d].dailyLimit: must be 0 when unlimitedDailyLimit is true", i)
		}
		if p.DailyGrabs < 0 {
			return Config{}, fmt.Errorf("indexers[%d].dailyGrabs: must be >= 0", i)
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
			Priority: p.Priority, Enabled: sourceEnabled(p.Enabled), MovieCategories: p.MovieCategories,
			TVCategories: p.TVCategories, KindCategories: p.KindCategories, DailyLimit: p.DailyLimit, UnlimitedDailyLimit: p.UnlimitedDailyLimit, DailyGrabs: p.DailyGrabs, Language: p.Language,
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
	cfg.sourceFileLocks.Usenet = sourceIDs(cfg.Usenet.Providers, usenetSourceID)
	cfg.sourceFileLocks.Debrid = sourceIDs(cfg.Debrid.Providers, debridSourceID)
	cfg.sourceFileLocks.Indexers = sourceIDs(cfg.Indexers, indexerSourceID)
	if err := validateSourceIDs("indexers", cfg.sourceFileLocks.Indexers); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func validateSourceIDs(section string, ids []string) error {
	seen := make(map[string]bool, len(ids))
	for i, id := range ids {
		if problem := SourceIDProblem(id, section == "indexers"); problem != "" {
			return fmt.Errorf("%s[%d].id: %s", section, i, problem)
		}
		if seen[id] {
			return fmt.Errorf("%s[%d].id: must be unique", section, i)
		}
		seen[id] = true
	}
	return nil
}

func sourceIDs[T any](rows []T, id func(T) string) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, id(row))
	}
	return ids
}

func sourceEnabled(value *bool) bool { return value == nil || *value }

func readUsenetSourceEntries(entries []usenetSourceEntry, dir string) ([]UsenetProvider, error) {
	var rows []UsenetProvider
	for i, entry := range entries {
		row := UsenetProvider(entry.sourceFileUsenetProvider)
		row.Enabled = sourceEnabled(entry.Enabled)
		// External declarations cannot be rewritten. Preserve the policy
		// of legacy backfill entries until they explicitly set metered.
		row.Metered = row.Backfill
		if entry.Metered != nil {
			row.Metered = *entry.Metered
		}
		password, err := sourceSecret(row.Password, entry.PasswordFile, dir)
		if err != nil {
			return nil, fmt.Errorf("usenet.providers[%d].password: %w", i, err)
		}
		row.Password = password
		rows = append(rows, row)
	}
	return rows, validateSourceIDs("usenet.providers", sourceIDs(rows, usenetSourceID))
}

func readDebridSourceEntries(entries []debridSourceEntry, dir string) ([]DebridProvider, error) {
	var rows []DebridProvider
	for i, entry := range entries {
		row := DebridProvider(entry.sourceFileDebridProvider)
		row.Enabled = sourceEnabled(entry.Enabled)
		key, err := sourceSecret(row.APIKey, entry.APIKeyFile, dir)
		if err != nil {
			return nil, fmt.Errorf("debrid.providers[%d].apiKey: %w", i, err)
		}
		row.APIKey = key
		rows = append(rows, row)
	}
	return rows, validateSourceIDs("debrid.providers", sourceIDs(rows, debridSourceID))
}

func environmentSourceRows[E, T any](variable string, read func([]E, string) ([]T, error)) ([]T, error) {
	raw := strings.TrimSpace(os.Getenv(variable))
	if raw == "" {
		return nil, nil
	}
	var entries []E
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&entries) != nil || dec.Decode(new(json.RawMessage)) != io.EOF || entries == nil {
		return nil, fmt.Errorf("%s: expected a JSON array of source entries", variable)
	}
	rows, err := read(entries, "")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", variable, err)
	}
	return rows, nil
}

func loadEnvironmentProviders(cfg *Config) error {
	usenet, err := environmentSourceRows(UsenetProvidersEnv, readUsenetSourceEntries)
	if err != nil {
		return err
	}
	debrid, err := environmentSourceRows(DebridProvidersEnv, readDebridSourceEntries)
	if err != nil {
		return err
	}
	if len(usenet)+len(debrid) == 0 {
		return nil
	}
	if cfg.sourceFileLocks == nil {
		cfg.sourceFileLocks = &SourceFileLocks{}
	}
	cfg.Usenet.Providers = overlaySourceRows(cfg.Usenet.Providers, usenet, usenetSourceID)
	cfg.Debrid.Providers = overlaySourceRows(cfg.Debrid.Providers, debrid, debridSourceID)
	cfg.sourceFileLocks.Usenet = sourceIDs(cfg.Usenet.Providers, usenetSourceID)
	cfg.sourceFileLocks.Debrid = sourceIDs(cfg.Debrid.Providers, debridSourceID)
	cfg.sourceFileLocks.UsenetEnvironment = sourceIDs(usenet, usenetSourceID)
	cfg.sourceFileLocks.DebridEnvironment = sourceIDs(debrid, debridSourceID)
	return nil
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

type SourceFileLockError struct {
	Section     string
	Environment string
}

func (e *SourceFileLockError) Error() string {
	if e.Environment != "" {
		return e.Section + " contains an entry set by " + e.Environment
	}
	return e.Section + " contains an entry set by the sources file"
}

func restoreSourceRows[T any](next, raw, declared []T, id func(T) string, lockError func(string) error) ([]T, error) {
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
				return nil, lockError(key)
			}
			seen[key] = true
		} else {
			out = append(out, row)
		}
	}
	for _, row := range declared {
		if key := id(row); !seen[key] {
			return nil, lockError(key)
		}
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

func sourceLockError(section, variable string, envIDs []string) func(string) error {
	return func(id string) error {
		err := &SourceFileLockError{Section: section}
		if slices.Contains(envIDs, id) {
			err.Environment = variable
		}
		return err
	}
}

func (s *Store) restoreSources(next *Config, raw Config) error {
	locks := s.sources.SourceFileLocks()
	for i := range next.ArrIntegrations {
		next.ArrIntegrations[i].normalizeTagIDs()
	}
	var err error
	next.ArrIntegrations, err = restoreSourceRows(next.ArrIntegrations, raw.ArrIntegrations, s.sources.ArrIntegrations, arrSourceID, sourceLockError("arrIntegrations", ArrIntegrationsEnv, locks.ArrEnvironment))
	if err != nil {
		return err
	}
	next.Usenet.Providers, err = restoreSourceRows(next.Usenet.Providers, raw.Usenet.Providers, s.sources.Usenet.Providers, usenetSourceID, sourceLockError("usenet.providers", UsenetProvidersEnv, locks.UsenetEnvironment))
	if err != nil {
		return err
	}
	next.Debrid.Providers, err = restoreSourceRows(next.Debrid.Providers, raw.Debrid.Providers, s.sources.Debrid.Providers, debridSourceID, sourceLockError("debrid.providers", DebridProvidersEnv, locks.DebridEnvironment))
	if err != nil {
		return err
	}
	next.Indexers, err = restoreSourceRows(next.Indexers, raw.Indexers, s.sources.Indexers, indexerSourceID, sourceLockError("indexers", "", nil))
	next.sourceFileLocks = nil
	return err
}
