import { calls, renderApp } from "./harness";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";
import { loadLocale, t } from "../i18n";
import { I18nProvider, useLocale } from "../i18n/react";
import { createFakeServer } from "../mock/server";
import { TEMPLATES, TEMPLATE_BUNDLES } from "../mock/templates";
import CollectionTemplates from "../pages/collections/Templates";
import { StarterBundlesCard } from "../pages/setup/StarterBundlesCard";

function SwitchLanguage() {
  const { setLocale } = useLocale();
  return <button onClick={() => void setLocale("fr")}>French</button>;
}

afterEach(async () => {
  cleanup();
  await loadLocale("en");
});

it("switches template copy in place and searches translated names and descriptions", async () => {
  const fake = createFakeServer();
  vi.stubGlobal("fetch", vi.fn(fake.fetch));
  render(
    <MemoryRouter initialEntries={["/collections/templates"]}>
      <I18nProvider>
        {() => (
          <>
            <SwitchLanguage />
            <CollectionTemplates />
          </>
        )}
      </I18nProvider>
    </MemoryRouter>,
  );
  const template = TEMPLATES.find((item) => item.id === "mood-edge-of-your-seat")!;
  expect(
    await screen.findByRole("button", { name: `Preview template ${template.name}` }),
  ).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "French" }));
  await waitFor(() => expect(t(template.name)).not.toBe(template.name));
  const name = t(template.name);
  // The translation catalogue can load before the page re-renders in French.
  fireEvent.change(await screen.findByRole("searchbox", { name: t("Find a template…") }), {
    target: { value: name },
  });
  const card = screen.getAllByRole("button", { name: t("Preview template {name}", { name }) })[0]!;
  fireEvent.click(card);
  const preview = await screen.findByRole("dialog", { name: t("Collection preview") });
  expect(within(preview).getByRole("heading", { name })).toBeInTheDocument();
  expect(within(preview).getByText(t(template.description))).toBeInTheDocument();
  expect(
    within(preview).getByText(t("{category} template", { category: t(template.category) })),
  ).toBeInTheDocument();
  fireEvent.change(screen.getByRole("searchbox", { name: t("Find a template…") }), {
    target: { value: t(template.description) },
  });
  expect(card).toBeInTheDocument();
  expect(fake.state.collections.find((item) => item.templateId === template.id)?.name).toBe(
    template.spec.name,
  );
});

it("renders setup bundles and their real template previews in the selected language", async () => {
  await loadLocale("fr");
  const fake = createFakeServer();
  vi.stubGlobal("fetch", vi.fn(fake.fetch));
  render(<StarterBundlesCard />);
  for (const bundle of TEMPLATE_BUNDLES) {
    expect(await screen.findByText(t(bundle.name))).toBeInTheDocument();
    expect(screen.getByText(t(bundle.description))).toBeInTheDocument();
  }
  fireEvent.click(screen.getAllByRole("button", { name: t("Preview bundle") })[0]!);
  const first = TEMPLATES.find((item) => item.id === TEMPLATE_BUNDLES[0]!.templateIds[0])!;
  expect(await screen.findByText(t(first.name))).toBeInTheDocument();
  const defaults = TEMPLATE_BUNDLES.find((bundle) => bundle.id === "core-defaults")!;
  for (const id of defaults.templateIds) {
    const template = TEMPLATES.find((item) => item.id === id)!;
    expect(screen.getByText(t(template.name))).toBeInTheDocument();
  }
});

it("offers the localized Home templates once in Core Defaults", async () => {
  await loadLocale("fr");
  const fake = createFakeServer();
  vi.stubGlobal("fetch", vi.fn(fake.fetch));
  render(
    <MemoryRouter initialEntries={["/collections/templates"]}>
      <I18nProvider>{() => <CollectionTemplates />}</I18nProvider>
    </MemoryRouter>,
  );
  const defaults = await screen.findByRole("region", { name: t("Core Defaults") });
  const templates = TEMPLATES.filter((item) => item.id.startsWith("home-"));
  expect(templates).toHaveLength(17);
  for (const template of templates) {
    const name = t("Preview template {name}", { name: t(template.name) });
    expect(within(defaults).getByRole("button", { name })).toBeInTheDocument();
    expect(screen.getAllByRole("button", { name })).toHaveLength(1);
  }
});

it("keeps the Home row position when adding a template from an existing row slot", async () => {
  const fake = createFakeServer();
  vi.stubGlobal("fetch", vi.fn(fake.fetch));
  render(
    <MemoryRouter
      initialEntries={[
        {
          pathname: "/collections/templates",
          state: { returnTo: "/recommendations?page=home&position=5&add=collection:" },
        },
      ]}
    >
      <I18nProvider>{() => <CollectionTemplates />}</I18nProvider>
    </MemoryRouter>,
  );
  fireEvent.click(await screen.findByRole("checkbox", { name: "Select Trending Movies" }));
  fireEvent.click(screen.getByRole("button", { name: /Add selected templates/ }));
  const link = await screen.findByRole("link", { name: "Put on a page…" });
  const params = new URL(link.getAttribute("href")!, "http://localhost").searchParams;
  expect(params.get("fromPage")).toBe("home");
  expect(params.get("position")).toBe("5");
});

it("uses one bundle selection and creates only the checked templates", async () => {
  await loadLocale("en");
  const { fake } = renderApp("/collections/templates");
  const region = await screen.findByRole("region", { name: "TV genres" }, { timeout: 6000 });
  fireEvent.click(within(region).getByRole("button", { name: "Preview bundle" }));
  const dialog = await screen.findByRole("dialog", { name: "TV genres" });
  const bundle = within(dialog);
  fireEvent.click(bundle.getByRole("button", { name: "Deselect all" }));
  expect(bundle.getByText(/^0 to create/)).toBeInTheDocument();
  fireEvent.click(bundle.getByRole("checkbox", { name: /^Crime Series/ }));
  fireEvent.click(bundle.getByRole("checkbox", { name: /^Sci-Fi & Fantasy Series/ }));
  expect(bundle.getByText(/^2 to create/)).toBeInTheDocument();
  expect(bundle.getAllByText("Will create")).toHaveLength(2);
  expect(bundle.getAllByText("Skipped").length).toBeGreaterThan(0);
  fireEvent.click(bundle.getByRole("button", { name: "Add selected templates" }));
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "TV genres" })).toBeNull());
  const applies = calls(fake, "POST", "/collections/template-bundles/tv-genres/apply");
  expect(applies).toHaveLength(1);
  expect(applies[0]?.body).toEqual({
    templateIds: expect.arrayContaining(
      TEMPLATES.filter(({ name }) =>
        ["Crime Series", "Sci-Fi & Fantasy Series"].includes(name),
      ).map(({ id }) => id),
    ),
  });
  expect((applies[0]?.body as { templateIds: string[] }).templateIds).toHaveLength(2);
  expect(await screen.findByRole("link", { name: "Put on a page…" })).toBeInTheDocument();
});
