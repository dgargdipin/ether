package app

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/auditlog"
)

// auditLog returns the audit log store, or nil before the database is open.
func (a *App) auditLog() *auditlog.Store {
	if a == nil || a.db == nil {
		return nil
	}
	a.auditlogOnce.Do(func() { a.auditlog = auditlog.NewStore(a.db) })
	return a.auditlog
}

// wireAuditLog stores this node's notable events in the audit log. Events relayed
// from other cluster nodes are left to the node that raised them, so each
// lands once in the shared database.
func (a *App) wireAuditLog() {
	store := a.auditLog()
	if store == nil {
		return
	}
	store.StartSettling(a.settled)
	a.closers = append(a.closers, store.Close)
	if a.eventBus == nil {
		return
	}
	var self string
	if a.cluster != nil {
		self = a.cluster.Self().ID
	}
	a.closers = append(a.closers, auditlog.Watch(a.eventBus, a.eventRegistry, store, auditlog.WatchOptions{
		LocalNode:  self,
		ViewerName: a.auditlogViewerName,
	}))
}

func (a *App) auditlogViewerName(ctx context.Context, id int64) string {
	if a.users == nil {
		return ""
	}
	user, err := a.users.User(ctx, id)
	if err != nil || user == nil {
		return ""
	}
	if name := strings.TrimSpace(user.Title); name != "" {
		return name
	}
	return strings.TrimSpace(user.Username)
}
