package collections

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/arrdownload"

	"github.com/braedonsaunders/ether/internal/config"
)

type ArrDownloadField struct {
	Name  string `json:"name"`
	Value any    `json:"value"`
}

type ArrDownloadClient struct {
	ID                       int                `json:"id,omitempty"`
	Name                     string             `json:"name"`
	Implementation           string             `json:"implementation"`
	ConfigContract           string             `json:"configContract"`
	Priority                 int                `json:"priority"`
	Enable                   bool               `json:"enable"`
	RemoveCompletedDownloads bool               `json:"removeCompletedDownloads"`
	RemoveFailedDownloads    bool               `json:"removeFailedDownloads"`
	Fields                   []ArrDownloadField `json:"fields"`
}

// SyncArrDownloadClients reconciles clients whose route and saved ID or
// per-connection name identify them as belonging to this Ether.
func SyncArrDownloadClients(ctx context.Context, row config.ArrIntegration, managed []ArrDownloadClient, ids *[2]int, enabled bool, useUsenet bool, retired []ArrDownloadClient) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	endpoint := row.URL + "/api/v3/downloadclient"
	existing, err := listArrDownloadClients(ctx, row)
	if err != nil {
		return err
	}
	var errs []error
	for _, want := range retired {
		errs = append(errs, removeArrDownloadClients(ctx, row, existing, want, want.ID))
	}
	for i, want := range managed {
		if !enabled || want.Implementation == "Sabnzbd" && !useUsenet {
			err := removeArrDownloadClients(ctx, row, existing, want, ids[i])
			errs = append(errs, err)
			if err == nil {
				ids[i] = 0
			}
			continue
		}

		want.ID, err = arrDownloadClientID(existing, want, ids[i])
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		ids[i] = want.ID
		method, target := http.MethodPost, endpoint
		if want.ID != 0 {
			method, target = http.MethodPut, endpoint+"/"+strconv.Itoa(want.ID)
		}
		data, err := arrRequest(ctx, row, method, target, want, arrDownloadResponseLimit)
		if err == nil && want.ID == 0 {
			var created ArrDownloadClient
			if json.Unmarshal(data, &created) != nil || created.ID <= 0 {
				err = errors.New("The arr did not return the registered download client ID")
			} else {
				ids[i] = created.ID
			}
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func removeArrDownloadClients(ctx context.Context, row config.ArrIntegration, existing []ArrDownloadClient, want ArrDownloadClient, trackedID int) error {
	var errs []error
	for _, found := range existing {
		if found.ID <= 0 || !ownsArrDownloadClient(found, want, trackedID) {
			continue
		}
		endpoint := row.URL + "/api/v3/downloadclient/" + strconv.Itoa(found.ID)
		if _, err := arrRequest(ctx, row, http.MethodDelete, endpoint, nil, arrDownloadResponseLimit); !ArrNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// TestArrDownloadClients makes the arr connect back to Ether before registration.
// Servarr validates name uniqueness even for tests. Include the existing ID
// when testing an update to a client we already registered.
func TestArrDownloadClients(ctx context.Context, row config.ArrIntegration, clients []ArrDownloadClient, useUsenet bool, trackedIDs ...int) error {
	existing, err := listArrDownloadClients(ctx, row)
	if err != nil {
		return err
	}
	for i, client := range clients {
		if client.Implementation == "Sabnzbd" && !useUsenet {
			continue
		}
		trackedID := 0
		if i < len(trackedIDs) {
			trackedID = trackedIDs[i]
		}
		client.ID, err = arrDownloadClientID(existing, client, trackedID)
		if err != nil {
			return err
		}
		if _, err := arrRequest(ctx, row, http.MethodPost, row.URL+"/api/v3/downloadclient/test", client, arrDownloadResponseLimit); err != nil {
			return err
		}
	}
	return nil
}

func listArrDownloadClients(ctx context.Context, row config.ArrIntegration) ([]ArrDownloadClient, error) {
	data, err := arrRequest(ctx, row, http.MethodGet, row.URL+"/api/v3/downloadclient", nil, arrDownloadResponseLimit)
	if err != nil {
		return nil, err
	}
	return decodeArrList[ArrDownloadClient](data, errors.New("Invalid download client list"))
}

func arrDownloadClientID(existing []ArrDownloadClient, want ArrDownloadClient, trackedID int) (int, error) {
	var id int
	for _, found := range existing {
		if !ownsArrDownloadClient(found, want, trackedID) {
			continue
		}
		if id != 0 || found.ID <= 0 {
			return 0, errors.New("The download client name is ambiguous")
		}
		id = found.ID
	}
	return id, nil
}

func ownsArrDownloadClient(found, want ArrDownloadClient, id int) bool {
	if found.Implementation != want.Implementation {
		return false
	}
	foundRoute := arrDownloadRoute(found)
	return foundRoute != "" && foundRoute == arrDownloadRoute(want) &&
		(found.Name == want.Name || id > 0 && found.ID == id)
}

// Match the connection and protocol across changes to a reverse proxy's path.
func arrDownloadRoute(client ArrDownloadClient) string {
	for _, field := range client.Fields {
		if field.Name != "urlBase" {
			continue
		}
		base, _ := field.Value.(string)
		if i := strings.LastIndex(base, arrdownload.Prefix); strings.HasPrefix(base, "/") && i >= 0 {
			return strings.TrimSuffix(base[i+len(arrdownload.Prefix):], "/")
		}
	}
	return ""
}
