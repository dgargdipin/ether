package startup

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
)

const databaseUnavailableMessage = "Ether can't reach its database. Ether will keep trying."

// DatabaseOutage tracks the current period of database connectivity. The
// monitor cancels requests still waiting for their first response on loss of
// connectivity. Already-started responses keep their original lifetime.
type DatabaseOutage struct {
	online atomic.Pointer[databaseOnline]
}

type databaseOnline struct {
	context.Context
	cancel context.CancelFunc
}

func NewDatabaseOutage() *DatabaseOutage {
	d := &DatabaseOutage{}
	d.SetReachable(true)
	return d
}

// SetReachable is called by the single database monitor.
func (d *DatabaseOutage) SetReachable(reachable bool) {
	if reachable {
		if d.online.Load() == nil {
			ctx, cancel := context.WithCancel(context.Background())
			d.online.Store(&databaseOnline{Context: ctx, cancel: cancel})
		}
	} else if prior := d.online.Swap(nil); prior != nil {
		prior.cancel()
	}
}

func (d *DatabaseOutage) Down() bool {
	return d != nil && d.online.Load() == nil
}

func (d *DatabaseOutage) Serve(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if d == nil {
		next.ServeHTTP(w, r)
		return
	}
	consoleAPI := strings.HasPrefix(r.URL.Path, "/ether/api/")
	online := d.online.Load()
	if online == nil {
		writeDatabaseUnavailable(w, consoleAPI)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(online, cancel)
	defer cancel()
	defer stop()

	response := &databaseResponse{ResponseWriter: w, online: online, stop: stop, consoleAPI: consoleAPI}
	next.ServeHTTP(response, r.WithContext(ctx))
	if !response.started && online.Err() != nil {
		response.WriteHeader(http.StatusServiceUnavailable)
	}
}

func writeDatabaseUnavailable(w http.ResponseWriter, consoleAPI bool) {
	w.Header().Set("Retry-After", "2")
	w.Header().Set("Cache-Control", "no-store")
	if consoleAPI {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
			"code": "starting", "message": databaseUnavailableMessage, "phase": string(PhaseWaitingDatabase),
		}})
		return
	}
	http.Error(w, databaseUnavailableMessage, http.StatusServiceUnavailable)
}

type databaseResponse struct {
	http.ResponseWriter
	online     *databaseOnline
	stop       func() bool
	started    bool
	rejected   bool
	consoleAPI bool
}

func (w *databaseResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *databaseResponse) WriteHeader(code int) {
	if w.started {
		return
	}
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols && w.online.Err() == nil {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.started = true
	w.stop()
	if w.online.Err() != nil {
		w.rejected = true
		clear(w.Header())
		writeDatabaseUnavailable(w.ResponseWriter, w.consoleAPI)
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *databaseResponse) Write(p []byte) (int, error) {
	if !w.started {
		w.WriteHeader(http.StatusOK)
	}
	if w.rejected {
		return 0, context.Canceled
	}
	return w.ResponseWriter.Write(p)
}

func (w *databaseResponse) Flush() {
	_ = w.FlushError()
}

func (w *databaseResponse) FlushError() error {
	if !w.started {
		w.WriteHeader(http.StatusOK)
	}
	if w.rejected {
		return context.Canceled
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *databaseResponse) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.stop()
	if w.online.Err() != nil {
		return nil, nil, context.Canceled
	}
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	w.started = err == nil
	return conn, rw, err
}
