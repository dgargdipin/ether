import { describe, expect, it } from "vitest";
import { normalizePublishedAddress, validatePublishedAddress } from "../pages/apps/plex-account";
import {
  awaySummary,
  claimSummary,
  homeSummary,
  isLoopbackAddress,
  usableAddresses,
} from "../pages/apps/reachability";

describe("app reachability copy", () => {
  it("ignores loopback and unspecified binds", () => {
    expect(isLoopbackAddress("127.0.0.1:32400")).toBe(true);
    expect(isLoopbackAddress("http://[::1]:32400")).toBe(true);
    expect(isLoopbackAddress("0.0.0.0:32400")).toBe(true);
    expect(
      usableAddresses({
        addresses: ["127.0.0.1:32400"],
        connectUrls: ["http://192.168.1.20:32400"],
      }),
    ).toEqual(["http://192.168.1.20:32400"]);
  });

  it("says home reachability is unchecked when only this computer is listening", () => {
    expect(homeSummary({ addresses: ["127.0.0.1:32400"], lan: "unknown" }).detail).toMatch(
      /only listening on this computer/,
    );
  });

  it("names the dedicated listener port first when several addresses are published", () => {
    const status = {
      lan: "unknown",
      connectUrls: [
        "http://192.168.1.65:32400/jellyfin",
        "http://192.168.1.65:8098",
        "http://[fd79:f184::1]:32400/jellyfin",
        "http://100.65.221.123:8098",
        "http://10.255.0.2:32400/jellyfin",
      ],
    };
    const detail = homeSummary(status).detail;
    expect(detail).toContain("http://192.168.1.65:8098");
    expect(detail).not.toMatch(/fd79|100\.65|10\.255|32400\/jellyfin/);
    const chosen = homeSummary(status, "http://192.168.1.65:32400/jellyfin").detail;
    expect(chosen).toContain("http://192.168.1.65:32400/jellyfin");
    expect(chosen).not.toContain(":8098");
  });

  it("names the address people use when home reachability was not checked", () => {
    expect(
      homeSummary({
        addresses: ["127.0.0.1:32400"],
        connectUrls: ["http://192.168.1.20:32400"],
        lan: "unknown",
      }).detail,
    ).toMatch(/Not checked yet.*192\.168\.1\.20:32400/);
  });

  it("says remote access is off instead of unknown", () => {
    expect(awaySummary({ wan: "unknown" }, { remoteAccess: false }).detail).toBe(
      "Not checked yet: remote access is off.",
    );
  });

  it("names the public route away from home and never calls a failed self-check unreachable", () => {
    const ok = awaySummary({
      wan: "reachable",
      wanReason: "self_check",
      wanAddress: "https://ether.example.com",
    });
    expect(ok.address).toBe("https://ether.example.com");
    expect(ok.detail).toMatch(/Checked from this server/);
    const failed = awaySummary({
      wan: "unknown",
      wanReason: "self_check_failed",
      wanAddress: "https://ether.example.com",
    });
    expect(failed.label).toBe("Not confirmed");
    expect(failed.detail).toMatch(/could not reach https:\/\/ether\.example\.com/);
  });

  it("keeps home-network apps from sounding like a failed remote check", () => {
    expect(awaySummary({ wan: "unknown" }, { homeNetwork: true }).detail).toMatch(/home network/);
  });

  it("names the Plex account that claimed the server", () => {
    expect(claimSummary(true, "alex")).toBe("Claimed by the Plex account alex.");
    expect(claimSummary(false)).toMatch(/Not claimed/);
  });

  it("normalizes and validates published addresses for subdomains and path prefixes", () => {
    expect(normalizePublishedAddress("https://Jellyfin.Example.com/")).toBe(
      "https://jellyfin.example.com",
    );
    expect(normalizePublishedAddress("https://example.com/jellyfin/")).toBe(
      "https://example.com/jellyfin",
    );
    expect(normalizePublishedAddress("http://203.0.113.10:8096/media/")).toBe(
      "http://203.0.113.10:8096/media",
    );
    expect(normalizePublishedAddress("https://[2001:db8::1]:8443/jf")).toBe(
      "https://[2001:db8::1]:8443/jf",
    );

    expect(validatePublishedAddress("https://example.com/jellyfin")).toBeUndefined();
    expect(validatePublishedAddress("http://localhost:8096")).toBeDefined();
    expect(validatePublishedAddress("http://127.0.0.1:8096")).toBeDefined();
    expect(validatePublishedAddress("https://user:pass@example.com")).toBeDefined();
    expect(validatePublishedAddress("https://example.com/jf?x=1")).toBeDefined();
    expect(validatePublishedAddress("https://example.com/jf//a")).toBeDefined();
    expect(validatePublishedAddress("https://example.com/../a")).toBeDefined();
  });
});
