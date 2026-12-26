package app

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
)

type arrDeleteRegistrations struct {
	webhookSecret, webhookURL, callback string
	webhookID                           int
	downloadSecret, downloadURL         string
	downloadIDs                         [2]int
}

// Remove the local registrations with the settings change and keep the
// ownership information in memory for this request's remote removals.
func (r *arrDeleteRegistrations) take(ctx context.Context, tx *sql.Tx, id string) error {
	err := tx.QueryRowContext(ctx, `DELETE FROM arr_webhooks WHERE connection_id=?
		RETURNING secret,arr_url,callback,notification_id`, id).
		Scan(&r.webhookSecret, &r.webhookURL, &r.callback, &r.webhookID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	err = tx.QueryRowContext(ctx, `DELETE FROM arr_download_connections WHERE connection_id=?
		RETURNING secret,target,torrent_client,usenet_client`, id).
		Scan(&r.downloadSecret, &r.downloadURL, &r.downloadIDs[0], &r.downloadIDs[1])
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

type arrDeleteResult struct {
	Webhook        string `json:"webhook"`
	DownloadClient string `json:"downloadClient"`
}

func (a *App) cleanDeletedArr(ctx context.Context, deleted config.ArrIntegration, registrations arrDeleteRegistrations) arrDeleteResult {
	const (
		done          = "done"
		manual        = "manual"
		notConfigured = "not_configured"
		stepTimeout   = 4 * time.Second
	)
	ctx = context.WithoutCancel(ctx)
	result := arrDeleteResult{Webhook: notConfigured, DownloadClient: notConfigured}
	if registrations.webhookSecret != "" {
		// A changed address may point at a different server. Never send
		// current credentials to the saved address of an older registration.
		result.Webhook = manual
		if registrations.webhookURL == deleted.URL {
			step, cancel := context.WithTimeout(ctx, stepTimeout)
			err := collections.RemoveArrWebhook(step, deleted, registrations.callback, registrations.webhookSecret, registrations.webhookID)
			cancel()
			if err == nil {
				result.Webhook = done
			}
		}
	}
	if a.arrDownloads != nil && registrations.downloadSecret != "" && registrations.downloadURL != "" {
		result.DownloadClient = manual
		if registrations.downloadURL == deleted.URL {
			step, cancel := context.WithTimeout(ctx, stepTimeout)
			clients := arrDownloadDefinitions(deleted, registrations.downloadSecret)
			err := collections.SyncArrDownloadClients(step, deleted, clients, &registrations.downloadIDs, false, false, nil)
			cancel()
			if err == nil {
				result.DownloadClient = done
			}
		}
	}
	return result
}
