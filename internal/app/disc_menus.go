package app

import (
	"context"
	"os/exec"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/bdj"
	bdjstream "github.com/braedonsaunders/ether/internal/disc/bdj/stream"
	"github.com/braedonsaunders/ether/internal/disc/dvd"
	"github.com/braedonsaunders/ether/internal/disc/hdmv"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func (a *App) discSessionFactory() func(context.Context) frontend.DiscMenuSessions {
	opts := disc.ServiceOptions{Factories: a.discFactories(), Enabled: a.discMenusEnabled, Logger: a.log}
	return func(ctx context.Context) frontend.DiscMenuSessions {
		return disc.NewService(ctx, opts)
	}
}

func (a *App) discFactories() map[disc.DiscFormat]disc.Factory {
	factories := map[disc.DiscFormat]disc.Factory{
		disc.DVD:  dvd.NewEngine,
		disc.HDMV: hdmv.New,
	}
	if a.bdjRuntime == nil {
		manager, err := bdj.NewBundleManager(bdj.BundleOptions{
			DataDir: a.opts.DataDir,
			Enabled: func() bool { return a.cfg.Read().DiscMenus.Java },
			SetEnabled: func(enabled bool) error {
				return a.cfg.Update(func(c *config.Config) error { c.DiscMenus.Java = enabled; return nil })
			},
			PolicyAllowed: func() bool {
				p := a.cfg.OperatorPolicy()
				return p.Allows(operatorpolicy.DiscMenus) && p.Allows(operatorpolicy.DiscMenusJava)
			},
			HTTPClient: egress.Client(egress.CapDirect, 0),
		})
		if err != nil {
			a.log.Error("BD-J runtime manifest", "err", err)
		} else {
			a.bdjRuntime = manager
			a.closers = append(a.closers, manager.Close)
		}
	}
	if a.bdjRuntime != nil {
		ffmpeg := ""
		if a.transcoder != nil {
			ffmpeg, _ = exec.LookPath(a.transcoder.FFmpegPath())
		}
		factories[disc.BDJ] = func() disc.Engine {
			if !a.cfg.OperatorPolicy().Allows(operatorpolicy.DiscMenusJava) {
				return nil
			}
			// An operator-provided runtime is a locked-on override of the owner setting.
			if !a.cfg.Read().DiscMenus.Java && a.bdjRuntime.Status().LockReason != "host" {
				return nil
			}
			return &bdjEngine{manager: a.bdjRuntime, ffmpeg: ffmpeg}
		}
	}
	return factories
}

func (a *App) discMenusEnabled() bool {
	return a.cfg.Read().DiscMenus.On() && a.cfg.OperatorPolicy().Allows(operatorpolicy.DiscMenus)
}

type bdjEngine struct {
	manager *bdj.BundleManager
	ffmpeg  string
	engine  disc.Engine
}

var _ disc.Advancer = (*bdjEngine)(nil)

func (e *bdjEngine) DiscMenuAvailable() bool {
	bundle, _ := e.manager.Bundle()
	return e.ffmpeg != "" && bundle != "" && (bdj.Config{Bundle: bundle}).Available()
}

func (e *bdjEngine) Start(ctx context.Context, d disc.Disc) (disc.DiscState, error) {
	if e.ffmpeg == "" {
		return disc.DiscState{Mode: disc.Ended, Reason: "play-main-feature", Message: "Java menus are unavailable because video conversion is unavailable"}, nil
	}
	bundle, message := e.manager.Bundle()
	if bundle == "" {
		return disc.DiscState{Mode: disc.Ended, Reason: "play-main-feature", Message: message}, nil
	}
	cfg := bdj.Config{Bundle: bundle}
	if !cfg.Available() {
		return disc.DiscState{Mode: disc.Ended, Reason: "play-main-feature", Message: "Java menus are unavailable on this server"}, nil
	}
	e.engine = e.manager.Manage(bdjstream.NewEngine(bdj.Factory(cfg), bdjstream.WithFFmpegPath(e.ffmpeg)))
	return e.engine.Start(ctx, d)
}

func (e *bdjEngine) Input(ctx context.Context, in disc.DiscInput) (disc.DiscState, error) {
	if e.engine == nil {
		return disc.DiscState{Mode: disc.Ended, Reason: "play-main-feature", Message: "Java menus are off on this server"}, nil
	}
	return e.engine.Input(ctx, in)
}

func (e *bdjEngine) Advance(ctx context.Context) (disc.DiscState, error) {
	if engine, ok := e.engine.(disc.Advancer); ok {
		return engine.Advance(ctx)
	}
	return disc.DiscState{}, nil
}

func (e *bdjEngine) Close() error {
	if e.engine == nil {
		return nil
	}
	return e.engine.Close()
}
