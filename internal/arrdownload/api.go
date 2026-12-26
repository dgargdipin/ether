// Package arrdownload exposes the download client protocols used by Servarr.
package arrdownload

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/articleprefix"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reading"
)

const Prefix = "/arr-download/"
const Category = "ether"
const maxUpload = 16 << 20

type Connection struct {
	ID, Secret, Path, EtherURL           string
	Enabled, FolderMissing, SetupPending bool
}

type Grab struct {
	Protocol, Category, Name, URL string
	Data                          []byte
}

type File struct {
	Name    string
	Size    int64
	Release core.Release
}

type Job struct {
	ID, Name, Category, Path, Failure string
	Files                             []File
}

type Backend interface {
	Connection(context.Context, string) (Connection, bool)
	Add(context.Context, Connection, Grab) (Job, error)
	History(context.Context, Connection, string, HistoryFilter) ([]Job, error)
	Delete(context.Context, Connection, string, []string, bool) error
	SetCategory(context.Context, Connection, []string, string) error
	Categories(context.Context, Connection) ([]string, error)
	CreateCategory(context.Context, Connection, string) error
	Open(context.Context, Connection, string, int) (core.MediaSource, error)
}

type Handler struct {
	Backend              Backend
	ArticlePrefixEnabled func() bool
}

func sign(secret, value string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

func StreamToken(secret, id, index string) string {
	return sign(secret, "stream/"+id+"/"+index)
}

func equal(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id, endpoint, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, Prefix), "/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	c, ok := h.Backend.Connection(r.Context(), id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload)
	switch {
	case c.Enabled && strings.HasPrefix(endpoint, "qb/api/v2/"):
		h.qb(w, r, c, strings.TrimPrefix(endpoint, "qb/api/v2/"))
	case c.Enabled && endpoint == "sab/api":
		h.sab(w, r, c)
	case strings.HasPrefix(endpoint, "stream/"):
		h.stream(w, r, c, strings.TrimPrefix(endpoint, "stream/"))
	default:
		http.NotFound(w, r)
	}
}

func (h Handler) stream(w http.ResponseWriter, r *http.Request, c Connection, path string) {
	id, index, ok := strings.Cut(path, "/")
	n, err := strconv.Atoi(index)
	if !ok || err != nil || n < 0 || !equal(r.URL.Query().Get("token"), StreamToken(c.Secret, id, index)) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	src, err := h.Backend.Open(r.Context(), c, id, n)
	if err != nil {
		http.Error(w, "Ether could not open the grabbed release", http.StatusBadGateway)
		return
	}
	defer src.Close()
	content := io.NewSectionReader(reading.ContextReaderAt(r.Context(), src), 0, src.Size())
	if prefix, ok := src.(core.ProvisionalReaderAt); ok && articleprefix.Allowed(r) &&
		h.ArticlePrefixEnabled != nil && h.ArticlePrefixEnabled() {
		w = &prefixResponse{ResponseWriter: w, ctx: r.Context(), content: content, source: prefix}
	}
	http.ServeContent(w, r, src.Name(), time.Time{}, content)
}

func form(r *http.Request) error {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		return r.ParseMultipartForm(maxUpload)
	}
	return r.ParseForm()
}

func upload(r *http.Request, field string) (string, []byte, error) {
	f, head, err := r.FormFile(field)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	return head.Filename, data, err
}

func respond(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func clientError(w http.ResponseWriter, err error) {
	http.Error(w, err.Error(), http.StatusBadRequest)
}

var errCategory = errors.New("Invalid category")

func validCategory(name string) bool {
	return name != "" && len(name) <= 128 && !strings.ContainsAny(name, "\r\n\x00")
}
