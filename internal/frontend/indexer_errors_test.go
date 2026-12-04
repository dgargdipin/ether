package frontend

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type detailedRejection struct{ reason core.PlaybackRejectionReason }

func (e *detailedRejection) Error() string                                       { return core.ErrKindCandidatesRejected.Error() }
func (e *detailedRejection) Unwrap() error                                       { return core.ErrKindCandidatesRejected }
func (e *detailedRejection) PlaybackProblemReason() core.PlaybackRejectionReason { return e.reason }

func TestRejectedReleaseGenericMessagesDescribeNoTitleMatch(t *testing.T) {
	languages := []string{
		"en", "de", "es", "fr", "it", "ja", "ko", "nl", "nb", "pl",
		"pt-BR", "ru", "sv", "tr", "uk", "zh-CN", "zh-TW", "da", "fi", "cs",
	}
	want := []string{
		"No release matched this title",
		"Kein Release passte zu diesem Titel",
		"Ninguna versión coincidió con este título",
		"Aucune version ne correspondait à ce titre",
		"Nessuna versione corrispondeva a questo titolo",
		"このタイトルに一致するリリースはありません",
		"이 제목과 일치하는 릴리스가 없습니다",
		"Geen enkele release kwam overeen met deze titel",
		"Ingen utgivelse samsvarte med denne tittelen",
		"Żadne wydanie nie pasowało do tego tytułu",
		"Nenhum lançamento correspondeu a este título",
		"Ни один релиз не соответствовал этому названию",
		"Ingen utgåva matchade den här titeln",
		"Bu başlıkla eşleşen bir sürüm bulunamadı",
		"Жоден реліз не відповідав цій назві",
		"没有发行版本与此标题匹配",
		"沒有發行版本與此標題相符",
		"Ingen udgivelse matchede denne titel",
		"Yksikään julkaisu ei vastannut tätä nimikettä",
		"Žádné vydání neodpovídalo tomuto titulu",
	}
	if len(sourceProblemText) != len(want) || len(languages) != len(want) {
		t.Fatalf("locale counts = text %d, languages %d, want %d", len(sourceProblemText), len(languages), len(want))
	}
	for locale, language := range languages {
		code, _, message := PlaybackSourceProblem(core.ErrKindCandidatesRejected, language)
		if code != "releases_rejected" || message != want[locale] {
			t.Errorf("locale %s rejection = (%q, %q), want (%q, %q)", language, code, message, "releases_rejected", want[locale])
		}
	}
}

func TestPlaybackSourceProblemTextUsesTypedDetailOnly(t *testing.T) {
	err := &detailedRejection{reason: core.PlaybackRejectionSceneDateMismatch}
	if got := PlaybackSourceProblemText(err, "en"); got != "No release matched this title: No indexed release matched this scene's date." {
		t.Fatalf("detailed rejection text = %q", got)
	}
	plain := errors.New("No indexed release matched this scene's date with token=secret")
	if got := PlaybackProblemDetail(plain); got != "" {
		t.Fatalf("untyped error text became client detail: %q", got)
	}
	unknown := &detailedRejection{reason: core.PlaybackRejectionReason(255)}
	if got := PlaybackProblemDetail(unknown); got != "" {
		t.Fatalf("unknown reason became client detail: %q", got)
	}
	if detail := PlaybackProblemDetail(err); len(detail) > 512 {
		t.Fatalf("client detail exceeds 512 bytes: %q", detail)
	}
	w := httptest.NewRecorder()
	if !WritePlaybackSourceProblem(w, err, "en") || strings.TrimSpace(w.Body.String()) != "No release matched this title" {
		t.Fatalf("single-line source problem exposed detail: %q", w.Body.String())
	}
}
