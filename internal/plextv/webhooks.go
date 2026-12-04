package plextv

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
)

// WebhookURLs reads the destinations configured on the token's plex.tv account.
func (c *Client) WebhookURLs(ctx context.Context, token string) ([]string, error) {
	resp, err := c.do(ctx, request{
		method: http.MethodGet, path: "/api/v2/user/webhooks", token: token, accept: "application/xml",
	})
	if err != nil {
		return nil, err
	}
	type webhook struct {
		URL string `xml:"url,attr" json:"url"`
	}
	var hooks []webhook
	if bytes.HasPrefix(bytes.TrimSpace(resp.body), []byte("<")) {
		var doc struct {
			XMLName  xml.Name
			Hooks    []webhook `xml:"webhook"`
			PMSHooks []webhook `xml:"Webhook"`
		}
		if err := xml.Unmarshal(resp.body, &doc); err != nil {
			return nil, err
		}
		switch doc.XMLName.Local {
		case "MediaContainer", "webhooks", "Webhooks":
			hooks = append(doc.Hooks, doc.PMSHooks...)
		default:
			return nil, errors.New("plex.tv: unexpected webhook list")
		}
	} else if err := json.Unmarshal(resp.body, &hooks); err != nil || hooks == nil {
		return nil, errors.New("plex.tv: invalid webhook list")
	}

	var urls []string
	seen := make(map[string]bool)
	for _, hook := range hooks {
		u, err := url.Parse(hook.URL)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || seen[hook.URL] {
			continue
		}
		seen[hook.URL] = true
		urls = append(urls, hook.URL)
	}
	return urls, nil
}
