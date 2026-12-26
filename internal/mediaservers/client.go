package mediaservers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const pageSize = 100

var errMissingEndpoint = errors.New("media server endpoint unavailable")

var authTokenEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

type providerIDs [3]string

var providers = [3]string{"tmdb", "imdb", "tvdb"}

type remoteItem struct {
	ID, Kind, Series     string
	IDs                  providerIDs
	Season, Episode, End int
}

type browserItem struct {
	ID, Type, SeriesID, LocationType               string
	ProviderIds                                    map[string]string
	ParentIndexNumber, IndexNumber, IndexNumberEnd *int
}

type siloItem struct {
	ID      string          `json:"content_id"`
	Type    string          `json:"type"`
	Series  string          `json:"series_id"`
	Season  *int            `json:"season_number"`
	Episode *int            `json:"episode_number"`
	TMDB    json.RawMessage `json:"tmdb_id"`
	IMDB    string          `json:"imdb_id"`
	TVDB    json.RawMessage `json:"tvdb_id"`
}

func (v siloItem) ids() providerIDs {
	return providerIDs{siloNumericID(v.TMDB), v.IMDB, siloNumericID(v.TVDB)}
}

func siloNumericID(raw json.RawMessage) string {
	id := strings.Trim(string(raw), "\"")
	if id == "null" || id == "0" {
		return ""
	}
	return id
}

func coordinate(n *int) int {
	if n == nil {
		return -1
	}
	return *n
}

type itemPage struct {
	items  []remoteItem
	rawIDs []string
	total  *int
	more   bool
	cursor string
}

// Keep the existing connection error for callers while identifying transport
// failures separately from malformed inventories and other scan failures.
var errUnreachable = fmt.Errorf("%w: server did not respond", ErrConnection)

func (s *Service) read(ctx context.Context, protocol core.Protocol, base string, access serverAccess, path string, params url.Values, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return ErrConnection
	}
	req.URL.RawQuery = params.Encode()
	req.Header.Set("Accept", "application/json, application/problem+json")
	switch protocol {
	case "silo":
		req.Header.Set("Authorization", "Bearer "+access.token)
		if access.profileID != "" {
			req.Header.Set("X-Profile-Id", access.profileID)
		}
	case "jellyfin":
		req.Header.Set("Authorization", `MediaBrowser Token="`+authTokenEscaper.Replace(access.token)+`"`)
	default:
		req.Header.Set("X-Emby-Token", access.token)
	}
	res, err := s.client.Do(req)
	if err != nil {
		return errUnreachable
	}
	defer res.Body.Close()
	if err := checkResponse(res); err != nil {
		return err
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(dst); err != nil {
		return ErrConnection
	}
	return nil
}

// Rejection describes an HTTP response from the remote media server.
type Rejection struct {
	Status int
	Detail string
}

func (e *Rejection) Error() string {
	return fmt.Sprintf("media server rejected the request (HTTP %d)", e.Status)
}

func (e *Rejection) Is(target error) bool {
	return target == errMissingEndpoint && e.Status == http.StatusNotFound
}

func checkResponse(res *http.Response) error {
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return ErrCredential
	}
	mediaType, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if res.StatusCode == http.StatusOK && mediaType != "application/problem+json" {
		return nil
	}
	rejection := &Rejection{Status: res.StatusCode}
	if mediaType == "application/problem+json" {
		var problem struct {
			Detail string `json:"detail"`
		}
		if json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&problem) == nil {
			rejection.Detail = strings.TrimSpace(problem.Detail)
		}
	}
	return rejection
}

func (s *Service) page(ctx context.Context, protocol core.Protocol, base string, access serverAccess, kind string, offset int, cursor string, limit int) (itemPage, error) {
	if protocol == "silo" {
		var response struct {
			Items []siloItem `json:"items"`
			Page  struct {
				More bool   `json:"has_more"`
				Next string `json:"next_cursor"`
			} `json:"page"`
		}
		q := url.Values{"type": {kind}, "limit": {number(limit)}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		if err := s.read(ctx, protocol, base, access, "/api/v2/catalog", q, &response); err != nil {
			return itemPage{}, err
		}
		if response.Items == nil || (response.Page.More && (response.Page.Next == "" || len(response.Items) == 0)) {
			return itemPage{}, ErrConnection
		}
		out := itemPage{more: response.Page.More, cursor: response.Page.Next}
		for _, v := range response.Items {
			if v.ID == "" {
				return itemPage{}, ErrConnection
			}
			if v.Type != kind {
				continue
			}
			out.items = append(out.items, remoteItem{ID: v.ID, Kind: v.Type, Series: v.Series, IDs: v.ids(), Season: coordinate(v.Season), Episode: coordinate(v.Episode), End: -1})
		}
		return out, nil
	}
	q := url.Values{"Recursive": {"true"}, "IncludeItemTypes": {"Movie,Series,Episode"}, "CollapseBoxSetItems": {"false"}, "Fields": {"ProviderIds"},
		"StartIndex": {number(offset)}, "Limit": {number(limit)}, "EnableImages": {"false"}, "EnableUserData": {"false"},
		"EnableTotalRecordCount": {"true"}, "SortBy": {"DateCreated,SortName"}, "SortOrder": {"Ascending"}}
	var response struct {
		Items            []browserItem
		TotalRecordCount *int
		StartIndex       *int
	}
	err := s.read(ctx, protocol, base, access, "/Items", q, &response)
	if errors.Is(err, errMissingEndpoint) && protocol == "emby" && !strings.HasSuffix(strings.ToLower(base), "/emby") {
		err = s.read(ctx, protocol, base, access, "/emby/Items", q, &response)
	}
	if err != nil {
		return itemPage{}, err
	}
	if response.Items == nil || (response.StartIndex != nil && *response.StartIndex != offset) {
		return itemPage{}, ErrConnection
	}
	if offset == 0 && response.TotalRecordCount != nil &&
		(len(response.Items) > *response.TotalRecordCount || (len(response.Items) == 0 && *response.TotalRecordCount > 0)) {
		return itemPage{}, ErrConnection
	}
	out := itemPage{total: response.TotalRecordCount, rawIDs: make([]string, 0, len(response.Items))}
	for _, v := range response.Items {
		if v.ID == "" {
			return itemPage{}, ErrConnection
		}
		out.rawIDs = append(out.rawIDs, v.ID)
		// Skipped entries still count toward the server's paging offsets.
		if strings.EqualFold(v.Type, "BoxSet") || strings.EqualFold(v.LocationType, "Virtual") {
			continue
		}
		item := remoteItem{ID: v.ID, Kind: strings.ToLower(v.Type), Series: v.SeriesID, Season: coordinate(v.ParentIndexNumber), Episode: coordinate(v.IndexNumber), End: coordinate(v.IndexNumberEnd)}
		for provider, value := range v.ProviderIds {
			for i, name := range providers {
				if strings.EqualFold(provider, name) {
					item.IDs[i] = value
				}
			}
		}
		out.items = append(out.items, item)
	}
	return out, nil
}

type credential struct {
	Username string
	Token    string
}

type serverAccess struct {
	token     string
	profileID string
}

func (s *Service) withCredential(ctx context.Context, protocol core.Protocol, base, stored string, fn func(serverAccess) error) error {
	var c credential
	if err := json.Unmarshal([]byte(stored), &c); err != nil {
		return ErrCredential
	}
	access := serverAccess{token: c.Token}
	if protocol != "silo" {
		return fn(access)
	}
	if c.Username != "" {
		token, err := s.siloLogin(ctx, base, c)
		if err != nil {
			return err
		}
		access.token = token
		defer s.siloLogout(ctx, base, token)
	}
	profileID, err := s.siloProfile(ctx, base, access)
	if err != nil {
		return err
	}
	access.profileID = profileID
	return fn(access)
}

func (s *Service) siloProfile(ctx context.Context, base string, access serverAccess) (string, error) {
	var profiles struct {
		Items []struct {
			ID      json.RawMessage `json:"id"`
			Default bool            `json:"is_default"`
			Primary bool            `json:"is_primary"`
			Owner   bool            `json:"is_owner"`
		} `json:"items"`
	}
	if err := s.read(ctx, "silo", base, access, "/api/v2/profiles", nil, &profiles); err != nil {
		return "", err
	}
	var first, primary string
	for _, profile := range profiles.Items {
		id := siloNumericID(profile.ID)
		if id == "" {
			continue
		}
		if profile.Default {
			return id, nil
		}
		if primary == "" && (profile.Primary || profile.Owner) {
			primary = id
		}
		if first == "" {
			first = id
		}
	}
	if primary != "" {
		return primary, nil
	}
	if first != "" {
		return first, nil
	}
	return "", &Rejection{Status: http.StatusOK}
}

func (s *Service) siloLogin(ctx context.Context, base string, c credential) (string, error) {
	payload, err := json.Marshal(map[string]string{"username": c.Username, "password": c.Token})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v2/auth/login", bytes.NewReader(payload))
	if err != nil {
		return "", ErrConnection
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Silo-Client", "Ether")
	req.Header.Set("X-Silo-Device-Id", "ether-media-server-sync")
	res, err := s.client.Do(req)
	if err != nil {
		return "", ErrConnection
	}
	defer res.Body.Close()
	if err := checkResponse(res); err != nil {
		return "", err
	}
	var grant struct {
		Token string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&grant); err != nil || grant.Token == "" {
		return "", ErrCredential
	}
	return grant.Token, nil
}

func (s *Service) siloLogout(ctx context.Context, base, token string) {
	if ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v2/auth/logout", nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := s.client.Do(req)
	if err == nil {
		_ = res.Body.Close()
	}
}
