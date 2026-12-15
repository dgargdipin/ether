# Frontend pairing example

This hosted example shows both ways a client can pair without a token field.
Install the manifest and `plugin.js`, then enable **Pocket Reader** in Apps.
The example echoes Ether's responses; production adapters should map those
responses to the requests and status codes used by their clients.

1. Post `{"deviceId":"tablet-1","deviceName":"Kitchen tablet"}` to
   `/pocket-reader/auth/device`. Keep the returned `secret` off-screen.
2. In Ether, choose the viewer and approve the displayed `code` using the
   existing Quick Connect form. Pending devices appear in Connect apps.
3. Post `{"secret":"…"}` to `/pocket-reader/auth/token` until it returns
   `approved` and a `token`. Don't retry after `expired`.
4. Alternatively, open Pocket Reader in Connect apps, create a one-time code,
   and post `{"code":"…"}` to `/pocket-reader/auth/exchange`.
5. Send `Authorization: Bearer <token>` to `/pocket-reader/session`. This
   route is not a pairing route and never works without a valid token.

For adapters built with the TypeScript SDK, the same methods are available
on `ctx.ether.frontend`. Go adapters use `FrontendContext(r.Context())` and
its `QuickConnectInitiate`, `QuickConnectPoll` or `ExchangeCode` methods.
In Python, use `ctx.ether.frontend.quick_connect_initiate(device)`,
`quick_connect_poll(secret)` or `exchange_code(code)`.
