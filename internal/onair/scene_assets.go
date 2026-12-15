package onair

import (
	"reflect"
	"strings"

	"github.com/braedonsaunders/ether/internal/onair/scene"
)

func assetDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, c := range value {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

// Scene properties can hold literals, binding expressions or keyframes.
// Only the value in a keyframe can contain an asset reference.
func mapAssetValue(value *scene.Value, kind string, visit func(string, string) string) {
	switch v := (*value).(type) {
	case string:
		if next := visit(v, kind); next != v {
			*value = next
		}
	case map[string]any:
		keys, _ := v["keys"].([]any)
		for _, key := range keys {
			if entry, ok := key.([]any); ok && len(entry) >= 2 {
				mapAssetValue(&entry[1], kind, visit)
			}
		}
	}
}

func mapLayerAssets(layer *scene.Layer, visit func(string, string) string) {
	mapAssetValue(&layer.Src, "image", visit)
	mapAssetValue(&layer.Font, "font", visit)
}

func mapSceneAssets(layers []scene.Layer, visit func(string, string) string) {
	for i := range layers {
		layer := &layers[i]
		mapLayerAssets(layer, visit)
		mapSceneAssets(layer.Layers, visit)
	}
}

// mapLookAssets visits only asset properties. Returning a different value
// rewrites that property while leaving binding expressions and display text alone.
func mapLookAssets(l *Look, visit func(value, kind string, sc *StyleScene) string) {
	update := func(value *string, kind string, sc *StyleScene) {
		if next := visit(*value, kind, sc); next != *value {
			*value = next
		}
	}
	update(&l.Brand.Logo, "image", nil)
	update(&l.Brand.Type.Display, "font", nil)
	update(&l.Brand.Type.Body, "font", nil)
	for i := range l.Controls {
		c := &l.Controls[i]
		if value, ok := c.Value.(string); ok && (c.Kind == "image" || c.Kind == "font") {
			if next := visit(value, c.Kind, nil); next != value {
				c.Value = next
			}
		}
	}
	for i := range l.Scenes {
		sc := &l.Scenes[i]
		for i := range sc.Sounds {
			snd := &sc.Sounds[i]
			update(&snd.AssetDigest, "audio", sc)
		}
		if sc.Video != nil {
			update(&sc.Video.AssetDigest, "video", sc)
		}
		mapSceneAssets(sc.Document.Layers, func(value, kind string) string {
			return visit(value, kind, sc)
		})
	}
}

func lookAssetDigests(l Look) map[string]string {
	refs := map[string]string{}
	mapLookAssets(&l, func(value, kind string, _ *StyleScene) string {
		if assetDigest(value) {
			refs[value] = kind
		}
		return value
	})
	return refs
}

func collectSceneAssets(layers []scene.Layer, bindings scene.Bindings, refs map[string]string) map[string]string {
	kinds := map[string]string{}
	mapSceneAssets(layers, func(value, kind string) string {
		d := bindings.Resolve(value)
		if d != "" && (kind == "image" || assetDigest(d)) {
			refs[d], kinds[d] = d, kind
		}
		return value
	})
	return kinds
}

// Be conservative: any keyframes, procedural layer, behaviour or post effect
// retains the normal per-frame renderer. This optimization is plugin-only.
func staticPluginScene(doc scene.Document) bool {
	if len(doc.Post) != 0 {
		return false
	}
	var check func([]scene.Layer) bool
	check = func(layers []scene.Layer) bool {
		for _, layer := range layers {
			switch layer.Type {
			case "rect", "ellipse", "path", "text", "image", "art", "logo", "gradient", "group":
			default:
				return false
			}
			if len(layer.Behave) > 0 || layer.Reveal != nil || layer.Start > 0 || layer.End > 0 {
				return false
			}
			value := reflect.ValueOf(layer)
			for i := 0; i < value.NumField(); i++ {
				field := value.Field(i)
				if field.Kind() == reflect.Interface && !field.IsNil() {
					kind := reflect.ValueOf(field.Interface()).Kind()
					if kind == reflect.Map || kind == reflect.Slice {
						return false
					}
				}
			}
			if !check(layer.Layers) {
				return false
			}
		}
		return true
	}
	return check(doc.Layers)
}
