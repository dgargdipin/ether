package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/atomicfile"
)

const setupCookie = "ether-setup"
const setupCodePath = "/api/setup/code"
const setupFailureLimit = 100
const setupFailureWindow = time.Hour

type SetupCode struct {
	file    string
	digest  [sha256.Size]byte
	session string
	limit   *authLimiter
	budget  setupFailureBudget
}

type setupFailureBudget struct {
	mu       sync.Mutex
	failures int
	until    time.Time
}

// recordAttempt checks the budget and counts a failure atomically. exhausted
// reports the transition into lockout, so callers can log it once per window.
func (b *setupFailureBudget) recordAttempt(now time.Time, failed bool) (retryAfter time.Duration, exhausted bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !now.Before(b.until) {
		b.failures = 0
	}
	if b.failures >= setupFailureLimit {
		return b.until.Sub(now), false
	}
	if !failed {
		return 0, false
	}
	if b.failures == 0 {
		b.until = now.Add(setupFailureWindow)
	}
	b.failures++
	return 0, b.failures == setupFailureLimit
}

// NewSetupCode issues a startup code and an independent browser credential.
func NewSetupCode(dir string, log *slog.Logger, fresh bool) *SetupCode {
	file := filepath.Join(dir, "setup-code.txt")
	if !fresh {
		removeSetupCode(file, log)
		return nil
	}
	pinned, configured := os.LookupEnv("ETHER_SETUP_TOKEN")
	code := strings.TrimSpace(pinned)
	if !configured {
		code = hex.EncodeToString(randomSetupBytes())
	} else if !validPinnedSetupCode(code) {
		log.Error("ETHER_SETUP_TOKEN rejected: use at least 24 characters from at least two of letters, digits, and symbols or punctuation. Generate a code with openssl rand -hex 16. Remote setup code redemption is disabled until restart")
		removeSetupCode(file, log)
		return nil
	}
	if err := atomicfile.Write(file, []byte(code+"\n"), 0o600); err != nil {
		log.Error("could not write setup code file", "err", err)
	} else {
		log.Info("First-run setup code written", "file", file)
	}
	return &SetupCode{file: file, digest: sha256.Sum256([]byte(code)),
		session: hex.EncodeToString(randomSetupBytes()), limit: newAuthLimiter()}
}

func validPinnedSetupCode(code string) bool {
	if !utf8.ValidString(code) || utf8.RuneCountInString(code) < 24 {
		return false
	}
	var letters, digits, symbols bool
	for _, char := range code {
		switch {
		case unicode.IsLetter(char):
			letters = true
		case unicode.IsDigit(char):
			digits = true
		case unicode.IsPunct(char) || unicode.IsSymbol(char):
			symbols = true
		}
	}
	return (letters && digits) || (symbols && (letters || digits))
}

func randomSetupBytes() []byte {
	var b [16]byte
	rand.Read(b[:]) // Go's crypto/rand terminates the process if its source fails.
	return b[:]
}

func removeSetupCode(file string, log *slog.Logger) {
	if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
		log.Warn("could not remove setup code file", "err", err)
	}
}

func (s *SetupCode) hasSession(r *http.Request) bool {
	if s == nil {
		return false
	}
	cookie, err := r.Cookie(setupCookie)
	return err == nil && subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(s.session)) == 1
}

func (h *Handler) setupCodeAvailable(r *http.Request) bool {
	return h.deps.SetupCode != nil && h.deps.ProxyAuth == nil && !h.setupClosed(r) &&
		!h.deps.Config.Read().Plex.Claimed && (h.deps.OwnerConfigured == nil || !h.deps.OwnerConfigured(r.Context()))
}

// RemoteSetupAccess is the exception to the normal LAN policy on a fresh
// server. Redeeming the code admits requests to APIs that allow first-run
// setup. Routes that require an owner identity still require an owner token.
func (h *Handler) RemoteSetupAccess(r *http.Request) bool {
	if h.deps.SetupCode == nil || h.deps.Config.Read().SetupComplete {
		return false
	}
	p := strings.TrimPrefix(r.URL.Path, "/ether")
	if h.deps.SetupCode.hasSession(r) {
		return true
	}
	if p == setupCodePath && r.Method == http.MethodPost {
		return true // eligibility checked before redeeming a code
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	return (p == "" || p == "/" || p == "/setup" || viewerConsolePath(p)) && h.setupCodeAvailable(r)
}

func (h *Handler) handleSetupCode(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) || !h.setupCodeAvailable(r) {
		writeError(w, http.StatusForbidden, "setup_code_unavailable", "Setup code access is unavailable.")
		return
	}
	code := h.deps.SetupCode
	// Key on the socket peer so spoofed forwarding headers cannot evade the
	// limiter. Browsers sharing a reverse proxy share its attempt budget.
	if !code.limit.allow(r.RemoteAddr, time.Now()) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "setup_code_rate_limited", "Too many setup code attempts. Try again in a minute.")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	decodeErr := decodeLoginJSON(w, r, &body)
	digest := sha256.Sum256([]byte(strings.TrimSpace(body.Code)))
	valid := decodeErr == nil && subtle.ConstantTimeCompare(digest[:], code.digest[:]) == 1
	retryAfter, exhausted := code.budget.recordAttempt(time.Now(), !valid)
	if exhausted {
		h.log.Warn("First-run setup code redemption locked after too many failed attempts", "limit", setupFailureLimit, "window", setupFailureWindow)
	}
	if retryAfter > 0 {
		seconds := (retryAfter + time.Second - 1) / time.Second
		w.Header().Set("Retry-After", strconv.FormatInt(int64(seconds), 10))
		writeError(w, http.StatusTooManyRequests, "setup_code_global_rate_limited", "Setup code redemption is temporarily locked after too many failed attempts. Try again after the lockout ends.")
		return
	}
	if decodeErr != nil {
		writeError(w, http.StatusBadRequest, "setup_code_invalid", "Enter a valid setup code.")
		return
	}
	if !valid {
		writeError(w, http.StatusUnauthorized, "setup_code_invalid", "Enter a valid setup code.")
		return
	}
	origin, ok := requestOriginInfo(r, h.proxyPrefixes())
	http.SetCookie(w, &http.Cookie{Name: setupCookie, Value: code.session, Path: "/ether",
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || (ok && origin.Scheme == "https")})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
