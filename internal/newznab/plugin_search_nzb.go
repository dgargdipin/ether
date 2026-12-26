package newznab

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/vault"
)

const (
	PluginSearchNZBRoutePrefix      = "plugin-nzb:route:"
	pluginSearchNZBStoredPrefix     = "plugin-nzb:stored:"
	pluginSearchNZBSeal             = "plugin-search-nzb/v1"
	MaxPluginSearchNZBBytes         = 8 << 20
	MaxPluginSearchNZBDownloadBytes = defaultMaxNZBBytes
	MaxPluginSearchNZBPasswordBytes = 4096
)

func isPluginSearchNZB(r core.Release) bool {
	return strings.HasPrefix(r.GUID, PluginSearchNZBRoutePrefix) || strings.HasPrefix(r.GUID, pluginSearchNZBStoredPrefix)
}

func (c *Client) pluginSearchNZBIdentity(r core.Release) string {
	if c.Config().IsAddon() && isPluginSearchNZB(r) {
		return r.GUID
	}
	return ""
}

// RegisterPluginSearchNZB seals the route ID and password before a search
// result can enter a cache, a ticket or another plugin's search results.
func (m *Manager) RegisterPluginSearchNZB(ctx context.Context, plugin, id, password string) (string, error) {
	if m.opts.Vault == nil {
		return "", errPluginNZB
	}
	ref := m.savePluginRefs(ctx, []pluginRefDescriptor{{pluginSearchNZBSeal, pluginNZBReference{
		IndexerID: plugin, ID: id, Password: password,
	}}}, true)[0]
	if ref == "" {
		return "", errPluginNZB
	}
	return PluginSearchNZBRoutePrefix + ref, nil
}

// PluginSearchNZBRoute opens a route descriptor for its originating plugin.
func (m *Manager) PluginSearchNZBRoute(ctx context.Context, plugin, guid string) (id, password string, err error) {
	ref, ok := strings.CutPrefix(guid, PluginSearchNZBRoutePrefix)
	if !ok || ref == "" {
		return "", "", errPluginNZB
	}
	stored, err := m.openPluginRef(ctx, pluginSearchNZBSeal, ref)
	if err != nil || stored.IndexerID != plugin || stored.ID == "" {
		return "", "", errPluginNZB
	}
	return stored.ID, stored.Password, nil
}

// StorePluginSearchNZB records inline XML or aliases an existing permanent
// vault reference to the source indexer's release ID.
func (m *Manager) StorePluginSearchNZB(ctx context.Context, indexer string, rel core.Release, xml, ref, password string) (core.Release, error) {
	if m.opts.Vault == nil {
		return core.Release{}, errPluginNZB
	}
	body := []byte(xml)
	if ref != "" {
		stored, err := m.openPluginRef(ctx, pluginNZBSeal, strings.TrimPrefix(ref, core.PluginNZBRefPrefix))
		if err != nil || stored.Key == "" {
			return core.Release{}, errPluginNZB
		}
		defer vault.Hold(m.opts.Vault, string(stored.Key))()
		body, err = m.readPluginNZBReference(ctx, stored.Key)
		if err != nil {
			return core.Release{}, err
		}
	}
	body, doc, err := preparePluginSearchNZB(body, password, MaxPluginSearchNZBBytes)
	if err != nil {
		return core.Release{}, err
	}
	rel.ContentID = string(vault.ContentKey(doc))
	archivePassword := strings.TrimSpace(password)
	if archivePassword == "" {
		archivePassword = doc.Password()
	}
	// The content key ignores the archive password and release metadata.
	// Use a keyed identity so distinct inline offers get separate records
	// without publishing a digest that can be used to guess the password.
	label := fmt.Sprintf("plugin-search-inline/v1:%q:%q:%q:%q:%d:%d:%q",
		indexer, rel.ContentID, ref, rel.Name, rel.Size, rel.Category, archivePassword)
	var identity []byte
	if keys, ok := m.opts.PluginReferences.(interface{ DerivedKey(string) []byte }); ok {
		identity = keys.DerivedKey(label)
	} else if archivePassword != "" {
		var random [sha256.Size]byte
		if _, err := rand.Read(random[:]); err != nil {
			return core.Release{}, err
		}
		identity = random[:]
	} else {
		hash := sha256.Sum256([]byte(label))
		identity = hash[:]
	}
	rel.GUID = pluginSearchNZBStoredPrefix + rel.ContentID + ":" + hex.EncodeToString(identity)
	rel.IndexerID = indexer
	rel.ID = releaseID(indexer, rel.GUID, "")
	rel.Password = rel.Password || archivePassword != ""
	rel.ExecutablePayload = doc.HasExecutablePayload()
	if rel.ExecutablePayload {
		return rel, nil // preserve the rejected search row without storing a payload
	}
	_, err = m.opts.Vault.Put(ctx, vault.PutRequest{Release: rel, Private: true, NZB: body, PluginNZBID: rel.GUID})
	return rel, err
}

// PreparePluginSearchNZB validates a route response and embeds its password
// before the indexer client stores the XML in the vault.
func PreparePluginSearchNZB(body []byte, password string) ([]byte, error) {
	return preparePluginRouteNZB(body, password, MaxPluginSearchNZBBytes)
}

// PreparePluginSearchNZBDownload validates a URL-supplied NZB at the indexer limit.
func PreparePluginSearchNZBDownload(body []byte, password string) ([]byte, error) {
	body, _, ok, err := unwrapNZB(body, MaxPluginSearchNZBDownloadBytes)
	if err != nil || !ok {
		return nil, errPluginNZB
	}
	return preparePluginRouteNZB(body, password, MaxPluginSearchNZBDownloadBytes)
}

func preparePluginRouteNZB(body []byte, password string, maxBytes int) ([]byte, error) {
	body, doc, err := preparePluginSearchNZB(body, password, maxBytes)
	if err == nil && doc.HasExecutablePayload() {
		return nil, core.ErrNotMediaFile
	}
	return body, err
}

func preparePluginSearchNZB(body []byte, password string, maxBytes int) ([]byte, *nzb.NZB, error) {
	if len(body) > maxBytes || len(password) > MaxPluginSearchNZBPasswordBytes {
		return nil, nil, errPluginNZB
	}
	doc, err := nzb.Parse(body)
	if err != nil {
		return nil, nil, errPluginNZB
	}
	if password = strings.TrimSpace(password); password != "" && password != doc.Password() {
		var ok bool
		body, ok = doc.SubsetMeta(func(*nzb.File) bool { return true }, map[string]string{"password": password})
		if !ok || len(body) > maxBytes {
			return nil, nil, errPluginNZB
		}
	}
	return body, doc, nil
}
