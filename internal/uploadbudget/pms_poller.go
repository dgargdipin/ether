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
	readings   map[string]*cachedServerReading
	lastPollAt time.Time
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
		opts:     opts,
		readings: map[string]*cachedServerReading{},
	}
}

// invalidate prevents an in-flight poll from restoring a removed link.
func (p *PMSPoller) invalidate() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.generation++
	clear(p.readings)
	p.lastPollAt = time.Time{}
}

// ClearIdle resets live external usage when Ether has no active remote streams.
func (p *PMSPoller) ClearIdle() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.readings {
		r.status.RemoteStreams = 0
		r.status.BandwidthKbps = 0
	}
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

// PollIfDue queries linked PMS servers if at least pmsPollInterval has elapsed
// (or force is true). Callers must only invoke this when Ether itself has at
// least one active remote stream.
func (p *PMSPoller) PollIfDue(ctx context.Context, force bool) ExternalUsage {
	if p == nil || p.opts.LinkedPMS == nil {
		return ExternalUsage{}
	}
	now := p.opts.Now()
	p.mu.Lock()
	if !force && !p.lastPollAt.IsZero() && now.Sub(p.lastPollAt) < pmsPollInterval {
		p.mu.Unlock()
		return p.Snapshot()
	}
	p.lastPollAt = now
	generation := p.generation
	p.mu.Unlock()

	targets, err := p.opts.LinkedPMS(ctx)
	if err != nil {
		// On uncertain topology, fail open rather than spend cached load.
		p.mu.Lock()
		if generation == p.generation {
			clear(p.readings)
		}
		p.mu.Unlock()
		return p.Snapshot()
	}

	active := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		if !target.SharesUplink || target.MachineID == "" || target.Token == "" || target.BaseURL == "" {
			continue
		}
		active[target.MachineID] = struct{}{}
	}
	p.mu.Lock()
	if generation != p.generation {
		p.mu.Unlock()
		return p.Snapshot()
	}
	for k := range p.readings {
		if _, ok := active[k]; !ok {
			delete(p.readings, k)
		}
	}
	p.mu.Unlock()

	for _, target := range targets {
		if _, ok := active[target.MachineID]; !ok || !target.SharesUplink {
			continue
		}
		p.pollOne(ctx, target, now, generation)
	}
	return p.Snapshot()
}

func (p *PMSPoller) pollOne(ctx context.Context, target ServerTarget, now time.Time, generation uint64) {
	ctx, cancel := context.WithTimeout(ctx, pmsRequestTimeout)
	defer cancel()
	remoteStreams, bandwidthKbps, err := p.fetchSessions(ctx, target.BaseURL, target.Token)

	p.mu.Lock()
	defer p.mu.Unlock()
	if generation != p.generation {
		return
	}
	rec := p.readings[target.MachineID]
	if rec == nil {
		rec = &cachedServerReading{}
		p.readings[target.MachineID] = rec
	}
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

type pmsFlexBool bool

func (b *pmsFlexBool) UnmarshalJSON(raw []byte) error {
	s := strings.ToLower(strings.Trim(strings.TrimSpace(string(raw)), `"`))
	*b = s == "true" || s == "1"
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
		MediaContainer struct {
			Metadata []struct {
				Session json.RawMessage `json:"Session"`
				Player  json.RawMessage `json:"Player"`
				Media   []struct {
					Bitrate pmsFlexInt `json:"bitrate"`
				} `json:"Media"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return 0, 0, err
	}
	for _, md := range env.MediaContainer.Metadata {
		sess, hasSess := decodeFirstObject[pmsSessionObj](md.Session)
		player, hasPlayer := decodeFirstObject[pmsPlayerObj](md.Player)
		if hasPlayer && strings.EqualFold(strings.TrimSpace(player.State), "stopped") {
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
				isRemote = !bool(player.Local)
			}
		}
		if !isRemote {
			continue
		}
		bw := 0
		if hasSess && int(sess.Bandwidth) > 0 {
			bw = int(sess.Bandwidth)
		}
		if bw == 0 && len(md.Media) > 0 && int(md.Media[0].Bitrate) > 0 {
			bw = int(md.Media[0].Bitrate)
		}
		remoteStreams++
		bandwidthKbps += bw
	}
	return remoteStreams, bandwidthKbps, nil
}
