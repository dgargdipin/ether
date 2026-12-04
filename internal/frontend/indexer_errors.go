package frontend

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"golang.org/x/text/language"
)

type IndexersPausedError = core.IndexersPausedError

const IndexersPausedCode = "indexer_paused"

var playbackErrorLocaleMatcher = language.NewMatcher([]language.Tag{
	language.English, language.German, language.Spanish, language.French, language.Italian,
	language.Japanese, language.Korean, language.Dutch, language.MustParse("nb"), language.Polish,
	language.MustParse("pt-BR"), language.Russian, language.Swedish, language.Turkish,
	language.Ukrainian, language.SimplifiedChinese, language.TraditionalChinese,
	language.Danish, language.Finnish, language.Czech,
})

var indexersPausedText = [...]struct{ noSearch, paused, unnamed string }{
	{"no indexer could be searched: %s", "%s paused (timing out)", "indexer"},
	{"kein Indexer konnte durchsucht werden: %s", "%s pausiert (Zeitüberschreitungen)", "Indexer"},
	{"no se pudo consultar ningún indexador: %s", "%s en pausa (tiempo de espera agotado)", "indexador"},
	{"aucun indexeur n’a pu être interrogé : %s", "%s en pause (délais d’attente dépassés)", "indexeur"},
	{"impossibile interrogare gli indicizzatori: %s", "%s in pausa (timeout)", "indicizzatore"},
	{"インデクサーを検索できませんでした：%s", "%s は一時停止中（タイムアウト）", "インデクサー"},
	{"인덱서를 검색할 수 없습니다: %s", "%s 일시 중지됨 (시간 초과)", "인덱서"},
	{"geen indexer kon worden doorzocht: %s", "%s gepauzeerd (time-outs)", "indexer"},
	{"ingen indekserere kunne søkes i: %s", "%s satt på pause (tidsavbrudd)", "indekserer"},
	{"nie udało się przeszukać żadnego indeksatora: %s", "%s wstrzymany (przekroczono czas oczekiwania)", "indeksator"},
	{"nenhum indexador pôde ser consultado: %s", "%s pausado (tempo limite excedido)", "indexador"},
	{"не удалось выполнить поиск ни в одном индексаторе: %s", "%s приостановлен (превышено время ожидания)", "индексатор"},
	{"ingen indexerare kunde sökas igenom: %s", "%s pausad (tidsgränsen överskrids)", "indexerare"},
	{"hiçbir indeksleyicide arama yapılamadı: %s", "%s duraklatıldı (zaman aşımı)", "indeksleyici"},
	{"не вдалося виконати пошук у жодному індексаторі: %s", "%s призупинено (перевищено час очікування)", "індексатор"},
	{"无法搜索任何索引器：%s", "%s 已暂停（请求超时）", "索引器"},
	{"無法搜尋任何索引器：%s", "%s 已暫停（要求逾時）", "索引器"},
	{"ingen indekser blev søgt: %s", "%s sat på pause (tidsgrænsen overskrides)", "indekser"},
	{"haku ei onnistunut yhdestäkään indeksoijasta: %s", "%s tauolla (aikakatkaisuja)", "indeksoija"},
	{"v žádném indexeru se nepodařilo vyhledat: %s", "%s pozastaven (vypršel časový limit)", "indexer"},
}

// IndexersPausedMessage renders only the structured pause diagnostic. It
// deliberately ignores all transport error text and connection details.
func IndexersPausedMessage(err error, languages ...string) string {
	var paused *core.IndexersPausedError
	if !errors.As(err, &paused) {
		return ""
	}
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	t := indexersPausedText[locale]
	reasons := make([]string, 0, len(paused.Names))
	for _, name := range paused.Names {
		name = strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, name))
		if name == "" {
			name = t.unnamed
		}
		reasons = append(reasons, fmt.Sprintf(t.paused, name))
	}
	return fmt.Sprintf(t.noSearch, strings.Join(reasons, ", "))
}

var sourceProblemText = [...]struct{ budget, rejected string }{
	{"Indexer daily limit reached", "No release matched this title"},
	{"Tageslimit des Indexers erreicht", "Kein Release passte zu diesem Titel"},
	{"Se alcanzó el límite diario del indexador", "Ninguna versión coincidió con este título"},
	{"Limite quotidienne de l’indexeur atteinte", "Aucune version ne correspondait à ce titre"},
	{"Limite giornaliero dell’indicizzatore raggiunto", "Nessuna versione corrispondeva a questo titolo"},
	{"インデクサーの1日の上限に達しました", "このタイトルに一致するリリースはありません"},
	{"인덱서의 일일 한도에 도달했습니다", "이 제목과 일치하는 릴리스가 없습니다"},
	{"Daglimiet van indexer bereikt", "Geen enkele release kwam overeen met deze titel"},
	{"Dagsgrensen for indeksereren er nådd", "Ingen utgivelse samsvarte med denne tittelen"},
	{"Osiągnięto dzienny limit indeksatora", "Żadne wydanie nie pasowało do tego tytułu"},
	{"Limite diário do indexador atingido", "Nenhum lançamento correspondeu a este título"},
	{"Достигнут дневной лимит индексатора", "Ни один релиз не соответствовал этому названию"},
	{"Indexeraren har nått sin dagsgräns", "Ingen utgåva matchade den här titeln"},
	{"Dizinleyicinin günlük sınırına ulaşıldı", "Bu başlıkla eşleşen bir sürüm bulunamadı"},
	{"Досягнуто денного ліміту індексатора", "Жоден реліз не відповідав цій назві"},
	{"已达到索引器的每日限额", "没有发行版本与此标题匹配"},
	{"已達索引器的每日限額", "沒有發行版本與此標題相符"},
	{"Indekserens daglige grænse er nået", "Ingen udgivelse matchede denne titel"},
	{"Indeksoijan päivittäinen raja on saavutettu", "Yksikään julkaisu ei vastannut tätä nimikettä"},
	{"Byl dosažen denní limit indexeru", "Žádné vydání neodpovídalo tomuto titulu"},
}

type playbackProblemReasoner interface {
	PlaybackProblemReason() core.PlaybackRejectionReason
}

// PlaybackProblemDetail maps recognized rejection reasons to fixed client
// text. Plugin-supplied strings belong in diagnostics, outside this response.
func PlaybackProblemDetail(err error) string {
	var reason playbackProblemReasoner
	if errors.Is(err, core.ErrKindCandidatesRejected) && errors.As(err, &reason) {
		switch reason.PlaybackProblemReason() {
		case core.PlaybackRejectionSceneDateMismatch:
			return "No indexed release matched this scene's date."
		}
	}
	return ""
}

// PlaybackSourceProblemText adds safe structured detail for protocols whose
// error field has room for more than the single localized summary line.
func PlaybackSourceProblemText(err error, languages ...string) string {
	_, _, message := PlaybackSourceProblem(err, languages...)
	if message == "" {
		return ""
	}
	if detail := PlaybackProblemDetail(err); detail != "" {
		return message + ": " + detail
	}
	return message
}

var debridThrottledText = [...]string{
	"%s asked Ether to slow down",
	"%s hat Ether gebeten, weniger Anfragen zu senden",
	"%s pidió a Ether que redujera el ritmo de solicitudes",
	"%s a demandé à Ether de ralentir ses requêtes",
	"%s ha chiesto a Ether di rallentare le richieste",
	"%s が Ether にリクエストの頻度を下げるよう求めました",
	"%s에서 Ether에 요청 빈도를 낮추라고 요청했습니다",
	"%s heeft Ether gevraagd minder verzoeken te sturen",
	"%s ba Ether om å sende færre forespørsler",
	"%s prosi Ether o zmniejszenie częstotliwości żądań",
	"%s pediu ao Ether para reduzir a frequência das requisições",
	"%s попросил Ether снизить частоту запросов",
	"%s bad Ether att skicka färre förfrågningar",
	"%s, Ether’dan istek sıklığını azaltmasını istedi",
	"%s попросив Ether зменшити частоту запитів",
	"%s 要求 Ether 降低请求频率",
	"%s 要求 Ether 降低請求頻率",
	"%s bad Ether om at sende færre anmodninger",
	"%s pyysi Etheriä vähentämään pyyntöjen määrää",
	"%s požádal Ether o snížení počtu požadavků",
}

// PlaybackSourceProblem exposes only localised, credential-free diagnostics.
func PlaybackSourceProblem(err error, languages ...string) (code string, status int, message string) {
	if msg := IndexersPausedMessage(err, languages...); msg != "" {
		return IndexersPausedCode, http.StatusServiceUnavailable, msg
	}
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	var throttled *core.DebridThrottleError
	var picked *core.PickedVersionError
	switch {
	case errors.As(err, &picked):
		return "version_unavailable", http.StatusConflict, picked.Error()
	case errors.As(err, &throttled):
		return "debrid_throttled", http.StatusTooManyRequests, fmt.Sprintf(debridThrottledText[locale], throttled.Provider)
	case errors.Is(err, core.ErrBudgetExhausted):
		return "indexer_budget_exhausted", http.StatusTooManyRequests, sourceProblemText[locale].budget
	case errors.Is(err, core.ErrSourceOverrideUnavailable):
		return "source_override_unavailable", http.StatusServiceUnavailable, "The configured source override could not play this title."
	case errors.Is(err, core.ErrKindCandidatesRejected):
		return "releases_rejected", http.StatusUnprocessableEntity, sourceProblemText[locale].rejected
	}
	return "", 0, ""
}

// WritePlaybackSourceProblem serves the shared source diagnostic for media
// protocols with plain-text playback errors.
func WritePlaybackSourceProblem(w http.ResponseWriter, err error, languages ...string) bool {
	code, status, msg := PlaybackSourceProblem(err, languages...)
	if msg == "" {
		return false
	}
	w.Header().Set("X-Ether-Media-Error", code)
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, msg, status)
	return true
}

// WriteAppConnectionError reports admission failures before media headers are sent.
func WriteAppConnectionError(w http.ResponseWriter, r *http.Request, err error) {
	if WritePlaybackPending(w, err, r.Header.Get("Accept-Language")) || WritePlaybackSourceProblem(w, err, r.Header.Get("Accept-Language")) {
		return
	}
	var reqLang *RequiredAudioLanguageError
	if errors.As(err, &reqLang) {
		http.Error(w, reqLang.Error(), http.StatusUnprocessableEntity)
		return
	}
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	status := http.StatusServiceUnavailable
	switch {
	case errors.Is(err, ErrUnauthorized):
		status = http.StatusUnauthorized
	case errors.Is(err, ErrStreamLimit):
		status = http.StatusTooManyRequests
	}
	http.Error(w, "Playback unavailable", status)
}
