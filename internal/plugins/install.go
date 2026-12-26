package plugins

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/braedonsaunders/ether/internal/plugins/pkgdigest"
	"github.com/braedonsaunders/ether/internal/stremio"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// Source describes where an install comes from.
type Source struct {
	Kind string // url|github|pkg|studio|catalogue
	URL  string
	// ID and Version select an entry from the signed catalogue (kind "catalogue").
	ID              string
	Version         string
	MarketplaceID   string
	catalogueUpdate bool
	// SHA256 is the expected lowercase hex SHA-256 of the downloaded artifact.
	SHA256   string
	reviewed *CatalogueArtifact
	// Pkg is the .etherpkg bytes (kind "pkg") or a Studio package.
	Pkg []byte
	// Manifest and Files install directly (Studio with loose files).
	Manifest json.RawMessage
	Files    map[string][]byte
	// Verified is set only by the signed catalogue (WS12).
	Verified bool
	// LAN allows a private-network manifest URL (owner confirmed).
	LAN bool
	// stremioOnly allows a remote manifest without an Ether package.
	stremioOnly bool
}

// Preview is what the install sheet shows before the owner confirms.
type Preview struct {
	DurableQuota  *blobcache.DurableQuota `json:"durableQuota,omitempty"`
	Manifest      Manifest                `json:"manifest"`
	RuntimeLimits *RuntimeLimits          `json:"runtimeLimits,omitempty"`
	// ListItems is how many titles one sync of each of its lists reads.
	ListItems *ListItemsGrant `json:"listItems,omitempty"`
	// Summary is the manifest summary with any "$t:" reference resolved
	// from the package's own strings.
	Summary string `json:"summary,omitempty"`
	// Icon is a browser-loadable URL or rasterized PNG data URI for preview.
	Icon                 string   `json:"icon,omitempty"`
	PermissionLines      []string `json:"permissions"`
	ReviewFingerprint    string   `json:"reviewFingerprint"`
	NeedsViewers         bool     `json:"needsViewers"`
	NeedsFolders         bool     `json:"needsFolders"`
	NeedsOperatorHosts   bool     `json:"needsOperatorHosts,omitempty"`
	LocalHosts           []string `json:"localHosts,omitempty"`
	PendingOperatorHosts []string `json:"pendingOperatorHosts,omitempty"`
	Verified             bool     `json:"verified"`
	StremioOnly          bool     `json:"stremioOnly"`
	AlreadyInstalled     bool     `json:"alreadyInstalled,omitempty"`
	InstalledVersion     string   `json:"installedVersion,omitempty"`
	AddedPermissions     []string `json:"addedPermissions,omitempty"`
	source               Source
	files                map[string][]byte
	manifestRaw          json.RawMessage
	resolved             resolvedPackage
}

// InstallReviewMessage tells an owner how to recover from a changed preview.
const InstallReviewMessage = "Review this plugin again before installing it."

// PackageDigest covers the loaded manifest and files used by Install.
func (p *Preview) PackageDigest() string {
	h := sha256.New()
	write := func(data []byte) {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(data)))
		h.Write(size[:])
		h.Write(data)
	}
	write(p.manifestRaw)
	for _, name := range slices.Sorted(maps.Keys(p.files)) {
		write([]byte(name))
		write(p.files[name])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// IsGitHubURL classifies a github.com repo URL.
func IsGitHubURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && strings.EqualFold(u.Hostname(), "github.com") &&
		len(strings.FieldsFunc(u.Path, func(r rune) bool { return r == '/' })) >= 2 &&
		!strings.HasSuffix(u.Path, "/manifest.json")
}

func (m *Manager) fetch(ctx context.Context, rawURL string, lan bool, max int64) ([]byte, error) {
	return m.fetchURL(ctx, rawURL, lan, max, false)
}

func (m *Manager) fetchAddon(ctx context.Context, rawURL string, lan bool, max int64) ([]byte, error) {
	return m.fetchURL(safefetch.WithLinkLocalBlocked(ctx), rawURL, lan, max, true)
}

func (m *Manager) fetchURL(ctx context.Context, rawURL string, lan bool, max int64, sameOrigin bool) ([]byte, error) {
	if lan {
		ctx = safefetch.WithTrustedOrigin(ctx, rawURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, errors.New("plugins: invalid fetch URL")
	}
	req.Header.Set("User-Agent", "Ether plugin host")
	client := *m.client
	priorRedirect := client.CheckRedirect
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		next.Header.Del("Referer")
		if sameOrigin && !safefetch.SameOrigin(rawURL, next.URL.String()) {
			return errors.New("plugins: redirect to another origin")
		}
		if priorRedirect != nil {
			return priorRedirect(next, via)
		}
		if len(via) >= 10 {
			return errors.New("plugins: too many redirects")
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("plugins: fetch failed")
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("plugins: fetch returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > max {
		return nil, fmt.Errorf("plugins: fetch is larger than %d bytes", max)
	}
	return body, nil
}

func verifyArtifactDigest(data []byte, wantHex string) error {
	want := strings.ToLower(strings.TrimSpace(wantHex))
	if len(want) != 64 {
		return fmt.Errorf("%w: invalid sha256 %q", ErrDigestMismatch, wantHex)
	}
	got := digestOf(data)
	if got != want {
		return fmt.Errorf("%w: got %s, want %s", ErrDigestMismatch, got, want)
	}
	return nil
}

func resolveMarketplace(ctx context.Context, cat Catalogue, id, version, marketplaceID string, update bool) (CatalogueArtifact, error) {
	if multi, ok := cat.(interface {
		ResolveMarketplace(context.Context, string, string, string, bool) (CatalogueArtifact, error)
	}); ok {
		return multi.ResolveMarketplace(ctx, id, version, marketplaceID, update)
	}
	return cat.Resolve(ctx, id, version)
}

func (m *Manager) resolveCatalogueSource(ctx context.Context, src Source) (Source, error) {
	if src.Kind != "catalogue" {
		return src, nil
	}
	if err := m.deps.OperatorPolicy.Require(operatorpolicy.Marketplace); err != nil {
		return src, err
	}
	if cat := m.getCatalogue(); cat != nil {
		key := src.ID
		if key == "" {
			key = src.URL
		}
		art, err := resolveMarketplace(ctx, cat, key, src.Version, src.MarketplaceID, src.catalogueUpdate)
		if err != nil {
			return src, err
		}
		if err := CheckMinEther(art.MinEther); err != nil {
			return src, err
		}
		src.ID = art.ID
		src.MarketplaceID = art.MarketplaceID
		src.Version = art.Version
		src.URL = art.URL
		src.SHA256 = art.SHA256
		src.reviewed = &art
		src.Verified = true
		return src, nil
	}
	return src, fmt.Errorf("plugins: no signed catalogue is configured")
}

// FetchManifest resolves a source to a manifest and its package files.
// GitHub repo URLs read the manifest from the latest release's .etherpkg
// asset, else manifest.json on the default branch.
func (m *Manager) loadSource(ctx context.Context, src Source) (raw json.RawMessage, files map[string][]byte, err error) {
	files = map[string][]byte{}
	switch src.Kind {
	case "pkg", "studio":
		if len(src.Manifest) > 0 {
			for k, v := range src.Files {
				files[k] = v
			}
			files["manifest.json"] = src.Manifest
			return src.Manifest, files, nil
		}
		if src.SHA256 != "" {
			if err := verifyArtifactDigest(src.Pkg, src.SHA256); err != nil {
				return nil, nil, err
			}
		}
		return readPkg(src.Pkg)
	case "url", "github", "catalogue", "":
		if src.Kind == "url" && len(src.Manifest) > 0 {
			// A link whose manifest the caller already holds (a migrated
			// add-on recorded while its host was unreachable); the hourly
			// refresh replaces it with the add-on's own.
			files["manifest.json"] = src.Manifest
			return src.Manifest, files, nil
		}
		if src.stremioOnly {
			b, _, err := m.loadURLManifest(ctx, src)
			if err != nil {
				return nil, nil, err
			}
			files["manifest.json"] = b
			return b, files, nil
		}
		if len(src.Pkg) > 0 {
			if src.SHA256 != "" {
				if err := verifyArtifactDigest(src.Pkg, src.SHA256); err != nil {
					return nil, nil, err
				}
			}
			return readPkg(src.Pkg)
		}
		if src.Kind == "catalogue" || strings.HasSuffix(src.URL, ".etherpkg") {
			b, err := m.fetch(ctx, src.URL, src.LAN, 64<<20)
			if err != nil {
				return nil, nil, err
			}
			if src.SHA256 != "" {
				if err := verifyArtifactDigest(b, src.SHA256); err != nil {
					return nil, nil, err
				}
			}
			return readPkg(b)
		}
		if IsGitHubURL(src.URL) {
			return m.loadGitHub(ctx, src)
		}
		// Install links are Stremio-style: stremio://, a configure page
		// or a manifest URL, with configuration in the path or query.
		b, manURL, err := m.loadURLManifest(ctx, src)
		if err != nil {
			return nil, nil, err
		}
		files["manifest.json"] = b
		// Sibling files the manifest points at (strings, schema, entry)
		// are fetched best-effort from the same directory.
		return b, m.fetchSiblings(ctx, manURL, b, files, src.LAN), nil
	default:
		return nil, nil, fmt.Errorf("plugins: unknown source kind %q", src.Kind)
	}
}

func (m *Manager) loadURLManifest(ctx context.Context, src Source) ([]byte, string, error) {
	base, err := stremio.NormalizeURL(src.URL)
	if err != nil {
		return nil, "", err
	}
	manURL := stremio.ManifestURL(base)
	fetch := m.fetch
	if src.stremioOnly {
		fetch = m.fetchAddon
	}
	b, err := fetch(ctx, manURL, src.LAN, 1<<20)
	if err != nil {
		return nil, "", err
	}
	if src.SHA256 != "" {
		if err := verifyArtifactDigest(b, src.SHA256); err != nil {
			return nil, "", err
		}
	}
	return b, manURL, nil
}

func (m *Manager) fetchSiblings(ctx context.Context, manURL string, manRaw []byte, files map[string][]byte, lan bool) map[string][]byte {
	man, err := ParseManifest(manRaw)
	if err != nil || man.Ether == nil {
		return files
	}
	base, err := url.Parse(manURL)
	if err != nil || !strings.HasSuffix(base.Path, "/manifest.json") {
		return files
	}
	var paths []string
	if icon := man.Ether.Icon; icon != "" && !strings.HasPrefix(icon, "http://") && !strings.HasPrefix(icon, "https://") {
		paths = append(paths, icon)
	}
	for _, a := range man.Ether.Contributes.FrontendAdapters {
		if ValidAdapterIconPath(a.Icon) {
			paths = append(paths, a.Icon)
		}
	}
	for _, kind := range man.Ether.Contributes.MediaKinds {
		if ValidAdapterIconPath(kind.Library.Icon) {
			paths = append(paths, kind.Library.Icon)
		}
	}
	if man.Ether.Runtime.Entry != "" {
		paths = append(paths, man.Ether.Runtime.Entry)
	}
	if man.Ether.Runtime.Module != "" {
		paths = append(paths, man.Ether.Runtime.Module)
	}
	for _, raw := range man.Ether.Strings {
		var p string
		if json.Unmarshal(raw, &p) == nil && p != "" {
			paths = append(paths, p)
		}
	}
	if ref := settingsRef(man.Ether.Settings); ref != "" {
		paths = append(paths, ref)
	}
	for _, p := range paths {
		if _, exists := files[p]; exists || unsafePath(p) {
			continue
		}
		sibling := *base
		sibling.Path = strings.TrimSuffix(base.Path, "manifest.json") + p
		sibling.RawPath = strings.TrimSuffix(base.EscapedPath(), "manifest.json") + (&url.URL{Path: p}).EscapedPath()
		if b, err := m.fetch(ctx, sibling.String(), lan, 32<<20); err == nil {
			files[p] = b
		}
	}
	return files
}

func (m *Manager) loadGitHub(ctx context.Context, src Source) (json.RawMessage, map[string][]byte, error) {
	u, _ := url.Parse(src.URL)
	parts := strings.FieldsFunc(u.Path, func(r rune) bool { return r == '/' })
	owner, repo := parts[0], strings.TrimSuffix(parts[1], ".git")
	api := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", owner, repo)
	if b, err := m.fetch(ctx, api, false, 1<<20); err == nil {
		var rel struct {
			Assets []struct {
				Name string `json:"name"`
				URL  string `json:"browser_download_url"`
			} `json:"assets"`
		}
		if json.Unmarshal(b, &rel) == nil {
			for _, a := range rel.Assets {
				if strings.HasSuffix(a.Name, ".etherpkg") {
					pkg, err := m.fetch(ctx, a.URL, false, 64<<20)
					if err != nil {
						return nil, nil, err
					}
					return readPkg(pkg)
				}
			}
		}
	}
	branch := "main"
	if b, err := m.fetch(ctx, fmt.Sprintf("https://api.github.com/repos/%s/%s", owner, repo), false, 1<<20); err == nil {
		var repoInfo struct {
			DefaultBranch string `json:"default_branch"`
		}
		if json.Unmarshal(b, &repoInfo) == nil && repoInfo.DefaultBranch != "" {
			branch = repoInfo.DefaultBranch
		}
	}
	manURL := fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s/manifest.json", owner, repo, branch)
	b, err := m.fetch(ctx, manURL, false, 1<<20)
	if err != nil {
		return nil, nil, err
	}
	files := map[string][]byte{"manifest.json": b}
	return b, m.fetchSiblings(ctx, manURL, b, files, false), nil
}

// readPkg reads an .etherpkg: a zip holding manifest.json, compiled JS or
// WASM, assets and strings. A `digest` entry (hex SHA-256 of the sorted
// path=digest lines) is verified when present.
func readPkg(pkg []byte) (json.RawMessage, map[string][]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(pkg), int64(len(pkg)))
	if err != nil {
		return nil, nil, fmt.Errorf("plugins: package: %w", err)
	}
	files := map[string][]byte{}
	var total int64
	for _, f := range zr.File {
		name := strings.TrimPrefix(f.Name, "./")
		if unsafePath(name) {
			return nil, nil, fmt.Errorf("plugins: unsafe package path %q", name)
		}
		if f.FileInfo().IsDir() || strings.HasPrefix(name, "__MACOSX/") {
			continue
		}
		if _, exists := files[name]; exists {
			return nil, nil, fmt.Errorf("plugins: duplicate package path")
		}
		if f.UncompressedSize64 > 64<<20 {
			return nil, nil, fmt.Errorf("plugins: package entry is too large")
		}
		rc, err := f.Open()
		if err != nil {
			return nil, nil, err
		}
		b, err := io.ReadAll(io.LimitReader(rc, (64<<20)+1))
		rc.Close() //nolint:errcheck,gosec
		if err != nil {
			return nil, nil, err
		}
		if len(b) > 64<<20 {
			return nil, nil, fmt.Errorf("plugins: package entry is too large")
		}
		total += int64(len(b))
		if total > 128<<20 {
			return nil, nil, fmt.Errorf("plugins: package is too large")
		}
		files[name] = b
	}
	man, ok := files["manifest.json"]
	if !ok {
		return nil, nil, fmt.Errorf("plugins: package has no manifest.json")
	}
	if _, ok := files["digest"]; ok && !pkgdigest.Matches(files) {
		return nil, nil, fmt.Errorf("plugins: package digest does not match its contents")
	}
	return man, files, nil
}

// PkgDigest computes an .etherpkg digest over its files (excluding the
// digest entry itself). pack (WS11) writes it; install verifies it.
func PkgDigest(files map[string][]byte) string { return pkgDigest(files) }

func pkgDigest(files map[string][]byte) string { return pkgdigest.Sum(files) }

func settingsRef(raw json.RawMessage) string {
	var doc map[string]any
	if json.Unmarshal(raw, &doc) == nil {
		if ref, ok := doc["$ref"].(string); ok {
			return ref
		}
	}
	return ""
}

type packageFileReader func(string) ([]byte, bool)

func packageFiles(files map[string][]byte) packageFileReader {
	return func(path string) ([]byte, bool) {
		data, ok := files[path]
		return data, ok
	}
}

type resolvedPackage struct {
	schema    json.RawMessage
	strings   map[string]map[string]string
	documents ScreenDocuments
}

func (p *Preview) resolve() error {
	resolved, err := resolvePackage(p.Manifest, p.source.Kind, packageFiles(p.files))
	if err != nil {
		return err
	}
	p.resolved = resolved
	if p.Manifest.Ether != nil {
		p.Summary = pluginText(resolved.strings, p.Manifest.Ether.Summary)
	}
	return nil
}

func resolvePackage(man Manifest, sourceKind string, read packageFileReader) (resolvedPackage, error) {
	var out resolvedPackage
	if err := validateSegmentFilesFrom(man, read); err != nil {
		return resolvedPackage{}, err
	}
	if man.Ether == nil {
		return out, nil
	}
	out.schema = man.Ether.Settings
	if ref := settingsRef(man.Ether.Settings); ref != "" {
		b, ok := read(ref)
		if !ok {
			return resolvedPackage{}, &ValidationError{[]FieldError{{"ether.settings.$ref", "the settings file is missing from the package"}}}
		}
		out.schema = b
	}
	if err := LintSettingsSchema(out.schema); err != nil {
		return resolvedPackage{}, err
	}
	if err := validateTCPSettings(man.Ether.Permissions.TCP, out.schema); err != nil {
		return resolvedPackage{}, err
	}
	if err := validateGlobalSearchSetting(man, out.schema); err != nil {
		return resolvedPackage{}, &ValidationError{[]FieldError{{"ether.search.globalSetting", err.Error()}}}
	}
	if err := validateIntegrationFiles(man, out.schema, read); err != nil {
		return resolvedPackage{}, err
	}
	out.strings = map[string]map[string]string{}
	for loc, raw := range man.Ether.Strings {
		var path string
		var doc map[string]string
		if json.Unmarshal(raw, &path) == nil {
			b, ok := read(path)
			if !ok {
				return resolvedPackage{}, &ValidationError{[]FieldError{{"ether.strings." + loc, "the strings file is missing from the package"}}}
			}
			if err := json.Unmarshal(b, &doc); err != nil {
				return resolvedPackage{}, &ValidationError{[]FieldError{{"ether.strings." + loc, "the strings file is not a JSON object of text"}}}
			}
		} else if err := json.Unmarshal(raw, &doc); err != nil {
			return resolvedPackage{}, &ValidationError{[]FieldError{{"ether.strings." + loc, "must be a file path or an object of text"}}}
		}
		out.strings[loc] = doc
	}
	if man.Ether.Runtime.Kind == "hosted" {
		entry := man.Ether.Runtime.Entry
		if entry == "" {
			entry = man.Ether.Runtime.Module
		}
		if sourceKind == "pkg" || sourceKind == "catalogue" {
			if _, ok := read(entry); !ok {
				return resolvedPackage{}, &ValidationError{[]FieldError{{"ether.runtime", "the entry file is missing from the package"}}}
			}
		}
	}
	if ScreensUseDocuments(man) {
		english := func(key string) (string, bool) { t, ok := out.strings["en"][key]; return t, ok }
		docs, err := compileScreenDocumentsFrom(man, read, english)
		if err != nil {
			return resolvedPackage{}, err
		}
		out.documents = docs
	}
	return out, nil
}

// cachedSourceEntry holds a recently fetched remote package/manifest so a
// PreviewInstall immediately followed by Install avoids downloading twice.
type cachedSourceEntry struct {
	raw     []byte
	files   map[string][]byte
	expires time.Time
}

const (
	previewSourceCacheTTL = 2 * time.Minute
	previewCheckCacheTTL  = 5 * time.Minute
	previewSourceCacheMax = 8
	previewCheckCacheMax  = 16
)

func previewSourceCacheKey(src Source) string {
	if len(src.Pkg) > 0 || len(src.Manifest) > 0 || (src.Kind != "url" && src.Kind != "catalogue") {
		return ""
	}
	if strings.TrimSpace(src.URL) == "" {
		return ""
	}
	return fmt.Sprintf("%s\x00%s\x00%s\x00%t\x00%t", src.Kind, strings.TrimSpace(src.URL),
		strings.ToLower(strings.TrimSpace(src.SHA256)), src.LAN, src.stremioOnly)
}

func (m *Manager) loadSourceCached(ctx context.Context, src Source) ([]byte, map[string][]byte, error) {
	key := previewSourceCacheKey(src)
	now := m.now()
	if key != "" {
		m.previewMu.Lock()
		if entry, ok := m.sourceCache[key]; ok && now.Before(entry.expires) {
			raw := append([]byte(nil), entry.raw...)
			files := make(map[string][]byte, len(entry.files))
			for k, v := range entry.files {
				files[k] = append([]byte(nil), v...)
			}
			m.previewMu.Unlock()
			return raw, files, nil
		}
		m.previewMu.Unlock()
	}
	raw, files, err := m.loadSource(ctx, src)
	if err != nil {
		return nil, nil, err
	}
	if key != "" {
		rawCopy := append([]byte(nil), raw...)
		filesCopy := make(map[string][]byte, len(files))
		for k, v := range files {
			filesCopy[k] = append([]byte(nil), v...)
		}
		m.previewMu.Lock()
		if m.sourceCache == nil {
			m.sourceCache = map[string]cachedSourceEntry{}
		}
		if len(m.sourceCache) >= previewSourceCacheMax {
			for k, e := range m.sourceCache {
				if !now.Before(e.expires) || len(m.sourceCache) >= previewSourceCacheMax {
					delete(m.sourceCache, k)
				}
			}
		}
		m.sourceCache[key] = cachedSourceEntry{raw: rawCopy, files: filesCopy, expires: now.Add(previewSourceCacheTTL)}
		m.previewMu.Unlock()
	}
	return raw, files, nil
}

func (m *Manager) checkPackageCached(ctx context.Context, raw []byte, files map[string][]byte) error {
	if m.deps.CheckPackage == nil {
		return nil
	}
	digest := pkgDigest(files)
	if digest == "" {
		digest = digestOf(raw)
	}
	now := m.now()
	if digest != "" {
		m.previewMu.Lock()
		if exp, ok := m.checkedDigests[digest]; ok && now.Before(exp) {
			m.previewMu.Unlock()
			return nil
		}
		m.previewMu.Unlock()
	}
	if err := m.deps.CheckPackage(ctx, raw, files); err != nil {
		return err
	}
	if digest != "" {
		m.previewMu.Lock()
		if m.checkedDigests == nil {
			m.checkedDigests = map[string]time.Time{}
		}
		if len(m.checkedDigests) >= previewCheckCacheMax {
			for k, exp := range m.checkedDigests {
				if !now.Before(exp) || len(m.checkedDigests) >= previewCheckCacheMax {
					delete(m.checkedDigests, k)
				}
			}
		}
		m.checkedDigests[digest] = now.Add(previewCheckCacheTTL)
		m.previewMu.Unlock()
	}
	return nil
}

// PreviewInstall fetches and validates a source without installing it.
func (m *Manager) PreviewInstall(ctx context.Context, src Source) (*Preview, error) {
	resolved, err := m.resolveCatalogueSource(ctx, src)
	if err != nil {
		return nil, err
	}
	src = resolved
	raw, files, err := m.loadSourceCached(ctx, src)
	if err != nil {
		return nil, err
	}
	man, err := ParseManifest(raw)
	if err != nil {
		return nil, err
	}
	if src.stremioOnly && !man.IsStremioOnly() {
		return nil, stremioOnlyError("url")
	}
	if src.Kind == "catalogue" && man.MarketplaceAdult() && !src.catalogueUpdate {
		if cat, ok := m.getCatalogue().(interface{ ShowAdultContent() bool }); ok && !cat.ShowAdultContent() {
			return nil, ErrNotFound
		}
	}

	if man.IsStremioOnly() && src.URL != "" {
		// One record per configured add-on: the same add-on installed with
		// two configurations (two debrid accounts) is two records, and the
		// same link pasted on another page is the same record. The record id
		// comes from the link, so an add-on's own id may be anything Stremio
		// accepts ("tmdb-addon", "stremio.addons.mediafusion|elfhosted").
		id, base, err := StremioInstallID(src.URL)
		if err != nil {
			return nil, err
		}
		man.ID, src.URL = id, base
	}
	if err := CheckMinEther(man.MinEther); err != nil {
		return nil, err
	}
	if err := man.Validate(); err != nil {
		return nil, err
	}
	if err := m.requireRuntimeAllowed(man); err != nil {
		return nil, err
	}
	if src.Kind != "catalogue" {
		if err := m.checkCatalogueVersion(ctx, man); err != nil {
			return nil, err
		}
	}
	if src.reviewed != nil {
		reviewed := src.reviewed
		if man.Ether == nil || man.Ether.Kind != reviewed.Kind {
			return nil, fmt.Errorf("plugins: manifest kind does not match the catalogue review")
		}
		if added := catalogueReviewDiff(*reviewed, man); len(added) != 0 {
			return nil, fmt.Errorf("plugins: manifest requests permissions beyond the catalogue review: %s", strings.Join(added, "; "))
		}
	}
	if src.ID != "" && man.ID != src.ID {
		return nil, fmt.Errorf("plugins: manifest id %q does not match catalogue entry %q", man.ID, src.ID)
	}
	if src.Version != "" && man.Version != src.Version {
		return nil, fmt.Errorf("plugins: manifest version %q does not match catalogue version %q", man.Version, src.Version)
	}
	p := &Preview{Manifest: man, RuntimeLimits: m.grantedRuntimeLimits(man), source: src, files: files, manifestRaw: raw, Verified: src.Verified, StremioOnly: man.IsStremioOnly()}
	p.ListItems = m.ListItemsGrant(man.ID, man)
	p.DurableQuota = m.grantedDurableQuota(man)
	p.PermissionLines, p.NeedsViewers, p.NeedsFolders = PermissionSheet(man)
	p.LocalHosts = DeclaredLocalHosts(man)
	if err := p.resolve(); err != nil {
		return nil, err
	}
	p.NeedsOperatorHosts = needsOperatorAddresses(man)
	if p.NeedsOperatorHosts {
		var existingGrants Grants
		var existingSettings map[string]any
		if cur, err := m.store.record(ctx, man.ID); err == nil {
			existingGrants, _ = m.store.grants(ctx, cur.ID)
			if row, sErr := m.store.settings(ctx, cur.ID); sErr == nil {
				existingSettings = row.Settings
			}
		}
		p.PendingOperatorHosts = PendingOperatorHosts(man, existingGrants, existingSettings, p.resolved.schema, m.BlockedOperatorHosts(man.ID), true)
	}
	p.Icon = m.previewIcon(ctx, man, files, src)
	// The conformance kit checks packages Ether runs; a plain Stremio add-on
	// is a remote service whose manifest was validated above.
	if m.deps.CheckPackage != nil && !man.IsStremioOnly() {
		if err := m.checkPackageCached(ctx, raw, files); err != nil {
			return nil, err
		}
	}
	if cur, err := m.store.record(ctx, man.ID); err == nil {
		p.AlreadyInstalled = true
		p.InstalledVersion = cur.Version
		p.AddedPermissions = m.permissionDiff(cur.Manifest, man)
	}
	review, err := json.Marshal(struct {
		Package, Kind, URL, MarketplaceID     string
		Permissions, LocalHosts, PendingHosts []string
		AddedPermissions                      []string
		LAN, Verified                         bool
	}{p.PackageDigest(), src.Kind, src.URL, src.MarketplaceID, p.PermissionLines, p.LocalHosts, p.PendingOperatorHosts,
		p.AddedPermissions, src.LAN, p.Verified})
	if err != nil {
		return nil, err
	}
	p.ReviewFingerprint = digestOf(review)
	return p, nil
}

func (m *Manager) previewIcon(ctx context.Context, man Manifest, files map[string][]byte, src Source) string {
	if man.Ether != nil {
		icon := strings.TrimSpace(man.Ether.Icon)
		if isHTTPURL(icon) {
			return icon
		}
		if icon != "" && !unsafePath(icon) && m.iconRaster != nil {
			if raw, ok := files[icon]; ok && len(raw) > 0 {
				if data, ct, err := m.iconRaster.Rasterize(
					ctx,
					"preview-icon:"+man.ID+":"+digestOf(raw),
					raw,
					artwork.RasterOptions{Width: 128, Height: 128, Format: "png"},
				); err == nil && len(data) > 0 {
					return "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(data)
				}
			}
		}
	} else if logo := strings.TrimSpace(man.Logo); isHTTPURL(logo) {
		return logo
	}
	if src.reviewed != nil && isHTTPURL(strings.TrimSpace(src.reviewed.Icon)) {
		return strings.TrimSpace(src.reviewed.Icon)
	}
	return ""
}

// InstallOptions carries the owner's install-time picks.
type InstallOptions struct {
	Grants     Grants
	Settings   map[string]any
	AutoUpdate bool
	Shadow     bool
	// AcceptAddedPermissions confirms an update that asks for more.
	AcceptAddedPermissions bool
	// ReplaceLibraries confirms a non-additive media-kind upgrade that
	// replaces the plugin's library contents (spec §2.5).
	ReplaceLibraries           bool
	rebuildConfirmation        string
	requireRebuildConfirmation bool
	fileUpdateDigest           string
	permissionConfirmation     string
}

type libraryLevelChangeError struct {
	*ValidationError
	confirmation string
}

func (e *libraryLevelChangeError) Unwrap() error { return e.ValidationError }

func isLibraryLevelChange(e *ValidationError) bool {
	for _, field := range e.Fields {
		if !strings.Contains(field.Field, ".levels[") {
			return false
		}
	}
	return len(e.Fields) > 0
}

func canRebuildChangedKinds(prev, next []MediaKindMeta) bool {
	for _, old := range prev {
		found := false
		for _, candidate := range next {
			if candidate.Key == old.Key && (!old.HasLibrary() || candidate.HasLibrary()) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func mediaKindsOf(m Manifest) []MediaKindMeta {
	if m.Ether == nil {
		return nil
	}
	return m.Ether.Contributes.MediaKinds
}

// checkCatalogueVersion also checks known versions installed from outside the
// marketplace. An unlisted version can still carry its own manifest minimum.
func (m *Manager) checkCatalogueVersion(ctx context.Context, man Manifest) error {
	cat := m.getCatalogue()
	if cat == nil {
		return nil
	}
	art, err := resolveMarketplace(ctx, cat, man.ID, man.Version, "", true)
	if err == nil {
		return CheckMinEther(art.MinEther)
	}
	var versionErr *EtherVersionError
	if errors.Is(err, ErrRevoked) || errors.As(err, &versionErr) {
		return err
	}
	return nil
}

// Install installs (or updates to) a previewed source.
func (m *Manager) Install(ctx context.Context, p *Preview, opts InstallOptions) (Record, error) {
	if p.source.Kind == "catalogue" {
		if err := m.deps.OperatorPolicy.Require(operatorpolicy.Marketplace); err != nil {
			return Record{}, err
		}
	}
	if key := previewSourceCacheKey(p.source); key != "" {
		m.previewMu.Lock()
		delete(m.sourceCache, key)
		m.previewMu.Unlock()
	}
	man := p.Manifest
	if p.source.Kind == "catalogue" && man.MarketplaceAdult() && !p.source.catalogueUpdate {
		if cat, ok := m.getCatalogue().(interface{ ShowAdultContent() bool }); ok && !cat.ShowAdultContent() {
			return Record{}, ErrNotFound
		}
	}
	if err := CheckMinEther(man.MinEther); err != nil {
		return Record{}, err
	}
	if err := m.requireRuntimeAllowed(man); err != nil {
		return Record{}, err
	}
	if p.source.Kind == "catalogue" {
		if cat := m.getCatalogue(); cat != nil {
			current, err := resolveMarketplace(ctx, cat, man.ID, man.Version, p.source.MarketplaceID, p.source.catalogueUpdate)
			if err != nil {
				return Record{}, err
			}
			if err := CheckMinEther(current.MinEther); err != nil {
				return Record{}, err
			}
			if p.source.reviewed == nil || current.URL != p.source.URL || !strings.EqualFold(current.SHA256, p.source.SHA256) {
				return Record{}, fmt.Errorf("plugins: catalogue entry changed since the package was reviewed")
			}
			if man.Ether == nil || man.Ether.Kind != current.Kind || len(catalogueReviewDiff(current, man)) != 0 {
				return Record{}, fmt.Errorf("plugins: catalogue review changed since the package was reviewed")
			}
		} else {
			return Record{}, fmt.Errorf("plugins: no signed catalogue is configured")
		}
	} else if err := m.checkCatalogueVersion(ctx, man); err != nil {
		return Record{}, err
	}
	unlock := m.lockPluginSettings(man.ID)
	defer unlock()
	cur, curErr := m.store.record(ctx, man.ID)
	if curErr != nil && !errors.Is(curErr, ErrNotFound) {
		return Record{}, curErr
	}
	existing := curErr == nil
	if p.source.stremioOnly && (!man.IsStremioOnly() || (existing && !cur.Manifest.IsStremioOnly())) {
		return Record{}, stremioOnlyError("url")
	}
	if existing && p.source.Kind == "catalogue" && cur.MarketplaceID != "" && cur.MarketplaceID != p.source.MarketplaceID {
		return Record{}, ErrNotFound
	}
	if opts.fileUpdateDigest != "" {
		if !existing {
			return Record{}, ErrNotFound
		}
		if cur.Manifest.IsStremioOnly() || man.IsStremioOnly() {
			return Record{}, &ValidationError{Fields: []FieldError{{Field: "package", Message: "The package could not be read."}}}
		}
		if (cur.Verified || cur.SourceKind == "catalogue") && !p.source.Verified {
			return Record{}, ErrMarketplaceFileUpdate
		}
		opts.Grants, opts.Settings = Grants{}, nil
		opts.AutoUpdate, opts.Shadow = cur.AutoUpdate, cur.Shadow
	}
	replaceLibraries := false
	if existing {
		if CompareSemVer(man.Version, cur.Version) <= 0 && man.Version != cur.Version {
			// Same-version reinstall is allowed (Studio); older is not.
			if CompareSemVer(man.Version, cur.Version) < 0 {
				return Record{}, fmt.Errorf("plugins: version %s is older than the installed %s; use rollback", man.Version, cur.Version)
			}
		}
		added := m.permissionDiff(cur.Manifest, man)
		if len(added) > 0 {
			var confirmation string
			if opts.fileUpdateDigest != "" {
				confirmation = digestOf(append(bytes.Clone(cur.ManifestRaw), opts.fileUpdateDigest...))
			}
			if !opts.AcceptAddedPermissions || (confirmation != "" && opts.permissionConfirmation != confirmation) {
				return Record{}, &PermissionIncreaseError{Added: added, confirmation: confirmation}
			}
		}
		prevKinds, nextKinds := mediaKindsOf(cur.Manifest), mediaKindsOf(man)
		if err := ValidateMediaKindsUpgrade(prevKinds, nextKinds); err != nil {
			canRebuild := canRebuildChangedKinds(prevKinds, nextKinds)
			confirmation := digestOf(append(append(bytes.Clone(cur.ManifestRaw), 0), p.manifestRaw...))
			if !opts.ReplaceLibraries || !canRebuild || (opts.requireRebuildConfirmation && opts.rebuildConfirmation != confirmation) {
				var validation *ValidationError
				if canRebuild && errors.As(err, &validation) && isLibraryLevelChange(validation) {
					return Record{}, &libraryLevelChangeError{ValidationError: validation, confirmation: confirmation}
				}
				return Record{}, err
			}
			replaceLibraries = true
		}
		if cur.ReplaceLibraries && bytes.Equal(cur.ManifestRaw, p.manifestRaw) {
			replaceLibraries = true
		}
	}
	var writeStyle func(context.Context, *sql.Tx) error
	var publishStyle func()
	if man.RuntimeKind() == "data" {
		if m.deps.StageStyleUpdate == nil {
			return Record{}, fmt.Errorf("plugins: style import is unavailable")
		}
		var err error
		writeStyle, publishStyle, err = m.deps.StageStyleUpdate(ctx, man.ID, p.files)
		if err != nil {
			return Record{}, err
		}
	}
	r := Record{
		ID: man.ID, Name: man.Name, Version: man.Version, Manifest: man, ManifestRaw: p.manifestRaw,
		SourceKind: sourceKindOf(p.source), SourceURL: p.source.URL, MarketplaceID: p.source.MarketplaceID, Enabled: true,
		Verified: p.source.Verified, AutoUpdate: opts.AutoUpdate, Shadow: opts.Shadow, ReplaceLibraries: replaceLibraries,
	}
	if man.Ether != nil {
		r.Kind = string(man.Ether.Kind)
	}
	if existing {
		r.InstalledAt = cur.InstalledAt
		r.Enabled = cur.Enabled
		if opts.fileUpdateDigest != "" && !cur.Verified && cur.SourceKind != "catalogue" && cur.SourceURL != "" {
			r.SourceKind, r.SourceURL = cur.SourceKind, cur.SourceURL
		}
		if cur.Version != man.Version {
			r.PrevVersion = cur.Version
		} else {
			r.PrevVersion = cur.PrevVersion
		}
	}
	// Updates preserve omitted picks in the grant transaction. Fresh installs
	// pre-grant local hosts shown in the permission review.
	g := opts.Grants
	if !existing && g.LocalHosts == nil {
		g.LocalHosts = DeclaredLocalHosts(man)
	}
	if g.LocalHosts != nil {
		normalized, err := normalizeLocalHosts(g.LocalHosts)
		if err != nil {
			return Record{}, &ValidationError{Fields: []FieldError{{Field: "localHosts", Message: err.Error()}}}
		}
		g.LocalHosts = normalized
	}
	if g.OperatorHosts != nil {
		normalized, err := normalizeOperatorHosts(g.OperatorHosts)
		if err != nil {
			return Record{}, &ValidationError{Fields: []FieldError{{Field: "operatorHosts", Message: err.Error()}}}
		}
		g.OperatorHosts = normalized
	}
	if p.source.LAN {
		g.LAN = true
	}
	// Pause new calls to this plugin while its bundle changes. Other plugins
	// can keep using their cached runtimes while the write is in progress.
	if !m.beginRuntimeReplacement(man.ID) {
		return Record{}, ErrBusy
	}
	dropped, err := m.store.saveGrants(ctx, r, &g, cur.Manifest, opts.fileUpdateDigest != "", func(tx *sql.Tx) error {
		if opts.fileUpdateDigest != "" {
			// Lock the installed row and make sure the update we reviewed is
			// still based on the installed package and its current controls.
			result, err := tx.ExecContext(ctx, `UPDATE plugins_installed SET version=version
				WHERE id=? AND manifest=? AND verified=? AND source_kind=? AND enabled=? AND shadow=? AND auto_update=? AND prev_version=?`,
				cur.ID, string(cur.ManifestRaw), bi(cur.Verified), cur.SourceKind, bi(cur.Enabled), bi(cur.Shadow), bi(cur.AutoUpdate), cur.PrevVersion)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				return &ValidationError{Fields: []FieldError{{Field: "package", Message: "The request was not understood."}}}
			}
		}
		row, err := readSettingsRow(ctx, tx, man.ID)
		if err != nil {
			return err
		}
		oldOrder := playbackOrder(runtimeContentSettings(cur, row))
		if existing {
			if _, err := m.store.sealSettings(cur, row); err != nil {
				return err
			}
		}
		row.Strings = p.resolved.strings
		row.Schema = p.resolved.schema
		if _, err := m.store.sealSettings(r, row); err != nil {
			return err
		}
		if opts.Settings != nil {
			if err := m.store.prepareSettings(r, &row, opts.Settings, false); err != nil {
				return err
			}
		}
		if existing {
			resetReboundTCPSettings(row, cur.Manifest, man)
		}
		if err := m.store.putFiles(ctx, tx, man.ID, man.Version, p.files); err != nil {
			return err
		}
		if err := m.store.writeSettings(ctx, tx, man.ID, row); err != nil {
			return err
		}
		if existing && !oldOrder.Equal(playbackOrder(runtimeContentSettings(r, row))) {
			if err := invalidatePlaybackOrder(ctx, tx, man.ID); err != nil {
				return err
			}
		}
		if err := m.store.upsertRecord(ctx, tx, r); err != nil {
			return err
		}
		if err := updatePackageRevision(ctx, tx, man.ID); err != nil {
			return err
		}
		if writeStyle != nil {
			if err := writeStyle(ctx, tx); err != nil {
				return err
			}
		}
		if existing {
			return dropPluginVersions(ctx, tx, man.ID, r.Version, r.PrevVersion)
		}
		return nil
	})
	var replacement *Record
	if existing {
		replacement = &r
	}
	retry := m.finishRuntimeReplacement(ctx, man.ID, err == nil, replacement)
	if err != nil {
		return Record{}, err
	}
	// Reconcile the installation before making its interrupted schedules due.
	defer m.requeueScheduledJobs(retry)
	unlock()
	if publishStyle != nil {
		publishStyle()
	}
	m.pruneBlockedOperatorHosts(man.ID, g.OperatorHosts)
	m.noteOutboxDrops(ctx, r, dropped)
	if h, err := m.store.health(ctx, man.ID); err == nil && h.Status == "" {
		_ = m.store.putHealth(ctx, man.ID, Health{Status: "ok", Observed: map[string]int{}})
	}
	ctx = context.WithoutCancel(ctx)
	saved, err := m.store.record(ctx, man.ID)
	if err != nil {
		return Record{}, err
	}
	m.broadcast(ctx)
	if !existing && saved.Enabled {
		m.mu.Lock()
		hooks := append([]func(context.Context, Record){}, m.installHooks...)
		m.mu.Unlock()
		for _, fn := range hooks {
			fn(ctx, saved)
		}
	}
	if !existing {
		m.emitBusEvent(events.EventPluginPackageInstalled, saved.ID, events.PluginPackageInstalledPayload{
			PluginID:    saved.ID,
			Name:        saved.Name,
			Version:     saved.Version,
			Kind:        saved.Kind,
			RuntimeKind: saved.Manifest.RuntimeKind(),
			Verified:    saved.Verified,
		}, false)
	} else if cur.Version != saved.Version {
		m.emitBusEvent(events.EventPluginPackageUpdated, saved.ID, events.PluginPackageUpdatedPayload{
			PluginID:    saved.ID,
			Name:        saved.Name,
			FromVersion: cur.Version,
			ToVersion:   saved.Version,
			Auto:        saved.AutoUpdate,
		}, false)
	}
	return saved, nil
}

func sourceKindOf(s Source) string {
	if s.Kind != "" {
		return s.Kind
	}
	if IsGitHubURL(s.URL) {
		return "github"
	}
	return "url"
}

// ErrNoUpdateSource reports a plugin with nowhere to fetch updates from: a
// Studio build, or a package file the marketplace does not list.
var ErrNoUpdateSource = errors.New("this plugin was installed from a file and the marketplace does not list it, so Ether cannot check it for updates")

// PermissionIncreaseError reports an update that asks for more access.
type PermissionIncreaseError struct {
	Added        []string
	confirmation string
}

func (e *PermissionIncreaseError) Error() string {
	return "plugins: this update asks for more access: " + strings.Join(e.Added, "; ")
}

// CheckUpdate fetches the plugin's source again. When a newer version
// exists it is stored as a pending update; auto-update applies it at once
// only for verified plugins whose permissions did not grow (SPEC §5.4).
func (m *Manager) CheckUpdate(ctx context.Context, id string) (*Preview, bool, error) {
	r, err := m.store.record(ctx, id)
	if err != nil {
		return nil, false, err
	}
	return m.checkUpdate(ctx, r)
}

func (m *Manager) checkUpdate(ctx context.Context, r Record) (*Preview, bool, error) {
	id := r.ID
	if r.SourceKind == "studio" {
		// A Studio build's link (an edited add-on's) is not an update source.
		return nil, false, fmt.Errorf("plugins: %s: %w", id, ErrNoUpdateSource)
	}
	sourceKind := r.SourceKind
	if sourceKind == "catalogue" || r.SourceURL == "" {
		if err := m.deps.OperatorPolicy.Require(operatorpolicy.Marketplace); err != nil {
			return nil, false, err
		}
	}
	if r.SourceURL == "" && sourceKind != "catalogue" {
		// Installed from a package file: the signed marketplace is the update
		// source when it lists this plugin. The catalogue review still gates
		// the update, and added permissions still need the owner's consent.
		cat := m.getCatalogue()
		if cat == nil {
			return nil, false, fmt.Errorf("plugins: %s: %w", id, ErrNoUpdateSource)
		}
		if _, err := resolveMarketplace(ctx, cat, id, "", "", true); err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil, false, fmt.Errorf("plugins: %s: %w", id, ErrNoUpdateSource)
			}
			return nil, false, err
		}
		sourceKind = "catalogue"
	}
	g, _ := m.store.grants(ctx, id)
	src := Source{Kind: sourceKind, URL: r.SourceURL, LAN: g.LAN, Verified: r.Verified}
	if sourceKind == "url" && r.Manifest.IsStremioOnly() {
		src.stremioOnly = true
	}
	if sourceKind == "catalogue" {
		src.ID = r.ID
		src.MarketplaceID = r.MarketplaceID
		src.catalogueUpdate = true
	}
	p, err := m.PreviewInstall(ctx, src)
	if err != nil {
		return nil, false, err
	}
	if r.Manifest.IsStremioOnly() && p.Manifest.IsStremioOnly() {
		// Same link, same add-on record, whatever id its manifest names.
		p.Manifest.ID = r.ID
		// A Stremio add-on changes its catalogs and resources without
		// versioning them, and asks for no permissions: its current
		// manifest always applies.
		if bytes.Equal(p.manifestRaw, r.ManifestRaw) {
			return p, false, nil
		}
		_, err := m.Install(ctx, p, InstallOptions{AutoUpdate: r.AutoUpdate, Shadow: r.Shadow})
		return p, true, err
	}
	if CompareSemVer(p.Manifest.Version, r.Version) <= 0 {
		return p, false, nil
	}
	added := m.permissionDiff(r.Manifest, p.Manifest)
	if r.AutoUpdate && r.Verified && len(added) == 0 {
		if _, err := m.Install(ctx, p, InstallOptions{AutoUpdate: r.AutoUpdate, Shadow: r.Shadow}); err == nil {
			return p, true, nil
		} else {
			var shape *libraryLevelChangeError
			if !errors.As(err, &shape) {
				return p, true, err
			}
		}
	}
	filesRaw, err := json.Marshal(p.files)
	if err != nil {
		return nil, false, err
	}
	res, err := m.store.db.ExecContext(ctx, `
UPDATE plugins_installed SET update_version = ?, update_manifest = ?, update_files = ?, update_marketplace_id = ?
WHERE id = ? AND package_revision = ?`, p.Manifest.Version, string(p.manifestRaw), string(filesRaw), p.source.MarketplaceID, id, r.packageRevision)
	if err != nil {
		return nil, false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return p, false, err
	}
	m.store.hostAccessChanged(ctx)
	return p, true, nil
}

// ErrMarketplaceFileUpdate means the uploaded file could not be verified
// against the Marketplace entry for an installed Marketplace plugin.
var ErrMarketplaceFileUpdate = errors.New("This plugin was installed from the Marketplace. To use this file, remove the plugin first, then install the file.")

// UpdateFromPackage updates an already-installed plugin in place from an
// uploaded .etherpkg archive, verifying the manifest ID matches id and
// preserving existing grants, settings, secrets, KV, enabled, shadow, and
// auto-update state.
func (m *Manager) UpdateFromPackage(ctx context.Context, id string, pkg []byte, opts InstallOptions) (Record, error) {
	cur, err := m.store.record(ctx, id)
	if err != nil {
		return Record{}, err
	}
	src := Source{Kind: "pkg", Pkg: pkg}
	if cur.Verified || cur.SourceKind == "catalogue" {
		// Ether signs the catalogue, which pins the archive's SHA-256.
		// An archive's optional internal digest cannot prove who published it.
		raw, _, err := readPkg(pkg)
		if err != nil {
			return Record{}, err
		}
		man, err := ParseManifest(raw)
		if err != nil {
			return Record{}, err
		}
		if man.ID != id {
			return Record{}, packageIDMismatch()
		}
		src.Kind, src.ID, src.Version = "catalogue", id, man.Version
		src.MarketplaceID, src.catalogueUpdate = cur.MarketplaceID, true
	}
	p, err := m.PreviewInstall(ctx, src)
	if err != nil {
		if src.Kind == "catalogue" && (errors.Is(err, ErrDigestMismatch) ||
			errors.Is(err, ErrCatalogueVersionNotFound) || errors.Is(err, ErrNotFound)) {
			return Record{}, ErrMarketplaceFileUpdate
		}
		return Record{}, err
	}
	if p.Manifest.ID != id {
		return Record{}, packageIDMismatch()
	}
	opts.fileUpdateDigest = digestOf(pkg)
	return m.Install(ctx, p, opts)
}

func packageIDMismatch() error {
	return &ValidationError{Fields: []FieldError{{Field: "package", Message: "The package could not be read."}}}
}

// ApplyUpdate installs a pending update previously stored by CheckUpdate.
func (m *Manager) ApplyUpdate(ctx context.Context, id string, acceptAdded bool) (Record, error) {
	return m.applyUpdate(ctx, id, InstallOptions{AcceptAddedPermissions: acceptAdded})
}

func (m *Manager) applyUpdate(ctx context.Context, id string, opts InstallOptions) (Record, error) {
	r, err := m.store.record(ctx, id)
	if err != nil {
		return Record{}, err
	}
	if r.UpdateVersion == "" || r.updateManifest == "" {
		return Record{}, fmt.Errorf("plugins: no update is waiting for %s", id)
	}
	opts.AutoUpdate, opts.Shadow = r.AutoUpdate, r.Shadow
	if r.SourceKind == "catalogue" || (r.SourceKind != "studio" && r.SourceURL == "") {
		g, _ := m.store.grants(ctx, id)
		p, err := m.PreviewInstall(ctx, Source{Kind: "catalogue", ID: id, Version: r.UpdateVersion, LAN: g.LAN, MarketplaceID: r.updateMarketplaceID, catalogueUpdate: true})
		if err != nil {
			return Record{}, err
		}
		return m.Install(ctx, p, opts)
	}
	man, err := ParseManifest([]byte(r.updateManifest))
	if err != nil {
		return Record{}, err
	}
	man.ID = r.ID
	var files map[string][]byte
	if err := json.Unmarshal([]byte(r.updateFiles), &files); err != nil {
		return Record{}, err
	}
	p := &Preview{Manifest: man, RuntimeLimits: m.grantedRuntimeLimits(man), files: files, manifestRaw: json.RawMessage(r.updateManifest),
		source: Source{Kind: r.SourceKind, URL: r.SourceURL, Verified: r.Verified}}
	if err := p.resolve(); err != nil {
		return Record{}, err
	}
	return m.Install(ctx, p, opts)
}

// Rollback returns a plugin to its previous version (one step).
func (m *Manager) Rollback(ctx context.Context, id string) (Record, error) {
	unlock := m.lockPluginSettings(id)
	defer unlock()
	r, err := m.store.record(ctx, id)
	if err != nil {
		return Record{}, err
	}
	if r.PrevVersion == "" {
		return Record{}, fmt.Errorf("plugins: %s has no earlier version to go back to", id)
	}
	files, err := m.store.files(ctx, id, r.PrevVersion)
	if err != nil {
		return Record{}, err
	}
	manRaw, ok := files["manifest.json"]
	if !ok {
		return Record{}, fmt.Errorf("plugins: the earlier version of %s is no longer stored", id)
	}
	man, err := ParseManifest(manRaw)
	if err != nil {
		return Record{}, err
	}
	man.ID = r.ID
	if err := CheckMinEther(man.MinEther); err != nil {
		return Record{}, err
	}
	if err := m.checkCatalogueVersion(ctx, man); err != nil {
		return Record{}, err
	}
	current := r
	prev := r.PrevVersion
	r.Version, r.Manifest, r.ManifestRaw, r.Name = prev, man, manRaw, man.Name
	if man.Ether != nil {
		r.Kind = string(man.Ether.Kind)
	}
	r.PrevVersion = ""
	r.UpdateVersion, r.updateManifest, r.updateFiles, r.updateMarketplaceID = "", "", "", ""
	resolved, err := resolvePackage(man, r.SourceKind, packageFiles(files))
	if err != nil {
		return Record{}, err
	}
	if !m.beginRuntimeReplacement(id) {
		return Record{}, ErrBusy
	}
	err = m.store.rollbackPackage(ctx, current, r, resolved)
	m.finishRuntimeReplacement(ctx, id, err == nil, nil)
	if err != nil {
		return Record{}, err
	}
	unlock()
	saved, err := m.store.record(ctx, id)
	if err != nil {
		return Record{}, err
	}
	m.broadcast(ctx)
	return saved, nil
}

// --- configure, test, options, health ---

const savedSecret = "Saved"

// SettingsSchema returns the resolved settings schema for a plugin.
func (m *Manager) SettingsSchema(ctx context.Context, id string) (json.RawMessage, error) {
	rec, err := m.store.cachedRecord(ctx, id)
	if err != nil {
		return nil, err
	}
	row, err := m.requestOwnerSettings(ctx, rec)
	if err != nil {
		return nil, err
	}
	if len(row.Schema) == 0 {
		return json.RawMessage("{}"), nil
	}
	return row.Schema, nil
}

func firstString(m map[string]any, keys ...string) (string, bool) {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s, true
		}
	}
	return "", false
}

// GetSettings returns settings with secrets replaced by "Saved".
func (m *Manager) GetSettings(ctx context.Context, id string) (map[string]any, json.RawMessage, error) {
	rec, err := m.store.cachedRecord(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	row, err := m.requestOwnerSettings(ctx, rec)
	if err != nil {
		return nil, nil, err
	}
	out := NonSecretSettings(row.Settings, row.Schema, settingsSecrets(rec))
	for name := range row.Secrets {
		if row.Secrets[name] != "" {
			out[name] = savedSecret
		}
	}
	return out, row.Schema, nil
}

// mergedSettings returns the full settings document (secrets opened) for
// delivery to the plugin through /ether/configure. Never logged.
func (m *Manager) mergedSettings(ctx context.Context, id string) (map[string]any, error) {
	if m.settingsQuarantined(id) {
		return nil, ErrDisabled
	}
	rec, err := m.store.cachedRecord(ctx, id)
	if err != nil {
		return nil, err
	}
	row, err := m.store.requestSettings(ctx, id)
	if err != nil {
		return nil, err
	}
	return m.store.settingsForDelivery(rec, row)
}

func (s *storage) settingsForDelivery(rec Record, row settingsRow) (map[string]any, error) {
	out := runtimeContentSettings(rec, row)
	for name, stored := range row.Secrets {
		plain, err := s.openSecret(rec.ID, name, stored)
		if err != nil {
			return nil, err
		}
		out[name] = plain
	}
	for field := range secretFieldNames(row.Schema, settingsSecrets(rec)) {
		if _, env := contentEnvironment(rec.Manifest, field); env != "" {
			out[field] = env
		}
	}
	return out, nil
}

// applySettings replaces the public document and updates explicitly supplied credentials.
func (s *storage) applySettings(rec Record, row *settingsRow, incoming map[string]any) error {
	secretNames := secretFieldNames(row.Schema, settingsSecrets(rec))
	row.Settings = make(map[string]any, len(incoming))
	for name, value := range incoming {
		if !secretNames[name] {
			row.Settings[name] = value
			continue
		}
		plain, _ := value.(string)
		switch plain {
		case savedSecret:
			continue
		case "":
			delete(row.Secrets, name)
		default:
			sealed, err := s.sealSecret(rec.ID, name, plain)
			if err != nil {
				return err
			}
			row.Secrets[name] = sealed
		}
	}
	return nil
}

// Configure stages an edit and saves it after the plugin accepts it.
// A "Saved" value keeps an existing sealed credential.
func (m *Manager) Configure(ctx context.Context, id string, incoming map[string]any) (map[string]string, error) {
	return m.configure(ctx, id, incoming, false, "")
}

func (m *Manager) configure(ctx context.Context, id string, incoming map[string]any, integrationPatch bool, setupStep string) (map[string]string, error) {
	unlock := m.lockPluginSettings(id)
	defer unlock()
	incoming = maps.Clone(incoming)
	if incoming == nil {
		incoming = map[string]any{}
	}
	r, err := m.store.record(ctx, id)
	if err != nil {
		return nil, err
	}
	row, err := m.ownerSettings(ctx, r)
	if err != nil {
		return nil, err
	}
	oldOrder := playbackOrder(runtimeContentSettings(r, row))
	var setupFields []string
	if setupStep != "" {
		step, ok := setupStepOf(r, setupStep)
		if !ok {
			return nil, ErrNotFound
		}
		setupFields = step.Fields
	}
	owned := integrationFields(r.Manifest)
	if integrationPatch {
		for key, value := range row.Settings {
			if _, supplied := incoming[key]; !supplied {
				incoming[key] = value
			}
		}
	} else {
		for key := range owned {
			if _, supplied := incoming[key]; supplied && slices.Contains(setupFields, key) {
				if _, env := contentEnvironment(r.Manifest, key); env == "" {
					continue
				}
			}
			delete(incoming, key)
			if value, exists := row.Settings[key]; exists {
				incoming[key] = value
			}
		}
	}
	if _, err := m.store.sealSettings(r, row); err != nil {
		return nil, err
	}
	if err := m.store.prepareSettings(r, &row, incoming, integrationPatch); err != nil {
		return nil, err
	}
	fields, err := m.deliverSettingsEdit(ctx, r, row)
	if err != nil || len(fields) > 0 {
		return fields, err
	}
	// Finish saving after acceptance even if the owner has closed the page.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DeadlineFor("/ether/configure"))
	defer cancel()
	orderChanged := !oldOrder.Equal(playbackOrder(runtimeContentSettings(r, row)))
	if err := m.store.commitSettingsEdit(saveCtx, id, row, orderChanged); err != nil {
		m.closeRuntime(id)
		return nil, err
	}
	m.mu.Lock()
	if rt, ok := m.runtimes[id].(*hostedRuntime); ok {
		rt.p.SettingsCommitted()
	}
	m.mu.Unlock()
	if r.Manifest.Ether != nil && r.Manifest.Ether.Permissions.TCP != nil && r.Manifest.Ether.Permissions.TCP.Playback {
		m.closeHostedTCPScopes(id)
	}
	m.forgetSeasons(id)
	quarantined := m.settingsQuarantined(id)
	if quarantined {
		m.settingsQuarantine.Delete(id)
	}
	unlock()
	if orderChanged || quarantined || hasTitleDetailSlot(r.Manifest) || r.Manifest.HasCapability(CapDebridProvider) ||
		r.Manifest.Ether != nil && r.Manifest.Ether.Contributes.Seasons != nil {
		m.broadcast(saveCtx, id)
	}
	return fields, nil
}

func (s *storage) prepareSettings(rec Record, row *settingsRow, incoming map[string]any, integrationPatch bool) error {
	values := NonSecretSettings(nil, row.Schema, settingsSecrets(rec))
	secrets := secretFieldNames(row.Schema, settingsSecrets(rec))
	for key, value := range incoming {
		if !integrationPatch || value != nil || secrets[key] {
			values[key] = value
		}
	}
	for key := range secrets {
		if _, supplied := values[key]; !supplied && row.Secrets[key] != "" {
			values[key] = savedSecret
		}
		if _, env := contentEnvironment(rec.Manifest, key); env != "" {
			if _, supplied := values[key]; !supplied {
				values[key] = savedSecret
			}
		}
	}
	if err := validateSettingsValues(row.Schema, values); err != nil {
		return err
	}
	return s.applySettings(rec, row, values)
}

func (m *Manager) deliverSettingsEdit(ctx context.Context, rec Record, row settingsRow) (map[string]string, error) {
	// An unavailable runtime receives the accepted document when it opens.
	if rec.Manifest.IsStremioOnly() || !m.effectiveRecord(rec).Enabled {
		return nil, nil
	}
	merged, err := m.store.settingsForDelivery(rec, row)
	if err != nil {
		return nil, err
	}
	request, err := settingsDeliveryRequest(rec.ID, merged)
	if err != nil {
		return nil, err
	}
	resp, err := m.Call(ctx, rec.ID, request)
	if err != nil {
		if errors.Is(err, ErrNoRuntime) || errors.Is(err, ErrDisabled) {
			return nil, nil
		}
		return nil, err
	}
	fields, err := configureResponse(resp)
	if err != nil {
		return nil, err
	}
	for k, v := range fields {
		if key, ok := strings.CutPrefix(v, "$t:"); ok {
			if translated, ok := m.ResolveText(ctx, rec.ID, key, "en"); ok {
				fields[k] = translated
			}
		}
	}
	return fields, nil
}

func settingsDeliveryRequest(id string, values map[string]any) (Request, error) {
	body, err := json.Marshal(values)
	return Request{PluginID: id, Method: http.MethodPost, Path: "/ether/configure", Body: body}, err
}

// errSettingsRejected is a configure answer that named field errors.
var errSettingsRejected = errors.New("plugin rejected stored settings")

// configureAccepted is the test of a configure answer for stored settings,
// delivered to a new runtime or to Keep's instance: any field error refuses
// the document, as configureResponse's caller does for an edit.
func configureAccepted(resp Response) error {
	fields, err := configureResponse(resp)
	if err == nil && len(fields) > 0 {
		err = errSettingsRejected
	}
	return err
}

func configureResponse(resp Response) (map[string]string, error) {
	if resp.Status != 0 && (resp.Status < http.StatusOK || resp.Status >= http.StatusMultipleChoices) {
		return nil, ErrUnavailable
	}
	if len(bytes.TrimSpace(resp.Body)) == 0 {
		return nil, nil
	}
	var out *struct {
		Errors map[string]string `json:"errors"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil || out == nil {
		return nil, ErrMalformedResponse
	}
	return out.Errors, nil
}

// TestResult is the plugin's /ether/test answer.
type TestResult struct {
	OK      bool     `json:"ok"`
	Message string   `json:"message,omitempty"`
	Details []string `json:"details,omitempty"`
}

// stremioProbe checks a plain Stremio add-on the Stremio way: its manifest
// answers 200 with a JSON object naming an id. A plain add-on has no
// /ether/test or /ether/health (those are Ether plugin routes), so asking
// for them reads the add-on's 404 page.
func (m *Manager) stremioProbe(ctx context.Context, id string) error {
	resp, err := m.Call(ctx, id, Request{Method: http.MethodGet, Path: "/manifest.json"})
	if err != nil {
		return err
	}
	if resp.Status != http.StatusOK {
		return fmt.Errorf("plugins: add-on %s manifest answered HTTP %d", id, resp.Status)
	}
	var man struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(resp.Body, &man) != nil || man.ID == "" {
		return fmt.Errorf("plugins: add-on %s manifest was not understood", id)
	}
	return nil
}

func (m *Manager) stremioOnly(ctx context.Context, id string) bool {
	rec, err := m.store.cachedRecord(ctx, id)
	return err == nil && rec.Manifest.IsStremioOnly()
}

// Test calls the plugin's /ether/test; a plain Stremio add-on is tested by
// reading its manifest.
func (m *Manager) Test(ctx context.Context, id string) (TestResult, error) {
	if m.stremioOnly(ctx, id) {
		if err := m.stremioProbe(ctx, id); err != nil {
			return TestResult{OK: false, Message: "The add-on did not answer."}, nil
		}
		m.recordOK(ctx, id)
		return TestResult{OK: true, Message: "The add-on answered."}, nil
	}
	resp, err := m.Call(ctx, id, Request{Method: "POST", Path: "/ether/test"})
	if err != nil {
		return TestResult{}, err
	}
	var out TestResult
	if len(resp.Body) > 0 {
		if err := json.Unmarshal(resp.Body, &out); err != nil {
			return TestResult{}, fmt.Errorf("plugins: test answer from %s was not understood", id)
		}
	}
	if out.OK {
		m.recordOK(ctx, id)
	}
	return out, nil
}

// Options calls /ether/options/{field} for runtime field options.
func (m *Manager) Options(ctx context.Context, id, field string, query ...map[string]string) (json.RawMessage, error) {
	var q map[string]string
	if len(query) > 0 {
		q = query[0]
	}
	resp, err := m.Call(ctx, id, Request{Method: "GET", Path: "/ether/options/" + field, Query: q})
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// CheckHealth calls /ether/health once and updates the health record.
// A failing call feeds the failure policy through Call already; a plugin
// reporting attention or error is recorded without counting as a crash.
func (m *Manager) CheckHealth(ctx context.Context, id string) (Health, error) {
	if rec, err := m.store.cachedRecord(ctx, id); err == nil && m.requireRuntimeAllowed(rec.Manifest) != nil {
		return m.HealthOf(ctx, id)
	}
	if m.settingsQuarantined(id) {
		return m.HealthOf(ctx, id)
	}
	if m.stremioOnly(ctx, id) {
		if err := m.stremioProbe(ctx, id); err == nil {
			m.recordOK(ctx, id)
		}
		return m.store.health(ctx, id)
	}
	if rec, err := m.store.cachedRecord(ctx, id); err == nil && m.sidecarWaiting(rec) {
		h, herr := m.store.health(ctx, id)
		if herr != nil {
			return Health{}, herr
		}
		return m.liveHealth(rec, h), nil
	}
	resp, err := m.Call(ctx, id, Request{Method: "GET", Path: "/ether/health"})
	if err != nil || resp.Failure.IsRetryable() {
		h, herr := m.store.health(ctx, id)
		if herr != nil {
			return Health{}, herr
		}
		return h, nil
	}
	var out struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	if len(resp.Body) > 0 {
		_ = json.Unmarshal(resp.Body, &out)
	}
	m.healthMu.Lock()
	defer m.healthMu.Unlock()
	h, err := m.store.health(ctx, id)
	if err != nil {
		return Health{}, err
	}
	stored := h
	switch out.Status {
	case "attention", "error":
		h.Status, h.Reason = out.Status, out.Reason
	default:
		okUnlessSkipping(&h)
		h.LastOK = m.now()
	}
	// A healthy plugin is checked every minute; rewriting the same health
	// each time is an idle write. Only a change, or a last good check
	// grown older than healthOKRefresh, is stored.
	if sameHealth(stored, h) && (h.LastOK.Equal(stored.LastOK) ||
		(!stored.LastOK.IsZero() && h.LastOK.Sub(stored.LastOK) < healthOKRefresh)) {
		return stored, nil
	}
	if err := m.store.putHealth(ctx, id, h); err != nil {
		return Health{}, err
	}
	return h, nil
}

// healthOKRefresh is how stale the stored time of a plugin's last good
// health check may grow while nothing else about its health changes.
const healthOKRefresh = 15 * time.Minute

// sameHealth reports whether a and b differ at most in LastOK.
func sameHealth(a, b Health) bool {
	a.LastOK, b.LastOK = time.Time{}, time.Time{}
	ra, errA := json.Marshal(a)
	rb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ra, rb)
}

// StremioInstallID is the record id of a plain Stremio add-on installed
// from link, and the normalised base URL it is reached at. The id depends
// on the link alone: the same link pasted on any page is the same add-on,
// even when its manifest changes, and two configurations of one add-on
// (two debrid accounts) are two add-ons.
func StremioInstallID(link string) (id, base string, err error) {
	u, err := stremio.NormalizeURL(link)
	if err != nil {
		return "", "", err
	}
	return "addon." + stremio.Fingerprint(u)[:16], u.String(), nil
}

// catalogueReviewDiff lists what man asks for beyond its catalogue entry. The
// package bytes are pinned by the entry's SHA-256, so what it contributes
// (libraries, screens, flow actions, badges) is exactly what was reviewed;
// only the permissions and capabilities declared on the entry are compared.
func catalogueReviewDiff(reviewed CatalogueArtifact, man Manifest) []string {
	approved := Manifest{Ether: &EtherBlock{Permissions: reviewed.Permissions, Capabilities: reviewed.Capabilities}}
	if man.Ether != nil {
		approved.Ether.Contributes = man.Ether.Contributes
		approved.Ether.Runtime = man.Ether.Runtime
	}
	return PermissionDiff(approved, man)
}
