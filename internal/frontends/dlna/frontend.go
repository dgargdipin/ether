// Package dlna presents a LAN-only UPnP MediaServer.
package dlna

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

type Frontend struct{ MachineID string }

func (Frontend) Describe() frontend.Descriptor {
	return frontend.Descriptor{ID: "dlna", Auth: "none_lan", Name: "DLNA", Version: "1.0", Clients: []string{"DLNA MediaServer"}, SettingsSchema: frontend.DLNASchema()}
}
func (f Frontend) ValidateSettings(settings frontend.Settings) error {
	for key, value := range settings {
		switch key {
		case "viewerId":
			if id, ok := value.(float64); !ok || math.IsNaN(id) || math.IsInf(id, 0) || id <= 0 || id > 9007199254740991 || id != math.Trunc(id) {
				return errors.New("invalid viewer")
			}
		case "discovery":
			if _, ok := value.(bool); !ok {
				return errors.New("invalid discovery setting")
			}
		default:
			return errors.New("unknown DLNA setting")
		}
	}
	return nil
}
func (f Frontend) Mount(_ context.Context, host frontend.Host) (frontend.Instance, error) {
	if f.MachineID == "" || host.LANViewer == nil || host.Experience == nil || host.Sessions == nil {
		return nil, errors.New("dlna requires LAN viewer and host services")
	}
	sum := sha256.Sum256([]byte("ether:dlna:" + f.MachineID))
	i := &instance{host: host, id: hex.EncodeToString(sum[:16])}
	if err := i.registerRoutes(); err != nil {
		return nil, err
	}
	i.ssdp = &ssdp{host: host, id: i.id}
	return i, nil
}

// RegisteredRoutes enumerates the same routes mounted at runtime.
func RegisteredRoutes() ([]route.Route, error) {
	i := &instance{}
	if err := i.registerRoutes(); err != nil {
		return nil, err
	}
	return i.router.Routes(), nil
}

func (i *instance) registerRoutes() error {
	i.router = &route.Router{}
	if i.host.LANViewer != nil {
		i.router.SetMiddleware(func(_ route.Route, next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				viewer, err := i.host.LANViewer(r.Context(), r)
				if err != nil || viewer == nil {
					http.Error(w, "Forbidden", http.StatusForbidden)
					return
				}
				if i.host.ClientSeen != nil && i.host.ClientIP != nil {
					if peer, ok := i.host.ClientIP(r); ok {
						if device := frontend.LANDevice(peer); device.ID != "" {
							i.host.ClientSeen(device.ID)
						}
					}
				}
				r = r.WithContext(context.WithValue(r.Context(), viewerKey{}, viewer))
				next.ServeHTTP(w, r)
			})
		})
	}
	for _, item := range []struct {
		method, path string
		handler      http.HandlerFunc
	}{
		{http.MethodGet, "/description.xml", i.description},
		{http.MethodGet, "/sessions/lazy/{tail...}", i.serveLAN},
		{http.MethodHead, "/sessions/lazy/{tail...}", i.serveLAN},
		{http.MethodGet, "/images/{id}", i.serveImage},
		{http.MethodHead, "/images/{id}", i.serveImage},
	} {
		if err := i.router.Handle(item.method, item.path, item.handler); err != nil {
			return err
		}
	}
	for _, svc := range services {
		if err := i.router.Handle(http.MethodGet, svc.path()+"/description.xml", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeService(w, svc.description())
		})); err != nil {
			return err
		}
		if err := i.router.Handle(http.MethodPost, svc.path()+"/control", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			svc.control(i, w, r)
		})); err != nil {
			return err
		}
	}
	return nil
}

func (i *instance) serveLAN(w http.ResponseWriter, r *http.Request) {
	mediasafety.SetHeaders(w)
	if i.host.LANStreams == nil {
		http.NotFound(w, r)
		return
	}
	i.host.LANStreams.ServeHTTP(w, r)
}

type instance struct {
	host      frontend.Host
	id        string
	router    *route.Router
	ssdp      *ssdp
	updateMu  sync.Mutex
	freshness frontend.PageFreshness
	updateID  uint32
}

func (i *instance) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/dlna/") {
			r = r.Clone(r.Context())
			u := *r.URL
			u.Path = strings.TrimPrefix(u.Path, "/dlna")
			r.URL = &u
		}
		i.router.ServeHTTP(w, r)
	})
}
func (Frontend) ReservedPaths() []string { return []string{"/dlna"} }

func (*instance) Listeners() []frontend.ListenerSpec {
	return frontend.SharedListenerSpecs(Frontend{}.ReservedPaths())
}
func (i *instance) Discovery() []frontend.Announcer { return []frontend.Announcer{i.ssdp} }
func (i *instance) Status(context.Context) frontend.Status {
	return frontend.Status{TargetVersion: "UPnP AV 1.0", Conformance: "partial", Warnings: i.ssdp.warnings()}
}
func (*instance) Close(context.Context) error { return nil }
func (i *instance) Routes() []route.Route     { return i.router.Routes() }
