// Package clientlaunch serves ticket-scoped documents, assets and viewer data
// for plugin content that runs inside a client embed.
package clientlaunch

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
)

const Prefix = "/vela/v0/launch/"
const lifetime = 30 * time.Minute
const minReuseLifetime = 5 * time.Minute
const maxTicketsPerViewer = 16
const accessTTL = 30 * time.Second

type Resource struct {
	Reader io.ReadSeekCloser
	MIME   string
	Name   string
	Digest string // lowercase SHA-256 of immutable asset bytes; empty for private source files
}

type BlobSpec struct {
	Size         int64        `json:"size"`
	Mtime        int64        `json:"mtime"`
	Text         string       `json:"text"`
	Unzip        bool         `json:"unzip"`
	Path         string       `json:"path"`
	Ref          string       `json:"ref"`
	MIME         string       `json:"mime"`
	Name         string       `json:"name"`
	Release      *ReleaseSpec `json:"release,omitempty"`
	PlayRequired bool         `json:"playRequired,omitempty"`
}

type StorageSpec struct {
	Path          string `json:"path"`
	Slots         int    `json:"slots"` // zero denotes a single object
	MaxBytes      int64  `json:"maxBytes"`
	Compatibility string `json:"compatibility"`
}

type Plan struct {
	Companion      *CompanionSpec      `json:"companion"`
	MenuActions    []MenuAction        `json:"menuActions"`
	Modules        map[string]string   `json:"modules"`
	Controller     *Controller         `json:"controller"`
	PadDir         string              `json:"padDir"`
	Descriptor     json.RawMessage     `json:"descriptor"`
	Script         string              `json:"script"`
	Resources      map[string]BlobSpec `json:"resources"`
	Storage        []StorageSpec       `json:"storage"`
	PrefetchOnly   bool                `json:"prefetchOnly,omitempty"`
	CacheOnly      bool                `json:"cacheOnly,omitempty"`
	NoReleaseQueue bool                `json:"-"`
	Resume         *ResumeSpec         `json:"resume,omitempty"`
}

type launchResponse struct {
	Version         int                  `json:"version"`
	TitleID         string               `json:"titleId"`
	ExpiresAt       time.Time            `json:"expiresAt"`
	PlayerURL       string               `json:"playerUrl"`
	Companion       *companionDescriptor `json:"companion,omitempty"`
	MenuActions     []MenuAction         `json:"menuActions,omitempty"`
	Payload         json.RawMessage      `json:"payload"`
	PrefetchOnly    bool                 `json:"prefetchOnly,omitempty"`
	SupportsSuspend bool                 `json:"supportsSuspend,omitempty"`
}

// Access identifies the authorized source of a launch plan.
type Access struct {
	PluginID   string
	LibraryKey string
	Item       string
}

type Service struct {
	controllers controllerRelay
	Root        string
	Resume      *ResumeStore
	Check       func(context.Context, int64, string) (Access, error)
	Open        func(context.Context, Access, Plan, string) (Resource, error)
	Now         func() time.Time
	OnLaunch    func(context.Context, int64, string, string, time.Time)
	mu          sync.Mutex
	tickets     map[string]*ticketEntry
	ticketSeq   uint64
	writes      sync.Mutex
}

type ticket struct {
	base       string
	viewer     int64
	item       string
	plan       Plan
	descriptor []byte
	expiry     time.Time
	origin     string
	parent     string
	device     string
}

type ticketEntry struct {
	grant          ticket
	planDigest     [sha256.Size]byte
	titleID        string
	response       json.RawMessage
	sequence       uint64
	mu             sync.Mutex
	until          time.Time
	access         Access
	allowed        bool
	retryCandidate string // guarded by Service.mu
	retryClaimed   bool
	retryUsed      bool
}

func (s *Service) authorize(ctx context.Context, token string) (ticket, Access, bool) {
	s.mu.Lock()
	entry := s.tickets[token]
	s.mu.Unlock()
	if entry == nil {
		return ticket{}, Access{}, false
	}
	// Coalesce refreshes for parallel requests without blocking other tickets.
	entry.mu.Lock()
	defer entry.mu.Unlock()
	now := s.now()
	if !now.Before(entry.grant.expiry) || ctx.Err() != nil {
		return ticket{}, Access{}, false
	}
	if !now.Before(entry.until) {
		access, err := s.Check(ctx, entry.grant.viewer, entry.grant.item)
		if ctx.Err() != nil {
			return ticket{}, Access{}, false
		}
		entry.access, entry.allowed = access, err == nil
		entry.until = now.Add(accessTTL)
	}

	s.mu.Lock()
	active := s.tickets[token] == entry
	s.mu.Unlock()
	return entry.grant, entry.access, active && entry.allowed && s.now().Before(entry.grant.expiry)
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) Issue(viewer int64, item, titleID string, plan Plan, base, origin, parent, device string) (json.RawMessage, error) {
	if !clientnet.ValidClientLaunchParent(parent) || origin == "" || !clientnet.ValidOrigin(origin) || plan.Script == "" || !validName(plan.Script) {
		return nil, errors.New("invalid launch plan")
	}
	if plan.Controller != nil && (plan.Controller.Players < 1 || plan.Controller.Players > 8 || len(plan.Controller.Buttons) > 32 || !validName(plan.PadDir)) {
		return nil, errors.New("invalid local controller declaration")
	}
	if err := plan.validateClientOptions(); err != nil {
		return nil, err
	}
	if len(plan.Modules) > 16 {
		return nil, errors.New("too many launch modules")
	}
	for route, filename := range plan.Modules {
		if !validName(route) || strings.Contains(route, "/") || route == "script" || !validName(filename) ||
			!strings.HasSuffix(route, ".mjs") || !strings.HasSuffix(filename, ".mjs") {
			return nil, errors.New("invalid launch module")
		}
	}
	if plan.Resume != nil && !plan.Resume.valid() {
		return nil, errors.New("invalid launch resume declaration")
	}
	names := make(map[string]bool)
	for _, spec := range plan.Storage {
		if !validName(spec.Path) || strings.Contains(spec.Path, "/") || spec.Path == "player" || spec.Path == "companion" || spec.Path == resumePath && plan.Resume != nil ||
			names[spec.Path] || spec.Slots < 0 || spec.Slots > 10 || spec.MaxBytes < 1 || spec.MaxBytes > 32<<20 {
			return nil, errors.New("invalid launch storage")
		}
		names[spec.Path] = true
	}
	for name, resource := range plan.Resources {
		if (resource.Release != nil || resource.PlayRequired) &&
			(!validName(name) || resource.Path != "" || resource.Ref != "" || resource.Text != "" || resource.Unzip ||
				resource.Release != nil && (resource.PlayRequired || !resource.Release.Valid())) {
			return nil, errors.New("invalid materialized launch resource")
		}
	}
	var descriptor map[string]any
	decoder := json.NewDecoder(bytes.NewReader(plan.Descriptor))
	decoder.UseNumber()
	if err := decoder.Decode(&descriptor); err != nil || descriptor == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid launch descriptor")
	}
	// Normalize the payload before hashing so object key order cannot prevent reuse.
	var err error
	plan.Descriptor, err = json.Marshal(descriptor)
	if err != nil {
		return nil, err
	}
	encodedPlan, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(encodedPlan)

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var oldestToken string
	var oldest *ticketEntry
	viewerTickets := 0
	for key, entry := range s.tickets {
		grant := entry.grant
		if !now.Before(grant.expiry) {
			delete(s.tickets, key)
			continue
		}
		if grant.viewer != viewer {
			continue
		}
		if grant.item == item && grant.parent == parent && grant.origin == origin && grant.base == base &&
			grant.device == device && !entry.retryUsed && entry.titleID == titleID && entry.planDigest == digest && grant.expiry.Sub(now) >= minReuseLifetime {
			return bytes.Clone(entry.response), nil
		}
		viewerTickets++
		if oldest == nil || entry.sequence < oldest.sequence {
			oldestToken, oldest = key, entry
		}
	}
	if viewerTickets < maxTicketsPerViewer && len(s.tickets) >= 1024 {
		return nil, errors.New("launch capacity exceeded")
	}

	token := hex.EncodeToString(randomBytes())
	expires := now.Add(lifetime).UTC()
	descriptor["expiresAt"] = expires.Format(time.RFC3339)
	ticketURL := base + Prefix + token + "/"
	resolved, err := json.Marshal(expand(descriptor, ticketURL))
	if err != nil {
		return nil, err
	}
	reply := launchResponse{
		Version: 1, TitleID: titleID, ExpiresAt: expires, PlayerURL: ticketURL + "player/",
		Payload: resolved, MenuActions: plan.MenuActions, PrefetchOnly: plan.PrefetchOnly, SupportsSuspend: plan.Resume != nil && s.Resume != nil,
	}
	if plan.Companion != nil {
		reply.Companion = plan.Companion.descriptor(ticketURL)
	}
	body, err := json.Marshal(reply)
	if err != nil {
		return nil, err
	}
	if s.tickets == nil {
		s.tickets = make(map[string]*ticketEntry)
	}
	if viewerTickets >= maxTicketsPerViewer {
		delete(s.tickets, oldestToken)
	}
	s.ticketSeq++
	s.tickets[token] = &ticketEntry{
		grant:      ticket{base, viewer, item, plan, resolved, expires, origin, parent, device},
		planDigest: digest, titleID: titleID, response: bytes.Clone(body), sequence: s.ticketSeq,
	}
	return body, nil
}

func randomBytes() []byte {
	b := make([]byte, 24)
	rand.Read(b)
	return b
}

func expand(value any, base string) any {
	switch v := value.(type) {
	case string:
		if tail, ok := strings.CutPrefix(v, "{launch}/"); ok {
			return base + tail
		}
	case map[string]any:
		for key, entry := range v {
			v[key] = expand(entry, base)
		}
	case []any:
		for index, entry := range v {
			v[index] = expand(entry, base)
		}
	}
	return value
}

func validName(name string) bool {
	return name != "" && len(name) < 512 && name != "." && name != ".." &&
		path.Clean(name) == name && !strings.HasPrefix(name, "/") && !strings.HasPrefix(name, "../") &&
		!strings.ContainsAny(name, "\\%?#\x00\r\n")
}

var player = template.Must(template.New("player").Parse(`<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Player</title></head><body><main id="player"></main><script nonce="{{.Nonce}}">window.ETHER_LAUNCH = {{.Descriptor}}; window.ETHER_PARENT_ORIGIN = {{.Parent}};</script><script type="module" nonce="{{.Nonce}}" src="script" crossorigin="anonymous"></script></body></html>`))

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, CompanionPairPrefix) {
		s.serveCompanionPair(w, r)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "private, no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox")
	h.Add("Vary", "Origin")
	token, resource, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, Prefix), "/")
	name, companion := strings.CutPrefix(resource, companionPrefix)
	if !companion && r.Header.Get("Origin") == "null" {
		h.Set("Access-Control-Allow-Origin", "null")
		h.Set("Access-Control-Expose-Headers", "ETag, Content-Range, Accept-Ranges, Retry-After")
	}
	if !ok || len(token) != 48 {
		http.NotFound(w, r)
		return
	}
	grant, access, ok := s.authorize(r.Context(), token)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if companion {
		s.serveCompanion(w, r, grant, access, name)
		return
	}
	if r.Method == http.MethodOptions && r.Header.Get("Origin") == "null" {
		h.Set("Access-Control-Allow-Headers", "Content-Type, Range, If-Match, If-None-Match, X-Ether-State-Compatibility")
		h.Set("Access-Control-Allow-Methods", "GET, HEAD, PUT, POST, DELETE, OPTIONS")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if resource == "controllers/socket" {
		s.controllerHost(w, r, token, grant)
		return
	}
	if grant.plan.Resume != nil && (resource == resumePath || strings.HasPrefix(resource, resumePath+"/")) {
		s.serveResume(w, r, grant, access, resource)
		return
	}
	for _, spec := range grant.plan.Storage {
		if resource == spec.Path || spec.Slots > 0 && strings.HasPrefix(resource, spec.Path+"/") {
			s.serveStorage(w, r, grant, spec, resource)
			return
		}
	}
	if !slices.Contains([]string{"GET", "HEAD"}, r.Method) {
		h.Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if resource == "player/" {
		nonce := hex.EncodeToString(randomBytes())
		ancestor := grant.parent
		if ancestor == "" {
			ancestor = "'none'"
		}
		source := grant.base + Prefix
		websocketOrigin := "ws" + strings.TrimPrefix(source, "http")
		// A raw navigation is sandboxed even outside the client's iframe.
		h.Set("Content-Security-Policy", fmt.Sprintf("sandbox allow-scripts; default-src 'none'; script-src 'nonce-%s' %s blob: 'wasm-unsafe-eval'; connect-src %s %s blob:; style-src %s 'unsafe-inline'; img-src %s blob: data:; worker-src blob: %s; base-uri 'none'; form-action 'none'; frame-ancestors %s", nonce, source, source, websocketOrigin, source, source, source, ancestor))
		h.Set("Content-Type", "text/html; charset=utf-8")
		if r.Method == http.MethodGet {
			if s.OnLaunch != nil && !strings.Contains(r.Header.Get("Sec-Purpose"), "prefetch") {
				s.OnLaunch(r.Context(), grant.viewer, grant.item, access.LibraryKey, s.now().UTC())
			}
			_ = player.Execute(w, struct {
				Nonce, Parent string
				Descriptor    json.RawMessage
			}{nonce, grant.parent, grant.descriptor})
		}
		return
	}
	if !validName(resource) {
		http.NotFound(w, r)
		return
	}
	spec := grant.plan.Resources[resource]
	if spec.PlayRequired {
		writeResourceProblem(w, r, &ResourceProblem{
			Status: http.StatusConflict, Code: "play_required", Message: "Start playback to load this content.",
		})
		return
	}
	if spec.Release != nil && r.Method == http.MethodHead {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	file, err := s.Open(r.Context(), access, grant.plan, resource)
	if err != nil {
		if spec.Release != nil {
			s.recordRetryCandidate(token, spec.Release.CandidateRef, err)
		}
		writeResourceProblem(w, r, err)
		return
	}
	defer file.Reader.Close()
	if strings.HasPrefix(resource, "pad/") {
		h.Set("Content-Type", file.MIME)
		http.ServeContent(w, r, file.Name, time.Time{}, file.Reader)
		return
	}
	s.serveAsset(w, r, file)
}
