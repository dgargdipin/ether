package vela

import (
	"github.com/braedonsaunders/ether/internal/frontend"
	"golang.org/x/text/language"
)

// Each row follows the order of downloadLocaleMatcher.
var autoSelectionMessages = map[frontend.AutoSelectionReason][20]string{
	frontend.AutoConnectionEstimate: {
		"Auto favored a lower bitrate based on this device’s recent download speeds.",
		"Auto bevorzugte aufgrund der letzten Downloadgeschwindigkeiten dieses Geräts eine niedrigere Bitrate.",
		"Auto prefirió una tasa de bits más baja según las velocidades de descarga recientes de este dispositivo.",
		"Auto a privilégié un débit inférieur d’après les vitesses de téléchargement récentes de cet appareil.",
		"Auto ha preferito un bitrate inferiore in base alle recenti velocità di download di questo dispositivo.",
		"このデバイスの最近のダウンロード速度に基づき、Auto は低いビットレートを優先しました。",
		"이 기기의 최근 다운로드 속도를 기준으로 자동 선택이 낮은 비트레이트를 우선했습니다.",
		"Auto gaf de voorkeur aan een lagere bitsnelheid op basis van recente downloadsnelheden van dit apparaat.",
		"Auto foretrakk en lavere bithastighet basert på enhetens nylige nedlastingshastigheter.",
		"Tryb Auto preferował niższą przepływność na podstawie ostatnich prędkości pobierania na tym urządzeniu.",
		"O modo Auto deu preferência a uma taxa de bits menor com base nas velocidades de download recentes deste dispositivo.",
		"Авторежим предпочёл меньший битрейт с учётом недавних скоростей загрузки на этом устройстве.",
		"Auto föredrog en lägre bithastighet utifrån enhetens senaste nedladdningshastigheter.",
		"Otomatik seçim, bu cihazın son indirme hızlarına göre daha düşük bir bit hızını tercih etti.",
		"Авторежим віддав перевагу нижчому бітрейту з огляду на нещодавні швидкості завантаження на цьому пристрої.",
		"根据此设备最近的下载速度，自动模式优先选择了较低的比特率。",
		"根據此裝置近期的下載速度，自動模式優先選擇了較低的位元速率。",
		"Auto foretrak en lavere bithastighed ud fra enhedens seneste downloadhastigheder.",
		"Automaattinen valinta suosi pienempää bittinopeutta laitteen viimeaikaisten latausnopeuksien perusteella.",
		"Automatická volba upřednostnila nižší datový tok podle nedávných rychlostí stahování na tomto zařízení.",
	},
	frontend.AutoSourceDelivery: {
		"Auto favored a lower bitrate based on recent speeds from the media source.",
		"Auto bevorzugte aufgrund der letzten Übertragungsraten der Medienquelle eine niedrigere Bitrate.",
		"Auto prefirió una tasa de bits más baja según las velocidades recientes de la fuente multimedia.",
		"Auto a privilégié un débit inférieur d’après les vitesses récentes de la source multimédia.",
		"Auto ha preferito un bitrate inferiore in base alle recenti velocità della sorgente multimediale.",
		"メディアソースの最近の転送速度に基づき、Auto は低いビットレートを優先しました。",
		"미디어 소스의 최근 전송 속도를 기준으로 자동 선택이 낮은 비트레이트를 우선했습니다.",
		"Auto gaf de voorkeur aan een lagere bitsnelheid op basis van recente overdrachtssnelheden van de mediabron.",
		"Auto foretrakk en lavere bithastighet basert på de nylige hastighetene fra mediekilden.",
		"Tryb Auto preferował niższą przepływność na podstawie ostatnich prędkości przesyłania ze źródła multimediów.",
		"O modo Auto deu preferência a uma taxa de bits menor com base nas velocidades recentes da fonte de mídia.",
		"Авторежим предпочёл меньший битрейт с учётом недавних скоростей передачи из источника медиа.",
		"Auto föredrog en lägre bithastighet utifrån mediekällans senaste överföringshastigheter.",
		"Otomatik seçim, medya kaynağının son aktarım hızlarına göre daha düşük bir bit hızını tercih etti.",
		"Авторежим віддав перевагу нижчому бітрейту з огляду на нещодавні швидкості передавання з джерела медіа.",
		"根据媒体源最近的传输速度，自动模式优先选择了较低的比特率。",
		"根據媒體來源近期的傳輸速度，自動模式優先選擇了較低的位元速率。",
		"Auto foretrak en lavere bithastighed ud fra mediekildens seneste overførselshastigheder.",
		"Automaattinen valinta suosi pienempää bittinopeutta medialähteen viimeaikaisten siirtonopeuksien perusteella.",
		"Automatická volba upřednostnila nižší datový tok podle nedávných přenosových rychlostí zdroje médií.",
	},
	frontend.AutoResumeSource: {
		"Auto reused the source from an earlier playback of this title.",
		"Auto hat die Quelle aus einer früheren Wiedergabe dieses Titels wiederverwendet.",
		"El modo Auto reutilizó la fuente de una reproducción anterior de este título.",
		"Auto a réutilisé la source d’une lecture précédente de ce titre.",
		"Auto ha riutilizzato la sorgente di una riproduzione precedente di questo titolo.",
		"Auto は、このタイトルの以前の再生で使ったソースを再利用しました。",
		"자동 선택이 이 타이틀을 이전에 재생할 때 사용한 소스를 다시 사용했습니다.",
		"Auto hergebruikte de bron van een eerdere afspeelsessie van deze titel.",
		"Auto brukte kilden fra en tidligere avspilling av denne tittelen på nytt.",
		"Tryb Auto ponownie użył źródła z wcześniejszego odtwarzania tego tytułu.",
		"O modo Auto reutilizou a fonte de uma reprodução anterior deste título.",
		"Авторежим повторно использовал источник предыдущего воспроизведения этого произведения.",
		"Auto återanvände källan från en tidigare uppspelning av den här titeln.",
		"Otomatik seçim, bu yapımın önceki oynatımında kullanılan kaynağı yeniden kullandı.",
		"Авторежим повторно використав джерело попереднього відтворення цього твору.",
		"自动模式重新使用了之前播放此内容时的来源。",
		"自動模式重新使用了先前播放此內容時的來源。",
		"Auto genbrugte kilden fra en tidligere afspilning af denne titel.",
		"Automaattinen valinta käytti uudelleen tämän nimikkeen aiemman toiston lähdettä.",
		"Automatická volba znovu použila zdroj z dřívějšího přehrávání tohoto titulu.",
	},
	frontend.AutoSourceSelection: {
		"Auto selected a source based on playback preferences and availability.",
		"Auto hat eine Quelle anhand der Wiedergabeeinstellungen und der Verfügbarkeit ausgewählt.",
		"El modo Auto eligió una fuente según las preferencias de reproducción y la disponibilidad.",
		"Le mode Auto a choisi une source selon les préférences de lecture et la disponibilité.",
		"La modalità Auto ha scelto una fonte in base alle preferenze di riproduzione e alla disponibilità.",
		"自動選択は、再生設定と利用可能なソースに基づいてソースを選びました。",
		"자동 선택이 재생 환경설정과 사용 가능 여부에 따라 소스를 선택했습니다.",
		"Auto koos een bron op basis van afspeelvoorkeuren en beschikbaarheid.",
		"Auto valgte en kilde basert på avspillingsinnstillinger og tilgjengelighet.",
		"Tryb Auto wybrał źródło na podstawie preferencji odtwarzania i dostępności.",
		"O modo Auto escolheu uma fonte com base nas preferências de reprodução e na disponibilidade.",
		"Авторежим выбрал источник с учётом настроек воспроизведения и доступности.",
		"Auto valde en källa utifrån uppspelningsinställningar och tillgänglighet.",
		"Otomatik seçim, oynatma tercihlerine ve kullanılabilirliğe göre bir kaynak seçti.",
		"Авторежим вибрав джерело з урахуванням налаштувань відтворення та доступності.",
		"自动模式根据播放偏好和可用性选择了来源。",
		"自動模式依據播放偏好和可用性選擇了來源。",
		"Auto valgte en kilde ud fra afspilningsindstillinger og tilgængelighed.",
		"Automaattinen valinta valitsi lähteen toistoasetusten ja saatavuuden perusteella.",
		"Automatická volba vybrala zdroj podle nastavení přehrávání a dostupnosti.",
	},
	frontend.AutoEncoderBusy:     {"Ether selected a version that can play without video encoding because all video encoder slots were occupied."},
	frontend.AutoEncoderDisabled: {"Ether selected a version that can play without video encoding because video transcoding is disabled."},
	frontend.AutoVersionUnavailable: {
		"The version you picked couldn’t be opened. Playing another version.",
		"Die ausgewählte Version konnte nicht geöffnet werden. Eine andere Version wird abgespielt.",
		"No se pudo abrir la versión que elegiste. Se está reproduciendo otra versión.",
		"La version choisie n’a pas pu être ouverte. Une autre version est en cours de lecture.",
		"Non è stato possibile aprire la versione scelta. È in riproduzione un’altra versione.",
		"選んだバージョンを開けなかったため、別のバージョンを再生しています。",
		"선택한 버전을 열 수 없어 다른 버전을 재생하고 있습니다.",
		"De gekozen versie kon niet worden geopend. Er wordt een andere versie afgespeeld.",
		"Den valgte versjonen kunne ikke åpnes. En annen versjon spilles av.",
		"Nie udało się otworzyć wybranej wersji. Odtwarzana jest inna wersja.",
		"Não foi possível abrir a versão escolhida. Outra versão está sendo reproduzida.",
		"Не удалось открыть выбранную версию. Воспроизводится другая версия.",
		"Den valda versionen kunde inte öppnas. En annan version spelas upp.",
		"Seçtiğiniz sürüm açılamadı. Başka bir sürüm oynatılıyor.",
		"Не вдалося відкрити вибрану версію. Відтворюється інша версія.",
		"无法打开你选择的版本，正在播放另一个版本。",
		"無法開啟你選擇的版本，正在播放另一個版本。",
		"Den valgte version kunne ikke åbnes. En anden version afspilles.",
		"Valitsemaasi versiota ei voitu avata. Toistetaan toista versiota.",
		"Vybranou verzi se nepodařilo otevřít. Přehrává se jiná verze.",
	},
	frontend.AutoSourceBelow4K: {
		"Ether selected a source below 4K based on playback preferences and availability.",
		"Ether hat anhand der Wiedergabeeinstellungen und der Verfügbarkeit eine Quelle unterhalb von 4K ausgewählt.",
		"Ether seleccionó una fuente de resolución inferior a 4K según las preferencias de reproducción y la disponibilidad.",
		"Ether a sélectionné une source de résolution inférieure à la 4K selon les préférences de lecture et la disponibilité.",
		"Ether ha scelto una fonte con risoluzione inferiore al 4K in base alle preferenze di riproduzione e alla disponibilità.",
		"Ether は、再生設定とソースの利用状況に基づき、4K 未満のソースを選びました。",
		"Ether가 재생 환경설정과 사용 가능 여부에 따라 4K 미만의 소스를 선택했습니다.",
		"Ether koos op basis van afspeelvoorkeuren en beschikbaarheid een bron onder 4K.",
		"Ether valgte en kilde under 4K basert på avspillingsinnstillinger og tilgjengelighet.",
		"Ether wybrał źródło o rozdzielczości poniżej 4K na podstawie preferencji odtwarzania i dostępności.",
		"O Ether selecionou uma fonte com resolução inferior a 4K com base nas preferências de reprodução e na disponibilidade.",
		"Ether выбрал источник с разрешением ниже 4K с учётом настроек воспроизведения и доступности.",
		"Ether valde en källa med lägre upplösning än 4K utifrån uppspelningsinställningar och tillgänglighet.",
		"Ether, oynatma tercihlerine ve kullanılabilirliğe göre 4K'nın altında bir kaynak seçti.",
		"Ether вибрав джерело з роздільною здатністю нижче за 4K з огляду на налаштування відтворення та доступність.",
		"Ether 根据播放偏好和可用性选择了低于 4K 的片源。",
		"Ether 依據播放偏好和可用性選擇了低於 4K 的來源。",
		"Ether valgte en kilde under 4K ud fra afspilningsindstillinger og tilgængelighed.",
		"Ether valitsi alle 4K:n lähteen toistoasetusten ja saatavuuden perusteella.",
		"Ether vybral zdroj s rozlišením nižším než 4K podle nastavení přehrávání a dostupnosti.",
	},
}

func autoSelectionReason(code frontend.AutoSelectionReason, languages string) object {
	messages, ok := autoSelectionMessages[code]
	if !ok {
		return nil
	}
	_, locale := language.MatchStrings(downloadLocaleMatcher, languages)
	message := messages[locale]
	if message == "" {
		message = messages[0]
	}
	return object{"code": code, "message": message}
}

// Each row follows the order of downloadLocaleMatcher. Layout phrases include
// the packing when known so translators can choose the natural word order.
var stereoVersionMessages = [20][7]string{
	{"Side by Side", "Half Side by Side", "Full Side by Side", "Top/Bottom", "Half Top/Bottom", "Full Top/Bottom", "Multiview"},
	{"Nebeneinander", "Nebeneinander, halbe Breite", "Nebeneinander, volle Breite", "Übereinander", "Übereinander, halbe Höhe", "Übereinander, volle Höhe", "Mehrere Ansichten"},
	{"Lado a lado", "Lado a lado, ancho medio", "Lado a lado, ancho completo", "Arriba y abajo", "Arriba y abajo, altura media", "Arriba y abajo, altura completa", "Varias vistas"},
	{"Côte à côte", "Côte à côte, demi-largeur", "Côte à côte, pleine largeur", "Haut et bas", "Haut et bas, demi-hauteur", "Haut et bas, pleine hauteur", "Vues multiples"},
	{"Affiancate", "Affiancate, larghezza dimezzata", "Affiancate, larghezza piena", "Sopra e sotto", "Sopra e sotto, altezza dimezzata", "Sopra e sotto, altezza piena", "Viste multiple"},
	{"左右", "左右（幅半分）", "左右（幅そのまま）", "上下", "上下（高さ半分）", "上下（高さそのまま）", "マルチビュー"},
	{"좌우", "좌우, 절반 너비", "좌우, 전체 너비", "상하", "상하, 절반 높이", "상하, 전체 높이", "다중 시점"},
	{"Naast elkaar", "Naast elkaar, halve breedte", "Naast elkaar, volle breedte", "Boven en onder", "Boven en onder, halve hoogte", "Boven en onder, volle hoogte", "Meerdere weergaven"},
	{"Side ved side", "Side ved side, halv bredde", "Side ved side, full bredde", "Over og under", "Over og under, halv høyde", "Over og under, full høyde", "Flere visninger"},
	{"Obok siebie", "Obok siebie, połowa szerokości", "Obok siebie, pełna szerokość", "Góra i dół", "Góra i dół, połowa wysokości", "Góra i dół, pełna wysokość", "Wiele widoków"},
	{"Lado a lado", "Lado a lado, meia largura", "Lado a lado, largura total", "Acima e abaixo", "Acima e abaixo, meia altura", "Acima e abaixo, altura total", "Várias vistas"},
	{"Рядом", "Рядом, половинная ширина", "Рядом, полная ширина", "Сверху и снизу", "Сверху и снизу, половинная высота", "Сверху и снизу, полная высота", "Несколько ракурсов"},
	{"Sida vid sida", "Sida vid sida, halv bredd", "Sida vid sida, full bredd", "Över och under", "Över och under, halv höjd", "Över och under, full höjd", "Flera vyer"},
	{"Yan yana", "Yan yana, yarım genişlik", "Yan yana, tam genişlik", "Üst üste", "Üst üste, yarım yükseklik", "Üst üste, tam yükseklik", "Çoklu görünüm"},
	{"Поруч", "Поруч, половинна ширина", "Поруч, повна ширина", "Зверху та знизу", "Зверху та знизу, половинна висота", "Зверху та знизу, повна висота", "Кілька ракурсів"},
	{"左右并排", "左右并排（半宽）", "左右并排（全宽）", "上下排列", "上下排列（半高）", "上下排列（全高）", "多视角"},
	{"左右並排", "左右並排（半寬）", "左右並排（全寬）", "上下排列", "上下排列（半高）", "上下排列（全高）", "多視角"},
	{"Side om side", "Side om side, halv bredde", "Side om side, fuld bredde", "Over og under", "Over og under, halv højde", "Over og under, fuld højde", "Flere visninger"},
	{"Vierekkäin", "Vierekkäin, puolikas leveys", "Vierekkäin, täysi leveys", "Päällekkäin", "Päällekkäin, puolikas korkeus", "Päällekkäin, täysi korkeus", "Useita näkymiä"},
	{"Vedle sebe", "Vedle sebe, poloviční šířka", "Vedle sebe, plná šířka", "Nad sebou", "Nad sebou, poloviční výška", "Nad sebou, plná výška", "Více pohledů"},
}

func stereoVersionLabel(label string, stereo *stereo3D, languages string) string {
	var phrase int
	switch stereo.Layout {
	case "side-by-side":
		phrase = 0
	case "top-bottom":
		phrase = 3
	case "multiview":
		phrase = 6
	default:
		return "3D · " + label
	}
	switch stereo.Packing {
	case "half":
		phrase++
	case "full":
		phrase += 2
	}
	_, locale := language.MatchStrings(downloadLocaleMatcher, languages)
	return "3D · " + stereoVersionMessages[locale][phrase] + " · " + label
}
