package clientlaunch

import (
	"bytes"
	"errors"
	"maps"
	"path"
	"slices"
	"strings"
)

func (p Plan) snapshot() Plan {
	p.Descriptor = bytes.Clone(p.Descriptor)
	p.Modules = maps.Clone(p.Modules)
	p.Storage = slices.Clone(p.Storage)
	p.Resume = copyPointer(p.Resume)
	if p.Controller != nil {
		p.Controller = copyPointer(p.Controller)
		p.Controller.Buttons = slices.Clone(p.Controller.Buttons)
	}
	if p.Companion != nil {
		p.Companion = copyPointer(p.Companion)
		p.Companion.Assets = slices.Clone(p.Companion.Assets)
		p.Companion.Configuration = bytes.Clone(p.Companion.Configuration)
	}
	p.MenuActions = slices.Clone(p.MenuActions)
	for i := range p.MenuActions {
		if parameter := p.MenuActions[i].Parameter; parameter != nil {
			copy := *parameter
			copy.Default = copyPointer(parameter.Default)
			p.MenuActions[i].Parameter = &copy
		}
	}
	p.Resources = maps.Clone(p.Resources)
	for name, resource := range p.Resources {
		if resource.Release == nil {
			continue
		}
		release := *resource.Release
		release.ArchiveMemberExtensions = slices.Clone(release.ArchiveMemberExtensions)
		release.Queue = copyPointer(release.Queue)
		if selector := release.FileSelector; selector != nil {
			copy := *selector
			copy.AlternateTitles = slices.Clone(selector.AlternateTitles)
			copy.Extensions = slices.Clone(selector.Extensions)
			copy.PreferredTags = slices.Clone(selector.PreferredTags)
			copy.ExcludedTags = slices.Clone(selector.ExcludedTags)
			release.FileSelector = &copy
		}
		resource.Release = &release
		p.Resources[name] = resource
	}
	return p
}

func copyPointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

type routeKind uint8

const (
	assetRoute routeKind = iota
	playerRoute
	controllerRoute
	resumeRoute
	storageRoute
	packageRoute
	padRoute
	companionRoute
)

type launchRoute struct {
	kind     routeKind
	subtree  bool
	filename string
	storage  StorageSpec
}

type launchRoutes map[string]launchRoute

func (routes launchRoutes) lookup(name string) launchRoute {
	if route, ok := routes[name]; ok {
		return route
	}
	if root, _, ok := strings.Cut(name, "/"); ok {
		if route := routes[root+"/"]; route.subtree {
			return route
		}
	}
	return launchRoute{}
}

func compileRoutes(p Plan) (launchRoutes, error) {
	routes := launchRoutes{
		"player/":            {kind: playerRoute},
		"player/script":      {kind: packageRoute, filename: p.Script},
		"controllers/socket": {kind: controllerRoute},
		companionPrefix:      {kind: companionRoute, subtree: true},
	}
	if p.Companion != nil {
		routes[companionPrefix] = launchRoute{kind: companionRoute, subtree: true, filename: p.Companion.Dir}
	}
	if p.PadDir != "" {
		routes["pad/"] = launchRoute{kind: padRoute, subtree: true, filename: p.PadDir}
	}
	if p.Resume != nil {
		routes[resumePath] = launchRoute{kind: resumeRoute}
		routes[resumePath+"/"] = launchRoute{kind: resumeRoute, subtree: true}
	}
	if len(p.Modules) > 16 {
		return nil, errors.New("too many launch modules")
	}
	for name, filename := range p.Modules {
		if !validName(name) || strings.Contains(name, "/") || !validName(filename) ||
			!strings.HasSuffix(name, ".mjs") || !strings.HasSuffix(filename, ".mjs") {
			return nil, errors.New("invalid launch module")
		}
		routes["player/"+name] = launchRoute{kind: packageRoute, filename: filename}
	}
	for _, spec := range p.Storage {
		if !validName(spec.Path) || strings.Contains(spec.Path, "/") || spec.Path == "player" || spec.Path == "companion" ||
			spec.Slots < 0 || spec.Slots > 10 || spec.MaxBytes < 1 || spec.MaxBytes > 32<<20 {
			return nil, errors.New("invalid launch storage")
		}
		if _, exists := routes[spec.Path]; exists {
			return nil, errors.New("launch routes overlap")
		}
		if spec.Slots > 0 {
			prefix := spec.Path + "/"
			if _, exists := routes[prefix]; exists || spec.Path == "controllers" {
				return nil, errors.New("launch routes overlap")
			}
			routes[prefix] = launchRoute{kind: storageRoute, subtree: true, storage: spec}
		}
		routes[spec.Path] = launchRoute{kind: storageRoute, storage: spec}
	}
	for name := range p.Resources {
		if !validName(name) {
			return nil, errors.New("invalid launch resource")
		}
		if _, exists := routes[name]; exists || routes.lookup(name).subtree {
			return nil, errors.New("launch routes overlap")
		}
		routes[name] = launchRoute{kind: assetRoute}
	}
	return routes, nil
}

// PackageFile resolves a ticket route to a file in the plugin package.
func (p Plan) PackageFile(name string) (string, bool) {
	route := p.routes.lookup(name)
	switch route.kind {
	case packageRoute:
		return route.filename, true
	case padRoute:
		return route.filename + "/" + path.Base(name), true
	case companionRoute:
		if route.filename != "" {
			return route.filename + "/" + strings.TrimPrefix(name, companionPrefix), true
		}
	}
	return "", false
}
