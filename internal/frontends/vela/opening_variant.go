package vela

import (
	"github.com/braedonsaunders/ether/internal/frontend"
	"golang.org/x/text/language"
)

func playbackABR(b playbackRequest) *frontend.VelaABRHint {
	h := b.ABR
	if h == nil || b.TitleID == "" || b.Queued || !(b.Client.HLS || b.Client.MSE) ||
		h.NetworkClass != "metered" && h.NetworkClass != "unmetered" ||
		h.EstimateSource != "history" && h.EstimateSource != "seed" ||
		h.SustainableBitrateKbps < 0 || h.SustainableBitrateKbps > 10_000_000 ||
		h.Viewport.Width < 2 || h.Viewport.Height < 2 || h.Viewport.Width > 32768 || h.Viewport.Height > 32768 {
		return nil
	}
	return h
}

func openingVariantWire(opening frontend.VelaOpeningVariant, languages string) object {
	r := opening.Rung
	mode := "transcode"
	if r.VideoCopy {
		mode = "copy"
	}
	return object{"id": r.ID, "height": r.Height, "bitrateKbps": (r.Bandwidth + 999) / 1000,
		"mode": mode, "reason": openingVariantReason(opening.Reason, languages)}
}

func openingVariantReason(reason, languages string) string {
	_, locale := language.MatchStrings(downloadLocaleMatcher, languages)
	if reason == "seed" {
		return openingSeedMessages[locale]
	}
	return openingMeasuredMessages[locale]
}

// Each row follows downloadLocaleMatcher.
var openingMeasuredMessages = [20]string{
	"Starting quality based on recent download speeds.",
	"Die Startqualität richtet sich nach den letzten Downloadgeschwindigkeiten.",
	"La calidad inicial se basa en las velocidades de descarga recientes.",
	"La qualité de départ tient compte des débits de téléchargement récents.",
	"La qualità iniziale tiene conto delle velocità di download recenti.",
	"最近のダウンロード速度に合わせた画質で再生を開始します。",
	"최근 다운로드 속도에 맞춰 재생 화질을 정했습니다.",
	"De startkwaliteit is gebaseerd op recente downloadsnelheden.",
	"Startkvaliteten er basert på nylige nedlastingshastigheter.",
	"Jakość początkowa uwzględnia ostatnie prędkości pobierania.",
	"A qualidade inicial tem em conta as últimas velocidades de transferência.",
	"Начальное качество учитывает недавнюю скорость загрузки.",
	"Startkvaliteten baseras på de senaste nedladdningshastigheterna.",
	"Başlangıç kalitesi son indirme hızlarına göre seçildi.",
	"Початкова якість враховує нещодавню швидкість завантаження.",
	"根据近期下载速度选择起始画质。",
	"根據近期下載速度選擇起始畫質。",
	"Startkvaliteten er baseret på de seneste downloadhastigheder.",
	"Aloituslaatu perustuu viimeaikaisiin latausnopeuksiin.",
	"Počáteční kvalita vychází z nedávných rychlostí stahování.",
}

var openingSeedMessages = [20]string{
	"Starting quality based on the type of connection.",
	"Die Startqualität richtet sich nach der Art der Verbindung.",
	"La calidad inicial se basa en el tipo de conexión.",
	"La qualité de départ tient compte du type de connexion.",
	"La qualità iniziale dipende dal tipo di connessione.",
	"接続の種類に合わせた画質で再生を開始します。",
	"연결 유형에 맞춰 재생 화질을 정했습니다.",
	"De startkwaliteit is gebaseerd op het type verbinding.",
	"Startkvaliteten er basert på tilkoblingstypen.",
	"Jakość początkowa zależy od rodzaju połączenia.",
	"A qualidade inicial depende do tipo de ligação.",
	"Начальное качество учитывает тип подключения.",
	"Startkvaliteten baseras på typen av anslutning.",
	"Başlangıç kalitesi bağlantı türüne göre seçildi.",
	"Початкова якість враховує тип підключення.",
	"根据连接类型选择起始画质。",
	"根據連線類型選擇起始畫質。",
	"Startkvaliteten er baseret på forbindelsestypen.",
	"Aloituslaatu perustuu yhteyden tyyppiin.",
	"Počáteční kvalita vychází z typu připojení.",
}
