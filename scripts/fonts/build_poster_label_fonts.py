"""Build the Posters Studio label fonts in internal/overlays/labelfonts.

Each font is the family's Bold from github.com/google/fonts (SIL OFL 1.1,
no Reserved Font Name), checked against a pinned sha256:

- variable families are instanced at wght 700 (Inter also at opsz 18, which
  matches Google Fonts' "Inter 18pt Bold" to within one font unit);
- a font whose glyphs carry their own hinting programs loses its hinting
  (they made drawing several times slower for nothing visible at poster
  sizes); a font with only a font-wide setup keeps it, as FreeType then
  picks its hinter by it;
- a family with no U+2605 BLACK STAR gets Inter Bold's, scaled by the ratio
  of the two fonts' cap heights, as the labels print "★ 86".

    pip install fonttools pillow==13.0.0
    python -I build_poster_label_fonts.py <source dir> <out dir>

<source dir> holds the downloaded google/fonts files under their own names
(the script prints the URLs of any that are missing).

Poster labels are laid out with whole-pixel advances, as FreeType's default
(auto-)hinting gives them; they don't follow from the outlines alone. For
each font the build also writes <font>.adv: the hinted advance of every
label character at every whole pixel size from ADV_MIN to ADV_MAX, as a
signed byte difference from the rounded outline advance, measured with
Pillow 13.0.0 (FreeType 2.14.3).
"""
import hashlib
import os
import struct
import sys

from fontTools.pens.transformPen import TransformPen
from fontTools.pens.ttGlyphPen import TTGlyphPen
from fontTools.ttLib import TTFont
from fontTools.varLib import instancer
from PIL import ImageFont

GF = "https://raw.githubusercontent.com/google/fonts/main/"

# key: (source path in google/fonts, sha256, variable axes or None)
FAMILIES = {
    "inter": ("ofl/inter/Inter[opsz,wght].ttf",
              "29160a80ff49ddcab2c97711247e08b1fab27a484a329ce8b813d820dc559031", {"opsz": 18, "wght": 700}),
    "oswald": ("ofl/oswald/Oswald[wght].ttf",
               "5b38c246e255a12f5712d640d56bcced0472466fc68983d2d0410ec0457c2817", {"wght": 700}),
    "montserrat": ("ofl/montserrat/Montserrat[wght].ttf",
                   "0f7b311b2f3279e4eef9b2f968bcdbab6e28f4daeb1f049f4f278a902bcd82f7", {"wght": 700}),
    "barlowcondensed": ("ofl/barlowcondensed/BarlowCondensed-Bold.ttf",
                        "e476562ec9c1e16cf16475895b511f08c804f438cc9a9f80a44ea50a0eeb5b65", None),
    "spacegrotesk": ("ofl/spacegrotesk/SpaceGrotesk[wght].ttf",
                     "acad6de1fc93436f5c0f1f4137751ef04f1aea3063e7036535970ffcfbd79f72", {"wght": 700}),
    "rubik": ("ofl/rubik/Rubik[wght].ttf",
              "1b3a7437ba2af80e465e773ed60c5036d1ba6ace492d89046dbcf18fb31e4e88", {"wght": 700}),
}

STAR = 0x2605

ADV_MIN, ADV_MAX = 6, 200
# Printable ASCII, Latin-1 and the label punctuation and marks.
ADV_CHARS = [chr(c) for c in range(0x20, 0x7F)] + [chr(c) for c in range(0xA0, 0x100)] + list("•·★–—‘’“”…")


def load(src_dir: str, key: str) -> TTFont:
    path, digest, axes = FAMILIES[key]
    local = os.path.join(src_dir, os.path.basename(path))
    if not os.path.exists(local):
        raise SystemExit(f"missing {local}: download {GF}{path}")
    data = open(local, "rb").read()
    if hashlib.sha256(data).hexdigest() != digest:
        raise SystemExit(f"{local}: not the pinned file; check it and update the digest")
    font = TTFont(local)
    if axes:
        font = instancer.instantiateVariableFont(font, axes, updateFontNames=True)
    return font


def strip_glyph_hinting(font: TTFont) -> None:
    glyf = font["glyf"]
    if "fpgm" not in font or not any(getattr(glyf[n], "program", None) for n in glyf.keys()):
        return
    for tag in ("fpgm", "prep", "cvt ", "cvar", "hdmx", "LTSH", "VDMX"):
        if tag in font:
            del font[tag]
    for name in glyf.keys():
        glyf[name].removeHinting()


def add_star(font: TTFont, inter: TTFont) -> None:
    if STAR in font.getBestCmap():
        return
    scale = font["OS/2"].sCapHeight / inter["OS/2"].sCapHeight
    src = inter.getGlyphSet()[inter.getBestCmap()[STAR]]
    pen = TTGlyphPen(None)
    src.draw(TransformPen(pen, (scale, 0, 0, scale, 0, 0)))
    glyph = pen.glyph()
    name = "uni2605"
    font.setGlyphOrder(font.getGlyphOrder() + [name])
    font["glyf"][name] = glyph
    glyph.recalcBounds(font["glyf"])
    font["hmtx"][name] = (round(src.width * scale), glyph.xMin)
    for table in font["cmap"].tables:
        if table.isUnicode():
            table.cmap[STAR] = name


def write_advances(font: TTFont, path: str, out: str) -> None:
    cmap = font.getBestCmap()
    upem = font["head"].unitsPerEm
    hmtx = font["hmtx"]
    chars = [c for c in ADV_CHARS if ord(c) in cmap]
    body = bytearray()
    for ppem in range(ADV_MIN, ADV_MAX + 1):
        face = ImageFont.truetype(path, ppem, layout_engine=ImageFont.Layout.BASIC)
        for c in chars:
            outline = hmtx[cmap[ord(c)]][0] * ppem / upem
            delta = int(face.getlength(c)) - int(outline + 0.5)
            if not -128 <= delta <= 127:
                raise SystemExit(f"{path}: advance of {c!r} at {ppem}px is out of range")
            body += struct.pack(">b", delta)
    head = b"ETHADV1\0" + struct.pack(">HHH", ADV_MIN, ADV_MAX, len(chars))
    head += b"".join(struct.pack(">I", ord(c)) for c in chars)
    with open(out, "wb") as f:
        f.write(head + bytes(body))


def main() -> None:
    src_dir, out = sys.argv[1], sys.argv[2]
    inter = load(src_dir, "inter")
    for key in FAMILIES:
        font = load(src_dir, key)
        strip_glyph_hinting(font)
        add_star(font, inter)
        path = os.path.join(out, key + "-bold.ttf")
        font.save(path)
        write_advances(TTFont(path), path, os.path.join(out, key + "-bold.adv"))


if __name__ == "__main__":
    main()
