package clientlaunch

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestControllerRelayScopesInputToAssignedSlot(t *testing.T) {
	s := &Service{
		Check: func(context.Context, int64, string) (Access, error) { return Access{}, nil },
		Open: func(context.Context, Access, Plan, string) (Resource, error) {
			return Resource{Reader: testResource{bytes.NewReader([]byte("<button>Pad</button>"))}}, nil
		},
	}
	server := httptest.NewServer(s)
	defer server.Close()
	plan := Plan{Descriptor: json.RawMessage(`{"url":"{launch}/controllers/socket"}`), Script: "player.mjs",
		PadDir: "assets/pad", Controller: &Controller{Players: 4, Buttons: []string{"A"}, Analog: true},
		Companion: &CompanionSpec{FirstSlot: 2, LastSlot: 4, Dir: "assets/pad", Configuration: json.RawMessage(`{"buttons":["A"]}`)}}
	raw, err := s.Issue(1, "item", "title", plan, server.URL, server.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var reply launchResponse
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	var desc struct{ URL string }
	if err = json.Unmarshal(reply.Payload, &desc); err != nil {
		t.Fatal(err)
	}
	socket := func(target string, origin string) *websocket.Conn {
		t.Helper()
		conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(target, "http"), http.Header{"Origin": []string{origin}})
		if err != nil {
			if resp != nil {
				resp.Body.Close()
			}
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		return conn
	}
	write := func(conn *websocket.Conn, msg string) {
		t.Helper()
		if err := conn.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
			t.Fatal(err)
		}
	}
	read := func(conn *websocket.Conn, typ string) controllerMessage {
		t.Helper()
		var event controllerMessage
		if err := conn.ReadJSON(&event); err != nil {
			t.Fatal(err)
		}
		if event.Type != typ {
			t.Fatalf("got %s, want %s", event.Type, typ)
		}
		return event
	}
	host := socket(desc.URL, "null")
	write(host, `{"type":"reserve","slot":2}`)
	read(host, "reserved")
	write(host, `{"type":"revoke","slot":2}`)
	if event := read(host, "left"); event.Slot != 2 {
		t.Fatal("pending slot was not released")
	}
	write(host, `{"type":"reserve","slot":3}`)
	reserved := read(host, "reserved")
	if reserved.Slot != 3 || !strings.HasPrefix(reserved.URL, server.URL+"/vela/v0/companion/") {
		t.Fatal("invalid reservation")
	}
	resp, err := server.Client().Get(reserved.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || string(body) != "<button>Pad</button>" || !strings.HasSuffix(resp.Request.URL.Path, "/") {
		t.Fatal("pad did not serve at the canonical scope")
	}
	phone := socket(reserved.URL+"/socket", "null")
	if event := read(phone, "joined"); event.Slot != 3 || event.Controller != nil || string(event.Configuration) != `{"buttons":["A"]}` {
		t.Fatal("incorrect phone assignment")
	}
	read(host, "joined")
	write(phone, `{"type":"button","seq":1,"slot":4,"button":"A","down":true,"url":"invalid"}`)
	if event := read(host, "button"); event.Slot != 3 || event.Seq != 1 || event.Down == nil || !*event.Down || event.URL != "" {
		t.Fatal("untrusted fields crossed relay")
	}
	write(phone, `{"type":"button","seq":1,"button":"A","down":false}`)
	write(phone, `{"type":"axis","seq":2,"axis":"lx","value":6}`)
	write(phone, `{"type":"axis","seq":3,"axis":"lx","value":-0.5}`)
	if event := read(host, "axis"); event.Seq != 3 || event.Value == nil || *event.Value != -0.5 {
		t.Fatal("invalid input passed relay")
	}
	write(host, `{"type":"revoke","slot":3}`)
	read(host, "left")
	u, err := url.Parse(reserved.URL)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, u.Path, nil))
	if w.Code != 404 {
		t.Fatal("revoked pair remained active")
	}
}
