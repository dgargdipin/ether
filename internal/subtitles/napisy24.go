package subtitles

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/logredact"
)

const napisy24BaseURL = "https://napisy24.pl"

func (s *Service) napisy24Enabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.napisy24.Enabled && s.dir != ""
}

// UpdateNapisy24 swaps the Napisy24 settings (e.g. from config.Store.Subscribe).
func (s *Service) UpdateNapisy24(cfg config.Napisy24) {
	s.mu.Lock()
	s.napisy24 = cfg
	s.mu.Unlock()
}

func (s *Service) searchNapisy24(ctx context.Context, title *core.Title, lang string) ([]Candidate, error) {
	if title == nil || !matchesSearchLanguages(lang, "pl") {
		return nil, nil
	}
	return s.searchNapisy24Title(ctx, title)
}

func (s *Service) downloadNapisy24(ctx context.Context, c Candidate) ([]byte, error) {
	id, ok := napisy24ListingID(c.providerKey)
	if !ok {
		return nil, errors.New("napisy24: invalid listing id")
	}
	return s.downloadNapisy24Listing(ctx, c, id)
}

func napisy24SRT(zipped []byte, fps float64) ([]byte, bool) {
	zr, err := zip.NewReader(bytes.NewReader(zipped), int64(len(zipped)))
	if err != nil {
		return nil, false
	}
	for _, f := range zr.File {
		switch strings.ToLower(filepath.Ext(f.Name)) {
		case ".srt", ".txt", ".sub":
		default:
			continue // Napisy24.pl.url and other extras
		}
		if f.FileInfo().IsDir() || f.UncompressedSize64 > maxSubtitleBytes {
			continue
		}
		r, err := f.Open()
		if err != nil {
			return nil, false
		}
		raw, err := io.ReadAll(io.LimitReader(r, maxSubtitleBytes+1))
		_ = r.Close()
		if err != nil || len(raw) > maxSubtitleBytes {
			return nil, false
		}
		srt, ok := legacySubtitleSRT(toUTF8Lang(raw, "pl"), fps)
		return []byte(srt), ok
	}
	return nil, false
}

// napisy24TestIMDB is The Matrix, which Napisy24 lists.
const napisy24TestIMDB = "tt0133093"

// TestNapisy24 checks that Napisy24 answers, with one title search.
func TestNapisy24(ctx context.Context) error {
	return testNapisy24(ctx, egress.Client(egress.CapMetadata, 10*time.Second), napisy24BaseURL)
}

func testNapisy24(ctx context.Context, hc *http.Client, base string) error {
	req, err := napisy24SearchRequest(ctx, base, "Ether v1", url.Values{"imdb": {napisy24TestIMDB}})
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return logredact.TransportError(err, "napisy24", nil)
	}
	defer resp.Body.Close()
	_, err = readNapisy24Listings(resp)
	return err
}
