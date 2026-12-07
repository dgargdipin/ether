package collections

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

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

// SyncArrDownloadClients identifies clients by their per-installation name
// and implementation. A similarly named owner-created client is untouched.
func SyncArrDownloadClients(ctx context.Context, row config.ArrIntegration, managed []ArrDownloadClient, ids *[2]int, enabled bool, useUsenet bool) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	const maxResponse = arrDownloadResponseLimit
	endpoint := row.URL + "/api/v3/downloadclient"
	existing, err := listArrDownloadClients(ctx, row)
	if err != nil {
		return err
	}
	var errs []error
	for i, want := range managed {
		want.ID, err = arrDownloadClientID(existing, want, ids[i])
		if err != nil {
			return err
		}
		ids[i] = want.ID
		foundURL := endpoint + "/" + strconv.Itoa(want.ID)
		if !enabled || want.Implementation == "Sabnzbd" && !useUsenet {
			if want.ID != 0 {
				_, err := arrRequest(ctx, row, http.MethodDelete, foundURL, nil, maxResponse)
				errs = append(errs, err)
				if err == nil {
					ids[i] = 0
				}
			}
			continue
		}

		method, target := http.MethodPost, endpoint
		if want.ID != 0 {
			method, target = http.MethodPut, foundURL
		}
		data, err := arrRequest(ctx, row, method, target, want, maxResponse)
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

// TestArrDownloadClients makes the arr connect back to Ether before registration.
// Servarr validates name uniqueness even for tests. Include the existing ID
// when testing an update to a client we already registered.
func TestArrDownloadClients(ctx context.Context, row config.ArrIntegration, clients []ArrDownloadClient, useUsenet bool) error {
	existing, err := listArrDownloadClients(ctx, row)
	if err != nil {
		return err
	}
	for _, client := range clients {
		if client.Implementation == "Sabnzbd" && !useUsenet {
			continue
		}
		client.ID, err = arrDownloadClientID(existing, client, 0)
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
	var existing []ArrDownloadClient
	if err := json.Unmarshal(data, &existing); err != nil || existing == nil {
		return nil, errors.New("Invalid download client list")
	}
	return existing, nil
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
	if found.Name == want.Name {
		return true
	}
	if id <= 0 || found.ID != id {
		return false
	}
	for _, actual := range found.Fields {
		if actual.Name != "urlBase" {
			continue
		}
		for _, expected := range want.Fields {
			if expected.Name == "urlBase" {
				return actual.Value == expected.Value
			}
		}
	}
	return false
}
