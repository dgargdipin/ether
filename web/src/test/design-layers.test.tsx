import { fireEvent, render, screen, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { normalizeDesignLayers, type DesignLayers } from "../pages/metadata/designLayers";
import {
  applyPresetById,
  applyStyleOverride,
  detectPresetId,
  inferOverlaysEnabled,
  normalizeOverlays,
  resolveRuleSettings,
  snapshotAsStyleOverride,
} from "../pages/metadata/model";
import {
  LayerFontControl,
  LogoBoxControls,
  PosterFramingControls,
  ShadeBandControls,
} from "../pages/metadata/studio/DesignLayerControls";
import { listPosterLayers, removePosterElement } from "../pages/metadata/studio/elements";
import { PresetsPopover } from "../pages/metadata/studio/PresetsPopover";

describe("exact Studio layers", () => {
  it("clamps to the documented ranges and drops empty sections", () => {
    expect(normalizeDesignLayers({})).toBeUndefined();
    expect(
      normalizeDesignLayers({
        logo: { maxWidth: 9, maxHeight: 0, bottom: 0.3, anchor: "bottom", capHeight: 0.2 },
        topShade: { height: 0.2, opacity: 2, curve: 0, tint: "poster" },
      }),
    ).toEqual({
      logo: { maxWidth: 1.5, maxHeight: 0.02, bottom: 0.3, anchor: "bottom", capHeight: 0.2 },
      topShade: { height: 0.2, opacity: 1, curve: 0.2, tint: "poster" },
    });
  });

  it("travels with saves, rules and custom presets, and a preset clears it", () => {
    const layers: DesignLayers = {
      font: "inter",
      bottomShade: { height: 0.4, opacity: 0.8, curve: 1.6, tint: "" },
    };
    const design = normalizeOverlays({ layers });
    expect(design.layers).toEqual(layers);
    const snapshot = snapshotAsStyleOverride(design);
    expect(snapshot.layers).toEqual(layers);
    expect(applyStyleOverride(normalizeOverlays({}), snapshot).layers).toEqual(layers);

    const custom = [
      { id: "mine", name: "Mine", description: "", override: { status: true, layers } },
    ];
    const applied = applyPresetById(normalizeOverlays({}), "mine", custom);
    expect(applied.layers).toEqual(layers);
    expect(detectPresetId(applied, custom)).toBe("mine");
    expect(detectPresetId(normalizeOverlays({ ...applied, layers: undefined }), custom)).toBe("");
    expect(applyPresetById(design, "clean_posters").layers).toBeUndefined();
  });

  it("starts the logo box on Automatic and edits the opted-in box", () => {
    const onChange = vi.fn();
    const { rerender } = render(<LogoBoxControls layers={undefined} onChange={onChange} />);
    fireEvent.click(screen.getByRole("switch", { name: "Exact logo box" }));
    const box = onChange.mock.calls[0]![0] as DesignLayers;
    expect(box.logo).toMatchObject({ maxWidth: 0.75, anchor: "center" });
    rerender(<LogoBoxControls layers={box} onChange={onChange} />);
    fireEvent.click(
      within(screen.getByRole("group", { name: "Logo sits" })).getByRole("button", {
        name: "On the line",
      }),
    );
    expect((onChange.mock.calls[1]![0] as DesignLayers).logo?.anchor).toBe("bottom");
  });

  it.each([
    { label: "Top shade", field: "topShade", opposite: "bottomShade" },
    { label: "Bottom shade", field: "bottomShade", opposite: "topShade" },
  ] as const)("activates clean artwork with the $label control", ({ label, field, opposite }) => {
    const onChange = vi.fn();
    render(<ShadeBandControls layers={undefined} onChange={onChange} />);
    fireEvent.click(screen.getByRole("switch", { name: label }));
    const next = onChange.mock.calls[0]![0] as DesignLayers;
    const band = next[field]!;
    expect(band.height).toBeGreaterThan(0);
    expect(band.matte).toBeUndefined();
    expect(next[opposite]).toBeUndefined();
    expect(inferOverlaysEnabled(normalizeOverlays({ layers: next }))).toBe(true);
    expect(
      inferOverlaysEnabled(
        normalizeOverlays({
          layers: { [field]: { ...band, height: 0, matte: 0.12 } },
        }),
      ),
    ).toBe(true);
    expect(
      inferOverlaysEnabled(
        normalizeOverlays({
          layers: { [field]: { ...band, opacity: 0 } },
        }),
      ),
    ).toBe(false);
    expect(
      inferOverlaysEnabled(
        normalizeOverlays({
          layers: next,
          canvas: { objects: { vignette: { hidden: true } } },
        }),
      ),
    ).toBe(false);
  });

  it("removes both exact bands when the vignette layer is removed", () => {
    const settings = normalizeOverlays({
      enabled: true,
      vignette: "dark",
      canvas: { order: ["vignette"], objects: { vignette: { opacity: 0.75 } } },
      layers: {
        font: "inter",
        topShade: { height: 0.22, opacity: 0.55, curve: 1, tint: "" },
        bottomShade: { matte: 0.15, height: 0.3, opacity: 0.75, curve: 1, tint: "poster" },
      },
    });
    expect(listPosterLayers(settings).map((layer) => layer.id)).toEqual(["vignette"]);
    const next = removePosterElement(settings, "vignette");
    expect(next.layers).toEqual({ font: "inter" });
    expect(next.vignette).toBe("none");
    expect(next.enabled).toBe(false);
    expect(listPosterLayers(next)).toEqual([]);
  });

  it("normalizes frame, border, shade matte, and logo recolor/alignment", () => {
    expect(normalizeDesignLayers({ frame: { zoom: 1, shiftX: 0, shiftY: 0 } })).toBeUndefined();
    expect(normalizeDesignLayers({ border: { width: 0 } })).toBeUndefined();
    expect(
      normalizeDesignLayers({
        frame: { zoom: 3, shiftX: -0.9, shiftY: -0.04 },
        border: { width: 8, color: "#ABCDEF" },
        bottomShade: { matte: 0.9, height: 0.3, opacity: 0.9, curve: 1, tint: "" },
        logo: {
          maxWidth: 0.72,
          maxHeight: 0.16,
          bottom: 0.08,
          anchor: "center",
          capHeight: 0.18,
          colorMode: "hex",
          colorHex: "#FF00AA",
          hAlign: "left",
          vAlign: "bottom",
        },
      }),
    ).toEqual({
      frame: { zoom: 2, shiftX: -0.5, shiftY: -0.04 },
      border: { width: 8, color: "#abcdef" },
      bottomShade: { matte: 0.5, height: 0.3, opacity: 0.9, curve: 1, tint: "" },
      logo: {
        maxWidth: 0.72,
        maxHeight: 0.16,
        bottom: 0.08,
        anchor: "center",
        capHeight: 0.18,
        colorMode: "hex",
        colorHex: "#ff00aa",
        hAlign: "left",
        vAlign: "bottom",
      },
    });
  });

  it("supports Dark Matte and Logoless presets and framing/border controls", () => {
    for (const id of ["dark_matte", "logoless_clean", "logoless_border"]) {
      const applied = applyPresetById(normalizeOverlays({}), id);
      expect(detectPresetId(applied)).toBe(id);
      if (id.startsWith("logoless_")) {
        expect(applied.artworkMode).toBe("textless_only");
        expect(applied.enabled).toBe(true);
      }
    }
    const onChange = vi.fn();
    const { rerender } = render(<PosterFramingControls layers={undefined} onChange={onChange} />);
    expect(screen.queryByRole("button", { name: "Reset artwork framing" })).toBeNull();
    fireEvent.click(screen.getByRole("switch", { name: "Poster border" }));
    expect((onChange.mock.calls[0]![0] as DesignLayers).border).toEqual({
      width: 8,
      color: "#ffffff",
    });
    const { container, unmount } = render(
      <PosterFramingControls
        layers={{ border: { width: 8, color: "#ffffff" } }}
        disabled
        onChange={onChange}
      />,
    );
    const border = within(container);
    const color = border.getByRole("button", { name: "Border color" });
    const width = border.getByRole("spinbutton", { name: "Border width" });
    expect(color).toBeDisabled();
    expect(width).toBeDisabled();
    expect(width.closest(".grid-cols-2")).toContainElement(color);
    unmount();
    rerender(
      <PosterFramingControls
        layers={normalizeDesignLayers({ frame: { zoom: 1.2, shiftY: -0.05 } })}
        onChange={onChange}
      />,
    );
    fireEvent.click(screen.getByRole("button", { name: "Reset artwork framing" }));
    expect(onChange.mock.calls[1]![0]).toBeUndefined();
  });

  it("edits logo color mode and alignment inside LogoBoxControls", () => {
    const onChange = vi.fn();
    const layers = normalizeDesignLayers({
      logo: { maxWidth: 0.75, maxHeight: 0.25, bottom: 0.1, anchor: "center", capHeight: 0.2 },
    });
    const { rerender } = render(<LogoBoxControls layers={layers} onChange={onChange} />);
    const colorGroup = screen.getByRole("group", { name: "Logo color" });
    expect(within(colorGroup).getByRole("button", { name: "Match poster" })).toBeInTheDocument();
    expect(within(colorGroup).getByRole("button", { name: "Custom" })).toBeInTheDocument();
    fireEvent.click(within(colorGroup).getByRole("button", { name: "White" }));
    expect((onChange.mock.calls[0]![0] as DesignLayers).logo?.colorMode).toBe("white");
    fireEvent.click(
      within(screen.getByRole("group", { name: "Horizontal align" })).getByRole("button", {
        name: "Left",
      }),
    );
    expect((onChange.mock.calls[1]![0] as DesignLayers).logo?.hAlign).toBe("left");
    expect(screen.getByRole("group", { name: "Vertical align" })).toBeInTheDocument();
    fireEvent.click(
      within(screen.getByRole("group", { name: "Logo sits" })).getByRole("button", {
        name: "On the line",
      }),
    );
    expect((onChange.mock.calls[2]![0] as DesignLayers).logo?.anchor).toBe("bottom");
    expect((onChange.mock.calls[2]![0] as DesignLayers).logo?.vAlign).toBeUndefined();
    rerender(
      <LogoBoxControls
        layers={normalizeDesignLayers({
          logo: { maxWidth: 0.75, maxHeight: 0.25, bottom: 0.1, anchor: "bottom", capHeight: 0.2 },
        })}
        onChange={onChange}
      />,
    );
    expect(screen.queryByRole("group", { name: "Vertical align" })).toBeNull();
  });

  it("preserves new quality icon styles and credits icon choices in normalizeOverlays", () => {
    for (const qualityStyle of ["media_badges", "glass_stack", "minimal_icons"] as const) {
      const normalized = normalizeOverlays({ quality: true, qualityStyle });
      expect(normalized.qualityStyle).toBe(qualityStyle);
    }
    for (const creditsIcon of [
      "clapper",
      "popcorn",
      "sparkles",
      "ticket",
      "film",
      "star",
      "text",
    ] as const) {
      const normalized = normalizeOverlays({ canvas: { creditsIcon } });
      expect(normalized.canvas?.creditsIcon).toBe(creditsIcon);
    }
  });

  it("lists server fonts and keeps an unknown imported font visible", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        Response.json({ fonts: [{ id: "inter", label: "Inter", licence: "OFL-1.1" }] }),
      ),
    );
    render(<LayerFontControl layers={{ font: "oswald" }} onChange={() => {}} />);
    const select = screen.getByRole("button", { name: "Label font" });
    expect(select).toHaveTextContent("oswald");
    vi.unstubAllGlobals();
  });
});

describe("existing custom Studio presets", () => {
  const customPresets = ["dark_matte", "logoless_clean", "logoless_border"].map(
    (id) =>
      ({
        id,
        name: `My ${id}`,
        description: "",
        override: { ratings: true, ratingSourceFormat: "icon", ageRatingFormat: "number" },
      }) as const,
  );

  it("shows only the custom tile when a builtin ID collides", () => {
    const onApplyPreset = vi.fn();
    render(
      <PresetsPopover
        open
        settings={normalizeOverlays({})}
        customPresets={customPresets}
        title={null}
        user={null}
        lang="en"
        nonce={0}
        onApplyPreset={onApplyPreset}
        onSaveCustomPreset={() => {}}
        onRenameCustomPreset={() => {}}
        onDeleteCustomPreset={() => {}}
      />,
    );
    for (const name of ["Dark Matte", "Logoless", "Logoless Border"]) {
      expect(screen.queryByRole("button", { name })).toBeNull();
    }
    for (const preset of customPresets) {
      expect(screen.getByRole("button", { name: preset.name })).toBeInTheDocument();
    }
    expect(screen.getByRole("button", { name: "Clean" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "My dark_matte" }));
    expect(onApplyPreset).toHaveBeenCalledWith("dark_matte");
  });

  it("uses the selected custom rule format and still inherits format for a builtin rule", () => {
    const settings = normalizeOverlays({
      artworkMode: "original",
      ageRatingFormat: "badge",
      ratingSourceFormat: "text",
      rules: [{ id: "movies", library: "Movies", preset: "dark_matte" }],
      customPresets,
    });
    expect(resolveRuleSettings(settings, "Movies", "")).toMatchObject({
      artworkMode: "original",
      ratingSourceFormat: "icon",
      ageRatingFormat: "number",
    });
    expect(resolveRuleSettings(settings, "Movies", "", [])).toMatchObject({
      artworkMode: "textless",
      ratingSourceFormat: "text",
      ageRatingFormat: "badge",
    });
  });
});

describe("exact ratings and ribbon sections", () => {
  it("opts the info line in, reorders and drops fields, and keeps one", async () => {
    const { RatingsLayerControls } = await import("../pages/metadata/studio/DesignSectionControls");
    const onChange = vi.fn();
    const { rerender } = render(<RatingsLayerControls layers={undefined} onChange={onChange} />);
    expect(screen.queryByRole("switch", { name: "Rating Bar" })).toBeNull();
    fireEvent.click(screen.getByRole("switch", { name: "Exact info line" }));
    const on = onChange.mock.calls[0]![0] as DesignLayers;
    expect(on.info).toMatchObject({ kind: "minimalist", fields: ["genre", "year", "rating"] });
    rerender(<RatingsLayerControls layers={on} onChange={onChange} />);
    fireEvent.click(screen.getByRole("button", { name: "Move Year earlier" }));
    expect((onChange.mock.calls[1]![0] as DesignLayers).info?.fields).toEqual([
      "year",
      "genre",
      "rating",
    ]);
    fireEvent.click(screen.getByRole("checkbox", { name: "Show Genre" }));
    expect((onChange.mock.calls[2]![0] as DesignLayers).info?.fields).toEqual(["year", "rating"]);
    const single = normalizeDesignLayers({ info: { ...on.info, fields: ["rating"] } });
    rerender(<RatingsLayerControls layers={single} onChange={onChange} />);
    expect(screen.getByRole("checkbox", { name: "Show Rating" })).toBeDisabled();
    fireEvent.click(
      within(screen.getByRole("group", { name: "Score colours" })).getByRole("button", {
        name: /Light/,
      }),
    );
    expect((onChange.mock.calls[3]![0] as DesignLayers).info?.palette[0]).toEqual({
      from: 0,
      color: "#ff5050",
    });
  });

  it("normalises an imported info line to the renderer's ranges", () => {
    const info = normalizeDesignLayers({
      info: {
        kind: "minimalist",
        fields: ["rating", "rating", "plot"],
        size: 2,
        color: "#ABCDEF",
        palette: [
          { from: 70, color: "#00ff00" },
          { from: 0, color: "#ff0000" },
        ],
      },
    })?.info;
    expect(info).toMatchObject({
      fields: ["rating"],
      size: 0.5,
      color: "#abcdef",
      palette: [
        { from: 0, color: "#ff0000" },
        { from: 70, color: "#00ff00" },
      ],
    });
  });

  it("switches the info line to a Rating Bar with an optional score bar and glow", async () => {
    const { RatingsLayerControls } = await import("../pages/metadata/studio/DesignSectionControls");
    const onChange = vi.fn();
    const layers = normalizeDesignLayers({
      info: { kind: "ratingBar", fields: ["genre", "year"] },
    });
    render(<RatingsLayerControls layers={layers} onChange={onChange} />);
    expect(screen.queryByRole("button", { name: "Separator" })).toBeNull();
    fireEvent.click(screen.getByRole("switch", { name: "Use Score bar" }));
    expect((onChange.mock.calls[0]![0] as DesignLayers).info?.bar).toEqual({ bottom: 0.04 });
    expect(screen.getAllByLabelText(/Bar end colour from score/)).toHaveLength(4);
    expect(
      normalizeDesignLayers({ info: { ...layers!.info!, kind: "clean", bar: { bottom: 0.1 } } })
        ?.info?.bar,
    ).toBeUndefined();
  });

  it("edits the diagonal sash and fills custom colours from the info tone", async () => {
    const { RibbonLayerControls } = await import("../pages/metadata/studio/DesignSectionControls");
    const onChange = vi.fn();
    const { rerender } = render(<RibbonLayerControls layers={undefined} onChange={onChange} />);
    expect(screen.getByRole("switch", { name: "Exact notch" })).not.toBeChecked();
    fireEvent.click(screen.getByRole("switch", { name: "Diagonal sash" }));
    const on = onChange.mock.calls[0]![0] as DesignLayers;
    expect(on.sash).toEqual({
      side: "right",
      length: 1.15,
      thickness: 0.12,
      fill: "tone",
      textColor: "#e1e1e1",
    });
    expect(normalizeDesignLayers({ sash: { ...on.sash!, fill: "custom" } })?.sash?.colors).toEqual({
      hi: "#3cbeb4",
      lo: "#1e8278",
      border: "#64dcd2",
    });
    rerender(<RibbonLayerControls layers={on} onChange={onChange} />);
    expect(screen.getByRole("button", { name: "Corner" })).toHaveTextContent("Right");
  });
});
