# Vela Plex Home profile switching and enrollment

Read `GET /vela/v0/capabilities` with the current viewer's bearer and
`X-Vela-Device-Id`. The top-level `plexHomeProfiles: true` advertises profile
selection. Ether v0.3.30 additionally advertises enrollment as the top-level
`plexHomeProfileEnroll: true`. Authenticated capabilities and the capabilities
embedded in bootstrap omit both fields when the viewer is known to be
ineligible for Plex Home switching.

## Start a profile challenge

Send `POST /vela/v0/auth/plex/profiles/challenge` with the current viewer's
`Authorization: Bearer <accessToken>` and `X-Vela-Device-Id`. The body is
`{"idempotencyKey":"<key>","device":{"id":"<deviceId>"}}`. Use the signed-in
device's ID in both the header and the body.

On success, the server returns HTTP 200 with `selectionToken`, `expiresAt`, and
`profiles`. The challenge lasts five minutes. Each profile has an opaque `id`,
a `name`, and a `protected` boolean, with optional `restricted` and `avatarUrl`
fields. Select the target using its returned profile ID.

## Complete a challenge

For multi-viewer enrollment, send `POST /vela/v0/auth/plex/profile/enroll` with
the same bearer and device header that started the challenge. Select a different
eligible profile. The legacy switch completes via
`POST /vela/v0/auth/plex/profile`, where the selection token authorizes
completion on its device. Both routes accept the same JSON body.

```json
{
  "selectionToken": "<challenge token>",
  "profileId": "<target profile ID>",
  "pin": "<Plex Home PIN>",
  "idempotencyKey": "<key>",
  "device": {"id": "<device ID>"}
}
```

Supply `pin` for a protected profile. Missing or incorrect PINs return HTTP 401
with `invalid_pin`. Each selection allows five protected-profile attempts
shared across the two completion routes. A further protected-profile attempt
returns HTTP 429 with `rate_limited`. A target that fails the household
eligibility check returns HTTP 403 with `profile_ineligible`. Successful
completion consumes the selection. Retry the same request with the same
idempotency key if the response is lost.

On success, the server returns HTTP 200 with the standard Vela sign-in fields
`accessToken`, `refreshToken`, `expiresAt`, and `viewer` for the selected
profile. Enrollment keeps the outgoing grant active and issues a separate grant
and refresh family for the selected viewer on the same device. Store and refresh
each viewer's tokens independently. `POST /vela/v0/auth/revoke` revokes the grant
and refresh family authenticated by that request. Legacy switch completion
revokes the outgoing grant after issuing the selected viewer's grant.
