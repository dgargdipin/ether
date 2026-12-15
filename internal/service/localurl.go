package service

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
)

// LocalEndpoints describes the actual listeners of one installation.
type LocalEndpoints struct {
	MainURL    string `json:"mainURL"`
	ConsoleURL string `json:"consoleURL"`
}

func marshalLocalEndpoints(endpoints LocalEndpoints) ([]byte, error) {
	if !validLocalURL(endpoints.MainURL) || !validLocalURL(endpoints.ConsoleURL) {
		return nil, fmt.Errorf("invalid local service endpoints")
	}
	return json.Marshal(endpoints)
}

func parseLocalEndpoints(raw []byte) (LocalEndpoints, error) {
	var endpoints LocalEndpoints
	if err := json.Unmarshal(raw, &endpoints); err != nil {
		return LocalEndpoints{}, err
	}
	if !validLocalURL(endpoints.MainURL) || !validLocalURL(endpoints.ConsoleURL) {
		return LocalEndpoints{}, fmt.Errorf("invalid published local service endpoints")
	}
	return endpoints, nil
}

func validLocalURL(base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port > 0 && port <= 65535 && u.Scheme == "http" && u.Hostname() != "" &&
		u.User == nil && u.Path == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}
