"""Render PostersPlus reference posters for Ether's fidelity review.

Usage (see README.md in this directory):

    python -I render_reference.py <postersplus checkout> <review dir>

Reads <review dir>/base/{original,textless,logo}.png and facts.json (written by
Ether's TestPostersPlusFidelity) and every <review dir>/designs/<id>.query,
then calls the upstream portrait compositor offline with the same art, logo,
canvas and facts. Writes <review dir>/postersplus/<id>.png and version.json.

PostersPlus is AGPL-3.0. This script only imports it from the path given;
nothing from it is copied into Ether. No network access and no keys: the
render inputs are passed directly, so no TMDB/MDBList call is made.
"""
import json
import os
import subprocess
import sys
from urllib.parse import parse_qsl, urlsplit


def main() -> None:
    upstream, review = os.path.abspath(sys.argv[1]), os.path.abspath(sys.argv[2])
    sys.path.insert(0, upstream)
    import config  # noqa: E402  (upstream module)
    config.BADGE_DIR = os.path.join(upstream, "badges")
    import main as pp  # noqa: E402
    import param_aliases  # noqa: E402
    from discovery import DiscoveryMeta  # noqa: E402
    from PIL import Image  # noqa: E402

    base = os.path.join(review, "base")
    facts = json.load(open(os.path.join(base, "facts.json")))
    out_dir = os.path.join(review, "postersplus")
    os.makedirs(out_dir, exist_ok=True)
    designs = sorted(f for f in os.listdir(os.path.join(review, "designs")) if f.endswith(".query"))
    for name in designs:
        text = open(os.path.join(review, "designs", name)).read().strip()
        query = urlsplit(text).query if ("?" in text or "://" in text) else text
        params = {}
        for key, value in param_aliases.expand(parse_qsl(query, keep_blank_values=True)):
            params.setdefault(key, value)
        landscape = pp._normalise_shape(params.get("shape")) == "landscape"
        cfg = pp.build_request_config(params)
        if landscape:
            # Landscape renders take the 16:9 backdrop; "original" art carries
            # its own printed title and gets no logo of ours.
            original = cfg.landscape_art == "original"
            art_name = "landscape_original.png" if original else "landscape_textless.png"
            render = pp.build_landscape
        else:
            cfg = pp._scale_render_cfg(cfg)
            original = cfg.use_original_art
            art_name = "original.png" if original else "textless.png"
            render = pp.build_poster
        size = (1000, 563) if landscape else (500, 750)
        override = os.path.join(review, "designs", name[:-len(".query")] + ".base")
        if os.path.exists(override):
            # Probe designs name their own art: "flat:#rrggbb" or a base file,
            # plus "logo" to composite the title logo.
            words = open(override).read().split()
            art_name, wants_logo = words[0], "logo" in words[1:]
        else:
            wants_logo = not (original or cfg.textless)
        if art_name.startswith("flat:#"):
            rgb = tuple(int(art_name[6 + i:8 + i], 16) for i in (0, 2, 4))
            art = Image.new("RGBA", size, rgb + (255,))
        else:
            art = Image.open(os.path.join(base, art_name)).convert("RGBA")
        logo = Image.open(os.path.join(base, "logo.png")).convert("RGBA") if wants_logo else None
        result = render(
            art, facts["score100"], facts["genre"], cfg,
            logo=logo,
            discovery_meta=DiscoveryMeta(is_new_season=facts["newSeason"]),
            quality_tokens=list(facts["quality"]),
            release_year=str(facts["year"]),
            media_kind=facts["kind"],
            age_rating=facts["ageYears"],
            certification=facts["contentRating"],
        )
        result.convert("RGB").save(os.path.join(out_dir, name[:-len(".query")] + ".png"))
        print(f"{name}: rendered from {art_name}")
    commit = subprocess.run(["git", "-C", upstream, "log", "-1", "--format=%H %cI"],
                            capture_output=True, text=True).stdout.strip()
    json.dump({"upstream": "UmbraProjects/PostersPlus", "commit": commit,
               "pillow": Image.__version__, "python": sys.version.split()[0]},
              open(os.path.join(out_dir, "version.json"), "w"), indent=2)


if __name__ == "__main__":
    main()
