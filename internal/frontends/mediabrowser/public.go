// Package mediabrowser implements the Jellyfin and Emby protocol surfaces.
package mediabrowser

import (
	"context"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/webclient"
)

// PublicInfo is supplied by the host, so the server identity remains stable
// across restarts and is distinct for each protocol surface.
type PublicInfo struct {
	ID, ServerName, LocalAddress, Version, ProductName string
	SetupComplete                                      bool
	// LoginHint, when set, returns the text the login screen shows under the
	// form (Branding LoginDisclaimer), such as where to approve Quick Connect.
	LoginHint func(*http.Request) string
	// BrandingCSS, when set, returns the custom CSS Jellyfin Web loads for
	// every viewer (Branding CustomCss): the owner's theme and own rules.
	BrandingCSS func() string
}

const webPath = "/web"

func (p PublicInfo) brandingCSS() string {
	if p.BrandingCSS == nil {
		return ""
	}
	return p.BrandingCSS()
}

type originResolver func(*http.Request) (clientnet.RequestOrigin, bool)
type surfaceResolver func(context.Context, *http.Request) (string, error)

func resolveRequestOrigin(r *http.Request, originFn originResolver) (clientnet.RequestOrigin, bool) {
	if originFn != nil {
		return originFn(r)
	}
	return clientnet.Origin(r)
}

func requestRedirectPrefix(r *http.Request, originFn originResolver) string {
	mountPrefix, _ := r.Context().Value(prefixKey{}).(string)
	fwdPrefix := ""
	if origin, ok := resolveRequestOrigin(r, originFn); ok {
		fwdPrefix = origin.Prefix
	}
	return clientnet.JoinPrefix(fwdPrefix, mountPrefix)
}

func publicRoutes(r *route.Router, getInfo func() PublicInfo, picker http.HandlerFunc, clientIP func(*http.Request) (netip.Addr, bool), originFn originResolver, surfaceFn surfaceResolver, webClient *webclient.Installer, playbackLAN func(netip.Addr) bool) error {
	if playbackLAN == nil {
		playbackLAN = clientnet.LAN
	}
	if picker == nil {
		picker = func(w http.ResponseWriter, _ *http.Request) { jsonReply(w, []any{}) }
	}
	handlers := []struct {
		method, path string
		handler      http.HandlerFunc
	}{
		{"GET", "/System/Info/Public", func(w http.ResponseWriter, r *http.Request) {
			info := getInfo()
			address := requestAddress(info, r, originFn, surfaceFn)
			if info.ProductName == "Emby Server" {
				jsonReply(w, map[string]any{"Id": info.ID, "ServerName": info.ServerName, "Version": info.Version, "LocalAddress": address, "LocalAddresses": []string{address}, "RemoteAddresses": []string{address}, "WanAddress": address})
				return
			}
			jsonReply(w, struct {
				ID                     string `json:"Id"`
				ServerName             string `json:"ServerName"`
				LocalAddress           string `json:"LocalAddress"`
				Version                string `json:"Version"`
				ProductName            string `json:"ProductName"`
				OperatingSystem        string `json:"OperatingSystem"`
				StartupWizardCompleted bool   `json:"StartupWizardCompleted"`
			}{info.ID, info.ServerName, address, info.Version, info.ProductName, "", info.SetupComplete})
		}},
		{"GET", "/Branding/Configuration", func(w http.ResponseWriter, r *http.Request) {
			out := map[string]any{}
			info := getInfo()
			if info.BrandingCSS != nil {
				w.Header().Set("Cache-Control", "no-cache")
				if css := info.brandingCSS(); css != "" {
					out["CustomCss"] = css
				}
			}
			if hint := info.LoginHint; hint != nil {
				w.Header().Add("Vary", "Accept-Language")
				if text := hint(r); text != "" {
					out["LoginDisclaimer"] = text
				}
			}
			jsonReply(w, out)
		}},
		{"GET", "/Branding/Css", func(w http.ResponseWriter, _ *http.Request) {
			writeBrandingCSS(w, getInfo().brandingCSS())
		}},
		{"GET", "/Branding/Css.css", func(w http.ResponseWriter, _ *http.Request) {
			writeBrandingCSS(w, getInfo().brandingCSS())
		}},
		{"POST", "/System/Ping", func(w http.ResponseWriter, _ *http.Request) { jsonReply(w, getInfo().ProductName) }},
		{"GET", webPath + "/{path...}", func(w http.ResponseWriter, r *http.Request) {
			if r.PathValue("path") == "ether-signin" && getInfo().ProductName != "Emby Server" {
				webSigninPage(w, r)
				return
			}
			serveWeb(w, r, getInfo().ProductName == "Emby Server", originFn, webClient)
		}},
		{"GET", "/Users/Public", picker},
		{"GET", "/System/Endpoint", func(w http.ResponseWriter, r *http.Request) {
			jsonReply(w, endpointInfo(r, clientIP, playbackLAN))
		}},
		{"GET", "/System/Ping", func(w http.ResponseWriter, _ *http.Request) {
			jsonReply(w, getInfo().ProductName)
		}},
	}
	// Real Jellyfin sends the bare root to the web client once it is
	// installed. Emby never registers this route and keeps its 404.
	if getInfo().ProductName != "Emby Server" {
		handlers = append(handlers, struct {
			method, path string
			handler      http.HandlerFunc
		}{"GET", "/", func(w http.ResponseWriter, r *http.Request) {
			if webClient != nil {
				if st, _ := webClient.State(); st == webclient.StatusReady {
					target := clientnet.RedirectPath(requestRedirectPrefix(r, originFn), "", webPath+"/")
					http.Redirect(w, r, target, http.StatusFound)
					return
				}
			}
			webPage(w, r, originFn)
		}})
	}
	for _, h := range handlers {
		if err := r.Handle(h.method, h.path, h.handler); err != nil {
			return err
		}
	}
	return nil
}

// endpointInfo reports where the caller sits relative to the server. Emby for
// tvOS and other native clients call it before signing in and treat a 404 as
// an unreachable server. IsLocal is a loopback peer and IsInNetwork follows
// playback locality. The peer comes from the host's trusted-proxy resolution.
func endpointInfo(r *http.Request, clientIP func(*http.Request) (netip.Addr, bool), playbackLAN func(netip.Addr) bool) map[string]bool {
	var ip netip.Addr
	ok := false
	if clientIP != nil {
		ip, ok = clientIP(r)
	} else if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		ip, ok = ap.Addr(), true
	}
	ip = ip.Unmap()
	local := ok && ip.IsLoopback()
	network := ok && playbackLAN(ip)
	return map[string]bool{"IsLocal": local, "IsInNetwork": network}
}

// requestAddress is the externally reachable base URL a client should use.
// When the host supplied the shared app address resolver (surfaceFn), it runs
// with the unified precedence (request-derived -> published -> server+path);
// standalone unit tests without a host resolver derive directly from the request.
func requestAddress(info PublicInfo, r *http.Request, originFn originResolver, surfaceFn surfaceResolver) string {
	mountPrefix, _ := r.Context().Value(prefixKey{}).(string)
	if info.LocalAddress != "" {
		if mountPrefix != "" {
			return strings.TrimRight(info.LocalAddress, "/") + mountPrefix
		}
		return info.LocalAddress
	}
	if surfaceFn != nil {
		if base, err := surfaceFn(r.Context(), r); err == nil && base != "" {
			return strings.TrimRight(base, "/")
		}
	}
	origin, ok := resolveRequestOrigin(r, originFn)
	if !ok {
		return ""
	}
	return origin.BaseURL(mountPrefix)
}

// requestPort is the port the client reached this surface on. It returns 0
// when the Host carries no explicit port, so the caller falls back to the
// configured listener port.
func requestPort(r *http.Request, originFn originResolver) int {
	if origin, ok := resolveRequestOrigin(r, originFn); ok {
		return origin.Port()
	}
	if _, port, err := net.SplitHostPort(r.Host); err == nil {
		if n, err := strconv.Atoi(port); err == nil {
			return n
		}
	}
	return 0
}

type prefixKey struct{}

// StripPrefix accepts the optional protocol prefix while preserving the rest
// of the request for the router. It does not mutate the incoming request.
func StripPrefix(prefix string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.URL.Path) >= len(prefix) && strings.EqualFold(r.URL.Path[:len(prefix)], prefix) && (len(r.URL.Path) == len(prefix) || r.URL.Path[len(prefix)] == '/') {
			clone := r.Clone(context.WithValue(r.Context(), prefixKey{}, prefix))
			u := *r.URL
			clone.URL = &u
			clone.URL.Path = r.URL.Path[len(prefix):]
			if clone.URL.Path == "" {
				clone.URL.Path = "/"
			}
			clone.URL.RawPath = ""
			r = clone
		}
		next.ServeHTTP(w, r)
	})
}

func webPage(w http.ResponseWriter, r *http.Request, originFn originResolver) {
	renderWebPage(w, r, originFn, "", false)
}

func renderWebPage(w http.ResponseWriter, r *http.Request, originFn originResolver, note string, emby bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.Header().Set("Vary", "Accept-Language")
	type copy struct{ heading, instruction string }
	translations := map[string]copy{
		"en":    {"Connect to Ether", "Open a native Jellyfin or Emby app, add this server's address, and sign in with your Ether viewer account or Quick Connect."},
		"fr":    {"Se connecter à Ether", "Ouvrez une application Jellyfin ou Emby native, ajoutez l’adresse de ce serveur et connectez-vous avec votre compte Ether ou Quick Connect."},
		"es":    {"Conectar a Ether", "Abra una aplicación nativa de Jellyfin o Emby, agregue la dirección de este servidor e inicie sesión con su cuenta de Ether o Quick Connect."},
		"de":    {"Mit Ether verbinden", "Öffnen Sie eine native Jellyfin- oder Emby-App, fügen Sie die Serveradresse hinzu und melden Sie sich mit Ihrem Ether-Konto oder Quick Connect an."},
		"cs":    {"Připojit k Etheru", "Otevřete nativní aplikaci Jellyfin nebo Emby, přidejte adresu tohoto serveru a přihlaste se svým účtem diváka Ether nebo pomocí rychlého připojení."},
		"da":    {"Opret forbindelse til Ether", "Åbn en indbygget Jellyfin- eller Emby-app, tilføj denne servers adresse, og log ind med din Ether-seerkonto eller hurtig forbindelse."},
		"fi":    {"Yhdistä Etheriin", "Avaa natiivi Jellyfin- tai Emby-sovellus, lisää tämän palvelimen osoite ja kirjaudu Ether-katselijatililläsi tai pikayhteydellä."},
		"it":    {"Connettiti a Ether", "Apri un’app nativa Jellyfin o Emby, aggiungi l’indirizzo di questo server e accedi con il tuo account spettatore Ether o con la connessione rapida."},
		"ja":    {"Ether に接続", "ネイティブの Jellyfin または Emby アプリを開き、このサーバーのアドレスを追加して、Ether の視聴者アカウントまたはクイック接続でログインしてください。"},
		"ko":    {"Ether에 연결", "Jellyfin 또는 Emby 네이티브 앱을 열고 이 서버의 주소를 추가한 다음 Ether 시청자 계정이나 빠른 연결로 로그인하세요."},
		"nb":    {"Koble til Ether", "Åpne en innebygd Jellyfin- eller Emby-app, legg til denne serverens adresse og logg inn med Ether-seerkontoen din eller hurtigtilkobling."},
		"nl":    {"Verbinding maken met Ether", "Open een native Jellyfin- of Emby-app, voeg het adres van deze server toe en meld je aan met je Ether-kijkersaccount of Snel verbinden."},
		"pl":    {"Połącz z Ether", "Otwórz natywną aplikację Jellyfin lub Emby, dodaj adres tego serwera i zaloguj się za pomocą konta widza Ether lub szybkiego łączenia."},
		"pt-BR": {"Conectar ao Ether", "Abra um aplicativo nativo do Jellyfin ou Emby, adicione o endereço deste servidor e entre com sua conta de espectador Ether ou com a conexão rápida."},
		"ru":    {"Подключиться к Ether", "Откройте нативное приложение Jellyfin или Emby, добавьте адрес этого сервера и войдите с учётной записью зрителя Ether или через быстрое подключение."},
		"sv":    {"Anslut till Ether", "Öppna en inbyggd Jellyfin- eller Emby-app, lägg till den här serverns adress och logga in med ditt Ether-tittarkonto eller snabbanslutning."},
		"tr":    {"Ether’e bağlan", "Yerel bir Jellyfin veya Emby uygulamasını açın, bu sunucunun adresini ekleyin ve Ether izleyici hesabınızla ya da hızlı bağlantıyla oturum açın."},
		"uk":    {"Підключитися до Ether", "Відкрийте нативний застосунок Jellyfin або Emby, додайте адресу цього сервера й увійдіть з обліковим записом глядача Ether або через швидке підключення."},
		"zh-CN": {"连接到 Ether", "打开原生 Jellyfin 或 Emby 应用，添加此服务器的地址，然后使用 Ether 观众账户或快速连接登录。"},
		"zh-TW": {"連線至 Ether", "開啟原生 Jellyfin 或 Emby 應用程式，新增此伺服器的位址，然後使用 Ether 觀眾帳號或快速連線登入。"},
	}
	lang := webLanguage(r)
	c := translations[lang]
	address := webAddress(r, originFn)
	addressHTML := ""
	if address != "" {
		addressHTML = fmt.Sprintf(`<p>%s</p><p><code>%s</code></p>`, html.EscapeString(addressLabels[lang]), html.EscapeString(address))
	}
	noteHTML := ""
	if note != "" {
		noteHTML = fmt.Sprintf(`<p>%s</p>`, html.EscapeString(note))
	}
	appsHTML := ""
	if emby {
		c.instruction = embyWebMessages[lang]
	} else {
		appsHTML = fmt.Sprintf(`<p>%s</p>%s<ul><li><a href="https://github.com/jarnedemeulemeester/findroid">Findroid</a></li><li><a href="https://github.com/jellyfin/swiftfin">Swiftfin</a></li><li><a href="https://github.com/jellyfin/jellyfin-media-player">Jellyfin Media Player</a></li></ul>`, html.EscapeString(appLabels[lang]), noteHTML)
	}
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="%s"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Ether</title><style>body{margin:0;background:#0e1116;color:#e7e9ee;font:16px/1.45 system-ui,sans-serif}main{max-width:36rem;margin:4rem auto;padding:0 1.25rem}h1{font-size:1.5rem;font-weight:650}p,li{color:#b7bdc9}code{color:#e7e9ee}a{color:#8eb6ff}</style><main><h1>%s</h1><p>%s</p>%s%s</main></html>`, lang, html.EscapeString(c.heading), html.EscapeString(c.instruction), addressHTML, appsHTML)
}

func webLanguage(r *http.Request) string {
	for _, part := range strings.Split(r.Header.Get("Accept-Language"), ",") {
		tag := strings.ToLower(strings.TrimSpace(strings.SplitN(part, ";", 2)[0]))
		if strings.HasPrefix(tag, "zh-tw") || strings.HasPrefix(tag, "zh-hant") {
			tag = "zh-TW"
		} else if strings.HasPrefix(tag, "zh") {
			tag = "zh-CN"
		} else if strings.HasPrefix(tag, "pt") {
			tag = "pt-BR"
		} else {
			tag = strings.SplitN(tag, "-", 2)[0]
		}
		if _, ok := addressLabels[tag]; ok {
			return tag
		}
	}
	return "en"
}

var addressLabels = map[string]string{
	"en": "Server address", "fr": "Adresse du serveur", "es": "Dirección del servidor",
	"de": "Serveradresse", "cs": "Adresa serveru", "da": "Serveradresse",
	"fi": "Palvelimen osoite", "it": "Indirizzo del server", "ja": "サーバーアドレス",
	"ko": "서버 주소", "nb": "Serveradresse", "nl": "Serveradres",
	"pl": "Adres serwera", "pt-BR": "Endereço do servidor", "ru": "Адрес сервера",
	"sv": "Serveradress", "tr": "Sunucu adresi", "uk": "Адреса сервера",
	"zh-CN": "服务器地址", "zh-TW": "伺服器位址",
}

var appLabels = map[string]string{
	"en": "Apps to try", "fr": "Applications à essayer", "es": "Aplicaciones para probar",
	"de": "Apps zum Ausprobieren", "cs": "Aplikace k vyzkoušení", "da": "Apps du kan prøve",
	"fi": "Kokeiltavia sovelluksia", "it": "App da provare", "ja": "試せるアプリ",
	"ko": "써 볼 앱", "nb": "Apper du kan prøve", "nl": "Apps om te proberen",
	"pl": "Aplikacje do wypróbowania", "pt-BR": "Apps para experimentar", "ru": "Приложения",
	"sv": "Appar att prova", "tr": "Denenecek uygulamalar", "uk": "Застосунки",
	"zh-CN": "可以试试的应用", "zh-TW": "可以試試的應用程式",
}

func webAddress(r *http.Request, originFn originResolver) string {
	origin, ok := resolveRequestOrigin(r, originFn)
	if !ok {
		return ""
	}
	if !origin.Proxied {
		if ip, err := netip.ParseAddr(origin.Hostname()); err == nil && netip.MustParsePrefix("172.16.0.0/12").Contains(ip.Unmap()) {
			return ""
		}
	}
	mountPrefix, _ := r.Context().Value(prefixKey{}).(string)
	return origin.BaseURL(mountPrefix)
}
