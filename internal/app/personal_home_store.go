package app

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("mediabrowser_personal_home", 1, `
CREATE TABLE mediabrowser_personal_home (
  protocol TEXT NOT NULL,
  viewer_id INTEGER NOT NULL,
  config TEXT NOT NULL,
  body TEXT NOT NULL,
  updated_ms INTEGER NOT NULL,
  PRIMARY KEY (protocol, viewer_id, config)
);`)
}

type personalHomeDisk struct{ app *App }

type personalHomeKey struct {
	protocol string
	viewerID int64
	prefix   string
}

type personalHomeWrite struct {
	config, body string
	at           int64
}

func homeDiskKey(protocol string, viewerID int64, config string) personalHomeKey {
	version, _, _ := strings.Cut(config, "\n")
	return personalHomeKey{protocol, viewerID, version + "\n"}
}

func (a *App) personalHomeDisk() personalHomeDisk { return personalHomeDisk{app: a} }

func (p personalHomeDisk) LoadPersonalHome(ctx context.Context, protocol string, viewerID int64, config string) ([]byte, error) {
	if p.app == nil || p.app.db == nil {
		return nil, nil
	}
	if q := p.app.personalHomeWrites; q != nil {
		if pending, ok := q.Pending(homeDiskKey(protocol, viewerID, config)); ok {
			if pending.config == config {
				return []byte(pending.body), nil
			}
			return nil, nil
		}
	}
	var body string
	err := p.app.db.QueryRowContext(ctx, `SELECT body FROM mediabrowser_personal_home WHERE protocol=? AND viewer_id=? AND config=?`, protocol, viewerID, config).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []byte(body), nil
}

func (p personalHomeDisk) SavePersonalHome(ctx context.Context, protocol string, viewerID int64, config string, body []byte) error {
	if p.app == nil || p.app.db == nil {
		return nil
	}
	key := homeDiskKey(protocol, viewerID, config)
	write := personalHomeWrite{config: config, body: string(body), at: time.Now().UnixMilli()}
	if q := p.app.personalHomeWrites; q != nil {
		if !q.Enqueue(key, write) {
			return core.ErrNotAvailable
		}
		return nil
	}
	return p.app.storePersonalHome(ctx, key, write)
}

func (a *App) initPersonalHomeWriter() {
	a.personalHomeWrites = store.NewOutbox(store.OutboxOptions[personalHomeKey, personalHomeWrite]{
		Name: "MediaBrowser personal Home", Logger: a.log, Cap: 2048, Timeout: time.Second,
		MinBackoff: 100 * time.Millisecond, MaxBackoff: 500 * time.Millisecond,
		Apply: a.storePersonalHome,
	})
	a.closers = append(a.closers, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.personalHomeWrites.Close(ctx); err != nil {
			a.log.Warn("personal Home saves still pending at shutdown", "err", err)
		}
	})
}

func (a *App) storePersonalHome(ctx context.Context, key personalHomeKey, write personalHomeWrite) error {
	tx, finish, err := store.BeginJoinedTx(ctx, a.db)
	if err != nil {
		return err
	}
	defer finish()
	if _, err := tx.ExecContext(ctx, `INSERT INTO mediabrowser_personal_home (protocol, viewer_id, config, body, updated_ms)
VALUES (?,?,?,?,?) ON CONFLICT(protocol, viewer_id, config) DO UPDATE SET body=excluded.body, updated_ms=excluded.updated_ms`,
		key.protocol, key.viewerID, write.config, write.body, write.at); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mediabrowser_personal_home
WHERE protocol=? AND viewer_id=? AND substr(config, 1, length(?))=? AND config<>?`,
		key.protocol, key.viewerID, key.prefix, key.prefix, write.config); err != nil {
		return err
	}
	return tx.Commit()
}

func (p personalHomeDisk) PersonalHomeViewers(ctx context.Context) ([]core.User, error) {
	if p.app == nil || p.app.users == nil {
		return nil, nil
	}
	return p.app.users.Users(ctx)
}

func (a *App) refreshPersonalHomes(userID int64) {
	if a == nil || a.frontends == nil || a.frontends.registry == nil || userID == 0 {
		return
	}
	for _, id := range []frontend.Protocol{"jellyfin", "emby"} {
		inst, ok := a.frontends.registry.Instance(id)
		if !ok || inst == nil {
			continue
		}
		warm, ok := inst.(interface{ RefreshPersonalHome(int64) })
		if ok {
			warm.RefreshPersonalHome(userID)
		}
	}
}
