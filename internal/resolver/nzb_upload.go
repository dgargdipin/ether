package resolver

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// maxConsoleNZBUploadBytes caps owner NZB uploads at the HTTP and service boundaries.
const maxConsoleNZBUploadBytes = 64 << 20

var (
	// ErrInvalidNZB reports that uploaded bytes are empty or not a valid NZB document.
	ErrInvalidNZB = errors.New("file is not a valid NZB")
	// ErrNZBTooLarge reports that an uploaded NZB exceeds maxConsoleNZBUploadBytes.
	ErrNZBTooLarge = errors.New("NZB file exceeds the 64 MB upload limit")
	// ErrNoVault reports that the NZB vault is not configured on this server.
	ErrNoVault = errors.New("NZB vault is not available")
)

// AddedNZB is the owner API response when an NZB is stored in the vault and
// attached to a movie or episode.
type AddedNZB struct {
	VaultKey  string       `json:"vaultKey"`
	Duplicate bool         `json:"duplicate"`
	Release   core.Release `json:"release"`
}

func uploadedNZBStem(filename string) string {
	name := filepath.Base(strings.ReplaceAll(strings.TrimSpace(filename), "\\", "/"))
	if name == "." || name == "/" {
		return ""
	}
	for _, suffix := range []string{".queued", ".gz", ".nzb"} {
		if strings.HasSuffix(strings.ToLower(name), suffix) {
			name = name[:len(name)-len(suffix)]
		}
	}
	// Strip SABnzbd-style "{password}" suffixes from filenames so archive
	// passwords are never copied into display release names.
	if at := strings.IndexByte(name, '{'); at >= 0 {
		name = strings.TrimSpace(name[:at])
	}
	return strings.TrimSpace(name)
}

func chooseUploadedNZBName(doc *nzb.NZB, filename, customName string) string {
	if n := strings.TrimSpace(customName); n != "" {
		return n
	}
	for _, k := range []string{"name", "title"} {
		for _, v := range doc.Meta[k] {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	if stem := uploadedNZBStem(filename); stem != "" {
		return stem
	}
	if len(doc.Files) > 0 {
		if stable := strings.TrimSpace(doc.Files[0].StableName()); stable != "" {
			return stable
		}
		return strings.TrimSpace(doc.Files[0].Name)
	}
	return "Uploaded NZB"
}

// AddNZB validates raw NZB XML, stores it in the NZB vault, and binds it as an
// owner-matched candidate for the given movie or episode.
func (s *Service) AddNZB(ctx context.Context, t *core.Title, filename, customName string, data []byte) (AddedNZB, error) {
	if s == nil || s.vault == nil {
		return AddedNZB{}, ErrNoVault
	}
	if t == nil || !pinnableKey(t.Key) {
		return AddedNZB{}, ErrNotPinnable
	}
	if len(data) == 0 {
		return AddedNZB{}, ErrInvalidNZB
	}
	if len(data) > maxConsoleNZBUploadBytes {
		return AddedNZB{}, ErrNZBTooLarge
	}
	doc, err := nzb.Parse(data)
	if err != nil {
		return AddedNZB{}, ErrInvalidNZB
	}
	vkey := vault.ContentKey(doc)
	existing, existErr := s.vault.Entry(ctx, vkey)
	duplicate := existErr == nil

	releaseName := chooseUploadedNZBName(doc, filename, customName)
	if duplicate && strings.TrimSpace(customName) == "" && strings.TrimSpace(existing.Name) != "" {
		releaseName = existing.Name
	}
	sreq := s.searchRequest(ctx, t)
	if t.Type == core.TypeEpisode || t.Key.Kind() == core.KindEpisode {
		if sreq.Episode <= 0 {
			sreq.Episode = max(1, t.Episode)
		}
	} else {
		sreq.Season = 0
		sreq.Episode = 0
	}
	profile, _, _ := s.consoleProfile(ctx, "", t)
	fp := ProfileFingerprint(profile, wantedAudio(profile, nil, s.catalogLanguage()))

	storedKey, err := s.vault.Put(ctx, vault.PutRequest{
		Release: core.Release{
			Name:     releaseName,
			TitleIDs: sreq.IDs,
			Info:     releaseparse.Parse(releaseName),
		},
		NZB:        data,
		Source:     "owner:upload",
		Private:    true,
		ProfileFP:  fp,
		OwnerMatch: true,
		Binding:    vault.BindingForSearch(sreq),
		TitleKey:   sreq.Title,
		Year:       sreq.Year,
		Season:     sreq.Season,
		Episode:    sreq.Episode,
	})
	if err != nil {
		if errors.Is(err, nzb.ErrInvalid) {
			return AddedNZB{}, ErrInvalidNZB
		}
		return AddedNZB{}, err
	}
	entry, err := s.vault.Entry(ctx, storedKey)
	if err != nil {
		return AddedNZB{}, err
	}
	rel := vaultSearchRelease(entry)
	if norm := s.normalizeSearchResults(sreq, []core.Release{rel}); len(norm) == 1 {
		rel = norm[0]
	}
	s.rememberReleases(t, []core.Release{rel})
	if e, known := s.getAvailability(ctx, int64(t.Key)); known && !e.available {
		_ = s.forgetAvailability(ctx, t.Key)
	}
	s.InvalidateDetailVariants()
	return AddedNZB{
		VaultKey:  string(storedKey),
		Duplicate: duplicate,
		Release:   rel,
	}, nil
}

func (h *consoleAPI) enrichEpisodeFromShow(ctx context.Context, t *core.Title) *core.Title {
	if t == nil || (t.Type != core.TypeEpisode && t.Key.Kind() != core.KindEpisode) || t.ShowKey == 0 || h.deps.Catalog == nil {
		return t
	}
	if t.ShowTitle != "" && t.ShowIDs != (core.IDs{}) {
		return t
	}
	showTitle, err := h.deps.Catalog.Get(ctx, t.ShowKey)
	if err != nil || showTitle == nil {
		return t
	}
	cp := *t
	if cp.Type == "" {
		cp.Type = core.TypeEpisode
	}
	if cp.ShowTitle == "" {
		cp.ShowTitle = showTitle.Title
	}
	if cp.ShowOriginalTitle == "" {
		cp.ShowOriginalTitle = showTitle.OriginalTitle
	}
	if cp.ShowEnglishTitle == "" {
		cp.ShowEnglishTitle = showTitle.EnglishTitle
	}
	if len(cp.ShowAlternativeTitles) == 0 && len(showTitle.AlternativeTitles) > 0 {
		cp.ShowAlternativeTitles = showTitle.AlternativeTitles
	}
	if cp.ShowYear == 0 {
		cp.ShowYear = showTitle.Year
	}
	if cp.ShowIDs == (core.IDs{}) {
		cp.ShowIDs = showTitle.IDs
	}
	if cp.ShowEpisodeCount == 0 && showTitle.LeafCount > 0 {
		cp.ShowEpisodeCount = showTitle.LeafCount
	}
	return &cp
}

func (h *consoleAPI) addNZB(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxConsoleNZBUploadBytes+(64<<10))
	q := r.URL.Query()
	rawKey := strings.TrimSpace(q.Get("key"))
	customName := strings.TrimSpace(q.Get("name"))
	filename := strings.TrimSpace(q.Get("filename"))
	var data []byte

	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if strings.EqualFold(ct, "multipart/form-data") {
		mr, err := r.MultipartReader()
		if err != nil {
			consoleError(w, http.StatusBadRequest, "invalid", "invalid multipart upload")
			return
		}
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				var maxErr *http.MaxBytesError
				if errors.As(err, &maxErr) {
					consoleError(w, http.StatusRequestEntityTooLarge, "too_large", ErrNZBTooLarge.Error())
					return
				}
				consoleError(w, http.StatusBadRequest, "invalid", "invalid multipart upload")
				return
			}
			formName := part.FormName()
			switch formName {
			case "key":
				b, rerr := io.ReadAll(io.LimitReader(part, 256))
				_ = part.Close()
				if rerr != nil {
					consoleError(w, http.StatusBadRequest, "invalid", "invalid key field")
					return
				}
				if rawKey == "" {
					rawKey = strings.TrimSpace(string(b))
				}
			case "name":
				b, rerr := io.ReadAll(io.LimitReader(part, 1024))
				_ = part.Close()
				if rerr != nil {
					consoleError(w, http.StatusBadRequest, "invalid", "invalid name field")
					return
				}
				if customName == "" {
					customName = strings.TrimSpace(string(b))
				}
			case "file", "nzb":
				if filename == "" {
					filename = part.FileName()
				}
				b, rerr := io.ReadAll(io.LimitReader(part, maxConsoleNZBUploadBytes+1))
				_ = part.Close()
				if rerr != nil {
					var maxErr *http.MaxBytesError
					if errors.As(rerr, &maxErr) {
						consoleError(w, http.StatusRequestEntityTooLarge, "too_large", ErrNZBTooLarge.Error())
						return
					}
					consoleError(w, http.StatusBadRequest, "invalid", "could not read NZB file")
					return
				}
				if len(b) > maxConsoleNZBUploadBytes {
					consoleError(w, http.StatusRequestEntityTooLarge, "too_large", ErrNZBTooLarge.Error())
					return
				}
				data = b
			default:
				_ = part.Close()
			}
		}
	} else {
		b, err := io.ReadAll(io.LimitReader(r.Body, maxConsoleNZBUploadBytes+1))
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				consoleError(w, http.StatusRequestEntityTooLarge, "too_large", ErrNZBTooLarge.Error())
				return
			}
			consoleError(w, http.StatusBadRequest, "invalid", "could not read request body")
			return
		}
		if len(b) > maxConsoleNZBUploadBytes {
			consoleError(w, http.StatusRequestEntityTooLarge, "too_large", ErrNZBTooLarge.Error())
			return
		}
		data = b
	}

	if len(customName) > 500 {
		consoleError(w, http.StatusBadRequest, "invalid", "name is too long")
		return
	}
	key, ok := parseKey(w, rawKey, true)
	if !ok {
		return
	}
	if len(data) == 0 {
		consoleError(w, http.StatusBadRequest, "invalid", ErrInvalidNZB.Error())
		return
	}
	t, ok := h.title(w, r.Context(), key)
	if !ok {
		return
	}
	t = h.enrichEpisodeFromShow(r.Context(), t)
	added, err := h.s.AddNZB(r.Context(), t, filename, customName, data)
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidNZB):
			consoleError(w, http.StatusBadRequest, "invalid", err.Error())
		case errors.Is(err, ErrNZBTooLarge):
			consoleError(w, http.StatusRequestEntityTooLarge, "too_large", err.Error())
		case errors.Is(err, ErrNoVault):
			consoleError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
		default:
			h.fail(w, err)
		}
		return
	}
	h.invalidate(key)
	added.Release = browserRelease(added.Release)
	consoleJSON(w, http.StatusOK, added)
}
