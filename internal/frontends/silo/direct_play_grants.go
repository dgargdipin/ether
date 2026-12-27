package silo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func (i *instance) directPlayRoutes() error {
	if err := i.router.Handle("POST", "/api/v2/direct-play/grants", http.HandlerFunc(i.issueDirectPlayGrant)); err != nil {
		return err
	}
	return i.router.Handle("POST", "/api/v2/direct-play/grants/renew", http.HandlerFunc(i.renewDirectPlayGrant))
}

func directPlayProblem(w http.ResponseWriter, reason string) {
	status := frontend.DirectPlayReasonStatus(reason)
	retryable := frontend.DirectPlayReasonRetryable(reason)
	w.Header().Set("Cache-Control", "no-store")
	if retryable && status != http.StatusBadRequest {
		w.Header().Set("Retry-After", "1")
	}
	problemReply(w, status, map[string]any{
		"type":      "/problems/direct_play/" + strings.ToLower(reason),
		"title":     "Direct play unavailable",
		"status":    status,
		"reason":    reason,
		"retryable": retryable,
	})
}

func directPlayReasonFromError(err error) string {
	if err == nil {
		return ""
	}
	var dpErr *frontend.DirectPlayError
	if errors.As(err, &dpErr) && dpErr.Reason != "" {
		return dpErr.Reason
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return frontend.DirectPlayReasonResolutionTimeout
	}
	return frontend.DirectPlayReasonDirectPlayUnavailable
}

// directPlayViewer authenticates a device credential and profile without
// collapsing AUTH_REQUIRED/AUTH_REVOKED/SCOPE_MISMATCH into one response.
func (i *instance) directPlayViewer(r *http.Request) (*frontend.Viewer, string, string) {
	token, ok := authhdr.Bearer(r.Header.Get("Authorization"))
	if !ok || token == "" {
		return nil, "", frontend.DirectPlayReasonAuthRequired
	}
	d := device(r)
	if d.ID == "" {
		return nil, "", frontend.DirectPlayReasonAuthRequired
	}
	v, _, err := i.resolveDevice(r.Context(), token, d)
	if err != nil || v == nil {
		return nil, "", frontend.DirectPlayReasonAuthRevoked
	}
	if profile := r.Header.Get("X-Profile-Id"); profile != "" && profile != i.viewerWireID(r.Context(), v.ID) {
		return nil, "", frontend.DirectPlayReasonScopeMismatch
	}
	return v, token, ""
}

func (i *instance) directPlayService() (frontend.DirectPlayGrantService, string) {
	if i == nil || i.host.Sessions == nil || !i.directDeliveryConfigured() {
		return nil, frontend.DirectPlayReasonForbidden
	}
	svc, ok := i.host.Sessions.(frontend.DirectPlayGrantService)
	if !ok {
		return nil, frontend.DirectPlayReasonDirectPlayUnavailable
	}
	if availability, ok := i.host.Sessions.(frontend.DirectPlayGrantAvailability); ok && !availability.DirectPlayGrantsAvailable() {
		return nil, frontend.DirectPlayReasonDirectPlayUnavailable
	}
	return svc, ""
}

func (i *instance) directPlayClientCaps(r *http.Request, v *frontend.Viewer, d frontend.Device) (frontend.ClientCaps, bool) {
	if i.host.Capabilities == nil {
		return frontend.ClientCaps{Protocol: "silo", Product: d.Client, Platform: d.Platform, DeviceName: d.DeviceName}, true
	}
	built, err := i.host.Capabilities.Build(i.identityContext(r), frontend.CapabilityRequest{
		Viewer:    v,
		Device:    caps.DeviceInfo{Protocol: "silo", ClientID: d.ID, Product: d.Client, Platform: d.Platform, Version: d.Version, DeviceName: d.DeviceName},
		UserAgent: r.UserAgent(),
	})
	if err != nil {
		return frontend.ClientCaps{}, false
	}
	if built.Client.Protocol == "" {
		built.Client.Protocol = "silo"
	}
	return built.Client, true
}

func decodeDirectPlayBody(r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing body")
	}
	return nil
}

type directPlayIssueBody struct {
	Revision         *int   `json:"revision"`
	InstallationID   string `json:"installation_id"`
	ItemID           string `json:"item_id"`
	Selection        string `json:"selection"`
	FileID           string `json:"file_id"`
	EditionID        string `json:"edition_id"`
	RepresentationID string `json:"representation_id"`
	ByteLength       *int64 `json:"byte_length"`
	StrongETag       string `json:"strong_etag"`
	ContentEncoding  string `json:"content_encoding"`
}

type directPlayRenewBody struct {
	Revision         *int   `json:"revision"`
	InstallationID   string `json:"installation_id"`
	GrantID          string `json:"grant_id"`
	RenewalHandle    string `json:"renewal_handle"`
	ItemID           string `json:"item_id"`
	EditionID        string `json:"edition_id"`
	RepresentationID string `json:"representation_id"`
	ByteLength       *int64 `json:"byte_length"`
	StrongETag       string `json:"strong_etag"`
	ContentEncoding  string `json:"content_encoding"`
}

func parseDirectPlayItemID(raw string) (frontend.RatingKey, string, bool) {
	if raw == "" {
		return 0, "", false
	}
	if n, err := ids.ParseDecimal(raw); err == nil && n > 0 {
		return frontend.RatingKey(n), raw, true
	}
	if key, err := ids.ParseRatingKeyGUID(raw); err == nil && key > 0 {
		return key, ids.RatingKeyGUID(key), true
	}
	return 0, "", false
}

func validStrongETagValue(tag string) bool {
	if len(tag) < 2 || tag[0] != '"' || tag[len(tag)-1] != '"' || strings.HasPrefix(tag, "W/") || strings.HasPrefix(tag, "w/") {
		return false
	}
	inner := tag[1 : len(tag)-1]
	return strings.IndexFunc(inner, func(c rune) bool { return c <= ' ' || c == '"' || c == 0x7f }) == -1
}

func validateDirectPlayRevision(revision *int) string {
	if revision == nil {
		return frontend.DirectPlayReasonInvalidRequest
	}
	if *revision != frontend.DirectPlayGrantRevision {
		return frontend.DirectPlayReasonUnsupportedRevision
	}
	return ""
}

func (i *instance) issueDirectPlayGrant(w http.ResponseWriter, r *http.Request) {
	v, _, authReason := i.directPlayViewer(r)
	if authReason != "" {
		directPlayProblem(w, authReason)
		return
	}
	if !v.IsOwner || v.Delegated {
		directPlayProblem(w, frontend.DirectPlayReasonForbidden)
		return
	}
	svc, serviceReason := i.directPlayService()
	if serviceReason != "" {
		directPlayProblem(w, serviceReason)
		return
	}
	var b directPlayIssueBody
	if decodeDirectPlayBody(r, &b) != nil {
		directPlayProblem(w, frontend.DirectPlayReasonInvalidRequest)
		return
	}
	if reason := validateDirectPlayRevision(b.Revision); reason != "" {
		directPlayProblem(w, reason)
		return
	}
	if b.InstallationID == "" {
		directPlayProblem(w, frontend.DirectPlayReasonInvalidRequest)
		return
	}
	if b.InstallationID != i.installationID() {
		directPlayProblem(w, frontend.DirectPlayReasonInstallationChanged)
		return
	}
	key, itemID, ok := parseDirectPlayItemID(b.ItemID)
	if !ok {
		directPlayProblem(w, frontend.DirectPlayReasonInvalidRequest)
		return
	}
	selection := b.Selection
	if selection == "" {
		directPlayProblem(w, frontend.DirectPlayReasonInvalidRequest)
		return
	}
	if selection != frontend.DirectPlayGrantSelectionAuto && selection != frontend.DirectPlayGrantSelectionExpl {
		directPlayProblem(w, frontend.DirectPlayReasonInvalidSelection)
		return
	}
	pinnedPresent := b.EditionID != "" || b.RepresentationID != "" || b.ByteLength != nil || b.StrongETag != "" || b.ContentEncoding != ""
	req := frontend.DirectPlayGrantRequest{
		Viewer:     v,
		Device:     device(r),
		Protocol:   "silo",
		Selection:  selection,
		Item:       key,
		ItemID:     itemID,
		FileID:     b.FileID,
		SourceETag: "",
	}
	switch selection {
	case frontend.DirectPlayGrantSelectionAuto:
		if b.FileID != "" || pinnedPresent {
			directPlayProblem(w, frontend.DirectPlayReasonInvalidSelection)
			return
		}
	case frontend.DirectPlayGrantSelectionExpl:
		if b.FileID != "" && pinnedPresent {
			directPlayProblem(w, frontend.DirectPlayReasonInvalidSelection)
			return
		}
		if b.FileID == "" && !pinnedPresent {
			directPlayProblem(w, frontend.DirectPlayReasonInvalidSelection)
			return
		}
		if pinnedPresent {
			if b.EditionID == "" || b.RepresentationID == "" || b.ByteLength == nil {
				directPlayProblem(w, frontend.DirectPlayReasonInvalidSelection)
				return
			}
			if b.StrongETag == "" {
				directPlayProblem(w, frontend.DirectPlayReasonStrongETagRequired)
				return
			}
			if *b.ByteLength <= 0 {
				directPlayProblem(w, frontend.DirectPlayReasonLengthRequired)
				return
			}
			if b.ContentEncoding != "" && b.ContentEncoding != frontend.DirectPlayContentEncoding {
				directPlayProblem(w, frontend.DirectPlayReasonIdentityEncodingRequired)
				return
			}
			if !validStrongETagValue(b.StrongETag) {
				directPlayProblem(w, frontend.DirectPlayReasonStrongETagRequired)
				return
			}
			req.Pinned = &frontend.DirectPlayPin{
				ItemID:           itemID,
				EditionID:        b.EditionID,
				RepresentationID: b.RepresentationID,
				ByteLength:       *b.ByteLength,
				StrongETag:       b.StrongETag,
				ContentEncoding:  frontend.DirectPlayContentEncoding,
			}
		}
	}
	clientCaps, capsOK := i.directPlayClientCaps(r, v, req.Device)
	if !capsOK {
		directPlayProblem(w, frontend.DirectPlayReasonDirectPlayUnavailable)
		return
	}
	req.Caps = clientCaps
	if selection == frontend.DirectPlayGrantSelectionExpl && req.Pinned == nil {
		if i.host.SourceOffers == nil {
			if i.host.Log != nil {
				i.host.Log.Warn("silo direct-play offer not found", "stage", "no_source_offers", "item", key)
			}
			directPlayProblem(w, frontend.DirectPlayReasonOfferNotFound)
			return
		}
		scope := frontend.VersionScope{Viewer: v, Device: req.Device, Protocol: "silo", Caps: clientCaps}
		offer, err := i.host.SourceOffers.Resolve(r.Context(), scope, b.FileID)
		if err != nil {
			switch {
			case errors.Is(err, frontend.ErrSourceGone):
				directPlayProblem(w, frontend.DirectPlayReasonOfferExpired)
			case errors.Is(err, context.DeadlineExceeded):
				directPlayProblem(w, frontend.DirectPlayReasonResolutionTimeout)
			case errors.Is(err, frontend.ErrNotAvailable):
				directPlayProblem(w, frontend.DirectPlayReasonDirectPlayUnavailable)
			default:
				if i.host.Log != nil {
					i.host.Log.Warn("silo direct-play offer not found", "stage", "resolve_offer", "item", key, "file_id", b.FileID, "err", err)
				}
				directPlayProblem(w, frontend.DirectPlayReasonOfferNotFound)
			}
			return
		}
		if offer.Target.Item != key || (offer.Target.VersionHandle == "" && offer.Target.DetailSource == "") {
			if i.host.Log != nil {
				i.host.Log.Warn("silo direct-play offer not found", "stage", "target_mismatch", "item", key, "offer_item", offer.Target.Item)
			}
			directPlayProblem(w, frontend.DirectPlayReasonOfferNotFound)
			return
		}
		if offer.Target.DetailSource != "" && offer.Target.VersionHandle != "" {
			directPlayProblem(w, frontend.DirectPlayReasonInvalidSelection)
			return
		}
		req.VersionHandle = offer.Target.VersionHandle
		req.ListedRelease = offer.Target.ListedRelease
		req.AutoSelector = offer.Target.LogicalAuto
		req.DetailSource = offer.Target.DetailSource
		req.SourceETag = offer.Target.ETag
	}
	grant, err := svc.IssueDirectPlayGrant(r.Context(), req)
	if err != nil {
		reason := directPlayReasonFromError(err)
		if i.host.Log != nil {
			i.host.Log.Warn("silo direct-play grant failed",
				"item", key,
				"selection", selection,
				"pinned", req.Pinned != nil,
				"has_file_id", b.FileID != "",
				"reason", reason)
		}
		directPlayProblem(w, reason)
		return
	}
	replyDirectPlayGrant(w, http.StatusCreated, grant)
}

func (i *instance) renewDirectPlayGrant(w http.ResponseWriter, r *http.Request) {
	v, _, authReason := i.directPlayViewer(r)
	if authReason != "" {
		directPlayProblem(w, authReason)
		return
	}
	if !v.IsOwner || v.Delegated {
		directPlayProblem(w, frontend.DirectPlayReasonForbidden)
		return
	}
	svc, serviceReason := i.directPlayService()
	if serviceReason != "" {
		directPlayProblem(w, serviceReason)
		return
	}
	var b directPlayRenewBody
	if decodeDirectPlayBody(r, &b) != nil {
		directPlayProblem(w, frontend.DirectPlayReasonInvalidRequest)
		return
	}
	if reason := validateDirectPlayRevision(b.Revision); reason != "" {
		directPlayProblem(w, reason)
		return
	}
	if b.InstallationID == "" {
		directPlayProblem(w, frontend.DirectPlayReasonInvalidRequest)
		return
	}
	if b.InstallationID != i.installationID() {
		directPlayProblem(w, frontend.DirectPlayReasonInstallationChanged)
		return
	}
	if b.GrantID == "" || b.RenewalHandle == "" {
		directPlayProblem(w, frontend.DirectPlayReasonInvalidRequest)
		return
	}
	key, itemID, ok := parseDirectPlayItemID(b.ItemID)
	if !ok {
		directPlayProblem(w, frontend.DirectPlayReasonInvalidRequest)
		return
	}
	if b.EditionID == "" || b.RepresentationID == "" || b.ByteLength == nil || b.ContentEncoding == "" {
		directPlayProblem(w, frontend.DirectPlayReasonInvalidRequest)
		return
	}
	if b.StrongETag == "" {
		directPlayProblem(w, frontend.DirectPlayReasonStrongETagRequired)
		return
	}
	if *b.ByteLength <= 0 {
		directPlayProblem(w, frontend.DirectPlayReasonLengthRequired)
		return
	}
	if b.ContentEncoding != frontend.DirectPlayContentEncoding {
		directPlayProblem(w, frontend.DirectPlayReasonIdentityEncodingRequired)
		return
	}
	if !validStrongETagValue(b.StrongETag) {
		directPlayProblem(w, frontend.DirectPlayReasonStrongETagRequired)
		return
	}
	clientCaps, capsOK := i.directPlayClientCaps(r, v, device(r))
	if !capsOK {
		directPlayProblem(w, frontend.DirectPlayReasonDirectPlayUnavailable)
		return
	}
	grant, err := svc.RenewDirectPlayGrant(r.Context(), frontend.DirectPlayRenewRequest{
		Viewer:        v,
		Device:        device(r),
		Protocol:      "silo",
		Caps:          clientCaps,
		Item:          key,
		GrantID:       b.GrantID,
		RenewalHandle: b.RenewalHandle,
		Pin: frontend.DirectPlayPin{
			ItemID:           itemID,
			EditionID:        b.EditionID,
			RepresentationID: b.RepresentationID,
			ByteLength:       *b.ByteLength,
			StrongETag:       b.StrongETag,
			ContentEncoding:  b.ContentEncoding,
		},
	})
	if err != nil {
		directPlayProblem(w, directPlayReasonFromError(err))
		return
	}
	replyDirectPlayGrant(w, http.StatusOK, grant)
}

func replyDirectPlayGrant(w http.ResponseWriter, status int, grant frontend.DirectPlayGrant) {
	w.Header().Set("Cache-Control", "no-store")
	reply(w, status, map[string]any{
		"revision":          grant.Revision,
		"grant_id":          grant.GrantID,
		"kind":              grant.Kind,
		"selection":         grant.Selection,
		"item_id":           grant.ItemID,
		"edition_id":        grant.EditionID,
		"representation_id": grant.RepresentationID,
		"byte_length":       grant.ByteLength,
		"strong_etag":       grant.StrongETag,
		"content_encoding":  grant.ContentEncoding,
		"media_url":         grant.MediaURL,
		"expires_at":        grant.ExpiresAt.UTC().Format(time.RFC3339Nano),
		"server_time":       grant.ServerTime.UTC().Format(time.RFC3339Nano),
		"renewal_handle":    grant.RenewalHandle,
	})
}
