import { describe, expect, it } from "vitest";
import { artworkHealth, computeHealth } from "../lib/health";

describe("artworkHealth", () => {
  it("stays off the card while every image host answers", () => {
    expect(artworkHealth({ failing: [] })).toBeNull();
    expect(artworkHealth(undefined)).toBeNull();
    expect(computeHealth({ artwork: { failing: [] } }).some((i) => i.id === "artwork")).toBe(false);
  });

  it("names a host whose DNS answer points back at this server", () => {
    const h = artworkHealth({
      failing: [
        {
          host: "image.tmdb.org",
          failures: 198,
          lastError:
            'Get "https://image.tmdb.org/t/p/w500/x.jpg": dial tcp 127.0.0.1:443: connect: connection refused',
          loopback: "127.0.0.1",
        },
      ],
    });
    expect(h?.level).toBe("warn");
    expect(h?.summary).toContain("image.tmdb.org");
    expect(h?.details[0]).toContain("127.0.0.1");
    expect(h?.details[0]).toMatch(/DNS/);
    expect(h?.href).toBe("/metadata");
  });

  it("shows the fetch error for any other failure", () => {
    const h = artworkHealth({
      failing: [{ host: "cdn.example", failures: 3, lastError: "i/o timeout" }],
    });
    expect(h?.details).toEqual(["cdn.example: i/o timeout"]);
    expect(
      computeHealth({ artwork: { failing: [{ host: "cdn.example", lastError: "x" }] } }).some(
        (i) => i.id === "artwork",
      ),
    ).toBe(true);
  });
});
