import { afterEach, describe, expect, it } from "vitest";
import {
  chooseSkin,
  skinAssetBase,
  skinSwatches,
  skinTokens,
  storedVelaSkin,
  viewerGuid,
} from "../lib/vela-skin-theme";
import { parsePortalArt } from "../components/SkinPortalArt";

describe("vela skin theme for the viewer portal", () => {
  afterEach(() => localStorage.clear());

  it("builds the Vela viewer id the server issues", () => {
    expect(viewerGuid(1)).toBe("00000000000000020000000000000001");
    expect(viewerGuid(255)).toBe("000000000000000200000000000000ff");
  });

  it("reads the viewer's own Vela pick before the browser-wide one", () => {
    localStorage.setItem("vela.pref.skin", "mochi");
    expect(storedVelaSkin("https://media.test", 7)).toBe("mochi");
    localStorage.setItem(`vela.pref.skin.https://media.test.${viewerGuid(7)}`, "kids");
    expect(storedVelaSkin("https://media.test", 7)).toBe("kids");
    // Another viewer's pick on the same browser is not this viewer's.
    expect(storedVelaSkin("https://media.test", 8)).toBe("mochi");
    localStorage.setItem("vela.pref.skin", "<script>");
    expect(storedVelaSkin("https://media.test", 9)).toBe("");
  });

  it("follows a forced owner skin, else the viewer, else the default", () => {
    expect(chooseSkin({ defaultSkinId: "marquee", force: true }, "kids")).toBe("marquee");
    expect(chooseSkin({ defaultSkinId: "marquee" }, "kids")).toBe("kids");
    expect(chooseSkin({ defaultSkinId: "marquee" }, "")).toBe("marquee");
    expect(chooseSkin(null, "")).toBe("");
  });

  it("takes swatches from installed skins, then the catalog, then the built-ins", () => {
    const appearance = { documents: [{ id: "neon", swatches: ["#000000", "#ffffff", "#ff00ff"] }] };
    expect(skinSwatches("neon", appearance, null)).toEqual(["#000000", "#ffffff", "#ff00ff"]);
    expect(
      skinSwatches("mochi", null, {
        documents: [{ id: "mochi", swatches: ["#111111", "#eeeeee", "#ff99cc"] }],
      }),
    ).toEqual(["#111111", "#eeeeee", "#ff99cc"]);
    expect(skinSwatches("cinematic", null, null)).toEqual(["#0b0f17", "#eef4fb", "#6ee7df"]);
    expect(skinSwatches("unknown", null, null)).toBeNull();
  });

  it("never shifts colours into the wrong roles or emits non-colours as CSS", () => {
    // The server accepts other CSS colour spellings in a skin; such a skin
    // is skipped whole rather than recoloured by dropping one entry.
    const odd = {
      documents: [
        { id: "odd", swatches: ["rgb(1, 2, 3)", "#ffffff", "#ff00ff"] },
        { id: "wide", swatches: ["#000000", "#ffffff", "#ff0000", "url(evil)"] },
        { id: "short", swatches: ["#000000", "#ffffff"] },
      ],
    };
    expect(skinSwatches("odd", odd, null)).toBeNull();
    expect(skinSwatches("wide", odd, null)).toEqual(["#000000", "#ffffff", "#ff0000"]);
    expect(skinSwatches("short", odd, null)).toBeNull();
    // Even handed unparsable colours directly, tokens stay plain numbers.
    const { tokens } = skinTokens(["red; } body { display:none", "#zzz", ""]);
    for (const value of Object.values(tokens)) expect(value).toMatch(/^\d+ \d+ \d+$/);
    expect(tokens["--ch-bg"]).toBe("0 0 0");
  });

  it("derives the console tokens from a skin's three colours", () => {
    const { tokens, dark } = skinTokens(["#1b1524", "#f9eefb", "#f49ac2"]);
    expect(dark).toBe(true);
    expect(tokens["--ch-bg"]).toBe("27 21 36");
    expect(tokens["--ch-fg"]).toBe("249 238 251");
    expect(tokens["--ch-primary"]).toBe("244 154 194");
    // Text on the pink accent is the skin's dark background, which reads better than white.
    expect(tokens["--ch-primary-fg"]).toBe("27 21 36");
    expect(skinTokens(["#ffffff", "#111111", "#2563eb"]).dark).toBe(false);
    expect(skinTokens(["#ffffff", "#111111", "#2563eb"]).tokens["--ch-primary-fg"]).toBe(
      "255 255 255",
    );
  });

  it("puts a light skin's dark text on a bright accent neither its background nor white reads on", () => {
    const { tokens, dark } = skinTokens(["#FFF8EE", "#1B2550", "#FFC93C"]);
    expect(dark).toBe(false);
    expect(tokens["--ch-primary-fg"]).toBe("27 37 80");
  });

  it("finds an installed skin's asset folder, and none for a built-in", () => {
    const appearance = {
      documents: [
        { id: "kids-chalk", url: "/vela/v0/appearance/skins/kids-chalk/1.0.2.json" },
        { id: "odd", url: "https://example.com/skins/odd/1.json" },
      ],
    };
    expect(skinAssetBase("kids-chalk", appearance)).toBe(
      "/vela/v0/appearance/skins/kids-chalk/1.0.2/",
    );
    expect(skinAssetBase("odd", appearance)).toBe("");
    expect(skinAssetBase("kids", appearance)).toBe("");
    expect(skinAssetBase("kids-chalk", null)).toBe("");
  });

  it("keeps only safe portal art from a skin's portal.json", () => {
    const art = parsePortalArt({
      background: "paper.svg",
      art: [
        { src: "teddy.svg", left: "3%", top: "40%", width: 120, rotate: -6, motion: "sway" },
        { src: "../secret.svg", left: "1%", width: 40 },
        { src: "https://example.com/x.svg", width: 40 },
        { src: "star.svg", width: "url(x)" },
        {
          src: "star.svg",
          width: "40px",
          top: "expression(alert(1))",
          rotate: 900,
          opacity: 4,
          motion: "spin",
          small: true,
        },
      ],
    });
    expect(art).toEqual({
      background: "paper.svg",
      art: [
        {
          src: "teddy.svg",
          left: "3%",
          top: "40%",
          width: "120px",
          rotate: -6,
          opacity: 1,
          motion: "sway",
          small: false,
        },
        { src: "star.svg", width: "40px", rotate: 180, opacity: 1, small: true },
      ],
    });
    expect(parsePortalArt({ background: "javascript:alert(1)" })).toBeNull();
    expect(parsePortalArt([])).toBeNull();
    expect(
      parsePortalArt({ art: Array.from({ length: 40 }, () => ({ src: "a.svg", width: 10 })) })?.art,
    ).toHaveLength(24);
  });
});
