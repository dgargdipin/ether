// Ether's Home row title and section-label adapter for the pinned Jellyfin Web.
// Personal Home rows carry ids.PersonalViewBit (1<<62) in the ids.View (4) GUID
// namespace; real libraries never set that bit and keep LatestFromLibrary.
(() => {
    const labels = {
        'ab': 'Ether ицәаҳәақәеи ааигәа иацҵоуи',
        'af': 'Ether-rye en onlangs bygevoeg',
        'ar': 'صفوف Ether والمضاف حديثًا',
        'ar-sa': 'صفوف Ether والمضاف حديثًا',
        'as': 'Ether শাৰীসমূহ আৰু শেহতীয়াকৈ যোগ কৰা',
        'az': 'Ether sətirləri və son əlavə edilənlər',
        'be': 'Радкі Ether і нядаўна дададзенае',
        'be-by': 'Радкі Ether і нядаўна дададзенае',
        'bg': 'Редове на Ether и наскоро добавено',
        'bg-bg': 'Редове на Ether и наскоро добавено',
        'bn': 'Ether সারি এবং সম্প্রতি যোগ করা',
        'bn-bd': 'Ether সারি এবং সম্প্রতি যোগ করা',
        'br': 'Linennoù Ether ha ouzhpennet nevez zo',
        'bs': 'Ether redovi i nedavno dodano',
        'ca': 'Files d\'Ether i afegits recentment',
        'ch': 'Lina\'la\' Ether yan nuebu na ma\'addå',
        'ckb': 'ڕیزەکانی Ether و بەم دواییە زیادکراوەکان',
        'cs': 'Řádky Ether a nedávno přidané',
        'cy': 'Rhesi Ether ac ychwanegwyd yn ddiweddar',
        'da': 'Ether-rækker og nyligt tilføjet',
        'de': 'Ether-Reihen und kürzlich hinzugefügt',
        'dv': 'Ether ބަރިތަކާއި ފަހުން އިތުރުކުރެވުނު ތަކެތި',
        'el': 'Σειρές Ether και πρόσφατα προστιθέμενα',
        'en': 'Ether rows and recently added',
        'en-gb': 'Ether rows and recently added',
        'en-us': 'Ether rows and recently added',
        'eo': 'Vicoj de Ether kaj plej novaj',
        'es': 'Filas de Ether y añadidos recientemente',
        'es-419': 'Filas de Ether y agregados recientemente',
        'es-ar': 'Filas de Ether y agregados recientemente',
        'es-do': 'Filas de Ether y agregados recientemente',
        'es-mx': 'Filas de Ether y agregados recientemente',
        'et': 'Etheri read ja viimati lisatud',
        'eu': 'Ether errenkadak eta berriki gehituak',
        'fa': 'ردیف‌های Ether و جدیدترین‌ها',
        'fi': 'Ether-rivit ja viimeksi lisätyt',
        'fil': 'Mga hilera ng Ether at kamakailang idinagdag',
        'fo': 'Ether-røðir og nýliga innlagt',
        'fr': 'Rangées Ether et ajouts récents',
        'fr-ca': 'Rangées Ether et ajouts récents',
        'ga': 'Sraitheanna Ether agus curtha leis le déanaí',
        'gl': 'Filas de Ether e engadidos recentemente',
        'gsw': 'Ether-Reihe und chürzlich dezuegfüegt',
        'gu': 'Ether હરોળો અને તાજેતરમાં ઉમેરેલું',
        'he': 'שורות Ether ונוספו לאחרונה',
        'he-il': 'שורות Ether ונוספו לאחרונה',
        'hi': 'Ether पंक्तियाँ और हाल ही में जोड़े गए',
        'hi-in': 'Ether पंक्तियाँ और हाल ही में जोड़े गए',
        'hr': 'Ether redovi i nedavno dodano',
        'ht': 'Ranje Ether ak sa ki fenk ajoute',
        'hu': 'Ether-sorok és nemrég hozzáadottak',
        'hy': 'Ether տողեր և վերջերս ավելացվածներ',
        'id': 'Baris Ether dan baru ditambahkan',
        'is': 'Ether-raðir og nýlega bætt við',
        'is-is': 'Ether-raðir og nýlega bætt við',
        'it': 'Righe Ether e aggiunti di recente',
        'ja': 'Etherの行と最近追加されたメディア',
        'jbo': 'la .ether. linji .e lo pu zi se jmina',
        'ka': 'Ether-ის მწკრივები და ახლახან დამატებული',
        'kab': 'Ijerriḍen n Ether d wid yettwarnan melmi kan',
        'kk': 'Ether қатарлары және жақында қосылғандар',
        'kn': 'Ether ಸಾಲುಗಳು ಮತ್ತು ಇತ್ತೀಚೆಗೆ ಸೇರಿಸಲಾದವು',
        'ko': 'Ether 행 및 최근 추가된 미디어',
        'kw': 'Resow Ether ha keworrys a-dhiwedhes',
        'ky': 'Ether саптары жана жакында кошулгандар',
        'lb': 'Ether-Reien a rezent derbäigesat',
        'lt': 'Ether eilutės ir neseniai pridėta',
        'lt-lt': 'Ether eilutės ir neseniai pridėta',
        'lv': 'Ether rindas un nesen pievienotie',
        'mg': 'Andalana Ether sy vao nampiana',
        'mi': 'Ngā rārangi Ether me ngā mea hou kua tāpirihia',
        'mk': 'Редови на Ether и неодамна додадени',
        'ml': 'Ether വരികളും അടുത്തിടെ ചേർത്തവയും',
        'mn': 'Ether мөрүүд болон сүүлд нэмэгдсэн',
        'mr': 'Ether ओळी आणि अलीकडे जोडलेले',
        'ms': 'Baris Ether dan baru ditambah',
        'mt': 'Ringieli ta\' Ether u miżjuda riċentement',
        'my': 'Ether အတန်းများနှင့် မကြာသေးမီက ထည့်သွင်းထားသည်များ',
        'nb': 'Ether-rader og nylig lagt til',
        'nds': 'Ether-Reegen un neelich toföögt',
        'ne': 'Ether पङ्क्तिहरू र हालसालै थपिएका',
        'nl': 'Ether-rijen en onlangs toegevoegd',
        'nn': 'Ether-rader og nyleg lagt til',
        'oc': 'Rengadas Ether e aponduts recentament',
        'pa': 'Ether ਕਤਾਰਾਂ ਅਤੇ ਹਾਲ ਹੀ ਵਿੱਚ ਸ਼ਾਮਲ ਕੀਤੇ',
        'pl': 'Rzędy Ether i ostatnio dodane',
        'pr': 'Ether rows \'n fresh plunder',
        'pt': 'Linhas do Ether e adicionados recentemente',
        'pt-br': 'Linhas do Ether e adicionados recentemente',
        'pt-pt': 'Linhas do Ether e adicionados recentemente',
        'ro': 'Rânduri Ether și adăugate recent',
        'ru': 'Ряды Ether и недавно добавленные',
        'si': 'Ether පේළි සහ මෑතකදී එක් කළ දෑ',
        'sk': 'Riadky Ether a nedávno pridané',
        'sl': 'Vrstice Ether in nedavno dodano',
        'sl-si': 'Vrstice Ether in nedavno dodano',
        'so': 'Safafka Ether iyo kuwii ugu dambeeyay ee lagu daray',
        'sq': 'Rreshtat Ether dhe të shtuara së fundmi',
        'sr': 'Ether редови и недавно додато',
        'sv': 'Ether-rader och nyligen tillagda',
        'sw': 'Safu za Ether na zilizoongezwa hivi karibuni',
        'ta': 'Ether வரிசைகள் மற்றும் சமீபத்தில் சேர்க்கப்பட்டவை',
        'te': 'Ether వరుసలు మరియు ఇటీవల జోడించినవి',
        'th': 'แถว Ether และที่เพิ่มล่าสุด',
        'tr': 'Ether satırları ve son eklenenler',
        'ug': 'Ether قۇرلىرى ۋە يېقىندا قوشۇلغانلار',
        'uk': 'Рядки Ether і нещодавно додані',
        'ur': 'Ether قطاریں اور تازہ ترین شامل کردہ',
        'ur-pk': 'Ether قطاریں اور تازہ ترین شامل کردہ',
        'uz': 'Ether qatorlari va yaqinda qo\'shilganlar',
        'vi': 'Hàng Ether và mới thêm gần đây',
        'zh': 'Ether 行与最近添加',
        'zh-cn': 'Ether 行与最近添加',
        'zh-hk': 'Ether 列同近排新增',
        'zh-tw': 'Ether 列與最新新增',
        'zu': 'Imigqa ye-Ether nokusanda kufakwa'
    };

    const latestMediaOption = '<option value="latestmedia">${HeaderLatestMedia}</option>';

    function personalView(id) {
        return /^0{15}4[4-7][0-9a-f]{15}$/i.test(String(id || '').replace(/-/g, ''));
    }

    function rowTitle(view, globalize, escapedName) {
        if (view && personalView(view.Id)) return escapedName;
        return globalize.translate('LatestFromLibrary', escapedName);
    }

    function sectionLabel(locale) {
        const key = String(locale || '').replace(/_/g, '-').toLowerCase();
        if (labels[key]) return labels[key];
        const base = key.replace(/-.*/, '');
        if (labels[base]) return labels[base];
        return labels['en-us'];
    }

    function escapeHtml(text) {
        return String(text)
            .replace(/&/g, '&amp;')
            .replace(/</g, '&lt;')
            .replace(/>/g, '&gt;')
            .replace(/"/g, '&quot;');
    }

    function translateHomeForm(html, globalize) {
        const raw = (html && html.default) || html;
        const locale = globalize && typeof globalize.getCurrentLocale === 'function' ? globalize.getCurrentLocale() : '';
        const option = '<option value="latestmedia">' + escapeHtml(sectionLabel(locale)) + '</option>';
        return globalize.translateHtml(String(raw).split(latestMediaOption).join(option), 'core');
    }

    window.__etherHome = { labels, personalView, rowTitle, sectionLabel, translateHomeForm };
})();
