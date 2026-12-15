import test from "node:test";
import assert from "node:assert/strict";
import { createTestHarness } from "./index.ts";

test("metadata source routes dispatch /ether/metadata/* endpoints", async () => {
  const harness = createTestHarness({
    manifest: {
      id: "community.example.anidb",
      name: "AniDB Archive",
      version: "1.0.0",
      ether: {
        protocol: 1,
        kind: "extension",
        summary: "Full anime metadata source for Details from.",
        runtime: { kind: "hosted", entry: "plugin.ts" },
        capabilities: ["metadata"],
        contributes: {
          metadata: {
            source: true,
            types: ["show", "movie"],
            episodeOrders: ["aired", "absolute"],
            people: true,
            images: true,
            search: true,
            lists: true,
          },
        },
      },
    },
    routes: {
      metadataResolve(req) {
        return {
          title: {
            id: req.id,
            type: req.type,
            title: req.title ?? "Resolved",
          },
        };
      },
      metadataLookup(req) {
        return {
          title: {
            id: req.id,
            type: req.type,
            title: "Lain",
            runtimeMinutes: 24,
            leafCount: 13,
            childCount: 1,
          },
        };
      },
      metadataFind(req) {
        return {
          refs: [
            {
              source: "plugin:community.example.anidb",
              id: `imdb:${req.ids.imdb ?? ""}`,
              type: req.type,
            },
          ],
        };
      },
      metadataSearch(req) {
        return {
          hits: [
            {
              ref: { source: "plugin:community.example.anidb", id: "a99", type: req.type },
              title: req.title,
              year: 1998,
            },
          ],
        };
      },
      metadataSeasons(req) {
        return {
          seasons: [
            {
              ref: req.ref,
              season: 1,
              title: "Layer",
              episodeCount: 13,
            },
          ],
        };
      },
      metadataEpisodes(req) {
        return {
          episodes: [
            {
              ref: { source: req.ref.source, id: "ep-1", type: "episode" },
              season: req.season,
              episode: 1,
              absolute: 1,
              title: "Weird",
              runtimeMinutes: 24,
            },
          ],
        };
      },
      metadataEpisodeOrders() {
        return {
          orders: [
            { kind: "aired", label: "Aired" },
            { kind: "absolute", label: "Absolute" },
          ],
        };
      },
      metadataImages() {
        return {
          artwork: {
            posters: [{ filePath: "https://img.example.invalid/poster.jpg", width: 1000, height: 1500 }],
          },
        };
      },
      metadataPerson(req) {
        return {
          person: {
            id: req.id,
            name: "Yoshitoshi ABe",
            role: "Original Character Design",
          },
        };
      },
      metadataLists(req) {
        return {
          hits: [
            {
              ref: { source: "plugin:community.example.anidb", id: "a99", type: req.type },
              title: `List:${req.kind}`,
            },
          ],
        };
      },
    },
  });

  const lookup = await harness.request({
    method: "POST",
    path: "/ether/metadata/lookup",
    body: { id: "a99", type: "show" },
  });
  assert.equal(lookup.status, 200);
  assert.equal((lookup.body as { title: { title: string } }).title.title, "Lain");

  const find = await harness.request({
    method: "POST",
    path: "/ether/metadata/find",
    body: { type: "show", ids: { imdb: "tt0500092" } },
  });
  assert.equal(find.status, 200);
  assert.equal((find.body as { refs: { id: string }[] }).refs[0]?.id, "imdb:tt0500092");

  const search = await harness.request({
    method: "POST",
    path: "/ether/metadata/search",
    body: { title: "Serial Experiments Lain", type: "show" },
  });
  assert.equal(search.status, 200);
  assert.equal((search.body as { hits: { title: string }[] }).hits[0]?.title, "Serial Experiments Lain");

  const seasons = await harness.request({
    method: "POST",
    path: "/ether/metadata/seasons",
    body: { ref: { id: "a99", type: "show" }, order: { kind: "aired" } },
  });
  assert.equal(seasons.status, 200);
  assert.equal((seasons.body as { seasons: { title?: string }[] }).seasons[0]?.title, "Layer");

  const episodes = await harness.request({
    method: "POST",
    path: "/ether/metadata/episodes",
    body: { ref: { id: "a99", type: "show" }, order: { kind: "aired" }, season: 1 },
  });
  assert.equal(episodes.status, 200);
  assert.equal((episodes.body as { episodes: { title?: string }[] }).episodes[0]?.title, "Weird");

  const orders = await harness.request({
    method: "POST",
    path: "/ether/metadata/episode-orders",
    body: { ref: { id: "a99", type: "show" } },
  });
  assert.equal(orders.status, 200);
  assert.equal((orders.body as { orders: { kind: string }[] }).orders[1]?.kind, "absolute");

  const images = await harness.request({
    method: "POST",
    path: "/ether/metadata/images",
    body: { id: "a99", type: "show" },
  });
  assert.equal(images.status, 200);
  assert.equal(
    (images.body as { artwork: { posters: { filePath?: string }[] } }).artwork.posters[0]?.filePath,
    "https://img.example.invalid/poster.jpg",
  );

  const person = await harness.request({
    method: "POST",
    path: "/ether/metadata/person",
    body: { id: "p1" },
  });
  assert.equal(person.status, 200);
  assert.equal((person.body as { person: { name: string } }).person.name, "Yoshitoshi ABe");

  const lists = await harness.request({
    method: "POST",
    path: "/ether/metadata/lists",
    body: { kind: "trending", type: "show", page: 1 },
  });
  assert.equal(lists.status, 200);
  assert.equal((lists.body as { hits: { title: string }[] }).hits[0]?.title, "List:trending");
});
