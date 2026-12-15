package frontend

// In playbackErrorLocaleMatcher order.
var unreleasedText = [...]struct{ coming, play, expected, unconfirmed, unaired, date string }{
	{"Coming %s · not playable yet", "%s isn't out until %s", "Expected for home viewing on %s", "No playable release confirmed yet", "Unaired", "2 Jan 2006"},
	{"Erscheint am %s · noch nicht abspielbar", "%s erscheint erst am %s", "Für zu Hause ab %s erwartet", "Noch keine abspielbare Version bestätigt", "Noch nicht ausgestrahlt", "02.01.2006"},
	{"Disponible el %s · aún no se puede reproducir", "%s no se estrena hasta el %s", "Fecha prevista para ver en casa: %s", "Aún no hay una versión disponible confirmada", "Sin emitir", "02/01/2006"},
	{"Disponible le %s · lecture pas encore possible", "%s ne sort que le %s", "Sortie à domicile prévue le %s", "Aucune version disponible confirmée pour le moment", "Pas encore diffusé", "02/01/2006"},
	{"In arrivo il %s · non ancora riproducibile", "%s esce il %s", "Disponibilità per la visione a casa prevista il %s", "Nessuna versione riproducibile ancora confermata", "Non ancora trasmesso", "02/01/2006"},
	{"%s公開予定 · まだ再生できません", "%sは%sまで公開されません", "自宅での視聴は%sからの予定", "再生できるバージョンはまだ確認できていません", "未放送", "2006年1月2日"},
	{"%s 공개 예정 · 아직 재생할 수 없음", "%s은(는) %s에 공개됩니다", "집에서 볼 수 있는 날짜는 %s로 예정되어 있습니다", "아직 재생할 수 있는 버전이 확인되지 않았습니다", "미방영", "2006년 1월 2일"},
	{"Verschijnt op %s · nog niet afspeelbaar", "%s verschijnt pas op %s", "Naar verwachting thuis te zien op %s", "Nog geen afspeelbare versie bevestigd", "Nog niet uitgezonden", "02-01-2006"},
	{"Kommer %s · kan ikke spilles av ennå", "%s kommer ikke før %s", "Forventet tilgjengelig hjemme fra %s", "Ingen avspillbar versjon bekreftet ennå", "Ikke sendt", "02.01.2006"},
	{"Premiera %s · jeszcze nie można odtworzyć", "%s ukaże się dopiero %s", "Przewidywana data premiery do obejrzenia w domu: %s", "Nie potwierdzono jeszcze wersji do odtworzenia", "Jeszcze nieemitowany", "02.01.2006"},
	{"Estreia em %s · ainda não pode ser reproduzido", "%s só estreia em %s", "Previsão para assistir em casa: %s", "Nenhuma versão disponível confirmada ainda", "Ainda não exibido", "02/01/2006"},
	{"Выходит %s · пока недоступно для просмотра", "«%s» выйдет только %s", "Ожидаемая дата выхода для домашнего просмотра: %s", "Пока нет подтверждённой версии для просмотра", "Ещё не вышло в эфир", "02.01.2006"},
	{"Kommer %s · går inte att spela upp ännu", "%s släpps först %s", "Väntas kunna ses hemma från %s", "Ingen spelbar version bekräftad ännu", "Inte sänt ännu", "2006-01-02"},
	{"Yayın tarihi %s · henüz oynatılamıyor", "%s, %s tarihine kadar yayınlanmayacak", "Evde izleme için beklenen tarih: %s", "Oynatılabilir bir sürüm henüz doğrulanmadı", "Henüz yayınlanmadı", "02.01.2006"},
	{"Виходить %s · поки недоступно для перегляду", "«%s» вийде лише %s", "Очікувана дата виходу для домашнього перегляду: %s", "Поки немає підтвердженої версії для перегляду", "Ще не вийшло в ефір", "02.01.2006"},
	{"%s上线 · 暂时无法播放", "《%s》要到%s才会上线", "预计%s可在家观看", "尚未确认有可播放的版本", "未播出", "2006年1月2日"},
	{"%s上線 · 暫時無法播放", "《%s》要到%s才會上線", "預計%s可在家觀看", "尚未確認有可播放的版本", "未播出", "2006年1月2日"},
	{"Kommer %s · kan endnu ikke afspilles", "%s udkommer først %s", "Forventes at kunne ses hjemme fra %s", "Ingen version til afspilning bekræftet endnu", "Ikke sendt endnu", "02.01.2006"},
	{"Julkaistaan %s · ei vielä katsottavissa", "%s julkaistaan vasta %s", "Arvioitu kotikatselun alkamispäivä: %s", "Katsottavaa versiota ei ole vielä vahvistettu", "Ei vielä esitetty", "2.1.2006"},
	{"Vyjde %s · zatím nelze přehrát", "%s vyjde až %s", "Předpokládané vydání pro domácí sledování: %s", "Zatím není potvrzena žádná verze k přehrání", "Dosud neodvysíláno", "2.1.2006"},
}
