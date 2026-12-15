# Watch order

A Watch order collection stores one ordered list of movies and episodes. Ether
looks up the immediate successor by the title that just played. The first
created, enabled watch order takes precedence if several contain the same title.
A movie keeps its own watch state. It does not advance the parent show's episode
counts or mark episodes watched.

## Vela

Check `GET /vela/v0/capabilities` for
`features.watchOrderNextUp.available`. When available, request the current
title's detail with `GET /vela/v0/titles/{id}?watchOrderNextUp=1`.

- A `nextUp` title object identifies the next playable movie or episode. Its
  `kind` matches the title itself and its `id` is the normal playback ID.
- `"nextUp": null` ends the order at this title, including when the immediate
  successor is unavailable or the viewer cannot see it.
- An omitted `nextUp` means Ether has no curated answer. Use the client's
  existing next-episode lookup.

For example, the relevant part of the response can be
`{"nextUp":{"id":"33b6871e-4028-4e82-8c50-df71b83db570","kind":"movie","name":"Dawn of the Deep Soul"}}`.
Use the same answer for the preview and autoplay, honor the autoplay switch,
and apply the viewer's next-episode spoiler settings to the successor card's
name, description, and artwork regardless of its kind.

## Plex and Jellyfin/Emby

Use `watchOrderNextUp=1` on Plex post-play and continuous play-queue requests
to receive films. Jellyfin/Emby accept the same option on `/Shows/NextUp` and
series episode playback requests with a `StartItemId` anchor. On
`/Shows/NextUp?watchOrderNextUp=1&fromItemId={id}`, the client can supply the
exact item that just played, including a film. Older clients keep
episode-only answers.
