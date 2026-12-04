import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it } from "vitest";
import { createFakeServer } from "../mock/server";
import { MDBListSettings } from "../pages/settings/MDBListIntegration";
import { MetadataCatalogue } from "../pages/settings/MetadataCatalogue";
import { TmdbCatalogueSettings } from "../pages/settings/TmdbCatalogueSettings";

afterEach(cleanup);

describe("metadata endpoint overrides UI & mock", () => {
  it("shows custom endpoint note in TmdbCatalogueSettings when active", () => {
    render(
      <TmdbCatalogueSettings
        active={false}
        configured
        bundled={false}
        fromEnvironment={false}
        customEndpoint={{
          variable: "ETHER_TMDB_BASE_URL",
          url: "http://metadata-proxy.internal/tmdb/3",
        }}
        disabled={false}
        draft={{ tmdbKey: "" }}
        onChange={() => {}}
        errors={{}}
      />,
    );
    expect(
      screen.getByText(
        "Using custom endpoint (ETHER_TMDB_BASE_URL): http://metadata-proxy.internal/tmdb/3",
      ),
    ).toBeVisible();
  });

  it("omits custom endpoint note in TmdbCatalogueSettings when unset", () => {
    render(
      <TmdbCatalogueSettings
        active={false}
        configured
        bundled
        fromEnvironment={false}
        disabled={false}
        draft={{ tmdbKey: "" }}
        onChange={() => {}}
        errors={{}}
      />,
    );
    expect(screen.queryByText(/Using custom endpoint/)).toBeNull();
  });

  it("shows custom endpoint note on MetadataCatalogue card and drawer", () => {
    render(
      <MemoryRouter>
        <MetadataCatalogue
          source="tvdb"
          identity={{ id: "tvdb", name: "TheTVDB" }}
          storedKey="••••"
          bundled={false}
          fromEnvironment={false}
          customEndpoint={{
            variable: "ETHER_TVDB_BASE_URL",
            url: "http://metadata-proxy.internal/tvdb/v4",
          }}
          enabled
          onSetEnabled={async () => {}}
          locked={false}
          onSave={async () => {}}
        />
      </MemoryRouter>,
    );
    expect(
      screen.getByText(
        "Using custom endpoint (ETHER_TVDB_BASE_URL): http://metadata-proxy.internal/tvdb/v4",
      ),
    ).toBeVisible();

    fireEvent.click(screen.getByRole("button", { name: "Manage TheTVDB" }));
    expect(
      screen.getAllByText(
        "Using custom endpoint (ETHER_TVDB_BASE_URL): http://metadata-proxy.internal/tvdb/v4",
      ).length,
    ).toBeGreaterThanOrEqual(2);
  });

  it("shows custom endpoint note on MDBListSettings when active", () => {
    render(
      <MDBListSettings
        customEndpoint={{
          variable: "ETHER_MDBLIST_BASE_URL",
          url: "http://metadata-proxy.internal/mdblist",
        }}
      />,
    );
    expect(
      screen.getByText(
        "Using custom endpoint (ETHER_MDBLIST_BASE_URL): http://metadata-proxy.internal/mdblist",
      ),
    ).toBeVisible();
  });

  it("returns endpoints on GET /metadata/sources only when configured in mock server", async () => {
    const plain = createFakeServer();
    const resPlain = await plain.fetch("/ether/api/metadata/sources");
    const bodyPlain = (await resPlain.json()) as { endpoints?: unknown };
    expect(bodyPlain.endpoints).toBeUndefined();

    const overridden = createFakeServer({
      envMetadataEndpoints: {
        tmdb: {
          variable: "ETHER_TMDB_BASE_URL",
          url: "http://metadata-proxy.internal/tmdb/3",
        },
        cinemeta: {
          variable: "ETHER_CINEMETA_URL",
          url: "http://metadata-proxy.internal/cinemeta",
        },
      },
    });
    const resOverridden = await overridden.fetch("/ether/api/metadata/sources");
    const bodyOverridden = (await resOverridden.json()) as {
      endpoints?: Record<string, { variable: string; url: string }>;
    };
    expect(bodyOverridden.endpoints?.tmdb?.url).toBe("http://metadata-proxy.internal/tmdb/3");
    expect(bodyOverridden.endpoints?.cinemeta?.variable).toBe("ETHER_CINEMETA_URL");
  });
});

it("shows a built-in TheTVDB key and lets the owner save a replacement", async () => {
  const saves: string[] = [];
  render(
    <MemoryRouter>
      <MetadataCatalogue
        source="tvdb"
        identity={{ id: "tvdb", name: "TheTVDB" }}
        storedKey=""
        bundled
        hasDefault
        enabled
        onSetEnabled={async () => {}}
        locked={false}
        onSave={async (key) => {
          saves.push(key);
        }}
      />
    </MemoryRouter>,
  );
  expect(screen.getByText("Built in")).toBeVisible();
  expect(screen.getByRole("switch", { name: "TheTVDB enabled" })).toBeDisabled();
  fireEvent.click(screen.getByRole("button", { name: "Manage TheTVDB" }));
  const key = screen.getByLabelText("TheTVDB API key");
  expect(key).toBeEnabled();
  fireEvent.change(key, { target: { value: "owner-key" } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(saves).toEqual(["owner-key"]);
});
