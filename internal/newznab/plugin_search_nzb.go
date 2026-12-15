package newznab

import (
	"context"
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
	MaxPluginSearchNZBPasswordBytes = 4096
)

func isPluginSearchNZB(r core.Release) bool {
	return strings.HasPrefix(r.GUID, PluginSearchNZBRoutePrefix) || strings.HasPrefix(r.GUID, pluginSearchNZBStoredPrefix)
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
		body, err = m.FetchNZB(ctx, core.Release{IndexerID: vault.IndexerID, GUID: "vault:" + string(stored.Key)})
		if err != nil {
			return core.Release{}, err
		}
	}
	body, doc, err := preparePluginSearchNZB(body, password)
	if err != nil {
		return core.Release{}, err
	}
	rel.ContentID = string(vault.ContentKey(doc))
	rel.GUID = pluginSearchNZBStoredPrefix + rel.ContentID
	rel.IndexerID = indexer
	rel.ID = releaseID(indexer, rel.GUID, "")
	rel.Password = rel.Password || doc.Password() != ""
	_, err = m.opts.Vault.Put(ctx, vault.PutRequest{Release: rel, Private: true, NZB: body})
	return rel, err
}

// PreparePluginSearchNZB validates a route response and embeds its password
// before the indexer client stores the XML in the vault.
func PreparePluginSearchNZB(body []byte, password string) ([]byte, error) {
	body, _, err := preparePluginSearchNZB(body, password)
	return body, err
}

func preparePluginSearchNZB(body []byte, password string) ([]byte, *nzb.NZB, error) {
	if len(body) > MaxPluginSearchNZBBytes || len(password) > MaxPluginSearchNZBPasswordBytes {
		return nil, nil, errPluginNZB
	}
	doc, err := nzb.Parse(body)
	if err != nil {
		return nil, nil, errPluginNZB
	}
	if password = strings.TrimSpace(password); password != "" && password != doc.Password() {
		var ok bool
		body, ok = doc.SubsetMeta(func(*nzb.File) bool { return true }, map[string]string{"password": password})
		if !ok || len(body) > MaxPluginSearchNZBBytes {
			return nil, nil, errPluginNZB
		}
	}
	return body, doc, nil
}
