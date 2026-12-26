package app

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/textclip"
)

// keepClientLog stores a log uploaded by a client app with this node's logs.
// The log line describes the upload and never quotes it.
func (a *App) keepClientLog(ctx context.Context, in frontend.ClientLog) (string, error) {
	if a.clientLogs == nil {
		return "", errors.New("client logs unavailable")
	}
	name, err := a.clientLogs.Save(in.Name, in.Body)
	attrs := []any{
		"client", textclip.Runes(in.Client, 64), "version", textclip.Runes(in.Version, 64),
		"viewer", in.Viewer, "bytes", len(in.Body),
	}
	if name == "" {
		a.log.WarnContext(ctx, "Could not keep the log a client sent", append(attrs, "err", err)...)
		return "", err
	}
	if err != nil {
		a.log.WarnContext(ctx, "Could not remove old client logs", "err", err)
	}
	a.log.InfoContext(ctx, "Client sent a log", append(attrs, "file", name)...)
	return name, nil
}
