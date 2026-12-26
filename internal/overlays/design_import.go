package overlays

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/go-chi/chi/v5"
	"go.yaml.in/yaml/v3"
)

const (
	designSchemaVersion = 1
	maxDesignBytes      = 256 << 10
	maxKometaOverlays   = 1000
)

type designImport struct {
	Design        StyleOverride   `json:"design"`
	RatingSources []string        `json:"ratingSources"`
	Report        []overlayImport `json:"report,omitempty"`
}

type overlayImport struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type kometaImport struct {
	designImport
	Libraries []kometaLibraryImport `json:"libraries,omitempty"`
}

type kometaLibraryImport struct {
	Name string `json:"name"`
	designImport
}

func designImportError(message extend.Text) error { return errors.New(message.Source) }

func readEtherDesign(r io.Reader) (designImport, error) {
	var file struct {
		Name          string          `json:"name"`
		SchemaVersion int             `json:"schemaVersion"`
		Design        *StyleOverride  `json:"design"`
		Elements      []CanvasElement `json:"elements"`
		RatingSources []string        `json:"ratingSources"`
	}
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return designImport{}, designImportError(extend.T("This file is not a supported Ether preset."))
	}
	if dec.Decode(new(json.RawMessage)) != io.EOF || file.SchemaVersion != designSchemaVersion ||
		strings.TrimSpace(file.Name) == "" || utf8.RuneCountInString(file.Name) > 80 || file.Design == nil ||
		file.Elements == nil || len(file.Elements) > maxCanvasElements || len(file.RatingSources) > 32 ||
		(file.Design.RatingSources != nil && len(*file.Design.RatingSources) > 32) {
		return designImport{}, designImportError(extend.T("This file is not a supported Ether preset."))
	}
	ov := *file.Design
	if ov.Canvas == nil {
		ov.Canvas = &CanvasDesign{}
	}
	ov.Canvas.Elements = file.Elements
	for i, el := range ov.Canvas.Elements {
		p := clampPlacement(el.placement())
		el.X, el.Y, el.Scale, el.Opacity = p.X, p.Y, p.Scale, p.Opacity
		if el.FontSize != 0 {
			el.FontSize = clampValue(el.FontSize, .5, 3)
		}
		if el.Width != 0 {
			minWidth := .04
			if el.Shape == "line" {
				minWidth = .01
			}
			el.Width = clampValue(el.Width, minWidth, 1)
		}
		if el.Height != 0 {
			el.Height = clampValue(el.Height, .01, 1)
		}
		el.StrokeWidth = clampValue(el.StrokeWidth, 0, 16)
		ov.Canvas.Elements[i] = el
	}
	for id, p := range ov.Canvas.Objects {
		ov.Canvas.Objects[id] = clampPlacement(p)
	}
	if frame := ov.StatusFrame; frame != nil {
		frame.Thickness = max(2, min(24, frame.Thickness))
		frame.Radius = max(0, min(48, frame.Radius))
	}
	cfg := ApplyOverride(Settings{RatingSources: file.RatingSources}, ov)
	if err := validateSettings(cfg); err != nil {
		return designImport{}, designImportError(extend.T("The preset contains settings Ether cannot use."))
	}
	return designImport{Design: normalizeStyleOverride(ov), RatingSources: cfg.RatingSources}, nil
}

func clampValue(value, lower, upper float64) float64 { return max(lower, min(upper, value)) }

func clampPlacement(p ObjectPlacement) ObjectPlacement {
	p.Scale = clampValue(p.Scale, 0, 3)
	if p.X != nil {
		*p.X = clampValue(*p.X, -.1, 1.1)
	}
	if p.Y != nil {
		*p.Y = clampValue(*p.Y, -.1, 1.1)
	}
	if p.Opacity != nil {
		*p.Opacity = clampValue(*p.Opacity, 0, 1)
	}
	return p
}

// Parse the YAML document as data. Kometa may reference external assets and
// files. Their names can be mapped, but this importer never opens them.
func readKometaDesign(r io.Reader) (kometaImport, error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(r)
	if err := dec.Decode(&doc); err != nil {
		return kometaImport{}, designImportError(extend.T("Ether could not read the YAML."))
	}
	if dec.Decode(new(yaml.Node)) != io.EOF || len(doc.Content) != 1 {
		return kometaImport{}, designImportError(extend.T("Use one YAML document at a time."))
	}
	root := yamlFields(doc.Content[0])
	if doc.Content[0].Kind == yaml.SequenceNode {
		root["overlay_files"] = doc.Content[0]
	}
	if len(root) == 0 {
		return kometaImport{}, designImportError(extend.T("The Kometa file must contain named settings."))
	}
	templates := yamlFields(root["templates"])
	out := kometaImport{designImport: readKometaOverlays(root, templates)}
	rows := len(out.Report)
	if libraries := root["libraries"]; libraries != nil && libraries.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(libraries.Content); i += 2 {
			local := readKometaOverlays(yamlFields(libraries.Content[i+1]), templates)
			if len(local.Report) == 0 {
				continue
			}
			rows += len(local.Report)
			if rows > maxKometaOverlays {
				break
			}
			out.Libraries = append(out.Libraries, kometaLibraryImport{
				Name: yamlText(libraries.Content[i]), designImport: local,
			})
		}
	}
	if rows > maxKometaOverlays {
		return kometaImport{}, designImportError(extend.T("Choose a file with 1,000 overlays or fewer."))
	}
	if len(out.Report) == 0 && len(out.Libraries) == 0 {
		return kometaImport{}, designImportError(extend.T("The Kometa file has no overlays."))
	}
	validate := func(result designImport) error {
		return validateSettings(normalizeSettings(ApplyOverride(Settings{RatingSources: result.RatingSources}, result.Design)))
	}
	if err := validate(out.designImport); err != nil {
		return kometaImport{}, designImportError(extend.T("The preset contains settings Ether cannot use."))
	}
	for _, library := range out.Libraries {
		if err := validate(library.designImport); err != nil {
			return kometaImport{}, designImportError(extend.T("The preset contains settings Ether cannot use."))
		}
	}
	return out, nil
}

func readKometaOverlays(root, templates map[string]*yaml.Node) designImport {
	var out designImport
	out.Design.Canvas = &CanvasDesign{Objects: map[string]ObjectPlacement{}}
	used := map[string]bool{}
	record := func(name, status, reason string) {
		out.Report = append(out.Report, overlayImport{Name: name, Status: status, Reason: reason})
	}
	add := func(name, kind string, vars map[string]*yaml.Node, adjusted bool) {
		if name == "" {
			name = kind
		}
		kind = strings.ReplaceAll(strings.ToLower(kind), "-", "_")
		regionalAge := strings.HasPrefix(kind, "content_rating_")
		if regionalAge {
			kind = "content_rating"
		}
		var layer, reason string
		switch kind {
		case "resolution", "audio_codec", "quality", "video_format", "hdr":
			layer = "marks"
			out.Design.Quality, out.Design.QualityStyle = boolPtr(true), QualityStyleIconRow
		case "ratings", "rating", "imdb", "tmdb", "rt_critic", "rt_audience", "tomatoes", "popcorn", "metacritic", "trakt", "letterboxd":
			layer = "ratings"
			out.Design.Ratings, out.Design.RatingStyle = boolPtr(true), "sources"
			out.Design.RatingLayout, out.Design.RatingSourceFormat = RatingLayoutInfoStrip, RatingSourceIcon
			for _, source := range kometaRatingSources(kind, vars) {
				if !slices.Contains(out.RatingSources, source) {
					out.RatingSources = append(out.RatingSources, source)
				}
			}
		case "mediastinger":
			layer = "credits"
		case "network", "streaming", "network_logo":
			layer = "network"
			if kind == "streaming" {
				adjusted = true
			}
		case "age", "content_rating", "content_ratings", "certification", "age_rating", "commonsense":
			layer = "age"
			out.Design.AgeRating, out.Design.AgeRatingFormat = boolPtr(true), AgeRatingBadge
			if kind == "commonsense" || regionalAge {
				reason = "age_rating"
			}
		case "release", "coming_soon", "release_status":
			out.Design.StatusFrame = &StatusFrame{Enabled: true, Thickness: 8, Radius: 22, Banner: "top", Shadow: true}
			if yamlText(vars["vertical_align"]) == "bottom" {
				out.Design.StatusFrame.Banner = "bottom"
			}
			if ink := yamlText(vars["back_color"]); validHexColor(ink) {
				out.Design.StatusFrame.Coming, out.Design.StatusFrame.Expected = ink, ink
			}
			layer = "statusFrame"
		case "ribbon", "status":
			layer = "ribbon"
			out.Design.Status, out.Design.RibbonShape = boolPtr(true), RibbonShapeBanner
			out.Design.RibbonTrigger, out.Design.RibbonContent = RibbonTriggerStatus, RibbonContentText
			if yamlText(vars["vertical_align"]) == "bottom" {
				out.Design.RibbonShape = RibbonShapeBottom
			}
			if ink := yamlText(vars["back_color"]); validHexColor(ink) {
				out.Design.RibbonColor, out.Design.RibbonFinish = ink, RibbonFinishFilled
			}
		default:
			record(name, "skipped", "no_match")
			return
		}
		if used[layer] {
			adjusted = true
		} else if layer != "statusFrame" {
			out.Design.Canvas.Objects[layer] = kometaPlacement(vars)
		}
		used[layer] = true
		if kind == "audio_codec" || yamlText(vars["font"]) != "" || yamlText(vars["font_color"]) != "" ||
			yamlText(vars["file"]) != "" || yamlText(vars["url"]) != "" ||
			vars["filters"] != nil || vars["plex_search"] != nil {
			adjusted = true
		}
		if reason != "" {
			record(name, "adjusted", reason)
		} else if adjusted {
			record(name, "adjusted", "closest")
		} else {
			record(name, "ready", "")
		}
	}

	files := root["overlay_files"]
	var entries []*yaml.Node
	if files != nil {
		entries = []*yaml.Node{files}
		if files.Kind == yaml.SequenceNode {
			entries = files.Content
		}
	}
	for _, entry := range entries {
		if len(out.Report) > maxKometaOverlays {
			break
		}
		fields := yamlFields(entry)
		name := yamlText(fields["default"])
		if name == "" {
			name = yamlText(fields["pmm"])
		}
		if name == "" {
			for _, key := range []string{"file", "url", "repo", "git"} {
				if yamlText(fields[key]) != "" {
					record("", "skipped", "external_file")
					break
				}
			}
			if yamlText(entry) != "" {
				record("", "skipped", "external_file")
			}
			continue
		}
		variables := fields["template_variables"]
		vars := yamlFields(variables)
		if unsupportedKometaVars(variables) || kometaConditional(vars) || kometaConditional(fields) {
			record(name, "skipped", "condition")
			continue
		}
		add(name, name, vars, false)
	}
	overlays := root["overlays"]
	if overlays != nil && overlays.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(overlays.Content) && len(out.Report) <= maxKometaOverlays; i += 2 {
			name := yamlText(overlays.Content[i])
			fields := yamlFields(overlays.Content[i+1])
			kind := name
			vars := map[string]*yaml.Node{}
			adjusted := false
			template := fields["template"]
			if template != nil && template.Kind == yaml.SequenceNode && len(template.Content) > 0 {
				adjusted = len(template.Content) > 1
				unsafe := false
				for _, item := range template.Content {
					params := yamlFields(item)
					decl := yamlFields(templates[yamlText(params["name"])])
					if kometaConditional(params) || kometaConditional(decl) || kometaConditional(yamlFields(decl["default"])) {
						unsafe = true
						break
					}
				}
				if unsafe {
					record(name, "skipped", "condition")
					continue
				}
				template = template.Content[0]
			}
			params := yamlFields(template)
			if ref := yamlText(params["name"]); ref != "" {
				kind = ref
				decl := yamlFields(templates[ref])
				if kometaConditional(decl) {
					record(name, "skipped", "condition")
					continue
				}
				copyYAMLFields(vars, yamlFields(decl["default"]))
				copyYAMLFields(vars, yamlFields(decl["overlay"]))
			}
			copyYAMLFields(vars, params)
			copyYAMLFields(vars, yamlFields(fields["template_variables"]))
			if unsupportedKometaVars(fields["template_variables"]) || kometaConditional(vars) {
				record(name, "skipped", "condition")
				continue
			}
			copyYAMLFields(vars, yamlFields(fields["overlay"]))
			copyYAMLFields(vars, fields)
			add(name, kind, vars, adjusted)
		}
	}
	return out
}

func unsupportedKometaVars(node *yaml.Node) bool {
	return node != nil && node.Kind != yaml.MappingNode && node.Tag != "!!null"
}

func yamlFields(node *yaml.Node) map[string]*yaml.Node {
	fields := map[string]*yaml.Node{}
	if node != nil && node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			if key := yamlText(node.Content[i]); key != "" {
				fields[key] = node.Content[i+1]
			}
		}
	}
	return fields
}

func copyYAMLFields(dst, src map[string]*yaml.Node) {
	for k, v := range src {
		dst[k] = v
	}
}

func yamlText(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.ScalarNode || node.Tag == "!!null" {
		return ""
	}
	runes := []rune(strings.TrimSpace(node.Value))
	return string(runes[:min(160, len(runes))])
}

func kometaConditional(vars map[string]*yaml.Node) bool {
	for key := range vars {
		key = strings.ToLower(key)
		for _, prefix := range []string{"builder_level", "limit", "exclude", "include", "use_", "suppress", "condition", "filter", "schedule"} {
			if strings.HasPrefix(key, prefix) {
				return true
			}
		}
	}
	return false
}

func kometaRatingSources(kind string, vars map[string]*yaml.Node) []string {
	var sources []string
	for _, value := range []string{kind, yamlText(vars["rating"]), yamlText(vars["rating1_image"]), yamlText(vars["rating2_image"]), yamlText(vars["rating3_image"])} {
		if source := kometaRatingSource(strings.ToLower(value)); source != "" && !slices.Contains(sources, source) {
			sources = append(sources, source)
		}
	}
	return sources
}

func kometaRatingSource(kind string) string {
	switch kind {
	case "imdb", "tmdb", "metacritic", "trakt", "letterboxd":
		return kind
	case "rt_critic", "tomatoes", "rt_tomato", "rotten_tomatoes":
		return "tomatoes"
	case "rt_audience", "popcorn", "rt_popcorn":
		return "popcorn"
	}
	return ""
}

func kometaPlacement(vars map[string]*yaml.Node) ObjectPlacement {
	var p ObjectPlacement
	parseAxis := func(offsetKey, alignKey string, span float64) *float64 {
		offset, err := strconv.ParseFloat(yamlText(vars[offsetKey]), 64)
		align := strings.ToLower(yamlText(vars[alignKey]))
		if (err != nil || math.IsNaN(offset) || math.IsInf(offset, 0)) && align == "" {
			return nil
		}
		if math.IsNaN(offset) || math.IsInf(offset, 0) {
			offset = 0
		}
		x := offset / span
		switch align {
		case "center":
			x += .4
		case "right", "bottom":
			x = .8 - x
		}
		return &x
	}
	p.X = parseAxis("horizontal_offset", "horizontal_align", 1000)
	p.Y = parseAxis("vertical_offset", "vertical_align", 1500)
	if size, err := strconv.ParseFloat(yamlText(vars["font_size"]), 64); err == nil && size > 0 {
		p.Scale = size / 48
	}
	return clampPlacement(p)
}

func importStudioDesign(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	fail := func(status int, reason string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "studio_import", "error": reason})
	}
	// A byte in the design can take up to six bytes when escaped in JSON.
	body := http.MaxBytesReader(w, r.Body, 6*maxDesignBytes+1024)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	var input struct {
		Text *string `json:"text"`
	}
	err := dec.Decode(&input)
	if err == nil {
		if tail := dec.Decode(new(json.RawMessage)); tail != io.EOF {
			err = tail
			if err == nil {
				err = errors.New("extra JSON value")
			}
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) || (input.Text != nil && len(*input.Text) > maxDesignBytes) {
		fail(http.StatusRequestEntityTooLarge, extend.T("This file is too large.").Source)
		return
	}
	if err != nil || input.Text == nil {
		fail(http.StatusBadRequest, extend.T("Ether could not read the import request.").Source)
		return
	}
	if strings.TrimSpace(*input.Text) == "" {
		fail(http.StatusBadRequest, extend.T("There is nothing to import.").Source)
		return
	}
	var v any
	reader := strings.NewReader(*input.Text)
	switch chi.URLParam(r, "format") {
	case "kometa":
		v, err = readKometaDesign(reader)
	case "postersplus":
		v, err = readPostersPlusDesign(reader)
	default:
		v, err = readEtherDesign(reader)
	}
	if err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(v)
}
