import { afterEach, describe, expect, it } from "vitest";
import {
  chooseSkin,
  skinSwatches,
  skinTokens,
  storedVelaSkin,
  viewerGuid,
} from "../lib/vela-skin-theme";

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
  });
});
