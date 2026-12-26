package resolver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// The Starr apps whose TRaSH Guides data Ether imports.
const (
	AppRadarr = "radarr"
	AppSonarr = "sonarr"
)

var errUnsupportedProfileQualities = errors.New("quality profile: none of its enabled qualities can be streamed")

// QualityImport is a TRaSH quality profile translated into Ether's terms. It
// keeps the profile's format references (formatItems) so the referenced
// custom formats can be resolved before the profile is saved.
type QualityImport struct {
	Profile   core.QualityProfile `json:"profile"`
	FormatIDs map[string]string   `json:"formatIds"`
	// formatScores holds the guide profile's own scores, keyed by format ID.
	formatScores map[string]int
	// TrashID is the profile's TRaSH ID, which its default format groups
	// are keyed by.
	TrashID string `json:"trashId,omitempty"`
	// ScoreSet names the trash_scores entry the profile's formats are scored
	// with ("sqp-1-2160p"); empty means each format's default score.
	ScoreSet string `json:"scoreSet,omitempty"`
	// App is the Starr app the quality names identify, or "" when they
	// read the same in Radarr and Sonarr.
	App string `json:"app,omitempty"`
	// Source names the guide the profile came from ("trash" or
	// "dictionarry"); empty for pasted JSON. It is what makes the saved
	// profile syncable.
	Source string `json:"source,omitempty"`
	// ProfileID is the source's profile file name or slug, the id a later
	// sync fetches again.
	ProfileID string `json:"profileId,omitempty"`
	// Skipped lists enabled qualities Ether has no equivalent for.
	Skipped []string `json:"skipped,omitempty"`
	// Warnings explain profile settings that do not carry over.
	Warnings []string `json:"warnings,omitempty"`
}

// ImportQualityProfile translates native TRaSH quality groups into exact
// source/resolution gates. Download upgrade/cutoff fields have no streaming
// equivalent; source ordering and minimum format score do. An enabled quality
// Ether cannot match (Raw-HD, SDTV) is skipped and reported, unless nothing
// playable would remain.
func ImportQualityProfile(data []byte) (QualityImport, error) {
	var native struct {
		Name                   string            `json:"name"`
		TrashID                string            `json:"trash_id"`
		ScoreSet               string            `json:"trash_score_set"`
		UpgradeAllowed         bool              `json:"upgradeAllowed"`
		Cutoff                 json.RawMessage   `json:"cutoff"`
		MinFormatScore         int               `json:"minFormatScore"`
		CutoffFormatScore      int               `json:"cutoffFormatScore"`
		MinUpgradeFormatScore  int               `json:"minUpgradeFormatScore"`
		Language               json.RawMessage   `json:"language"`
		TrashQualityDefinition json.RawMessage   `json:"trash_quality_definition"`
		Items                  []json.RawMessage `json:"items"`
		FormatItems            json.RawMessage   `json:"formatItems"`
	}
	if len(data) > 8<<20 {
		return QualityImport{}, fmt.Errorf("quality profile: too large")
	}
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '[' {
		return QualityImport{}, fmt.Errorf("quality profile: expected one profile object, not a list")
	}
	if err := json.Unmarshal(data, &native); err != nil {
		return QualityImport{}, fmt.Errorf("quality profile: not valid profile JSON: %w", err)
	}
	native.Name = strings.TrimSpace(native.Name)
	if native.Name == "" || len(native.Items) == 0 {
		return QualityImport{}, fmt.Errorf("quality profile: name and items are required")
	}
	var formatIDs map[string]string
	if f := bytes.TrimSpace(native.FormatItems); len(f) > 0 && !bytes.Equal(f, []byte("null")) {
		if f[0] == '[' {
			// Radarr and Sonarr's own API exports list formats by local id.
			return QualityImport{}, fmt.Errorf("quality profile: this looks like a Radarr or Sonarr API export; use a TRaSH Guides profile instead")
		}
		if err := json.Unmarshal(f, &formatIDs); err != nil {
			return QualityImport{}, fmt.Errorf("quality profile: formatItems must map format names to trash IDs")
		}
	}
	if len(formatIDs) > 1000 {
		return QualityImport{}, fmt.Errorf("quality profile: too many custom formats")
	}
	imp := QualityImport{FormatIDs: formatIDs, TrashID: strings.TrimSpace(native.TrashID), ScoreSet: strings.TrimSpace(native.ScoreSet)}
	// TRaSH's Sonarr profiles carry trash_quality_definition; Radarr
	// profiles carry language. Sonarr v4 can also include language, so the
	// Sonarr marker wins. Remux naming is the fallback for profiles that
	// carry neither.
	if qd := bytes.TrimSpace(native.TrashQualityDefinition); len(qd) > 0 && !bytes.Equal(qd, []byte("null")) {
		imp.App = AppSonarr
	} else if language := bytes.TrimSpace(native.Language); len(language) > 0 && !bytes.Equal(language, []byte("null")) {
		imp.App = AppRadarr
	}
	// The pack ranks with its own quality order and custom formats, exactly
	// as its authors wrote it; Ether adds only its streaming formats.
	p := core.QualityProfile{
		Name:                 native.Name,
		MinSizeMBPerMin:      5, // the same fake filter as a new profile; scaled down for SD
		MinCustomFormatScore: &native.MinFormatScore,
		CustomFormatScores:   core.StreamingFormatScores(),
	}
	seenQuality := map[string]bool{}
	skipped := map[string]bool{}
	add := func(name string) string {
		q, _, height, ok := parseImportedQuality(name)
		if !ok {
			if !skipped[name] {
				skipped[name] = true
				imp.Skipped = append(imp.Skipped, name)
			}
			return ""
		}
		if imp.App == "" {
			if strings.HasPrefix(name, "Remux-") {
				imp.App = AppRadarr
			} else if strings.HasSuffix(name, " Remux") {
				imp.App = AppSonarr
			}
		}
		if seenQuality[q] {
			return ""
		}
		seenQuality[q] = true
		p.AllowedQualities = append(p.AllowedQualities, q)
		p.MaxHeight = max(p.MaxHeight, height)
		if p.MinHeight == 0 || height < p.MinHeight {
			p.MinHeight = height
		}
		return q
	}
	// Starr ranks the top item highest; qualities grouped together rank
	// equally.
	for i, raw := range native.Items {
		var item struct {
			Name    string            `json:"name"`
			Allowed bool              `json:"allowed"`
			Items   []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(raw, &item); err != nil || (strings.TrimSpace(item.Name) == "" && len(item.Items) == 0) {
			return QualityImport{}, qualityEntryError{entry: i + 1}
		}
		if !item.Allowed {
			continue
		}
		names := []string{item.Name}
		if len(item.Items) > 0 {
			names = names[:0]
			for j, child := range item.Items {
				var name string
				if json.Unmarshal(child, &name) != nil {
					var obj struct {
						Name    string `json:"name"`
						Allowed *bool  `json:"allowed"`
					}
					if err := json.Unmarshal(child, &obj); err != nil {
						return QualityImport{}, qualityEntryError{entry: i + 1, member: j + 1}
					}
					if obj.Allowed != nil && !*obj.Allowed {
						continue
					}
					name = obj.Name
				}
				if strings.TrimSpace(name) == "" {
					return QualityImport{}, qualityEntryError{entry: i + 1, member: j + 1}
				}
				names = append(names, name)
			}
		}
		var order []string
		for _, name := range names {
			if q := add(name); q != "" {
				order = append(order, q)
			}
		}
		if len(order) > 0 {
			p.QualityOrder = append(p.QualityOrder, core.QualityItem{Name: strings.TrimSpace(item.Name), Qualities: order})
		}
	}
	if len(p.AllowedQualities) == 0 {
		if len(imp.Skipped) > 0 {
			return QualityImport{}, fmt.Errorf("%w (%s)", errUnsupportedProfileQualities, strings.Join(imp.Skipped, ", "))
		}
		return QualityImport{}, fmt.Errorf("quality profile: no playable qualities enabled")
	}
	if p.MaxHeight >= 2160 {
		// UHD profiles exist for HDR. It still needs an app that supports
		// it, and Dolby Vision without an HDR10 base stays off.
		p.AllowHDR, p.AllowDolbyVision = true, true
	}
	if len(imp.Skipped) > 0 {
		imp.Warnings = append(imp.Warnings, skippedQualitiesWarning(imp.Skipped))
	}
	if native.UpgradeAllowed || len(bytes.TrimSpace(native.Cutoff)) > 0 || native.CutoffFormatScore != 0 || native.MinUpgradeFormatScore != 0 {
		imp.Warnings = append(imp.Warnings, "Upgrade and cutoff settings are left out: Ether picks the best release each time a title plays, so there is nothing to upgrade.")
	}
	var language string
	if json.Unmarshal(native.Language, &language) == nil {
		switch name := importedProfileLanguageName(language); name {
		case "", "unknown":
		case core.ProfileLanguageAny:
			p.Language = core.ProfileLanguageAny
		case core.ProfileLanguageOriginal:
			p.Language = core.ProfileLanguageOriginal
		default:
			if knownLanguageName(name) && releaseparse.KnownLanguage(name) {
				p.Language = name
			} else {
				imp.Warnings = append(imp.Warnings, fmt.Sprintf("The %s language requirement is left out: Ether doesn't recognise that language.", language))
			}
		}
	}
	imp.Profile = p
	return imp, nil
}

// qualityEntryError identifies the bad entry using the order in the guide.
type qualityEntryError struct {
	entry  int
	member int
}

func (e qualityEntryError) message() (string, []string) {
	args := []string{"entry", strconv.Itoa(e.entry)}
	if e.member == 0 {
		return extend.T("Could not read quality entry {entry}.").Source, args
	}
	return extend.T("Could not read member {member} in quality entry {entry}.").Source,
		append(args, "member", strconv.Itoa(e.member))
}

func (e qualityEntryError) Error() string {
	source, args := e.message()
	for i := 0; i < len(args); i += 2 {
		source = strings.ReplaceAll(source, "{"+args[i]+"}", args[i+1])
	}
	return source
}

func skippedQualitiesWarning(skipped []string) string {
	return fmt.Sprintf("Left out %s: Ether has no equivalent for %s.",
		strings.Join(skipped, ", "), plural(len(skipped), "this quality", "these qualities"))
}

// parseImportedQuality maps a Starr quality name ("WEBDL-1080p", Radarr's
// "Remux-2160p", Sonarr's "Bluray-1080p Remux", "DVD") to Ether's
// source-resolution gate. ok is false for qualities with no equivalent.
func parseImportedQuality(name string) (q string, source core.Source, height int, ok bool) {
	sourceName, resolution, _ := strings.Cut(strings.TrimSpace(name), "-")
	// Sonarr names remuxes "Bluray-1080p Remux" (Radarr: "Remux-1080p").
	if r, ok := strings.CutSuffix(strings.ToLower(resolution), " remux"); ok {
		sourceName, resolution = "remux", r
	}
	switch strings.ToLower(sourceName) {
	case "webdl":
		source = core.SourceWEBDL
	case "webrip":
		source = core.SourceWEBRip
	case "bluray":
		source = core.SourceBluRay
	case "remux":
		source = core.SourceRemux
	case "hdtv":
		source = core.SourceHDTV
	case "dvd":
		source = core.SourceDVD
	default:
		return "", "", 0, false
	}
	height = 480
	if resolution != "" {
		var err error
		height, err = strconv.Atoi(strings.TrimSuffix(strings.ToLower(resolution), "p"))
		if err != nil || height <= 0 || height > 4320 {
			return "", "", 0, false
		}
	}
	return fmt.Sprintf("%s-%d", source, height), source, height, true
}

func releaseQuality(info core.ReleaseInfo) string {
	height := info.ResolutionTier()
	if height == 0 && info.Source == core.SourceDVD {
		height = 480 // a DVD rip names no resolution; Starr's DVD quality is 480
	}
	return fmt.Sprintf("%s-%d", info.Source, height)
}

// qualityGateMatch reports whether an imported source-resolution gate
// covers a release. A release that names no resolution matches a gate of
// its own source: an unlabelled WEB-DL is a WEB-DL. The profile's minimum
// height still rules it out when it falls below the floor.
func qualityGateMatch(gate string, info core.ReleaseInfo) bool {
	source, resolution, ok := strings.Cut(gate, "-")
	if !ok || source != string(info.Source) {
		return false
	}
	height, err := strconv.Atoi(resolution)
	if err != nil {
		return false
	}
	return info.Height == 0 || info.MatchesResolution(height)
}

// Imported profiles use the French enum for either of its regional aliases.
func importedProfileLanguageName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if formatLanguageName(name) == "french" {
		return "french"
	}
	return name
}

func knownLanguageName(name string) bool {
	for _, n := range starrLanguages {
		if n == name {
			return true
		}
	}
	return false
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func cmpOr(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}

// Import format statuses.
const (
	FormatPresent     = "present"     // already in the owner's custom formats
	FormatAdd         = "add"         // added by the import
	FormatUnsupported = "unsupported" // uses a rule Ether can't evaluate
	FormatMissing     = "missing"     // not found in TRaSH Guides
)

// ImportFormat is one custom format an imported profile references.
type ImportFormat struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Score  int    `json:"score"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// QualityImportPlan previews an import: the profile as it will be saved, the
// custom formats it references and what carries over.
type QualityImportPlan struct {
	// Source is "trash", "dictionarry" or "" for pasted JSON; ProfileID
	// and TrashID identify the source profile a sync fetches again.
	Source    string              `json:"source"`
	App       string              `json:"app"`
	Database  string              `json:"database,omitempty"`
	NoSync    bool                `json:"noSync,omitempty"`
	ProfileID string              `json:"profileId"`
	TrashID   string              `json:"trashId"`
	Profile   core.QualityProfile `json:"profile"`
	ScoreSet  string              `json:"scoreSet,omitempty"`
	Formats   []ImportFormat      `json:"formats"`
	Skipped   []string            `json:"skippedQualities"`
	// Unusable, when set, is why the profile cannot work in Ether; Apply
	// refuses it.
	Unusable       string   `json:"unusable,omitempty"`
	MinimumWarning string   `json:"-"`
	Warnings       []string `json:"warnings"`
	// Definitions holds the source's current definition of every format
	// the profile scores, including ones already saved. The guide sync
	// upserts them so a saved profile tracks the source exactly. Not part
	// of the preview JSON: the owner's editor does not need the rules.
	Definitions []core.CustomFormat `json:"-"`
}

var (
	// ErrProfileExists rejects an import whose name another profile uses.
	ErrProfileExists = errors.New("a profile with that name already exists")
	// ErrImportRejected wraps configuration validation failures on import.
	ErrImportRejected = errors.New("the import would make the configuration invalid")
	// ErrImportUnusable rejects an import whose profile could never accept
	// a release.
	ErrImportUnusable = errors.New("the imported profile cannot work")
)

// formatID is the id the scorer keys a format by.
func formatID(f core.CustomFormat) string {
	if f.ID != "" {
		return f.ID
	}
	return f.Name
}

// formatScore is a format's score in a TRaSH score set, else its default.
func formatScore(f core.CustomFormat, set string) int {
	if v, ok := f.Scores[set]; ok && set != "" {
		return v
	}
	return f.Scores["default"]
}

// PlanQualityImport resolves imp's custom formats against the owner's
// current ones (cfg) and the TRaSH definitions found (by trash ID), and
// names the profile so it doesn't clash. Definitions the scorer cannot
// compile are reported as unsupported and left out, so an import can never
// make the scoring configuration invalid.
func PlanQualityImport(imp QualityImport, app string, found map[string]core.CustomFormat, cfg config.Config) QualityImportPlan {
	plan := QualityImportPlan{Source: imp.Source, App: app, ProfileID: imp.ProfileID, TrashID: imp.TrashID,
		Profile: cloneImportedProfile(imp.Profile), ScoreSet: imp.ScoreSet, Skipped: imp.Skipped,
		Formats: []ImportFormat{}, Warnings: append([]string{}, imp.Warnings...)}
	if plan.Skipped == nil {
		plan.Skipped = []string{}
	}
	existing := map[string]core.CustomFormat{}
	for _, f := range cfg.Resolver.CustomFormats {
		existing[formatID(f)] = f
	}
	scores := map[string]int{}
	seen := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(imp.FormatIDs)) {
		id := strings.TrimSpace(imp.FormatIDs[name])
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		f := ImportFormat{ID: id, Name: name}
		def, fetched := found[id]
		have, present := existing[id]
		valid := false
		if fetched {
			def.ID = id
			def.App = app
			f.Name = cmpOr(def.Name, name)
			if _, err := NewFormatScorer([]core.CustomFormat{def}); err != nil {
				if present {
					// The owner's working definition stays; only the
					// source's score is adopted below.
				} else {
					f.Status, f.Reason = FormatUnsupported, unsupportedReason(def, err)
				}
			} else {
				valid = true
			}
		}
		switch {
		case present:
			f.Status = FormatPresent
			f.Name = cmpOr(have.Name, name)
		case fetched && valid:
			f.Status = FormatAdd
			f.Name = cmpOr(def.Name, name)
		case fetched: // unsupported, reported above
		default:
			f.Status, f.Reason = FormatMissing, "Not found in TRaSH Guides"
		}
		if f.Status == FormatPresent || f.Status == FormatAdd || fetched {
			if score, ok := imp.formatScores[id]; ok {
				f.Score = score
			} else if fetched {
				f.Score = formatScore(def, imp.ScoreSet)
			} else {
				f.Score = formatScore(have, imp.ScoreSet)
			}
		}
		if f.Status == FormatPresent || f.Status == FormatAdd {
			scores[id] = f.Score
			if fetched && valid {
				plan.Definitions = append(plan.Definitions, def)
			}
		}
		plan.Formats = append(plan.Formats, f)
	}
	if len(existing)+plan.Added() > 1000 {
		plan.Warnings = append(plan.Warnings, "Ether keeps at most 1,000 custom formats; remove some under a quality profile's custom format definitions before importing this profile.")
	}
	slices.SortStableFunc(plan.Formats, func(a, b ImportFormat) int {
		if a.Score != b.Score {
			return b.Score - a.Score
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	var lost int
	for _, f := range plan.Formats {
		if f.Status == FormatUnsupported || f.Status == FormatMissing {
			lost++
		}
	}
	if lost > 0 {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("%d custom %s can't be imported and won't score releases for this profile.", lost, plural(lost, "format", "formats")))
	}
	if other := len(existing) - countPresent(plan.Formats); other > 0 {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("%d custom %s already saved %s part of this profile and won't change its ranking.", other, plural(other, "format", "formats"), plural(other, "isn't", "aren't")))
	}
	if plan.Profile.CustomFormatScores == nil {
		plan.Profile.CustomFormatScores = map[string]int{}
	}
	for id, v := range scores {
		plan.Profile.CustomFormatScores[id] = v
	}
	// No release can exceed the sum of the positive scores the import can
	// score, so a higher preferred minimum can only produce closest matches.
	bestPossible := 0
	for _, v := range scores {
		if v > 0 {
			bestPossible += v
		}
	}
	if len(imp.FormatIDs) > 0 && len(scores) == 0 {
		plan.Unusable = "None of this profile's custom formats can be imported."
	}
	if core.QualityOrderError(plan.Profile.QualityOrder) != "" {
		plan.Unusable = extend.T("This profile has a quality order Ether can't use.").Source
	}
	if min := plan.Profile.MinCustomFormatScore; min != nil && *min > bestPossible {
		plan.MinimumWarning = fmt.Sprintf("This profile prefers a custom format score of at least %d, but its importable formats can score at most %d. Ether will use the best available release while keeping hard rules.", *min, bestPossible)
		plan.Warnings = append(plan.Warnings, plan.MinimumWarning)
	}
	plan.Profile.Name = uniqueProfileName(plan.Profile.Name, cfg.Quality.Profiles)
	return plan
}

func countPresent(fs []ImportFormat) int {
	n := 0
	for _, f := range fs {
		if f.Status == FormatPresent {
			n++
		}
	}
	return n
}

// unsupportedReason explains, for the owner, why the scorer rejected def.
func unsupportedReason(def core.CustomFormat, err error) string {
	for _, s := range def.Specifications {
		switch s.Implementation {
		case "IndexerFlagSpecification":
			return "Uses indexer flags, which Ether doesn't read"
		case "ReleaseTypeSpecification":
			return "Uses Sonarr's release type, which Ether doesn't match"
		}
	}
	msg := err.Error()
	if _, after, ok := strings.Cut(msg, "\": "); ok {
		msg = after
	}
	if msg == "" {
		return "Uses a rule Ether can't evaluate"
	}
	return strings.ToUpper(msg[:1]) + msg[1:]
}

// uniqueProfileName suffixes name ("Name (2)") until no profile uses it.
func uniqueProfileName(name string, profiles []core.QualityProfile) string {
	taken := func(n string) bool {
		return slices.ContainsFunc(profiles, func(p core.QualityProfile) bool { return p.Name == n })
	}
	if !taken(name) {
		return name
	}
	for i := 2; ; i++ {
		if n := fmt.Sprintf("%s (%d)", name, i); !taken(n) {
			return n
		}
	}
}

// Apply adds the planned profile to c under name (the planned name when
// empty) and merges the formats it needs into c's custom formats, keeping
// every existing definition. The new profile scores only its own formats,
// as in Radarr and Sonarr, and every other profile scores the added formats
// 0: importing a profile never changes how the others rank releases. Apply
// only mutates c, so it can be retried against fresher settings.
func (p QualityImportPlan) Apply(c *config.Config, name string) error {
	if p.Unusable != "" {
		return fmt.Errorf("%w: %s", ErrImportUnusable, p.Unusable)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = p.Profile.Name
	}
	if len(name) > 200 {
		return fmt.Errorf("%w: the profile name is too long", ErrImportRejected)
	}
	if slices.ContainsFunc(c.Quality.Profiles, func(q core.QualityProfile) bool { return q.Name == name }) {
		return ErrProfileExists
	}
	have := map[string]bool{}
	for _, f := range c.Resolver.CustomFormats {
		have[formatID(f)] = true
	}
	prof := cloneImportedProfile(p.Profile)
	prof.Name = name
	if p.Source != "" {
		prof.Import = &core.ProfileImport{
			Source:   p.Source,
			App:      p.App,
			Profile:  p.ProfileID,
			TrashID:  p.TrashID,
			ScoreSet: p.ScoreSet,
			Database: p.Database,
			NoSync:   p.NoSync,
			SyncedAt: time.Now().UTC(),
		}
	} else {
		prof.Import = nil
	}
	for _, f := range p.Definitions {
		id := formatID(f)
		if id == "" || have[id] {
			continue
		}
		have[id] = true
		if p.Source != "" {
			f.ManagedBy = managedBySource(p.Source, p.Database, p.App)
		}
		c.Resolver.CustomFormats = append(c.Resolver.CustomFormats, f)
	}
	if len(prof.CustomFormatScores) == 0 {
		prof.CustomFormatScores = nil
	}
	c.Quality.Profiles = append(c.Quality.Profiles, prof)
	return nil
}

// Added counts the custom formats the import adds.
func (p QualityImportPlan) Added() int {
	n := 0
	for _, f := range p.Formats {
		if f.Status == FormatAdd {
			n++
		}
	}
	return n
}

func managedBySource(source, dbID, app string) string {
	if source == "" {
		return ""
	}
	if strings.TrimSpace(dbID) != "" {
		return source + ":" + strings.TrimSpace(dbID) + ":" + app
	}
	return source + ":" + app
}
