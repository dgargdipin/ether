package subtitles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// Test checks the owner's OpenSubtitles settings: with account credentials
// it logs in (which also validates the API key); otherwise it makes one
// API-key-only request.
func Test(ctx context.Context, cfg config.OpenSubtitles) error {
	return test(ctx, egress.Client(egress.CapMetadata, 10*time.Second), defaultBaseURL, cfg)
}

// TestSubDL validates the owner's SubDL API key with one search request.
func TestSubDL(ctx context.Context, cfg config.SubDL) error {
	return testSubDL(ctx, egress.Client(egress.CapMetadata, 10*time.Second), subdlBaseURL, cfg)
}

// TestSubSource validates the owner's SubSource API key with one search request.
func TestSubSource(ctx context.Context, cfg config.SubSource) error {
	return testSubSource(ctx, egress.Client(egress.CapMetadata, 10*time.Second), subsourceBaseURL, cfg)
}

func testSubSource(ctx context.Context, hc *http.Client, base string, cfg config.SubSource) error {
	key := strings.TrimSpace(cfg.APIKey)
	if key == "" {
		return errors.New("a SubSource API key is required")
	}
	req, err := subsourceMoviesSearchRequest(ctx, base, key, "Ether v1", url.Values{
		"searchType": {"text"},
		"q":          {"inception"},
		"type":       {"movie"},
	})
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return logredact.TransportError(err, "subsource", nil)
	}
	defer resp.Body.Close()
	_, err = readSubSourceMoviesSearch(resp)
	return err
}

func testSubDL(ctx context.Context, hc *http.Client, base string, cfg config.SubDL) error {
	key := strings.TrimSpace(cfg.APIKey)
	if key == "" {
		return errors.New("a SubDL API key is required")
	}
	req, err := subdlSearchRequest(ctx, base, key, "Ether v1", url.Values{
		"client":        {subdlClient},
		"type":          {"movie"},
		"film_name":     {"inception"},
		"subs_per_page": {"1"},
	})
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return logredact.TransportError(err, "subdl", nil)
	}
	defer resp.Body.Close()
	_, err = readSubDLSearch(resp)
	return err
}

func test(ctx context.Context, hc *http.Client, base string, cfg config.OpenSubtitles) error {
	key := strings.TrimSpace(cfg.APIKey)
	if key == "" {
		return errors.New("an OpenSubtitles API key is required")
	}
	base = strings.TrimSuffix(base, "/")
	var req *http.Request
	var err error
	if cfg.Username != "" {
		body, _ := json.Marshal(map[string]string{"username": cfg.Username, "password": cfg.Password})
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, base+"/login", bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
		}
	} else {
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, base+"/infos/formats", nil)
	}
	if err != nil {
		return err
	}
	req.Header.Set("Api-Key", key)
	req.Header.Set("User-Agent", "Ether v1")
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("opensubtitles: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode == http.StatusOK:
		return nil
	case resp.StatusCode == http.StatusUnauthorized && cfg.Username != "":
		return errors.New("OpenSubtitles rejected the username or password")
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return errors.New("OpenSubtitles rejected the API key")
	default:
		return fmt.Errorf("opensubtitles: %s", resp.Status)
	}
}
