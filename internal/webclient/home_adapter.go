package webclient

import (
	_ "embed"
	"fmt"
	"strings"
)

//go:embed home_adapter.js
var homeAdapter string

// AdaptHome renders Ether's personal Home rows under their own title instead of
// "Recently Added in <row>", while keeping LatestFromLibrary for real libraries
// and giving the Home section dropdown a clear localized label. Changes are
// made in memory so the verified upstream install stays untouched.
func AdaptHome(name string, raw []byte) ([]byte, error) {
	var replacements [][2]string
	prefix := ""
	switch name {
	case "index.html":
		replacements = [][2]string{
			{`src="runtime.bundle.js?`, `src="runtime.bundle.js?ether_home=1&`},
		}
	case "runtime.bundle.js":
		replacements = [][2]string{{
			`s.miniCssF=`,
			`s.u=(function(original){return function(id){var name=original(id);return name.startsWith("65126.")||name.startsWith("user-home.")?name+"?ether_home=1":name}})(s.u),s.miniCssF=`,
		}}
	case "65126.1932a6d52e2f813f2205.chunk.js":
		replacements = [][2]string{{
			`i.A.tv?o+='<h2 class="sectionTitle sectionTitle-cards">'+s.Ay.translate("LatestFromLibrary",g()(n.Name))+"</h2>":(o+='<a is="emby-linkbutton" href="'+T.appRouter.getRouteUrl(n,{section:"latest"})+'" class="more button-flat button-flat-mini sectionTitleTextButton">',o+='<h2 class="sectionTitle sectionTitle-cards">',o+=s.Ay.translate("LatestFromLibrary",g()(n.Name)),o+="</h2>"`,
			`i.A.tv?o+='<h2 class="sectionTitle sectionTitle-cards">'+window.__etherHome.rowTitle(n,s.Ay,g()(n.Name))+"</h2>":(o+='<a is="emby-linkbutton" href="'+T.appRouter.getRouteUrl(n,{section:"latest"})+'" class="more button-flat button-flat-mini sectionTitleTextButton">',o+='<h2 class="sectionTitle sectionTitle-cards">',o+=window.__etherHome.rowTitle(n,s.Ay,g()(n.Name)),o+="</h2>"`,
		}}
		prefix = homeAdapter + "\n"
	case "user-home.e4ae606b60dda7eefc69.chunk.js":
		replacements = [][2]string{{
			`e.element.innerHTML=u.Ay.translateHtml(n,"core")`,
			`e.element.innerHTML=window.__etherHome.translateHomeForm(n,u.Ay)`,
		}}
		prefix = homeAdapter + "\n"
	default:
		return raw, nil
	}
	text := string(raw)
	for _, pair := range replacements {
		if strings.Count(text, pair[0]) != 1 {
			return nil, fmt.Errorf("unsupported Jellyfin Web home adapter anchor in %s", name)
		}
		text = strings.Replace(text, pair[0], pair[1], 1)
	}
	return []byte(prefix + text), nil
}

func HomeAdapterAsset(name string) bool {
	return name == "index.html" || name == "runtime.bundle.js" || name == "65126.1932a6d52e2f813f2205.chunk.js" || name == "user-home.e4ae606b60dda7eefc69.chunk.js"
}

// AdaptedAsset reports whether a Jellyfin Web asset is patched in memory before serving.
func AdaptedAsset(name string) bool {
	return SubtitleAdapterAsset(name) || HomeAdapterAsset(name)
}

// Adapt applies all in-memory Ether adapters for the pinned Jellyfin Web client.
func Adapt(name string, raw []byte) ([]byte, error) {
	out, err := AdaptSubtitles(name, raw)
	if err != nil {
		return nil, err
	}
	return AdaptHome(name, out)
}
