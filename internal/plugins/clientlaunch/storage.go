package clientlaunch

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type revision struct {
	Slot          int       `json:"slot,omitempty"`
	ETag          string    `json:"etag"`
	Compatibility string    `json:"compatibilityKey"`
	Updated       time.Time `json:"updatedAt"`
	Size          int64     `json:"byteLength"`
}

func readRevision(f *os.File) (revision, *bufio.Reader, error) {
	var rev revision
	reader := bufio.NewReader(f)
	line, err := reader.ReadSlice('\n')
	if err == nil {
		err = json.Unmarshal(line, &rev)
	}
	return rev, reader, err
}

func (s *Service) serveStorage(w http.ResponseWriter, r *http.Request, grant ticket, spec StorageSpec, resource string) {
	key := sha256.Sum256([]byte(grant.item + "\x00" + spec.Path))
	dir := filepath.Join(s.Root, strconv.FormatInt(grant.viewer, 10), hex.EncodeToString(key[:]))
	if spec.Slots > 0 && resource == spec.Path {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		entries := make([]revision, 0, spec.Slots)
		for slot := 1; slot <= spec.Slots; slot++ {
			f, err := os.Open(filepath.Join(dir, strconv.Itoa(slot)))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				w.WriteHeader(500)
				return
			}
			rev, _, err := readRevision(f)
			f.Close()
			if err != nil {
				w.WriteHeader(500)
				return
			}
			entries = append(entries, rev)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string][]revision{spec.Path: entries})
		return
	}
	slot := 0
	if spec.Slots > 0 {
		suffix := strings.TrimPrefix(resource, spec.Path+"/")
		n, err := strconv.Atoi(suffix)
		if err != nil || n < 1 || n > spec.Slots || strconv.Itoa(n) != suffix {
			http.NotFound(w, r)
			return
		}
		slot = n
	}
	filename := filepath.Join(dir, strconv.Itoa(slot))
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		f, err := os.Open(filename)
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			w.WriteHeader(500)
			return
		}
		defer f.Close()
		rev, reader, err := readRevision(f)
		if err != nil {
			w.WriteHeader(500)
			return
		}
		if rev.Compatibility != spec.Compatibility {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.Header().Set("ETag", rev.ETag)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(rev.Size, 10))
		if r.Method == http.MethodGet {
			_, _ = io.CopyN(w, reader, rev.Size)
		}
	case http.MethodPut, http.MethodDelete:
		s.mutate(w, r, dir, filename, slot, spec)
	default:
		w.Header().Set("Allow", "GET, HEAD, PUT, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Service) mutate(w http.ResponseWriter, r *http.Request, dir, filename string, slot int, spec StorageSpec) {
	var temp string
	var rev revision
	if r.Method == http.MethodPut {
		contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if contentType != "application/octet-stream" {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		if spec.Compatibility != "" && r.Header.Get("X-Ether-State-Compatibility") != spec.Compatibility {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if r.ContentLength > spec.MaxBytes {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, spec.MaxBytes))
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err = os.MkdirAll(dir, 0700); err != nil {
			w.WriteHeader(500)
			return
		}
		f, err := os.CreateTemp(dir, ".pending-")
		if err != nil {
			w.WriteHeader(500)
			return
		}
		temp = f.Name()
		defer os.Remove(temp)
		rev = revision{slot, fmt.Sprintf("\"%x\"", randomBytes()), spec.Compatibility, s.now().UTC(), int64(len(body))}
		if err = json.NewEncoder(f).Encode(rev); err == nil {
			_, err = f.Write(body)
		}
		if err == nil {
			err = f.Sync()
		}
		if err = errors.Join(err, f.Close()); err != nil {
			w.WriteHeader(500)
			return
		}
	}
	s.writes.Lock()
	defer s.writes.Unlock()
	old, err := os.Open(filename)
	exists := err == nil
	if exists {
		var current revision
		current, _, err = readRevision(old)
		old.Close()
		if err != nil {
			w.WriteHeader(500)
			return
		}
		if match := r.Header.Get("If-Match"); match != "" && match != "*" && match != current.ETag {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		w.WriteHeader(500)
		return
	}
	if !exists && r.Header.Get("If-Match") != "" || exists && r.Header.Get("If-None-Match") == "*" {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	if r.Method == http.MethodDelete {
		if exists && os.Remove(filename) != nil {
			w.WriteHeader(500)
			return
		}
	} else {
		if os.Rename(temp, filename) != nil {
			w.WriteHeader(500)
			return
		}
		w.Header().Set("ETag", rev.ETag)
	}
	w.WriteHeader(http.StatusNoContent)
}
