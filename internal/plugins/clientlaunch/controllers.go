package clientlaunch

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const CompanionPairPrefix = "/vela/v0/companion/"

type Controller struct {
	Players     int      `json:"players"`
	Buttons     []string `json:"buttons"`
	Analog      bool     `json:"analog"`
	Touchscreen bool     `json:"touchscreen"`
}

type controllerMessage struct {
	Configuration json.RawMessage `json:"configuration,omitempty"`
	Type          string          `json:"type"`
	Slot          int             `json:"slot,omitempty"`
	Seq           int64           `json:"seq,omitempty"`
	Button        string          `json:"button,omitempty"`
	Down          *bool           `json:"down,omitempty"`
	Axis          string          `json:"axis,omitempty"`
	Value         *float64        `json:"value,omitempty"`
	URL           string          `json:"url,omitempty"`
	Controller    *Controller     `json:"controller,omitempty"`
}

type controllerSession struct {
	socket *websocket.Conn
	grant  ticket
	token  string
	out    chan controllerMessage
	done   chan struct{}
	slots  map[int]*pairing
}

type pairing struct {
	session *controllerSession
	slot    int
	expiry  time.Time
	phone   *websocket.Conn
	token   string
}

type controllerRelay struct {
	mu    sync.Mutex
	hosts map[string]*controllerSession
	pairs map[string]*pairing
}

func controllerUpgrade(w http.ResponseWriter, r *http.Request, origin string) (*websocket.Conn, error) {
	up := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return r.Header.Get("Origin") == origin }}
	socket, err := up.Upgrade(w, r, nil)
	if err == nil {
		socket.SetReadLimit(1024)
	}
	return socket, err
}

func (session *controllerSession) send(msg controllerMessage) {
	select {
	case session.out <- msg:
	case <-session.done:
	default:
		_ = session.socket.Close()
	}
}

func (session *controllerSession) write() {
	for {
		select {
		case <-session.done:
			return
		case msg := <-session.out:
			_ = session.socket.SetWriteDeadline(time.Now().Add(3 * time.Second))
			if session.socket.WriteJSON(msg) != nil {
				_ = session.socket.Close()
				return
			}
		}
	}
}

func (s *Service) controllerHost(w http.ResponseWriter, r *http.Request, token string, grant ticket) {
	if r.Method != http.MethodGet || grant.plan.Controller == nil || grant.plan.Controller.Players < 2 || grant.plan.PadDir == "" {
		http.NotFound(w, r)
		return
	}
	origin := r.Header.Get("Origin")
	if origin != "null" && origin != grant.origin {
		http.NotFound(w, r)
		return
	}
	socket, err := controllerUpgrade(w, r, origin)
	if err != nil {
		return
	}
	defer socket.Close()
	next := &controllerSession{socket: socket, grant: grant, token: token, slots: make(map[int]*pairing), out: make(chan controllerMessage, 128), done: make(chan struct{})}
	relay := &s.controllers
	relay.mu.Lock()
	if relay.hosts == nil {
		relay.hosts = make(map[string]*controllerSession)
		relay.pairs = make(map[string]*pairing)
	}
	if relay.hosts[token] != nil {
		relay.mu.Unlock()
		return
	}
	relay.hosts[token] = next
	relay.mu.Unlock()
	go next.write()
	defer close(next.done)
	defer func() {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		for _, p := range next.slots {
			relay.release(p)
		}
		delete(relay.hosts, token)
	}()
	_ = socket.SetReadDeadline(grant.expiry)
	for {
		var cmd controllerMessage
		if socket.ReadJSON(&cmd) != nil {
			return
		}
		if cmd.Slot < 2 || cmd.Slot > grant.plan.Controller.Players {
			continue
		}
		relay.mu.Lock()
		prior := next.slots[cmd.Slot]
		switch cmd.Type {
		case "reserve":
			if prior != nil {
				if prior.phone != nil {
					relay.mu.Unlock()
					continue
				}
				relay.release(prior)
			}
			pair := &pairing{session: next, slot: cmd.Slot, expiry: s.now().Add(2 * time.Minute), token: hex.EncodeToString(randomBytes())}
			relay.pairs[pair.token] = pair
			next.slots[cmd.Slot] = pair
			relay.mu.Unlock()
			next.send(controllerMessage{Type: "reserved", Slot: cmd.Slot, URL: grant.base + CompanionPairPrefix + pair.token})
		case "revoke":
			if prior != nil {
				relay.release(prior)
			}
			next.send(controllerMessage{Type: "left", Slot: cmd.Slot})
			relay.mu.Unlock()
		default:
			relay.mu.Unlock()
		}
	}
}

func (relay *controllerRelay) release(p *pairing) {
	delete(relay.pairs, p.token)
	delete(p.session.slots, p.slot)
	if p.phone != nil {
		_ = p.phone.Close()
	}
}

func (s *Service) serveCompanionPair(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")

	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token, name, hasSlash := strings.Cut(strings.TrimPrefix(r.URL.Path, CompanionPairPrefix), "/")
	relay := &s.controllers
	relay.mu.Lock()
	pair := relay.pairs[token]
	available := pair != nil && (pair.phone != nil && name != "socket" || pair.phone == nil && s.now().Before(pair.expiry))
	relay.mu.Unlock()
	if !available {
		http.NotFound(w, r)
		return
	}
	grant, access, ok := s.authorize(r.Context(), pair.session.token)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !hasSlash {
		http.Redirect(w, r, grant.base+CompanionPairPrefix+token+"/", http.StatusTemporaryRedirect)
		return
	}
	source := grant.base + CompanionPairPrefix + token + "/"
	socketSource := "ws" + strings.TrimPrefix(source, "http")
	h.Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; script-src "+source+"; style-src "+source+"; connect-src "+socketSource+"; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	if name == "socket" {
		s.controllerPhone(w, r, pair)
		return
	}
	mime := "text/html; charset=utf-8"
	switch name {
	case "":
		name = "index.html"
	case "pad.js":
		mime = "text/javascript; charset=utf-8"
	case "pad.css":
		mime = "text/css; charset=utf-8"
	default:
		http.NotFound(w, r)
		return
	}
	asset, err := s.Open(r.Context(), access, grant.plan, "pad/"+name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer asset.Reader.Close()
	h.Set("Content-Type", mime)
	http.ServeContent(w, r, name, time.Time{}, asset.Reader)
}

func (s *Service) controllerPhone(w http.ResponseWriter, r *http.Request, p *pairing) {
	relay := &s.controllers
	origin := r.Header.Get("Origin")
	if origin != "null" {
		http.NotFound(w, r)
		return
	}
	relay.mu.Lock()
	if relay.pairs[p.token] != p || p.phone != nil || !s.now().Before(p.expiry) {
		relay.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	socket, err := controllerUpgrade(w, r, origin)
	if err != nil {
		relay.mu.Unlock()
		return
	}
	p.phone = socket
	p.session.send(controllerMessage{Type: "joined", Slot: p.slot})
	relay.mu.Unlock()
	defer socket.Close()
	defer func() {
		relay.mu.Lock()
		current := p.session.slots[p.slot] == p
		if current {
			relay.release(p)
		}
		if current {
			p.session.send(controllerMessage{Type: "left", Slot: p.slot})
		}
		relay.mu.Unlock()
	}()
	_ = socket.SetWriteDeadline(time.Now().Add(3 * time.Second))
	controller := p.session.grant.plan.Controller
	joined := controllerMessage{Type: "joined", Slot: p.slot, Controller: controller}
	if companion := p.session.grant.plan.Companion; companion != nil {
		joined.Controller = nil
		joined.Configuration = companion.Configuration
	}
	if socket.WriteJSON(joined) != nil {
		return
	}
	_ = socket.SetReadDeadline(p.session.grant.expiry)
	var seq int64
	for {
		_, body, err := socket.ReadMessage()
		if err != nil {
			return
		}
		var input controllerMessage
		if json.Unmarshal(body, &input) != nil || input.Seq <= seq || input.Seq > 9007199254740991 {
			continue
		}
		seq = input.Seq
		switch input.Type {
		case "button":
			if input.Down == nil || !slices.Contains(controller.Buttons, input.Button) {
				continue
			}
			input = controllerMessage{Type: "button", Slot: p.slot, Seq: seq, Button: input.Button, Down: input.Down}
		case "axis":
			if !controller.Analog || input.Value == nil || *input.Value < -1 || *input.Value > 1 || !slices.Contains([]string{"lx", "ly", "rx", "ry"}, input.Axis) {
				continue
			}
			input = controllerMessage{Type: "axis", Slot: p.slot, Seq: seq, Axis: input.Axis, Value: input.Value}
		default:
			continue
		}
		relay.mu.Lock()
		active := p.session.slots[p.slot] == p
		if active {
			// Serialize delivery with revoke and disconnect so a stale input cannot
			// arrive after the slot's release event.
			p.session.send(input)
		}
		relay.mu.Unlock()
		if !active {
			return
		}
	}
}
