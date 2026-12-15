package admin

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/usenet"
	"golang.org/x/sync/errgroup"
)

const (
	providerImportTTL = 5 * time.Minute
	maxImportPreviews = 8
)

var (
	errImportURL     = errors.New("invalid NZBGet URL")
	errImportConnect = errors.New("NZBGet connection failed")
	errImportAuth    = errors.New("NZBGet credentials were rejected")
	errNothingToAdd  = errors.New("no providers to add")
)

type importPreview struct {
	owner   [sha256.Size]byte
	expires time.Time
	rows    []importProvider
	timer   *time.Timer
}

type providerImports struct {
	mu       sync.Mutex
	previews map[string]*importPreview
}

func (s *providerImports) put(owner [sha256.Size]byte, rows []importProvider) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.previews) >= maxImportPreviews {
		return ""
	}
	if s.previews == nil {
		s.previews = make(map[string]*importPreview)
	}
	token := rand.Text()
	p := &importPreview{owner: owner, expires: time.Now().Add(providerImportTTL), rows: rows}
	p.timer = time.AfterFunc(providerImportTTL, func() {
		s.mu.Lock()
		delete(s.previews, token)
		s.mu.Unlock()
	})
	s.previews[token] = p
	return token
}

// take consumes a preview once, even when two submissions race.
func (s *providerImports) take(owner [sha256.Size]byte, token string) []importProvider {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.previews[token]
	if p == nil || p.owner != owner {
		return nil
	}
	delete(s.previews, token)
	p.timer.Stop()
	if !time.Now().Before(p.expires) {
		return nil
	}
	return p.rows
}

type providerImportRow struct {
	Index       int    `json:"index"`
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	DebridKind  string `json:"debridKind,omitempty"`
	Host        string `json:"host,omitempty"`
	Port        int    `json:"port,omitempty"`
	TLS         bool   `json:"tls,omitempty"`
	Connections int    `json:"connections,omitempty"`
	Priority    int    `json:"priority"`
	Backfill    bool   `json:"backfill,omitempty"`
	Backbone    string `json:"backbone,omitempty"`
	Enabled     bool   `json:"enabled"`
	Secret      string `json:"secret,omitempty"`
	Username    string `json:"username,omitempty"`
	Duplicate   bool   `json:"duplicate,omitempty"`
	Present     bool   `json:"present,omitempty"`
	Problem     string `json:"problem,omitempty"`
}

func maskImportedSecret(secret string) string {
	if secret == "" {
		return ""
	}
	if utf8.RuneCountInString(secret) <= 4 {
		return RedactedSecret
	}
	end := len(secret)
	for range 4 {
		_, width := utf8.DecodeLastRuneInString(secret[:end])
		end -= width
	}
	return RedactedSecret + secret[end:]
}

type importedAccount struct {
	kind, server, credential string
	port                     int
}

func usenetImportAccount(p config.UsenetProvider) importedAccount {
	host := strings.Trim(strings.TrimSpace(p.Host), "[]")
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.Unmap().String()
	}
	port := p.Port
	if port == 0 {
		port = 119
		if p.TLS {
			port = 563
		}
	}
	return importedAccount{"usenet", strings.ToLower(strings.TrimSuffix(host, ".")), p.Username, port}
}

func debridImportAccount(p config.DebridProvider) importedAccount {
	return importedAccount{kind: p.Kind, credential: strings.TrimSpace(p.APIKey)}
}

func (p importProvider) account() importedAccount {
	if p.debrid != nil {
		return debridImportAccount(*p.debrid)
	}
	return usenetImportAccount(*p.usenet)
}

func providerImportAccounts(c config.Config) map[importedAccount]bool {
	accounts := make(map[importedAccount]bool, len(c.Usenet.Providers)+len(c.Debrid.Providers))
	for _, p := range c.Usenet.Providers {
		accounts[usenetImportAccount(p)] = true
	}
	for _, p := range c.Debrid.Providers {
		accounts[debridImportAccount(p)] = true
	}
	return accounts
}

// Usenet imports arrive in source priority order. Allocate one local
// priority per source tier so accounts at the same level stay together.
type usenetImportTiers struct {
	next     int
	assigned map[int]int
}

func newUsenetImportTiers(saved []config.UsenetProvider) usenetImportTiers {
	tiers := usenetImportTiers{assigned: make(map[int]int)}
	for _, p := range saved {
		tiers.next = max(tiers.next, p.Priority+1)
	}
	return tiers
}

func (t *usenetImportTiers) priority(source int) int {
	if priority, ok := t.assigned[source]; ok {
		return priority
	}
	priority := t.next
	t.assigned[source] = priority
	t.next++
	return priority
}

func (p importProvider) preview(index int, duplicate, present bool) providerImportRow {
	out := providerImportRow{
		Index: index, Priority: p.priority(), Duplicate: duplicate, Present: present, Problem: p.problem,
	}
	if d := p.debrid; d != nil {
		out.Kind, out.Name, out.DebridKind = "debrid", d.Name, d.Kind
		out.Enabled, out.Secret = d.Enabled, maskImportedSecret(d.APIKey)
	} else {
		u := p.usenet
		out.Kind, out.Name, out.Host, out.Port, out.TLS = "usenet", u.Name, u.Host, u.Port, u.TLS
		out.Enabled, out.Backfill, out.Backbone, out.Connections = u.Enabled, u.Backfill, u.Backbone, u.Connections
		out.Secret, out.Username = maskImportedSecret(u.Password), maskImportedSecret(u.Username)
	}
	return out
}

func requireImportOwner(w http.ResponseWriter, r *http.Request) bool {
	if access, _ := RequestAccess(r.Context()); access.Owner {
		return true
	}
	writeError(w, http.StatusForbidden, "import_owner", "sign in with an owner account")
	return false
}

func (h *Handler) handleProviderImportPreview(w http.ResponseWriter, r *http.Request) {
	if !requireImportOwner(w, r) {
		return
	}
	source, mode := r.URL.Query().Get("source"), r.URL.Query().Get("mode")
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, providerImportBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "import_size", errImportSize.Error())
		} else {
			writeError(w, http.StatusBadRequest, "import_format", errImportFormat.Error())
		}
		return
	}
	data = bytes.TrimPrefix(data, []byte("\ufeff"))
	var rows []importProvider
	switch {
	case source == "nzbget" && mode == "connect":
		rows, err = fetchNZBGetConfig(r.Context(), data)
	case source == "nzbget" && mode == "":
		rows, err = parseNZBGet(parseNZBGetFile(string(data)), false)
	case source == "sabnzbd" && mode == "":
		rows, err = parseSABnzbd(string(data))
	case source == "decypharr" && mode == "":
		rows, err = parseDecypharr(data)
	default:
		err = errImportFormat
	}
	switch {
	case err == errImportSize:
		writeError(w, http.StatusRequestEntityTooLarge, "import_size", err.Error())
	case err == errImportURL:
		writeError(w, http.StatusBadRequest, "import_url", err.Error())
	case err == errImportAuth:
		writeError(w, http.StatusBadGateway, "import_auth", err.Error())
	case err == errImportConnect:
		writeError(w, http.StatusBadGateway, "import_connect", err.Error())
	case err != nil:
		writeError(w, http.StatusBadRequest, "import_format", errImportFormat.Error())
	case len(rows) == 0:
		writeError(w, http.StatusBadRequest, "import_empty", "no accounts found in the configuration")
	default:
		policy := h.deps.Config.OperatorPolicy()
		for i := range rows {
			if d := rows[i].debrid; d != nil && !policy.AllowsDebridKind(d.Kind) {
				rows[i].problem = "operator_policy"
			}
		}
		slices.SortStableFunc(rows, func(a, b importProvider) int {
			if (a.debrid != nil) != (b.debrid != nil) {
				if a.debrid != nil {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.priority(), b.priority())
		})
		snapshot := h.deps.Config.Read()
		saved := providerImportAccounts(snapshot)
		tiers := newUsenetImportTiers(snapshot.Usenet.Providers)
		seen := make(map[importedAccount]bool, len(rows))
		preview := make([]providerImportRow, 0, len(rows))
		for i, row := range rows {
			key := row.account()
			item := row.preview(i, seen[key] || saved[key], saved[key])
			if row.usenet != nil && row.problem == "" && !item.Duplicate {
				item.Priority = tiers.priority(row.priority())
			}
			preview = append(preview, item)
			if row.problem == "" {
				seen[key] = true
			}
		}
		token := h.imports.put(sha256.Sum256([]byte(tokenFromRequest(r))), rows)
		if token == "" {
			writeError(w, http.StatusTooManyRequests, "import_busy", "too many pending import previews")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"token": token, "rows": preview})
	}
}

func fetchNZBGetConfig(ctx context.Context, data []byte) ([]importProvider, error) {
	var input struct {
		URL, Username, Password string
	}
	if err := json.Unmarshal(data, &input); err != nil {
		return nil, errImportFormat
	}
	u, err := url.Parse(strings.TrimSpace(input.URL))
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errImportURL
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && ip.Unmap().IsLinkLocalUnicast() {
		return nil, errImportURL
	}
	if strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/jsonrpc") {
		u.Path = strings.TrimRight(u.Path, "/")
		u.RawPath = strings.TrimRight(u.RawPath, "/")
	} else {
		u = u.JoinPath("jsonrpc")
	}
	ctx = safefetch.WithTrustedOrigin(ctx, u.String())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(),
		strings.NewReader(`{"jsonrpc":"2.0","method":"config","params":[],"id":1}`))
	if err != nil {
		return nil, errImportURL
	}
	req.SetBasicAuth(input.Username, input.Password)
	req.Header.Set("Content-Type", "application/json")
	base := egress.Client(egress.CapDirect, 15*time.Second)
	base.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client := (&safefetch.Guard{}).Client(base)
	defer client.CloseIdleConnections()
	res, err := client.Do(req)
	if err != nil {
		return nil, errImportConnect
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, errImportAuth
	case http.StatusOK:
	default:
		return nil, errImportConnect
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, providerImportBytes+1))
	if len(body) > providerImportBytes {
		return nil, errImportSize
	}
	var response struct {
		Result []configOption
		Error  json.RawMessage
	}
	if err != nil || json.Unmarshal(body, &response) != nil || response.Result == nil ||
		(len(response.Error) != 0 && string(response.Error) != "null") {
		return nil, errImportConnect
	}
	return parseNZBGet(response.Result, true)
}

type providerImportResult struct {
	Index  int    `json:"index"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	ID     string `json:"id,omitempty"`
}

func (h *Handler) handleProviderImportApply(w http.ResponseWriter, r *http.Request) {
	if !requireImportOwner(w, r) {
		return
	}
	var input struct {
		Token   string `json:"token"`
		Indexes []int  `json:"indexes"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if decodeJSON(r, &input) != nil || len(input.Indexes) > providerImportRows {
		writeError(w, http.StatusBadRequest, "import_format", errImportFormat.Error())
		return
	}
	rows := h.imports.take(sha256.Sum256([]byte(tokenFromRequest(r))), input.Token)
	if rows == nil {
		writeError(w, http.StatusGone, "import_expired", "the import preview expired")
		return
	}
	// An empty selection discards a preview when its drawer is closed.
	selected := make([]bool, len(rows))
	for _, i := range input.Indexes {
		if i < 0 || i >= len(rows) {
			writeError(w, http.StatusBadRequest, "import_format", errImportFormat.Error())
			return
		}
		selected[i] = true
	}

	seen := providerImportAccounts(h.deps.Config.Read())
	results := make([]providerImportResult, 0, len(input.Indexes))
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	var probes errgroup.Group
	probes.SetLimit(8)
	for i := range rows {
		if !selected[i] {
			continue
		}
		results = append(results, providerImportResult{Index: i})
	}
	for i := range results {
		result := &results[i]
		row := rows[result.Index]
		switch {
		case row.problem != "":
			result.Status, result.Reason = "failed", row.problem
		case seen[row.account()]:
			result.Status = "present"
		default:
			probes.Go(func() error {
				if reason := h.checkImportedProvider(ctx, row); reason != "" {
					result.Status, result.Reason = "failed", reason
				}
				return nil
			})
		}
	}
	_ = probes.Wait()

	h.saveImportedProviders(rows, results)
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

func (h *Handler) checkImportedProvider(ctx context.Context, row importProvider) (reason string) {
	defer func() {
		if recover() != nil {
			reason = "check"
		}
	}()
	if ctx.Err() != nil {
		return "timeout"
	}
	ctx, cancel := context.WithTimeout(ctx, h.deps.TestTimeout)
	defer cancel()
	if p := row.debrid; p != nil {
		if len(ValidateConfig(withDebridProvider(*p))) > 0 {
			return "settings"
		}
		if h.deps.TestDebrid == nil {
			return "check"
		}
		if err := h.deps.TestDebrid(ctx, *p); err != nil {
			switch {
			case errors.Is(err, debrid.ErrAuth):
				return "debrid_auth"
			case errors.Is(err, context.DeadlineExceeded):
				return "timeout"
			default:
				return "debrid_check"
			}
		}
		return ""
	}
	p := *row.usenet
	if len(ValidateConfig(withProvider(p))) > 0 {
		return "settings"
	}
	if h.deps.TestUsenet == nil {
		return "check"
	}
	if err := h.deps.TestUsenet(ctx, p); err != nil {
		var pe *usenet.ProviderError
		if errors.As(err, &pe) {
			return pe.Kind
		}
		return "check"
	}
	return ""
}

func (h *Handler) saveImportedProviders(rows []importProvider, results []providerImportResult) {
	pending := false
	for i := range results {
		if results[i].Status == "" {
			pending = true
			results[i].ID = "import-" + rand.Text()
		}
	}
	if !pending {
		return
	}

	// Append against the latest provider settings. Store.Update also retries
	// against fresh shared settings on a cluster write conflict.
	outcomes := make([]providerImportResult, len(results))
	err := h.persistConfig(func(c *config.Config) error {
		copy(outcomes, results)
		seen := providerImportAccounts(*c)
		nextDebrid := 0
		usenetTiers := newUsenetImportTiers(c.Usenet.Providers)
		for _, p := range c.Debrid.Providers {
			nextDebrid = max(nextDebrid, p.Priority+1)
		}
		changed := false
		for i := range outcomes {
			result := &outcomes[i]
			if result.Status != "" {
				continue
			}
			row := rows[result.Index]
			key := row.account()
			if seen[key] {
				result.Status, result.ID = "present", ""
				continue
			}
			if p := row.debrid; p != nil {
				d := *p
				d.ID, d.Priority = result.ID, nextDebrid
				c.Debrid.Providers = append(c.Debrid.Providers, d)
				nextDebrid++
			} else {
				u := *row.usenet
				u.ID, u.Priority = result.ID, usenetTiers.priority(u.Priority)
				c.Usenet.Providers = append(c.Usenet.Providers, u)
			}
			seen[key], changed, result.Status = true, true, "added"
		}
		if !changed {
			return errNothingToAdd
		}
		return nil
	})
	if err == nil || errors.Is(err, errNothingToAdd) {
		copy(results, outcomes)
		return
	}
	// A cluster may have committed the shared settings before a node-local
	// write failed. Report what the running store actually accepted.
	saved := h.deps.Config.Get()
	savedIDs := make(map[string]bool, len(saved.Usenet.Providers)+len(saved.Debrid.Providers))
	for _, p := range saved.Usenet.Providers {
		savedIDs[p.ID] = true
	}
	for _, p := range saved.Debrid.Providers {
		savedIDs[p.ID] = true
	}
	for i := range results {
		switch {
		case outcomes[i].Status == "present", results[i].ID != "" && savedIDs[results[i].ID]:
			results[i] = outcomes[i]
		case results[i].Status == "":
			results[i].Status, results[i].Reason, results[i].ID = "failed", "save", ""
		}
	}
}
