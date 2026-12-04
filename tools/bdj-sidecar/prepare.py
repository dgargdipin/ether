"""Apply the Ether changes to the verified libbluray 1.3.4 source."""
from pathlib import Path


def replace(file, before, after):
    path = Path(file)
    content = path.read_text()
    if content.count(before) != 1:
        raise SystemExit(f"Unexpected libbluray source: {file}")
    path.write_text(content.replace(before, after))


# Remove the optional dynamic AACS/BD+ loaders and keep only pass-through disc IO.
for name in ("aacs", "bdplus"):
    Path(f"src/libbluray/disc/{name}.c").write_text(
        "typedef int ether_disabled_disc_decoder;\n")

Path("src/libbluray/disc/dec.c").write_text(r"""/* Clear backups only. */
#include "dec.h"
#include "enc_info.h"
#include <string.h>
BD_DEC *dec_init(struct dec_dev *dev, struct bd_enc_info *info,
                 const char *keys, void *regs, void *read, void *write)
{
    (void)dev; (void)keys; (void)regs; (void)read; (void)write;
    memset(info, 0, sizeof(*info));
    return NULL;
}
void dec_close(BD_DEC **p) { *p = NULL; }
const uint8_t *dec_data(BD_DEC *p, int type) { (void)p; (void)type; return NULL; }
const uint8_t *dec_disc_id(BD_DEC *p) { (void)p; return NULL; }
void dec_start(BD_DEC *p, uint32_t n) { (void)p; (void)n; }
void dec_title(BD_DEC *p, uint32_t n) { (void)p; (void)n; }
void dec_application(BD_DEC *p, uint32_t n) { (void)p; (void)n; }
struct bd_file_s *dec_open_stream(BD_DEC *p, struct bd_file_s *fp, uint32_t id)
{ (void)p; (void)id; return fp; }
""")

replace("src/libbluray/bluray.c", "int bd_play(BLURAY *bd)\n", "int bd_play_from(BLURAY *bd, unsigned title)\n")
replace("src/libbluray/bluray.c", "    /* start playback from FIRST PLAY title */\n\n    result = _play_title(bd, BLURAY_TITLE_FIRST_PLAY);",
        """    /* A direct initial top-menu/title start skips first play. */
    if (title != BLURAY_TITLE_FIRST_PLAY)
        bd->title_type = title_hdmv;
    result = _play_title(bd, title);""")
replace("src/libbluray/bluray.c", "static int _try_play_title(BLURAY *bd, unsigned title)",
        "int bd_play(BLURAY *bd) { return bd_play_from(bd, BLURAY_TITLE_FIRST_PLAY); }\n\n"
        "static int _try_play_title(BLURAY *bd, unsigned title)")
replace("src/libbluray/bluray.h", "int  bd_play(BLURAY *bd);",
        "int  bd_play(BLURAY *bd);\nint bd_play_from(BLURAY *bd, unsigned title);")

java = "src/libbluray/bdj/java/org/videolan/"
replace("src/libbluray/bdj/java/java/awt/BDGraphicsBase.java",
        "        if ((sw == 0) || (sh == 0) || (dw == 0) || (dh == 0))",
        """        // Match AWT's no-op for an absent image.
        if (img == null) {
            return true;
        }

        if ((sw == 0) || (sh == 0) || (dw == 0) || (dh == 0))""")
replace(java + "Libbluray.java", 'System.setProperty("bluray.network.connected", "YES");',
        'System.setProperty("bluray.network.connected", "NO");')
# The legacy SocketImplFactory uses a removed Java 17 no-arg constructor.
# The SecurityManager and OS sandbox prohibit connections independently.
replace(java + "Libbluray.java", '''        /* hook sockets (limit network connections) */
        try {
            BDJSocketFactory.init();
        } catch (Throwable t) {
            System.err.println("Hooking socket factory failed: " + t + "\\n" + Logger.dumpStack(t));
        }

''', "")
replace(java + "BDJSecurityManager.java", '''        String enable = System.getProperty("bluray.network.connected");
        if (enable != null && enable.equals("YES"))
            return;
        deny(perm);''', "        deny(perm);")
file = "src/libbluray/bdj/bdj.c"
replace(file, '        "jre/lib/jli", "lib/jli",', '        "lib", "jre/lib/jli", "lib/jli",')
replace(file, '("-Xms256M");', '("-Xms32M");')
replace(file, '("-Xss2048k");', '''("-Xss512k");
    option[n++].optionString = str_printf("-Djava.io.tmpdir=%s", getenv("TMPDIR") ? getenv("TMPDIR") : "/tmp");
    option[n++].optionString = str_dup("-XX:+UseSerialGC");
    option[n++].optionString = str_dup("-XX:ActiveProcessorCount=2");
    option[n++].optionString = str_dup("-XX:ReservedCodeCacheSize=48m");
    option[n++].optionString = str_dup("-XX:CompressedClassSpaceSize=64m");
    option[n++].optionString = str_dup("-XX:MaxMetaspaceSize=96m");
    option[n++].optionString = str_dup("-XX:MaxDirectMemorySize=32m");''')

file = "src/libbluray/bdj/native/java_awt_BDFontMetrics.c"
replace(file, "#include <jni.h>", '#include <jni.h>\n#include <strings.h>\n#include "util/strutl.h"')
replace(file, '    BD_DEBUG(DBG_BDJ | DBG_CRIT, "BD-J font config support not compiled in\\n");',
        '''    /* Deterministic offscreen logical fonts, independent of the host's desktop. */
    const char *dir = getenv("ETHER_BDJ_FONTS");
    if (dir) {
        const char *family = "Sans";
        if (!strcasecmp(font_family, "serif") || !strcasecmp(font_family, "dejavu serif"))
            family = "Serif";
        if (!strncasecmp(font_family, "mono", 4) || !strcasecmp(font_family, "dejavu sans mono"))
            family = "SansMono";
        const char *style = "";
        if (font_style & 2) {
            const int serif = !strcmp(family, "Serif");
            style = (font_style & 1) ? (serif ? "-BoldItalic" : "-BoldOblique")
                                     : (serif ? "-Italic" : "-Oblique");
        } else if (font_style & 1) {
            style = "-Bold";
        }
        filename = str_printf("%s/DejaVu%s%s.ttf", dir, family, style);
    }''')
replace(java + "Libbluray.java", '            case 406: key = HRcEvent.VK_COLORED_KEY_3; break;', '''
            case 406: key = HRcEvent.VK_COLORED_KEY_3; break;
            case 413: key = HRcEvent.VK_STOP; break;
            case 415: key = HRcEvent.VK_PLAY; break;
            case 424: key = HRcEvent.VK_TRACK_PREV; break;
            case 425: key = HRcEvent.VK_TRACK_NEXT; break;
            case 461: key = KeyEvent.VK_ESCAPE; break;
            case 19: key = KeyEvent.VK_PAUSE; break;''')
