package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/arrdownload"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/remote"
	"github.com/braedonsaunders/ether/internal/store"
)

func (a *App) downloadConnection(id string) (config.ArrIntegration, bool) {
	cfg := a.cfg.Read()
	for _, row := range cfg.ArrIntegrations {
		if row.ID != id {
			continue
		}
		if row.DownloadClient.CompletedPath == "" {
			row.DownloadClient.CompletedPath = a.defaultArrCompletedFolder()
		}
		return row, true
	}
	return config.ArrIntegration{}, false
}

func (a *App) defaultArrCompletedFolder() string {
	folder := filepath.Join(a.opts.DataDir, "arr-completed")
	if absolute, err := filepath.Abs(folder); err == nil {
		return absolute
	}
	return folder
}

func arrDownloadDefinitions(row config.ArrIntegration, secret string) []collections.ArrDownloadClient {
	// This opaque suffix is stable after a lost response, and identifies the
	// clients Ether owns without exposing any of the submitted credentials.
	markerHash := sha256.Sum256([]byte("arr-download-client/" + secret))
	marker := hex.EncodeToString(markerHash[:8])
	base, err := url.Parse(row.DownloadClient.EtherURL)
	if err != nil {
		base = &url.URL{}
	}
	ssl := base.Scheme == "https"
	port, _ := strconv.Atoi(base.Port())
	if port == 0 {
		port = 80
		if ssl {
			port = 443
		}
	}
	category := "movieCategory"
	if row.Kind == "sonarr" {
		category = "tvCategory"
	}
	makeClient := func(implementation, protocol, route string, credentials ...collections.ArrDownloadField) collections.ArrDownloadClient {
		return collections.ArrDownloadClient{
			Name: "Ether " + protocol + " (" + marker + ")", Implementation: implementation, ConfigContract: implementation + "Settings",
			Priority: 1, Enable: true, RemoveCompletedDownloads: true, RemoveFailedDownloads: true,
			Fields: append([]collections.ArrDownloadField{
				{Name: "host", Value: base.Hostname()}, {Name: "port", Value: port}, {Name: "useSsl", Value: ssl},
				{Name: "urlBase", Value: strings.TrimRight(base.Path, "/") + arrdownload.Prefix + row.ID + "/" + route},
				{Name: category, Value: arrdownload.Category},
			}, credentials...),
		}
	}
	return []collections.ArrDownloadClient{
		makeClient("QBittorrent", "Torrents", "qb", collections.ArrDownloadField{Name: "username", Value: "ether"}, collections.ArrDownloadField{Name: "password", Value: secret}),
		makeClient("Sabnzbd", "Usenet", "sab", collections.ArrDownloadField{Name: "apiKey", Value: secret}),
	}
}

func (a *App) refreshArrDownloadClients(ctx context.Context) {
	if a.arrDownloads == nil {
		return
	}
	a.arrMu.Lock()
	defer a.arrMu.Unlock()
	cfg := a.cfg.Read()
	useUsenet := arrUsesUsenet(cfg)
	for _, row := range cfg.ArrIntegrations {
		effective, ok := a.downloadConnection(row.ID)
		if !ok || ctx.Err() != nil {
			continue
		}
		if err := a.syncArrDownloadClient(ctx, effective, useUsenet, false); err != nil && ctx.Err() == nil {
			a.log.Debug("Arr download client setup", "connection", row.ID, "err", err)
		}
	}
}

func arrUsesUsenet(cfg config.Config) bool {
	for _, provider := range cfg.Usenet.Providers {
		if provider.Enabled && provider.Host != "" {
			return true
		}
	}
	return false
}

func (a *App) syncArrDownloadClient(ctx context.Context, row config.ArrIntegration, useUsenet, removing bool) error {
	if a.arrDownloads == nil {
		return nil
	}
	enabled := row.HandlesDownloads() && !row.Disabled && !removing
	var target, current, etherURL, folderPath, folderState, lastError string
	var lastAttempt int64
	var ids [2]int
	err := a.db.QueryRowContext(ctx, `SELECT target,registration_fingerprint,registration_at,torrent_client,usenet_client,setup_address,setup_path,folder_state,registration_error FROM arr_download_connections WHERE connection_id=?`, row.ID).Scan(&target, &current, &lastAttempt, &ids[0], &ids[1], &etherURL, &folderPath, &folderState, &lastError)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !enabled && errors.Is(err, sql.ErrNoRows) && (!removing || !row.HandlesDownloads()) {
		return nil
	}
	addresses := a.arrDownloadAddresses(row)
	fingerprint := arrRegistrationFingerprint(row, addresses, enabled, useUsenet)
	if !removing && current == fingerprint && lastAttempt != 0 {
		cleanedUp := !enabled && target == "" && ids == [2]int{} && lastError == ""
		if cleanedUp || time.Since(time.Unix(lastAttempt, 0)) < 5*time.Minute {
			return nil
		}
	}
	secret, err := a.arrDownloads.Secret(ctx, row.ID)
	if err != nil {
		return err
	}

	if enabled {
		folderPath, err = probeArrDownloadFolder(ctx, row, folderPath)
		folderState = "visible"
		if err != nil || folderPath == "" {
			folderState = "missing"
		}
		if err == nil {
			// The Arr's test calls back into Ether and should see the confirmed mount.
			if _, writeErr := a.db.ExecContext(ctx, `UPDATE arr_download_connections SET setup_path=?,folder_state=? WHERE connection_id=?`, folderPath, folderState, row.ID); writeErr != nil {
				return writeErr
			}
			var verified string
			verified, err = verifyArrDownloadAddress(ctx, row, secret, addresses, useUsenet && folderState == "visible", ids[:]...)
			if err == nil {
				etherURL = verified
			}
		}
	}
	if err == nil && (!enabled || folderState == "visible") {
		retired, retiredErr := a.retiredArrDownloadClients(ctx, row)
		if retiredErr != nil {
			return retiredErr
		}
		row.DownloadClient.EtherURL = etherURL
		// Record the destination before talking to the Arr. A lost create
		// response can then be reconciled even when the switch was turned off.
		target = row.URL
		if _, writeErr := a.db.ExecContext(ctx, `UPDATE arr_download_connections SET target=? WHERE connection_id=?`, target, row.ID); writeErr != nil {
			return writeErr
		}
		err = collections.SyncArrDownloadClients(ctx, row, arrDownloadDefinitions(row, secret), &ids, enabled, useUsenet, retired)
		if err == nil && !enabled {
			target, folderState = "", ""
		}
	}

	message := ""
	if err != nil {
		message = err.Error()
	}
	storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, writeErr := a.db.ExecContext(storeCtx, `UPDATE arr_download_connections SET target=?,registered=?,registration_error=?,registration_at=?,registration_fingerprint=?,torrent_client=?,usenet_client=?,setup_address=?,setup_path=?,folder_state=? WHERE connection_id=?`,
		target, store.BoolInt(err == nil && enabled && folderState == "visible"), message, time.Now().Unix(), fingerprint, ids[0], ids[1], etherURL, folderPath, folderState, row.ID)
	return errors.Join(err, writeErr)
}

// Keep the registration records after removal. They prove which older clients
// belong to this Ether, even when the old registration never recorded an ID.
func (a *App) retiredArrDownloadClients(ctx context.Context, row config.ArrIntegration) ([]collections.ArrDownloadClient, error) {
	active := map[string]bool{row.ID: true}
	if a.cfg != nil {
		for _, connection := range a.cfg.Read().ArrIntegrations {
			active[connection.ID] = true
		}
	}
	rows, err := a.db.QueryContext(ctx, `SELECT connection_id,secret,target,torrent_client,usenet_client FROM arr_download_connections`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var retired []collections.ArrDownloadClient
	for rows.Next() {
		var id, secret, target string
		var torrentID, usenetID int
		if err := rows.Scan(&id, &secret, &target, &torrentID, &usenetID); err != nil {
			return nil, err
		}
		if active[id] {
			continue
		}
		old := config.ArrIntegration{ID: id, Kind: row.Kind}
		clients := arrDownloadDefinitions(old, secret)
		if target == row.URL {
			clients[0].ID, clients[1].ID = torrentID, usenetID
		}
		retired = append(retired, clients...)
	}
	return retired, rows.Err()
}

func arrRegistrationFingerprint(row config.ArrIntegration, addresses []string, enabled, useUsenet bool) string {
	data, _ := json.Marshal(row)
	data = append(data, byte(store.BoolInt(enabled)), byte(store.BoolInt(useUsenet)))
	sum := sha256.Sum256(append(data, strings.Join(addresses, "\x00")...))
	return hex.EncodeToString(sum[:])
}

func probeArrDownloadFolder(ctx context.Context, row config.ArrIntegration, previous string) (string, error) {
	local := filepath.Join(row.DownloadClient.CompletedPath, row.ID)
	if err := os.MkdirAll(local, 0o750); err != nil {
		return "", errors.New("Ether could not create the completed folder")
	}
	probe, err := os.CreateTemp(local, "ether-folder-check-*.txt")
	if err != nil {
		return "", errors.New("Ether could not check the completed folder")
	}
	defer os.Remove(probe.Name())
	if err := probe.Close(); err != nil {
		return "", errors.New("Ether could not check the completed folder")
	}
	return collections.FindArrCompletedFolder(ctx, row, local, previous, filepath.Base(probe.Name())), nil
}

func (a *App) arrDownloadAddresses(row config.ArrIntegration) []string {
	if row.DownloadClient.EtherURL != "" {
		return []string{row.DownloadClient.EtherURL}
	}
	if a.cfg == nil {
		return nil
	}
	cfg := a.cfg.Read()
	var addresses []string
	add := func(raw string) {
		if base, ok := parseConfiguredURL(raw); ok && !slices.Contains(addresses, base) {
			addresses = append(addresses, base)
		}
	}
	for _, configured := range cfg.Plex.EffectiveCustomURLs() {
		add(configured)
	}
	if published, ok := configuredOrigin(cfg, ""); ok {
		add(published)
	}
	port := cfg.Server.Port
	if front := a.front.Load(); front != nil && front.port != 0 {
		port = front.port
	}
	if port <= 0 {
		return addresses
	}
	portString := strconv.Itoa(port)
	if bind := net.ParseIP(cfg.Server.BindAddress); bind != nil && !bind.IsUnspecified() {
		add("http://" + net.JoinHostPort(bind.String(), portString))
	} else {
		interfaces, _ := remote.LANAddresses(remote.LANOptions{IncludeIPv6: true, IncludeVirtual: true})
		for _, iface := range interfaces {
			add("http://" + net.JoinHostPort(iface.IP.String(), portString))
		}
	}
	if target, err := url.Parse(row.URL); err == nil {
		if ip := net.ParseIP(target.Hostname()); ip.IsLoopback() || target.Hostname() == "localhost" {
			add("http://" + net.JoinHostPort(target.Hostname(), portString))
		}
	}
	return addresses
}

func verifyArrDownloadAddress(ctx context.Context, row config.ArrIntegration, secret string, candidates []string, useUsenet bool, trackedIDs ...int) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	for _, candidate := range candidates {
		if ctx.Err() != nil {
			break
		}
		row.DownloadClient.EtherURL = candidate
		attempt, stop := context.WithTimeout(ctx, 6*time.Second)
		err := collections.TestArrDownloadClients(attempt, row, arrDownloadDefinitions(row, secret), useUsenet, trackedIDs...)
		stop()
		if err == nil {
			return candidate, nil
		}
	}
	return "", errors.New("Radarr or Sonarr could not reach Ether at the available addresses")
}

func (a *App) ResolveArrDownloadSTRM(ctx context.Context, connectionID string, u *url.URL) (core.Release, error) {
	if a.arrDownloads == nil {
		return core.Release{}, core.ErrNotFound
	}
	return a.arrDownloads.ResolveSTRM(ctx, connectionID, u)
}
