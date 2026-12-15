package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Status is what the tray displays about the local server.
type Status struct {
	Running       bool
	MachineID     string
	FriendlyName  string
	Version       string
	VersionIsPMS  bool  // identity reports a compatibility version, not Ether's release
	SetupComplete *bool // nil when setup state is unknown
	Streams       int   // active streams, -1 when unknown
}

// StatusClient reads the console and falls back to Plex identity when needed.
type StatusClient struct {
	baseURL string
	mainURL string
	http    *http.Client
}

func NewStatusClient(baseURL string, hc *http.Client) *StatusClient {
	if hc == nil {
		hc = http.DefaultClient
	}
	baseURL = strings.TrimRight(baseURL, "/")
	return &StatusClient{baseURL: baseURL, mainURL: baseURL, http: hc}
}

type identityXML struct {
	XMLName           xml.Name `xml:"MediaContainer"`
	MachineIdentifier string   `xml:"machineIdentifier,attr"`
	FriendlyName      string   `xml:"friendlyName,attr"`
	Version           string   `xml:"version,attr"`
}

// apiStatus mirrors the admin status endpoint loosely: unknown fields are
// ignored so tray and server can evolve independently.
type apiStatus struct {
	Version       string `json:"version"`
	FriendlyName  string `json:"friendlyName"`
	Server        string `json:"server"`
	SetupComplete *bool  `json:"setupComplete"`
	ActiveStreams *int   `json:"activeStreams"`
	Streams       *int   `json:"streams"`
}

type bootstrapStatus struct {
	Version       string `json:"version"`
	SetupComplete *bool  `json:"setupComplete"`
	ServerName    string `json:"serverName"`
}

func (c *StatusClient) bootstrap(ctx context.Context) (bootstrapStatus, error) {
	var boot bootstrapStatus
	body, err := c.get(ctx, c.baseURL, "/ether/api/bootstrap")
	if err != nil {
		return boot, err
	}
	if err := json.Unmarshal(body, &boot); err != nil {
		return boot, err
	}
	if boot.Version == "" && boot.SetupComplete == nil {
		return boot, fmt.Errorf("invalid Ether bootstrap response")
	}
	return boot, nil
}

// Poll uses the public bootstrap when the widget needs authentication or
// omits setup state. A separate Plex listener can still report liveness.
func (c *StatusClient) Poll(ctx context.Context) (Status, error) {
	st := Status{Streams: -1}
	consoleCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var api apiStatus
	if body, err := c.get(consoleCtx, c.baseURL, "/ether/api/status"); err == nil && json.Unmarshal(body, &api) == nil {
		st.Running = api.Version != "" || api.SetupComplete != nil
		st.FriendlyName = api.FriendlyName
		if st.FriendlyName == "" {
			st.FriendlyName = api.Server
		}
		st.Version = strings.TrimPrefix(api.Version, "v")
		st.SetupComplete = api.SetupComplete
		switch {
		case api.ActiveStreams != nil:
			st.Streams = *api.ActiveStreams
		case api.Streams != nil:
			st.Streams = *api.Streams
		}
	}
	if !st.Running || st.SetupComplete == nil || st.Version == "" {
		if boot, err := c.bootstrap(consoleCtx); err == nil {
			st.Running = true
			if st.Version == "" {
				st.Version = strings.TrimPrefix(boot.Version, "v")
			}
			if st.SetupComplete == nil {
				st.SetupComplete = boot.SetupComplete
			}
			if st.FriendlyName == "" {
				st.FriendlyName = boot.ServerName
			}
		}
	}

	// Keep identity metadata when the console shares the main listener.
	// For a dedicated console, Plex is only needed as a liveness fallback.
	if st.Running && c.mainURL != c.baseURL {
		return st, nil
	}
	body, err := c.get(ctx, c.mainURL, "/identity")
	if err != nil {
		if st.Running {
			return st, nil
		}
		return st, err
	}
	var id identityXML
	if err := xml.Unmarshal(body, &id); err != nil {
		if st.Running {
			return st, nil
		}
		return st, fmt.Errorf("parse /identity: %w", err)
	}
	st.Running = true
	st.MachineID = id.MachineIdentifier
	if st.FriendlyName == "" {
		st.FriendlyName = id.FriendlyName
	}
	if st.Version == "" {
		st.Version = strings.TrimPrefix(id.Version, "v")
		st.VersionIsPMS = true
	}
	return st, nil
}

func (c *StatusClient) get(ctx context.Context, base, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return nil, err
	}
	if path == "/identity" {
		// Identity is decoded as XML. Ether and PMS prefer JSON whenever
		// application/json appears anywhere in Accept, even after XML.
		req.Header.Set("Accept", "application/xml")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("X-Plex-Product", "Ether Tray")
	req.Header.Set("X-Plex-Client-Identifier", "ether-tray")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", path, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}
