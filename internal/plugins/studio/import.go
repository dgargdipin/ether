package studio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

// ErrNotEditable reports a plugin whose code does not live on this server
// (a sidecar on another device).
var ErrNotEditable = errors.New("studio: this plugin runs on another device; its code is not on this server")

// ImportPlugin opens an installed plugin in Studio: its newest draft when
// it has one, otherwise a new draft built from what is installed. A
// Stremio add-on becomes a native plugin that answers the same routes
// through the add-on, so editing it has no limits a native plugin lacks.
func (s *Studio) ImportPlugin(ctx context.Context, pluginID string) (*Project, error) {
	if s.mgr == nil {
		return nil, fmt.Errorf("studio: plugin manager is not configured")
	}
	if p, err := s.importDraft(pluginID); p != nil || err != nil {
		return p, err
	}
	rec, err := s.mgr.Get(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	switch {
	case rec.Manifest.IsStremioOnly():
		files, err := addonProjectFiles(rec)
		if err != nil {
			return nil, err
		}
		return s.createFromFiles(ctx, rec.Name, rec.ID, "addon", rec.ID, files, nil, true)
	case rec.Manifest.RuntimeKind() == "hosted":
		pkg, err := s.mgr.PackageFiles(ctx, rec.ID)
		if err != nil {
			return nil, err
		}
		files := sourceFiles(pkg)
		addonOf := ""
		if rec.Manifest.Ether != nil && rec.Manifest.Ether.Stremio {
			addonOf = rec.ID
		}
		return s.createFromFiles(ctx, rec.Name, rec.ID, templateFor(rec.Manifest, addonOf), addonOf, files, nil, true)
	default:
		return nil, ErrNotEditable
	}
}

func (s *Studio) importDraft(pluginID string) (*Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.draftForPluginLocked(pluginID)
	if p == nil {
		return nil, err
	}
	return cloneProject(p), nil
}

func templateFor(m plugins.Manifest, addonOf string) string {
	switch {
	case addonOf != "":
		return "addon"
	case m.HasCapability(plugins.CapListSource):
		return "list"
	}
	return "plugin"
}

// sourceFiles keeps an installed package's editable text files and restores
// the saved source entry. A legacy bundle stays active unless recompiling a
// conventional source entry produces the same bundle.
func sourceFiles(pkg map[string][]byte) map[string]string {
	var doc map[string]any
	manifest := pkg["manifest.json"]
	dec := json.NewDecoder(bytes.NewReader(manifest))
	dec.UseNumber()
	if json.Valid(manifest) {
		_ = dec.Decode(&doc)
	}
	ether, _ := doc["ether"].(map[string]any)
	rt, _ := ether["runtime"].(map[string]any)
	entry, _ := rt["entry"].(string)
	source, _ := rt[studioSourceEntry].(string)

	out := map[string]string{}
	for name, b := range pkg {
		if !utf8.Valid(b) {
			continue
		}
		if source != "" {
			if name == source || (name != entry && name != entry+".map") {
				out[name] = string(b)
			}
			continue
		}
		if strings.HasSuffix(name, ".map") || strings.HasPrefix(name, "dist/") {
			continue
		}
		switch path.Ext(name) {
		case ".ts", ".tsx", ".js", ".json", ".md", ".svg", ".css", ".html", ".txt":
			out[name] = string(b)
		}
	}
	if entry == "" {
		return out
	}
	if source != "" {
		delete(rt, studioSourceEntry)
		rt["entry"] = source
		out["manifest.json"] = prettyJSON(doc)
		if js, _, _ := wasm.Compile(out, source); len(js) > 0 {
			return out
		}
		rt["entry"] = entry
		out["manifest.json"] = prettyJSON(doc)
	}
	if _, kept := out[entry]; kept {
		return out
	}
	if b, ok := pkg[entry]; ok && utf8.Valid(b) {
		if source == "" {
			for _, src := range []string{"src/plugin.ts", "plugin.ts", "src/index.ts", "index.ts"} {
				if js, _, _ := wasm.Compile(out, src); len(js) > 0 && bytes.Equal(js, b) {
					rt["entry"] = src
					out["manifest.json"] = prettyJSON(doc)
					return out
				}
			}
		}
		out[entry] = string(b)
	}
	return out
}

// createFromFiles stores a draft for pluginID from ready files.
func (s *Studio) createFromFiles(ctx context.Context, name, pluginID, template, addonOf string, files, overrides map[string]string, installed bool) (*Project, error) {
	merged := map[string]string{}
	for k, v := range files {
		merged[k] = v
	}
	for k, v := range overrides {
		merged[k] = v
	}
	comp := s.CompileFiles(merged, "")
	return s.createDraft(ctx, &Project{
		Template: template, Name: name, PluginID: pluginID, AddonOf: addonOf,
		Installed: installed, Files: merged, Diagnostics: comp.Diagnostics,
	})
}

// addonProjectFiles writes the native plugin equivalent of an add-on: its
// own Stremio manifest (types, catalogues, extras, resources, id prefixes)
// with an Ether block that runs code in Ether and answers through the
// add-on, plus code with clear places to change what it returns.
func addonProjectFiles(rec plugins.Record) (map[string]string, error) {
	var doc map[string]any
	if err := json.Unmarshal(rec.ManifestRaw, &doc); err != nil || doc == nil {
		raw, err := json.Marshal(rec.Manifest)
		if err != nil {
			return nil, err
		}
		doc = map[string]any{}
		_ = json.Unmarshal(raw, &doc)
	}
	delete(doc, "ether")
	doc["id"] = rec.ID
	doc["version"] = nextPatch(rec.Version)
	// Roles come from the Stremio fields above (catalogs, resources), so
	// the Ether block only says how the code runs.
	ether := map[string]any{
		"protocol": 1,
		"stremio":  true,
		"runtime":  map[string]any{"kind": "hosted", "entry": "src/plugin.ts"},
		"summary":  "$t:summary",
		"strings":  map[string]any{"en": "i18n/en.json"},
		"author":   map[string]any{"name": "Server owner"},
		"license":  "MIT",
	}
	if prev := rec.Manifest.Ether; prev != nil && prev.Author.Name != "" {
		ether["author"] = map[string]any{"name": prev.Author.Name}
	}
	doc["ether"] = ether
	// A native manifest follows the console's copy rules; the add-on's own
	// text can be long or shouty.
	if d, _ := doc["description"].(string); d != "" {
		doc["description"] = plainCopy(d, 300)
	}

	summary := plainCopy(rec.Manifest.Description, 80)
	if summary == "" {
		summary = plainCopy(rec.Name, 80)
	}
	text := map[string]string{"summary": summary}
	return map[string]string{
		"manifest.json": prettyJSON(doc),
		"i18n/en.json":  prettyJSON(text),
		"src/plugin.ts": addonPluginSource(rec),
	}, nil
}

// plainCopy fits third-party text to the console's copy rules.
func plainCopy(s string, max int) string {
	s = strings.NewReplacer("!", "", "—", ", ", "–", "-").Replace(strings.TrimSpace(s))
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > max {
		r := []rune(s)[:max-3]
		cut := string(r)
		if i := strings.LastIndex(cut, " "); i > max/2 {
			cut = cut[:i]
		}
		s = strings.TrimRight(strings.TrimSpace(cut), ",.;:") + "..."
	}
	if s != "" {
		r := []rune(s)
		r[0] = []rune(strings.ToUpper(string(r[0])))[0]
		s = string(r)
	}
	return s
}

func nextPatch(v string) string {
	parts := strings.SplitN(strings.TrimSpace(v), ".", 3)
	if len(parts) == 3 {
		patch := parts[2]
		suffix := ""
		if i := strings.IndexAny(patch, "-+"); i >= 0 {
			patch, suffix = patch[:i], ""
		}
		if n, err := strconv.Atoi(patch); err == nil {
			return fmt.Sprintf("%s.%s.%d%s", parts[0], parts[1], n+1, suffix)
		}
	}
	return "1.0.1"
}

func addonPluginSource(rec plugins.Record) string {
	name := strings.ReplaceAll(rec.Name, "*/", "")
	return `// ` + name + `, opened from its Stremio add-on in Studio.
// Ether calls the same add-on routes as before: catalogues, metadata,
// streams and subtitles. Each one is answered by the add-on itself through
// ether.addon.get, so this plugin behaves exactly like the original until
// you change it. To drop or add a catalogue, edit "catalogs" in
// manifest.json: Ether offers exactly the catalogues listed there. Edit the
// functions below to filter, rename or merge what the add-on returns. The
// add-on's link stays sealed in Ether.

type Request = {
  method: string;
  path: string;
  query?: Record<string, string[] | string>;
};

/** Change a catalogue page before Ether sees it. */
function editCatalog(type: string, id: string, metas: any[]): any[] {
  return metas;
}

/** Change one title's details. */
function editMeta(type: string, id: string, meta: any): any {
  return meta;
}

/** Change the playable sources found for a title. */
function editStreams(type: string, id: string, streams: any[]): any[] {
  return streams;
}

/** Change the subtitles offered for a title. */
function editSubtitles(type: string, id: string, subtitles: any[]): any[] {
  return subtitles;
}

function addon(route: string): any {
  const res = ether.addon.get(route);
  if (res.status !== 200) throw new Error("The add-on answered HTTP " + res.status);
  // Some add-ons answer an unknown title with an empty or non-JSON body.
  try {
    return res.body ? JSON.parse(res.body) : {};
  } catch {
    return {};
  }
}

const ROUTE = /^\/(catalog|meta|stream|subtitles|addon_catalog)\/([^/]+)\/([^/]+?)(?:\/[^/]*)?\.json$/;

export function handle(req: Request) {
  if (req.path === "/ether/health") {
    return { status: 200, body: { status: "ok", reason: "" } };
  }
  if (req.path === "/ether/configure") {
    return { status: 200, body: { errors: {} } };
  }
  if (req.path === "/ether/test") {
    try {
      addon("/manifest.json");
      return { status: 200, body: { ok: true, message: "The add-on answers." } };
    } catch (e) {
      return { status: 200, body: { ok: false, message: String(e) } };
    }
  }
  const m = ROUTE.exec(req.path);
  if (!m) {
    return { status: 404, body: { error: { code: "not_found", message: "Route not found." } } };
  }
  const resource = m[1]!;
  const type = decodeURIComponent(m[2]!);
  const id = decodeURIComponent(m[3]!);
  let body: any;
  try {
    body = addon(req.path);
  } catch (e) {
    return { status: 502, body: { error: { code: "upstream", message: String(e) } } };
  }
  if (resource === "catalog") body.metas = editCatalog(type, id, body.metas || []);
  if (resource === "meta" && body.meta) body.meta = editMeta(type, id, body.meta);
  if (resource === "stream") body.streams = editStreams(type, id, body.streams || []);
  if (resource === "subtitles") body.subtitles = editSubtitles(type, id, body.subtitles || []);
  return { status: 200, body };
}

(globalThis as any).handle = handle;
`
}
