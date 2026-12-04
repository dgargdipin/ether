import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { expect, it, vi } from "vitest";
import { api } from "../../lib/api";
import { releaseConsole } from "../../lib/releases";
import { SourceOverrides } from "./SourceOverrides";

const movie = { key: "1000000000000857", type: "movie" as const, title: "Saving Private Ryan" };
const show = { key: "2000000000001396", type: "show" as const, title: "Breaking Bad" };
const seasonOne = { key: "3000000013960001", type: "season", season: 1, title: "Season 1" };
const seasonTwo = { key: "3000000013960002", type: "season", season: 2, title: "Season 2" };
const episode = {
  key: "4000013960010001",
  type: "episode",
  season: 1,
  episode: 1,
  title: "Pilot",
};

const button = (name: string) => screen.getByRole("button", { name });

function renderOverrides() {
  vi.spyOn(api, "searchCatalog").mockImplementation(async (query) =>
    [movie, show].filter((title) => title.title === query),
  );
  vi.spyOn(releaseConsole, "children").mockImplementation(async (key) => {
    if (key === show.key) return [seasonOne, seasonTwo];
    if (key === seasonOne.key) return [episode];
    return [];
  });
  vi.spyOn(releaseConsole, "sourceOverrides").mockResolvedValue([]);
  const preview = vi.spyOn(releaseConsole, "previewSourceOverride").mockResolvedValue({
    name: "Torrent preview",
    infoHash: "hash",
    canSave: true,
    files: [],
    mappings: [],
  });
  render(
    <MemoryRouter>
      <SourceOverrides />
    </MemoryRouter>,
  );
  fireEvent.change(screen.getByLabelText("Magnet link"), {
    target: { value: "magnet:?xt=urn:btih:example" },
  });
  return preview;
}

async function pickTitle(title: string) {
  fireEvent.change(screen.getByRole("textbox", { name: "Search titles" }), {
    target: { value: title },
  });
  fireEvent.click(await screen.findByRole("button", { name: new RegExp(title) }));
}

async function pickOption(picker: string, option: string) {
  await waitFor(() => expect(button(picker)).toBeEnabled());
  fireEvent.click(button(picker));
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

it("selects a movie or an entire show directly from the results and clears the previous preview", async () => {
  const preview = renderOverrides();
  await pickTitle(movie.title);
  expect(screen.getByText(`Selected target: ${movie.title}`)).toBeVisible();
  expect(screen.queryByRole("list", { name: "Search results" })).toBeNull();
  fireEvent.click(button("Preview files"));
  await screen.findByText("Torrent preview");
  expect(preview).toHaveBeenLastCalledWith(expect.objectContaining({ key: movie.key }));

  await pickTitle(show.title);
  expect(screen.getByText(`Selected target: ${show.title}`)).toBeVisible();
  expect(button("Save override")).toBeDisabled();
  fireEvent.click(button("Preview files"));
  await screen.findByText("Torrent preview");
  expect(preview).toHaveBeenLastCalledWith(expect.objectContaining({ key: show.key }));
});

it("uses the displayed season or episode as the target and discards previews when scope changes", async () => {
  const preview = renderOverrides();
  await pickTitle(show.title);
  await pickOption("Season", "Season 1");
  fireEvent.click(button("Preview files"));
  await screen.findByText("Torrent preview");
  expect(preview).toHaveBeenLastCalledWith(expect.objectContaining({ key: seasonOne.key }));

  await pickOption("Episode", "E01 Pilot");
  expect(button("Save override")).toBeDisabled();
  fireEvent.click(button("Preview files"));
  await screen.findByText("Torrent preview");
  expect(preview).toHaveBeenLastCalledWith(expect.objectContaining({ key: episode.key }));

  await pickOption("Episode", "Entire season");
  expect(screen.getByText("Selected target: Breaking Bad · Season 1")).toBeVisible();
  await pickOption("Season", "Season 2");
  fireEvent.click(button("Preview files"));
  await screen.findByText("Torrent preview");
  expect(preview).toHaveBeenLastCalledWith(expect.objectContaining({ key: seasonTwo.key }));

  await pickOption("Season", "Entire show");
  expect(screen.getByText("Selected target: Breaking Bad")).toBeVisible();
  expect(button("Save override")).toBeDisabled();
});
