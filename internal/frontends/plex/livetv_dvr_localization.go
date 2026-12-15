package plex

import (
	"net/http"
	"strings"
)

type dvrLabels struct {
	before, after, newOnly, channel, airingTime, keep, any string
	episode, movie, allEpisodes, allAirings                string
	latest, latestOne, pastDays                            string
	untilWatched, untilSpace                               string
}

// Plex renders these server-provided dialog labels. Setting IDs, numeric
// values and status codes stay the same in every language.
var dvrTranslations = map[string]dvrLabels{
	"en":    {"Minutes before start", "Minutes after end", "New episodes only", "Channel", "Airing time", "Keep", "Any", "This Episode", "This Movie", "All Episodes", "All Airings", "%d latest episodes", "Latest episode", "Past %d days", "Until watched", "Until space is needed"},
	"cs":    {"Minuty před začátkem", "Minuty po konci", "Pouze nové díly", "Kanál", "Čas vysílání", "Ponechat", "Libovolné", "Tento díl", "Tento film", "Všechny díly", "Všechna vysílání", "Nejnovější díly (%d)", "Nejnovější díl", "Posledních %d dní", "Do zhlédnutí", "Dokud není potřeba místo"},
	"da":    {"Minutter før start", "Minutter efter slut", "Kun nye afsnit", "Kanal", "Sendetid", "Behold", "Alle", "Dette afsnit", "Denne film", "Alle afsnit", "Alle udsendelser", "%d nyeste afsnit", "Nyeste afsnit", "Seneste %d dage", "Indtil set", "Indtil der mangler plads"},
	"de":    {"Minuten vor Beginn", "Minuten nach Ende", "Nur neue Folgen", "Sender", "Sendezeit", "Behalten", "Beliebig", "Diese Folge", "Dieser Film", "Alle Folgen", "Alle Ausstrahlungen", "%d neueste Folgen", "Neueste Folge", "Letzte %d Tage", "Bis zum Ansehen", "Bis Speicherplatz benötigt wird"},
	"es":    {"Minutos antes del inicio", "Minutos después del final", "Solo episodios nuevos", "Canal", "Hora de emisión", "Conservar", "Cualquiera", "Este episodio", "Esta película", "Todos los episodios", "Todas las emisiones", "%d episodios más recientes", "Episodio más reciente", "Últimos %d días", "Hasta que se vea", "Hasta que se necesite espacio"},
	"fi":    {"Minuuttia ennen alkua", "Minuuttia lopun jälkeen", "Vain uudet jaksot", "Kanava", "Lähetysaika", "Säilytä", "Mikä tahansa", "Tämä jakso", "Tämä elokuva", "Kaikki jaksot", "Kaikki lähetykset", "%d uusinta jaksoa", "Uusin jakso", "Viimeiset %d päivää", "Katsomiseen asti", "Kunnes tilaa tarvitaan"},
	"fr":    {"Minutes avant le début", "Minutes après la fin", "Nouveaux épisodes uniquement", "Chaîne", "Heure de diffusion", "Conserver", "Sans restriction", "Cet épisode", "Ce film", "Tous les épisodes", "Toutes les diffusions", "%d derniers épisodes", "Dernier épisode", "%d derniers jours", "Jusqu’au visionnage", "Jusqu’à ce que de la place soit nécessaire"},
	"it":    {"Minuti prima dell’inizio", "Minuti dopo la fine", "Solo nuovi episodi", "Canale", "Orario di messa in onda", "Conserva", "Qualsiasi", "Questo episodio", "Questo film", "Tutti gli episodi", "Tutte le trasmissioni", "%d episodi più recenti", "Episodio più recente", "Ultimi %d giorni", "Fino alla visione", "Finché non serve spazio"},
	"ja":    {"開始前の時間（分）", "終了後の時間（分）", "新しいエピソードのみ", "チャンネル", "放送時刻", "保存する範囲", "指定なし", "このエピソード", "この映画", "すべてのエピソード", "すべての放送", "最新の%d話", "最新のエピソード", "過去%d日間", "視聴するまで", "空き容量が必要になるまで"},
	"ko":    {"시작 전 시간(분)", "종료 후 시간(분)", "새 에피소드만", "채널", "방송 시간", "보관", "제한 없음", "이 에피소드", "이 영화", "모든 에피소드", "모든 방송", "최근 에피소드 %d개", "가장 최근 에피소드", "최근 %d일", "시청할 때까지", "공간이 필요할 때까지"},
	"nb":    {"Minutter før start", "Minutter etter slutt", "Bare nye episoder", "Kanal", "Sendetid", "Behold", "Alle", "Denne episoden", "Denne filmen", "Alle episoder", "Alle sendinger", "%d nyeste episoder", "Nyeste episode", "Siste %d dager", "Til den er sett", "Til det trengs plass"},
	"nl":    {"Minuten vóór het begin", "Minuten na het einde", "Alleen nieuwe afleveringen", "Zender", "Uitzendtijd", "Bewaren", "Alle", "Deze aflevering", "Deze film", "Alle afleveringen", "Alle uitzendingen", "%d nieuwste afleveringen", "Nieuwste aflevering", "Afgelopen %d dagen", "Tot bekeken", "Tot er ruimte nodig is"},
	"pl":    {"Minuty przed początkiem", "Minuty po zakończeniu", "Tylko nowe odcinki", "Kanał", "Godzina emisji", "Zachowaj", "Dowolne", "Ten odcinek", "Ten film", "Wszystkie odcinki", "Wszystkie emisje", "Najnowsze odcinki (%d)", "Najnowszy odcinek", "Ostatnie %d dni", "Do obejrzenia", "Dopóki nie zabraknie miejsca"},
	"pt":    {"Minutos antes do início", "Minutos após o fim", "Somente episódios novos", "Canal", "Horário de exibição", "Manter", "Qualquer", "Este episódio", "Este filme", "Todos os episódios", "Todas as exibições", "%d episódios mais recentes", "Episódio mais recente", "Últimos %d dias", "Até assistir", "Até precisar de espaço"},
	"ru":    {"Минуты до начала", "Минуты после окончания", "Только новые серии", "Канал", "Время эфира", "Хранить", "Без ограничений", "Эта серия", "Этот фильм", "Все серии", "Все эфиры", "Последние серии (%d)", "Последняя серия", "Последние %d дней", "До просмотра", "Пока не понадобится место"},
	"sv":    {"Minuter före start", "Minuter efter slut", "Bara nya avsnitt", "Kanal", "Sändningstid", "Behåll", "Alla", "Det här avsnittet", "Den här filmen", "Alla avsnitt", "Alla sändningar", "%d senaste avsnitt", "Senaste avsnittet", "Senaste %d dagarna", "Tills avsnittet har setts", "Tills utrymme behövs"},
	"tr":    {"Başlangıçtan önceki dakika", "Bitişten sonraki dakika", "Yalnızca yeni bölümler", "Kanal", "Yayın saati", "Sakla", "Tümü", "Bu bölüm", "Bu film", "Tüm bölümler", "Tüm yayınlar", "Son %d bölüm", "Son bölüm", "Son %d gün", "İzlenene kadar", "Yer gerekene kadar"},
	"uk":    {"Хвилини до початку", "Хвилини після завершення", "Лише нові серії", "Канал", "Час ефіру", "Зберігати", "Без обмежень", "Ця серія", "Цей фільм", "Усі серії", "Усі ефіри", "Останні серії (%d)", "Остання серія", "Останні %d днів", "До перегляду", "Доки не знадобиться місце"},
	"zh":    {"开始前的分钟数", "结束后的分钟数", "仅录制新剧集", "频道", "播出时间", "保留", "不限", "本集", "这部电影", "所有剧集", "所有播出", "最新 %d 集", "最新一集", "最近 %d 天", "直到看完", "直到需要存储空间"},
	"zh-tw": {"開始前的分鐘數", "結束後的分鐘數", "僅錄製新集數", "頻道", "播出時間", "保留", "不限", "本集", "這部電影", "所有集數", "所有播出", "最新 %d 集", "最新一集", "最近 %d 天", "直到看完", "直到需要儲存空間"},
}

func recordingLabels(r *http.Request) dvrLabels {
	tag := notificationLanguage(r)
	if traditionalChinese(tag) {
		return dvrTranslations["zh-tw"]
	}
	base, _, _ := strings.Cut(strings.ToLower(strings.ReplaceAll(tag, "_", "-")), "-")
	if base == "no" {
		base = "nb"
	}
	if labels, ok := dvrTranslations[base]; ok {
		return labels
	}
	return dvrTranslations["en"]
}
