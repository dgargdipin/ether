package admin

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

type ProfileDetails interface {
	SetProfileDetails(context.Context, int64, *string, *[]byte) error
	ProfilePhoto(context.Context, int64, string) ([]byte, error)
	User(context.Context, int64) (*core.User, error)
}

func validProfileName(name string) bool {
	return name != "" && utf8.RuneCountInString(name) <= 80 && strings.IndexFunc(name, unicode.IsControl) < 0
}

func (h *Handler) handleOwnerProfile(w http.ResponseWriter, r *http.Request) {
	id, ok := myKidID(w, r)
	if ok {
		h.saveProfileDetails(w, r, id)
	}
}

func (h *Handler) handleOwnProfile(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	viewer, err := h.portalViewer(r)
	if err != nil || viewer == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	h.saveProfileDetails(w, r, viewer.ID)
}

func (h *Handler) saveProfileDetails(w http.ResponseWriter, r *http.Request, id int64) {
	if h.deps.ProfileDetails == nil {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	var body struct {
		Name   *string `json:"name"`
		Photo  *string `json:"photo"`
		Avatar string  `json:"avatar"`
	}
	if decodeJSON(r, &body) != nil || body.Photo != nil && body.Avatar != "" {
		writeError(w, http.StatusBadRequest, "invalid", "Check the name and photo.")
		return
	}
	if body.Name != nil {
		*body.Name = strings.TrimSpace(*body.Name)
		if !validProfileName(*body.Name) {
			writeError(w, http.StatusBadRequest, "profile_name", "Enter a name between 1 and 80 characters.")
			return
		}
	}
	var photo *[]byte
	if body.Photo != nil || body.Avatar != "" {
		var data []byte
		if body.Avatar != "" {
			data = profileAvatar(body.Avatar)
		} else if *body.Photo != "" {
			data = normalizedProfilePhoto(*body.Photo)
		}
		if data == nil && (body.Avatar != "" || *body.Photo != "") {
			writeError(w, http.StatusBadRequest, "profile_photo", "Choose an image under 5 MB.")
			return
		}
		photo = &data
	}
	if err := h.deps.ProfileDetails.SetProfileDetails(r.Context(), id, body.Name, photo); err != nil {
		writeError(w, http.StatusBadRequest, "profile_failed", "Could not save the profile.")
		return
	}
	viewer, err := h.deps.ProfileDetails.User(r.Context(), id)
	if err != nil || viewer == nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": viewer.Title, "photo": viewer.Thumb})
}

func normalizedProfilePhoto(raw string) []byte {
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(data) > 5<<20 {
		return nil
	}
	bounds, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || bounds.Width < 1 || bounds.Height < 1 || bounds.Width > 4096 || bounds.Height > 4096 {
		return nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	n := min(bounds.Width, bounds.Height)
	rect := image.Rect(0, 0, n, n).Add(img.Bounds().Min.Add(image.Pt((bounds.Width-n)/2, (bounds.Height-n)/2)))
	dst := image.NewRGBA(image.Rect(0, 0, 256, 256))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, rect, xdraw.Src, nil)
	var result bytes.Buffer
	if png.Encode(&result, dst) != nil {
		return nil
	}
	return result.Bytes()
}

func profileAvatar(name string) []byte {
	palette := map[string]color.RGBA{
		"blue":   {R: 55, G: 101, B: 195, A: 255},
		"green":  {R: 40, G: 127, B: 94, A: 255},
		"purple": {R: 125, G: 78, B: 177, A: 255},
		"orange": {R: 179, G: 93, B: 49, A: 255},
	}
	bg, ok := palette[name]
	if !ok {
		return nil
	}
	img := image.NewRGBA(image.Rect(0, 0, 128, 128))
	for y := range 128 {
		for x := range 128 {
			fill := bg
			if (x-64)*(x-64)+(y-45)*(y-45) < 20*20 || y > 83 && (x-64)*(x-64)+(y-117)*(y-117) < 37*37 {
				fill = color.RGBA{R: 249, G: 245, B: 239, A: 255}
			}
			img.SetRGBA(x, y, fill)
		}
	}
	var result bytes.Buffer
	if png.Encode(&result, img) != nil {
		return nil
	}
	return result.Bytes()
}

func (h *Handler) handleProfilePhoto(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || h.deps.ProfileDetails == nil {
		http.NotFound(w, r)
		return
	}
	data, err := h.deps.ProfileDetails.ProfilePhoto(r.Context(), id, r.PathValue("tag"))
	if err != nil || len(data) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "private, max-age=300")
	_, _ = w.Write(data)
}

func (h *Handler) handleClearProfileHistory(w http.ResponseWriter, r *http.Request) {
	id, ok := myKidID(w, r)
	if !ok {
		return
	}
	if h.deps.ClearProfileHistory == nil {
		http.NotFound(w, r)
		return
	}
	if err := h.deps.ClearProfileHistory(r.Context(), id); err != nil {
		h.myKidsReply(w, r, nil, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"cleared": true})
}
