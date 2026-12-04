package frontend

import (
	"errors"
	"fmt"

	"github.com/braedonsaunders/ether/internal/transcode"
	"golang.org/x/text/language"
)

// In playbackErrorLocaleMatcher order. Keep viewer names off client responses.
var videoEncoderCapacityText = [...]string{
	"The server is already converting video for %d other streams. " + transcode.VideoEncoderCapacityAdvice,
	"Der Server konvertiert bereits Video für %d andere Streams. Versuche es gleich noch einmal oder wähle eine niedrigere Qualität.",
	"El servidor ya está convirtiendo vídeo para otras transmisiones (%d). Vuelve a intentarlo en un momento o elige una calidad inferior.",
	"Le serveur convertit déjà des vidéos pour d’autres flux (%d). Réessaie dans un instant ou choisis une qualité inférieure.",
	"Il server sta già convertendo video per altri flussi (%d). Riprova tra poco o scegli una qualità inferiore.",
	"サーバーはすでに他の %d 本のストリームの動画を変換しています。少し待ってから再試行するか、画質を下げてください。",
	"서버가 이미 다른 스트림 %d개의 동영상을 변환 중입니다. 잠시 후 다시 시도하거나 화질을 낮추세요.",
	"De server zet al video om voor %d andere streams. Probeer het zo opnieuw of kies een lagere kwaliteit.",
	"Serveren konverterer allerede video for %d andre strømmer. Prøv igjen om et øyeblikk, eller velg lavere kvalitet.",
	"Serwer konwertuje już wideo dla innych strumieni (%d). Spróbuj ponownie za chwilę lub wybierz niższą jakość.",
	"O servidor já está convertendo vídeo para outras transmissões (%d). Tente novamente em instantes ou escolha uma qualidade menor.",
	"Сервер уже преобразует видео для других потоков (%d). Попробуйте чуть позже или выберите более низкое качество.",
	"Servern konverterar redan video för %d andra strömmar. Försök igen om en stund eller välj lägre kvalitet.",
	"Sunucu zaten diğer yayınlar (%d) için video dönüştürüyor. Biraz sonra tekrar deneyin veya daha düşük görüntü kalitesi seçin.",
	"Сервер уже перетворює відео для інших потоків (%d). Спробуйте за мить або виберіть нижчу якість.",
	"服务器正在为其他 %d 路视频流转换视频。请稍后重试，或选择较低画质。",
	"伺服器正在為其他 %d 路串流轉換影片。請稍後再試，或選擇較低畫質。",
	"Serveren konverterer allerede video for %d andre streams. Prøv igen om et øjeblik, eller vælg en lavere kvalitet.",
	"Palvelin muuntaa jo videota muille suoratoistoille (%d). Yritä hetken kuluttua uudelleen tai valitse heikompi kuvanlaatu.",
	"Server už převádí video pro jiné streamy (%d). Zkuste to znovu za chvíli nebo vyberte nižší kvalitu.",
}

// VideoEncoderCapacityMessage localizes an exhausted local video budget.
func VideoEncoderCapacityMessage(err error, languages ...string) string {
	var capacity *transcode.EncoderCapacityError
	if !errors.As(err, &capacity) {
		return ""
	}
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	if locale == 0 && capacity.Running == 1 {
		return "The server is already converting video for 1 other stream. " + transcode.VideoEncoderCapacityAdvice
	}
	return fmt.Sprintf(videoEncoderCapacityText[locale], capacity.Running)
}
