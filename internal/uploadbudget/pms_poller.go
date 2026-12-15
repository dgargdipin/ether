package uploadbudget

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	pmsPollInterval     = 15 * time.Second
	pmsRequestTimeout   = 3 * time.Second
	pmsStaleGrace       = 2 * time.Minute
	pmsMaxResponseBytes = 4 << 20
)

// ServerTarget identifies one already-linked Plex Media Server whose active
// remote sessions share this internet connection.
type ServerTarget struct {
	MachineID    string
	Name         string
	BaseURL      string
	Token        string
	SharesUplink bool
}

// ExternalServerStatus reports the latest polled remote load on one linked PMS.
type ExternalServerStatus struct {
	MachineID     string    `json:"machineId,omitempty"`
	Name          string    `json:"name"`
	Source        string    `json:"source"`
	RemoteStreams int       `json:"remoteStreams"`
	BandwidthKbps int       `json:"bandwidthKbps"`
	Reachable     bool      `json:"reachable"`
	LastChecked   time.Time `json:"lastChecked,omitzero"`
}

// ExternalUsage aggregates remote bandwidth across all linked sibling PMS
// servers sharing this connection.
type ExternalUsage struct {
	TotalKbps     int
	RemoteStreams int
	Servers       []ExternalServerStatus
}

// PMSPollerOptions supplies the existing links. The owner must explicitly
// mark each link that shares this server's uplink.
type PMSPollerOptions struct {
	HTTP      *http.Client
	ClientID  string
	Now       func() time.Time
	LinkedPMS func(context.Context) ([]ServerTarget, error)
}

type cachedServerReading struct {
	status   ExternalServerStatus
	lastOKAt time.Time
}

// PMSPoller polls /status/sessions on already-linked Plex Media Servers,
// strictly on demand when Ether itself has active remote streams.
type PMSPoller struct {
	opts PMSPollerOptions

	mu         sync.Mutex
	readings   map[string]cachedServerReading
	lastPollAt time.Time
	polling    bool
	generation uint64
}

// NewPMSPoller constructs a sibling PMS poller.
func NewPMSPoller(opts PMSPollerOptions) *PMSPoller {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.HTTP == nil {
		opts.HTTP = &http.Client{Timeout: pmsRequestTimeout}
	}
	client := *opts.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	opts.HTTP = &client
	return &PMSPoller{
		opts: opts,
	}
}

// invalidate prevents an in-flight poll from restoring a removed link.
func (p *PMSPoller) invalidate() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.generation++
	p.readings = nil
	p.lastPollAt = time.Time{}
}

// Snapshot returns the current cached external PMS usage without network I/O.
func (p *PMSPoller) Snapshot() ExternalUsage {
	if p == nil {
		return ExternalUsage{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.opts.Now()
	var out ExternalUsage
	for _, r := range p.readings {
		st := r.status
		if !r.lastOKAt.IsZero() && now.Sub(r.lastOKAt) > pmsStaleGrace {
			st.RemoteStreams = 0
			st.BandwidthKbps = 0
			st.Reachable = false
		}
		out.TotalKbps += st.BandwidthKbps
		out.RemoteStreams += st.RemoteStreams
		out.Servers = append(out.Servers, st)
	}
	return out
}

// PollIfDue refreshes the snapshot if the last pass finished at least
// pmsPollInterval ago (or force is true). Callers must only invoke this
// while Ether has an active remote stream.
func (p *PMSPoller) PollIfDue(ctx context.Context, force bool) ExternalUsage {
	p.pollIfDue(ctx, force)
	return p.Snapshot()
}

// pollIfDue reports whether it published a new snapshot.
func (p *PMSPoller) pollIfDue(ctx context.Context, force bool) bool {
	if p == nil || p.opts.LinkedPMS == nil || ctx.Err() != nil {
		return false
	}
	p.mu.Lock()
	if p.polling || (!force && !p.lastPollAt.IsZero() && p.opts.Now().Sub(p.lastPollAt) < pmsPollInterval) {
		p.mu.Unlock()
		return false
	}
	p.polling = true
	generation := p.generation
	previous := p.readings
	p.mu.Unlock()

	targets, err := p.opts.LinkedPMS(ctx)
	var next map[string]cachedServerReading
	if err == nil {
		next = make(map[string]cachedServerReading, len(targets))
		for _, target := range targets {
			if ctx.Err() != nil {
				break
			}
			if !target.SharesUplink || target.MachineID == "" || target.Token == "" || target.BaseURL == "" {
				continue
			}
			next[target.MachineID] = p.pollOne(ctx, target, previous[target.MachineID])
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.polling = false
	if generation != p.generation || ctx.Err() != nil {
		return false
	}
	// A failed lookup leaves the shared uplink topology unknown.
	p.readings = next
	p.lastPollAt = p.opts.Now()
	return true
}

func (p *PMSPoller) pollOne(ctx context.Context, target ServerTarget, rec cachedServerReading) cachedServerReading {
	ctx, cancel := context.WithTimeout(ctx, pmsRequestTimeout)
	defer cancel()
	remoteStreams, bandwidthKbps, err := p.fetchSessions(ctx, target.BaseURL, target.Token)
	now := p.opts.Now()

	rec.status.MachineID = target.MachineID
	rec.status.Name = target.Name
	rec.status.Source = "linked_pms"
	rec.status.LastChecked = now
	rec.status.Reachable = err == nil
	if err == nil {
		rec.status.RemoteStreams = remoteStreams
		rec.status.BandwidthKbps = bandwidthKbps
		rec.lastOKAt = now
	}
	return rec
}

func (p *PMSPoller) fetchSessions(ctx context.Context, baseURL, token string) (remoteStreams, bandwidthKbps int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/status/sessions", nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Token", token)
	if p.opts.ClientID != "" {
		req.Header.Set("X-Plex-Client-Identifier", p.opts.ClientID)
	}
	resp, err := p.opts.HTTP.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0, 0, fmt.Errorf("pms status/sessions: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, pmsMaxResponseBytes))
	if err != nil {
		return 0, 0, err
	}
	return parsePMSSessionsJSON(body)
}

type pmsFlexInt int

func (f *pmsFlexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if n, err := strconv.Atoi(s); err == nil {
		*f = pmsFlexInt(n)
		return nil
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		*f = pmsFlexInt(v)
		return nil
	}
	return nil
}

type pmsFlexBool uint8

const (
	pmsBoolUnknown pmsFlexBool = iota
	pmsBoolFalse
	pmsBoolTrue
)

func (b *pmsFlexBool) UnmarshalJSON(raw []byte) error {
	s := strings.ToLower(strings.Trim(strings.TrimSpace(string(raw)), `"`))
	switch s {
	case "true", "1":
		*b = pmsBoolTrue
	case "false", "0":
		*b = pmsBoolFalse
	default:
		*b = pmsBoolUnknown
	}
	return nil
}

type pmsSessionObj struct {
	Bandwidth pmsFlexInt `json:"bandwidth"`
	Location  string     `json:"location"`
}

type pmsPlayerObj struct {
	Local pmsFlexBool `json:"local"`
	State string      `json:"state"`
}

// decodeFirstObject handles Plex JSON fields that vary between a single object
// and a single-element array across PMS versions.
func decodeFirstObject[T any](raw json.RawMessage) (T, bool) {
	var zero T
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return zero, false
	}
	if strings.HasPrefix(s, "[") {
		var list []T
		if err := json.Unmarshal(raw, &list); err == nil && len(list) > 0 {
			return list[0], true
		}
		return zero, false
	}
	var one T
	if err := json.Unmarshal(raw, &one); err == nil {
		return one, true
	}
	return zero, false
}

// parsePMSSessionsJSON counts active WAN sessions and their aggregate kbps
// from a real Plex Media Server /status/sessions JSON payload.
func parsePMSSessionsJSON(body []byte) (remoteStreams, bandwidthKbps int, err error) {
	var env struct {
		MediaContainer *struct {
			Size     json.RawMessage `json:"size"`
			Metadata []*struct {
				Session json.RawMessage `json:"Session"`
				Player  json.RawMessage `json:"Player"`
				Media   []struct {
					Bitrate  pmsFlexInt  `json:"bitrate"`
					Selected pmsFlexBool `json:"selected"`
				} `json:"Media"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return 0, 0, err
	}
	container := env.MediaContainer
	if container == nil {
		return 0, 0, fmt.Errorf("pms status/sessions: missing session container")
	}
	if len(container.Size) > 0 {
		size, err := strconv.Atoi(strings.Trim(string(container.Size), `"`))
		if err != nil || size != len(container.Metadata) {
			return 0, 0, fmt.Errorf("pms status/sessions: invalid session count")
		}
	} else if container.Metadata == nil {
		return 0, 0, fmt.Errorf("pms status/sessions: missing session list")
	}
	for _, md := range container.Metadata {
		if md == nil {
			return 0, 0, fmt.Errorf("pms status/sessions: missing session entry")
		}
		sess, hasSess := decodeFirstObject[pmsSessionObj](md.Session)
		player, hasPlayer := decodeFirstObject[pmsPlayerObj](md.Player)
		switch strings.ToLower(strings.TrimSpace(player.State)) {
		case "stopped", "paused":
			continue
		}
		loc := strings.ToLower(strings.TrimSpace(sess.Location))
		isRemote := false
		switch loc {
		case "wan":
			isRemote = true
		case "lan":
			isRemote = false
		default:
			if hasPlayer {
				isRemote = player.Local == pmsBoolFalse
			}
		}
		if !isRemote {
			continue
		}
		bw := 0
		if hasSess && int(sess.Bandwidth) > 0 {
			bw = int(sess.Bandwidth)
		}
		if bw == 0 && len(md.Media) > 0 {
			// Keep the first version as a fallback when PMS omits selection.
			bw = max(0, int(md.Media[0].Bitrate))
			for _, media := range md.Media {
				if media.Selected == pmsBoolTrue {
					bw = max(0, int(media.Bitrate))
					break
				}
			}
		}
		remoteStreams++
		bandwidthKbps += bw
	}
	return remoteStreams, bandwidthKbps, nil
}
