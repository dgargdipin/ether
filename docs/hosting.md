# Running Ether behind a reverse proxy or as a hosted service

Run Ether on a private service address and terminate TLS at the reverse proxy.
Keep the data directory on a writable persistent volume. In Kubernetes, use a
ClusterIP Service and restrict ingress to the proxy and other explicitly trusted
callers. Forward paths unchanged and preserve Host and protocol headers,
including `X-Plex-*`. Set `X-Forwarded-Proto` and build
`X-Forwarded-For` from known peers. At the public edge, discard client-supplied
forwarding headers. Set `ETHER_TRUSTED_PROXIES` to the actual connecting proxy
IPs, CIDRs, or resolvable names, separated by commas or spaces. This replaces
the saved list and makes the field read-only without a policy lock. Trust the smallest range that covers your proxy.

## Public address and console sign-in

**Forgot your sign-in?** requires a direct connection to the running console
using the server’s LAN IP or localhost. Reverse-proxy requests cannot use it,
including requests admitted by proxy authentication. If your operator policy
requires proxy authentication for the console, use the offline reset command.
The official Docker and Podman images store `recovery-code.txt` in the
persistent volume mounted at `/config` by default. The code is also in
`docker logs <container>`, `podman logs <container>`, and `/config/logs/ether.log`.
See [Reset a forgotten local owner sign-in](install.md#reset-a-forgotten-local-owner-sign-in)
for the steps and the offline command.

Set `ETHER_PUBLIC_URL=https://ether.example.com` to give this instance a single
public address. Use HTTP or HTTPS and include a port if the URL needs one. Ether
publishes that address alone to plex.tv, builds public links from it, and permits
its host at the MCP endpoint. For HTTPS, the proxy provides the certificate and
Ether skips plex.direct certificate requests and renewals, including manual retries.
Away from home and Plex Remote access show the address read-only. While set,
Ether skips UPnP and public-IP discovery. An invalid value suppresses Plex
publication. Unset it to restore saved address settings.

To require an external sign-in before opening the owner console, set
`ETHER_PROXY_AUTH_HEADER=X-Ether-Console-Key` and mount a high-entropy shared
secret at the path in `ETHER_PROXY_AUTH_SECRET_FILE`. The file takes precedence
over `ETHER_PROXY_AUTH_SECRET`. Restart Ether after rotating the secret.
Proxy admission requires the matching header from an explicitly trusted peer.
Ether still requires its own owner sign-in after setup. Proxy admission works
with `server.allowRemoteConsole: false`. That setting controls the console's
network check when proxy authentication is absent.

To require the trusted proxy header on owner-token API calls after setup, add
`"require": ["console.require-proxy-key"]` to the policy file or set
`ETHER_POLICY_REQUIRE=console.require-proxy-key`. The header and secret must
match and the connecting peer must be trusted. Include the header on
owner-authenticated bootstrap calls as well. Viewer portal requests keep their
existing access rules. MCP, OAuth registration and token exchange, and OAuth
discovery keep their existing machine access rules.

For separate app subdomains, set
`ETHER_PUBLISHED_ADDRESSES=jellyfin=https://jf.example.com,vela=https://vela.example.com`.
Each app can appear once. Use the console app IDs `jellyfin`, `emby`, `silo`,
`vela`, `stremio`, `webdav`, `m3u`, `xtream`, or `plex`. The URL accepts the
same HTTP(S) address or path prefix as **Apps › Published addresses**.
Each listed app uses that address for its public links. Other apps keep
their saved addresses or their `ETHER_PUBLIC_URL` defaults. Configure the
corresponding routes in your proxy.

`plex` fills **Custom server URLs**. Plex apps get that address besides the ones
Ether finds itself, while `ETHER_PUBLIC_URL` replaces them all.

### Plex apps say the server is unavailable

In a container with its own network, such as a Kubernetes pod without
`hostNetwork` or a Docker bridge, Ether only sees the container's address. Plex
apps on your network can't reach it, even though plex.tv shows the server as
claimed. The console warns about it. Tell Ether the address of the computer or
node, with the port it forwards. In Kubernetes, take it from the node the pod
runs on:

```yaml
ports:
  - containerPort: 32400
    hostPort: 32400
env:
  - name: HOST_IP
    valueFrom:
      fieldRef:
        fieldPath: status.hostIP
  - name: ETHER_PUBLISHED_ADDRESSES
    value: plex=http://$(HOST_IP):32400
```

With a certificate from Plex, Ether also publishes the secure form of that
address. The port in the address is the one on the node.

On an installation without an owner, set `ETHER_PLEX_CLAIM` to a fresh code
from [plex.tv/claim](https://plex.tv/claim). Ether tries the code on startup
and saves the resulting Plex connection. If the code has expired, replace it
with a fresh one and restart. Later starts use the saved connection even if
the variable is still set. Remove the variable after the claim succeeds. The
Plex account page shows that the claim came from the environment, and the
claim code itself stays out of the saved config and logs.

The [environment table](install.md#environment-overrides) lists the
integration credentials and Prowlarr connection settings available to
deployment manifests. Ether shows the effective settings in the console,
with credentials masked and overridden fields locked. Remove the variables
and restart to return to your saved console settings.

### Traefik and Kubernetes example

Use three priorities. Route the following paths directly at priority 300 and
strip any client-supplied console header.

- Viewer portal and shared assets: exact `/ether/me`, `/ether/api/me`,
  `/ether/api/bootstrap` and `/ether/favicon.svg`, plus prefixes
  `/ether/api/me/` and `/ether/assets/`.
- MCP and OAuth: exact `/ether/mcp`, `/ether/oauth/register`,
  `/ether/oauth/token`, `/.well-known/oauth-protected-resource`,
  `/.well-known/oauth-protected-resource/ether/mcp` and
  `/.well-known/oauth-authorization-server`.
- Plugin adapter streams under `/ether/v1/kind-media/`.

The media ticket in the path is its own credential.

For remote MCP clients that require HTTPS, use the public HTTPS address
followed by `/ether/mcp`. Keep the public Host and any non-standard port on
requests to Ether, and have the trusted proxy send `X-Forwarded-Proto: https`.
When the address matches `ETHER_PUBLIC_URL`, Ether advertises HTTPS for MCP
and OAuth even though the proxy connects to Ether over HTTP.

MCP requires its own bearer grant. Discovery is public, client registration
validates client metadata, and token exchange requires the authorization code
and its PKCE verifier. These routes ignore the console header. Keep the
browser's `/ether/oauth/authorize` and owner approval behind SSO at priority
200. Priority 100 serves everything else directly and strips the header.

With `console.require-proxy-key`, add a route above priority 300 for
`/ether/api/bootstrap` requests carrying the console's
`X-Ether-Admin-Token`. Apply the same strip, SSO, and set-header middlewares
as the priority 200 route. If owner clients use bearer or Plex token headers
on shared API paths, route those calls through the same SSO and header
injection. Keep unauthenticated bootstrap and machine routes on their
direct routes.

Create a per-instance Kubernetes Secret and mount its value in Ether at
`ETHER_PROXY_AUTH_SECRET_FILE`. Have your deployment automation read that
same Secret and set `customRequestHeaders.X-Ether-Console-Key` in the
`ether-set-console-key` middleware. The Headers middleware takes a literal
value. Keep the rendered middleware out of source control and restrict read
access to it. Point `ether-console-sso` at your SSO service's authorization
endpoint. That endpoint must verify access to this instance before returning
success. The example assumes all
middlewares are in the Ether Service's namespace and the Service listens on
port 32400.

```yaml
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata:
  name: ether-strip-console-key
spec:
  headers:
    customRequestHeaders:
      X-Ether-Console-Key: ""
---
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata:
  name: ether-console-sso
spec:
  forwardAuth:
    address: https://sso.example.com/auth/ether
---
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata:
  name: ether-set-console-key
spec:
  headers:
    customRequestHeaders:
      X-Ether-Console-Key: "<render from this instance's Secret>"
---
apiVersion: traefik.io/v1alpha1
kind: IngressRoute
metadata:
  name: ether
spec:
  entryPoints:
    - websecure
  routes:
    - match: >-
        Host(`ether.example.com`) &&
        (Path(`/ether/me`) || Path(`/ether/api/me`) || PathPrefix(`/ether/api/me/`) ||
        Path(`/ether/api/bootstrap`) || Path(`/ether/favicon.svg`) || PathPrefix(`/ether/assets/`) ||
        PathPrefix(`/ether/v1/kind-media/`) ||
        Path(`/ether/mcp`) || Path(`/ether/oauth/register`) || Path(`/ether/oauth/token`) ||
        Path(`/.well-known/oauth-protected-resource`) ||
        Path(`/.well-known/oauth-protected-resource/ether/mcp`) ||
        Path(`/.well-known/oauth-authorization-server`))
      priority: 300
      kind: Rule
      middlewares:
        - name: ether-strip-console-key
      services:
        - name: ether
          port: 32400
    - match: Host(`ether.example.com`) && (Path(`/ether`) || PathPrefix(`/ether/`))
      priority: 200
      kind: Rule
      middlewares:
        - name: ether-strip-console-key
        - name: ether-console-sso
        - name: ether-set-console-key
      services:
        - name: ether
          port: 32400
    - match: Host(`ether.example.com`)
      priority: 100
      kind: Rule
      middlewares:
        - name: ether-strip-console-key
      services:
        - name: ether
          port: 32400
  tls: {}
```

[Traefik ForwardAuth reference](https://doc.traefik.io/traefik/reference/routing-configuration/http/middlewares/forwardauth/) and [Traefik Headers reference](https://doc.traefik.io/traefik/reference/routing-configuration/http/middlewares/headers/).

### First-run setup

With proxy authentication enabled, sign in through the proxy and open
`/ether/` to set up the owner. For deployments using Ether's setup-code flow,
read `setup-code.txt` inside the data directory and enter it over HTTPS.
The startup log identifies the file. A fresh server generates a code at startup
unless you set `ETHER_SETUP_TOKEN`. Generate a pinned code with
`openssl rand -hex 16`. It must have at least 24 characters from at least two
character groups (letters, digits, or punctuation and symbols). Finishing setup
closes code access and removes the file.

## Plex account egress proxy

Hosting-provider addresses can be refused by plex.tv account APIs even while
Ether's public Plex and stream routes must remain on the host. Use Ether's one
selective outbound proxy rather than process-wide `HTTPS_PROXY`:

```yaml
environment:
  ETHER_OUTBOUND_PROXY: http://warp:40000
  ETHER_OUTBOUND_PROXY_ROUTES: plextv
```

This ElfHosted-style layout sends claim, registration/publication, PIN sign-in,
resources and presence, friends/shares and access-token sync, and plex.direct
certificate issuance through the WARP proxy. Debrid, Usenet, stream relays,
the Plex frontend, the published remote-access route itself, and all other
unlisted traffic stay direct. Use `ETHER_OUTBOUND_PROXY_FILE` instead when the
mounted value is a proxy URL with credentials. The environment-owned address,
credentials, enable switch, and complete route list are read-only in the
console; unset the variables to restore the saved owner settings.

## Per-host egress

Set `ETHER_OUTBOUND_PROXY_RULES` to send an add-on through a broker and
Plex account requests through WARP:

```sh
ETHER_OUTBOUND_PROXY_RULES=torrentio.strem.fun=http://user:pass@broker:8888,plex.tv=http://warp:8888
```

Each request uses the most specific matching host rule before the route
settings. Use `.example.com` for a domain and its subdomains, or
`example.com=direct` to use the normal connection. Requests without a host
rule retain the existing route behavior. Use `ETHER_OUTBOUND_PROXY_RULES_FILE`
for mounted secrets. The file takes the same entries separated by commas
or newlines. A non-empty environment value takes precedence. The console
shows environment rules as locked and masks their credentials. Requests
carrying an operator credential only use operator-supplied rules.

## Pre-seeded clients

`ETHER_CLIENTS_DIR` defaults to `<data dir>/clients`. For read-only hosting,
mount a pre-seeded directory and set the variable to its mount path, even if
you use the default path. Ether checks the writability of the configured mount.
Place Vela in `vela/` with `index.html` and optional `version.json`. Place
Jellyfin Web in `jellyfin-web/<pinned version>/` with `index.html`, and include
`jellyfin-web/version-<pinned version>.sha256`. Ether serves available assets
from the mount. A read-only mount disables Vela check/install/rollback and
Jellyfin Web automatic downloads. Missing assets appear in Apps and Overview
health.

## Metadata credentials and endpoints

| Variable | Purpose |
| --- | --- |
| `ETHER_TMDB_DEFAULT_API_KEY`, `ETHER_TMDB_DEFAULT_API_KEY_FILE` | Default TMDB v3 key or v4 read token. |
| `ETHER_TVDB_DEFAULT_API_KEY`, `ETHER_TVDB_DEFAULT_API_KEY_FILE` | Default TheTVDB key. |
| `ETHER_TMDB_API_KEY`, `ETHER_TVDB_API_KEY` | Existing overrides. They take precedence and lock editing the corresponding key. |
| `ETHER_TMDB_BASE_URL` | TMDB API root, typically including `/3`. |
| `ETHER_TVDB_BASE_URL` | TheTVDB API root, typically including `/v4`. |
| `ETHER_MDBLIST_BASE_URL` | MDBList API root. |
| `ETHER_CINEMETA_URL` | Cinemeta add-on root. |

A direct default value takes precedence over its mounted file. Setup and
Integrations show a default in use as **Built in**. An owner's saved key
takes precedence over the default. Clearing the owner key restores the
available default. The environment keys stay out of `config.json` and support
bundles. The TMDB enable switch still applies.

Metadata endpoints must use HTTP or HTTPS with a host and without embedded
credentials, queries, or fragments. Integrations shows active overrides.
For an in-cluster cache or service, add its hostname or DNS suffix to
`NO_PROXY` or `outbound.bypass` if Ether uses an outbound proxy.

Metadata requests using an operator-supplied or bundled key, the default AI
provider, and operator-supplied release-health URLs connect directly by
default. Set `ETHER_OPERATOR_PROXY` to an HTTP(S) or SOCKS5 proxy URL to
use an operator-managed proxy, or set it to `environment` to opt in to
`HTTP_PROXY` and `HTTPS_PROXY`. Both options honor `NO_PROXY`. The console's
outbound policy still applies to requests using owner-supplied keys.

## Default AI provider

Set `ETHER_AI_BASE_URL` to an OpenAI-compatible endpoint and
`ETHER_AI_MODEL` to its model name. If needed, supply `ETHER_AI_API_KEY` or mount
it at `ETHER_AI_API_KEY_FILE`. A direct value takes precedence. An instance with
untouched AI settings adopts this as **Built in**. Owners can change or disable
it, and that choice persists. Environment values stay outside the saved
configuration.

## Mounted sources

Set `ETHER_SOURCES_FILE` to the path of a mounted JSON file, for example
`/etc/ether/sources.json`. The file is optional. Mount it read-only and keep
its credentials in environment variables or separate read-only secret mounts.

```json
{
  "usenet": {
    "providers": [
      {
        "id": "primary-news",
        "name": "Primary news",
        "host": "news.example.com",
        "port": 563,
        "tls": true,
        "username": "account-name",
        "password": "${NEWS_PASSWORD}",
        "connections": 20,
        "priority": 10,
        "enabled": true
      }
    ]
  },
  "debrid": {
    "providers": [
      {
        "id": "torbox-primary",
        "kind": "torbox",
        "name": "TorBox",
        "apiKeyFile": "/run/secrets/torbox",
        "priority": 10,
        "enabled": true
      }
    ]
  },
  "indexers": [
    {
      "id": "private-news",
      "name": "Private news indexer",
      "url": "https://indexer.example.com",
      "protocol": "usenet",
      "apiKeyFile": "/run/secrets/newznab",
      "priority": 10,
      "enabled": true,
      "movieCategories": [2000],
      "tvCategories": [5000]
    }
  ]
}
```

An indexer row may set `timeoutSeconds` (0 or omitted = automatic, otherwise 1 to 300),
the same range as the console. A value from the file shows read-only in the drawer.
Use `protocol: "torrent"` for Torznab. Newznab and Torznab both use
`kind: "newznab"` when a kind is specified. Use `passwordFile` for a Usenet
password or `apiKeyFile` for a debrid or indexer API key. Supply each secret
either directly or through its file. Ether expands `${ENV_NAME}` references
in secret values and secret file paths. Relative secret paths are relative to
the sources document. Ether removes a final newline (LF or CRLF) from each
secret file. An unreadable file, an unset referenced variable, or an invalid
source entry prevents startup. An omitted `enabled` defaults to true. A
whole-list operator policy lock and a file declaration for the same provider
list are conflicting settings.

Every row needs a stable ID unique within its list. Keep the ID when you edit
a row or rotate a key so Ether can keep state associated with that ID. To
override a console entry, use the **Source ID** shown in its editor. The
mounted row replaces the whole saved row while the file is active. Ether
reads the file at startup and keeps its rows and credentials out of
`config.json`. Remove a declaration or unset `ETHER_SOURCES_FILE` and restart
to restore the saved row, or remove the row from the list if it existed only
in the file.

### Provider declarations in the environment

For deployments without a sources mount, `ETHER_USENET_PROVIDERS` and
`ETHER_DEBRID_PROVIDERS` accept the same JSON arrays as `usenet.providers` and
`debrid.providers` in the example. For example, in a shell:

```sh
export ETHER_DEBRID_PROVIDERS='[{"id":"torbox-primary","kind":"torbox","name":"TorBox","apiKeyFile":"/run/secrets/torbox","priority":10}]'
```

Environment rows take precedence over mounted rows with the same ID.
Mounted rows in turn take precedence over saved console rows. Removing an
environment declaration and restarting reveals the mounted or saved row
with that ID, if one exists. Environment declarations use the same secret
references. Use absolute paths for secret files in environment declarations.
The console displays the environment variable that locks each row.

### Viewing and ordering declared sources

Under **Sources › Usenet**, **Debrid**, and **Indexers**, mounted rows are
labelled **From the sources file**. Open **View** to see their settings and
masked credentials. Lower priority values run first. Mounted indexers share
one search order with console indexers and plugin sources, and the file fixes
the priority of its rows. Leave gaps between file priorities if you want to
move other rows between them in the console. Prowlarr continues to sync its
own indexers. Set its connection in the console or with `ETHER_PROWLARR_URL`
and `ETHER_PROWLARR_API_KEY`. The `prowlarr-` and `plugin:` indexer ID prefixes
are reserved.

## Provision Radarr and Sonarr connections

Declare named connections under `arrIntegrations` in the mounted sources
file. Each connection can back a library created in the console.

```json
{
  "arrIntegrations": [
    {
      "id": "radarr-4k",
      "kind": "radarr",
      "name": "4K movies",
      "url": "http://radarr-4k:7878",
      "apiKeyFile": "secrets/radarr-4k.key",
      "mode": "full",
      "webhookBaseUrl": "http://ether:32400",
      "arrPath": "/movies",
      "etherPath": "/mnt/media/movies",
      "rootFolder": "/movies",
      "qualityProfileId": 4,
      "tagIds": [2]
    }
  ]
}
```

Use `kind: "sonarr"` for a TV connection. You can also set
`ETHER_ARR_INTEGRATIONS` to the JSON array itself, using `apiKey` or an
absolute `apiKeyFile` for the credential. Give each connection a unique,
stable ID using letters, digits, dashes or underscores. The console shows
these connections as read-only under **Integrations › Library sources**.
On a cluster, supply the same declarations on each eligible leader.

- `mode` defaults to `readonly`. Use `full` to enable the webhook and title
  changes. Read-only connections poll and can offer mapped media files.
- `webhookBaseUrl` is the Ether base address as seen from the Arr. If omitted,
  Ether uses `ETHER_PUBLIC_URL` when set. Route `POST /ether/arr/webhook/<connection-id>`
  to Ether's console listener and forward the Authorization header. Ether
  creates a separate Basic authentication secret for each connection.
- `arrPath` and `etherPath` map the shared library folder. Use an absolute
  path for the Ether folder and mount it on the nodes that serve playback.
  If library files are symlinks and the mount paths differ, also set
  `arrMountPath` and `etherMountPath`, for example `/debrid` and `/mnt/zurg`.
  Keep both folders available on the playback nodes. Ether reports reachability
  from local file checks made during playback and source selection. This also
  covers `.strm` links. Ether opens third-party HTTP or HTTPS links using byte
  ranges and resolves its own links internally. The HTTP path blocks loopback,
  link-local and cloud metadata targets, including redirect targets.
- On Windows, Ether needs access to the symlink or junction target as the
  account running the Ether service. A drive letter created in an interactive
  sign-in session, including an rclone mount or a `subst` drive, may be
  invisible to a service running as `LocalSystem`. Use a mount available to
  the service account or a UNC share that the account can read. Set
  `arrMountPath` to the target prefix in the link and `etherMountPath` to the
  path the service can open. If the console reports an unreachable symlink
  target, check access from the service account on the playback host.
- `rootFolder`, `qualityProfileId`, and `tagIds` supply the Add title defaults.
  Ether always includes the `ether` tag.
- Sonarr also accepts `seasonFolder` and `monitor`. Use `all` (the default),
  `future`, `missing`, `existing`, `firstSeason`, `latestSeason`, or `none`.

[Radarr and Sonarr libraries in the user guide](user-guide.md#radarr-and-sonarr-libraries)

### Let Ether handle downloads

Connections start in **Read only** mode. In **Full integration**, **Ether
handles downloads** is enabled by default. Radarr or Sonarr still chooses
releases with its own monitoring, quality profiles, and custom formats. Ether
registers and tests a qBittorrent client and, when Usenet is configured, a
SABnzbd client. Turn the option off to keep using your own download clients.
Returning to **Read only** removes the download clients Ether registered.

To provision the equivalent settings, add these properties to the connection
in the mounted file or the `ETHER_ARR_INTEGRATIONS` array.

```json
{
  "mode": "full",
  "handleDownloads": true,
  "downloadClient": {
    "etherUrl": "http://ether:32450",
    "completedPath": "/data/arr-completed",
    "remotePath": "/downloads/ether"
  }
}
```

- **Ether address** is the URL the arr and any player opening the stream links
  can reach. If omitted, Ether tries its published and LAN addresses and uses the
  first one the arr can reach through its download-client test.
- **Completed folder in Ether** defaults to `arr-completed` under Ether's data
  directory. Mount the folder in both containers and give Ether write access
  and the arr permission to read the files. Keep it separate from imported
  media. On a cluster, use a shared mount with identical paths on eligible nodes.
- **Completed folder as the arr sees it** defaults to the same path. Set it when
  the arr mounts the same files at a different path and auto-detection cannot
  find the shared folder. Ether verifies the path with a temporary probe file
  before registering a client. You can set either the shared mount or the
  exact per-connection path the arr sees.

Cached torrent grabs and playable NZBs produce one `.strm` file per video.
The arr imports those files and can then report the title as available to
Overseerr or Jellyseerr. Ether records matching releases as preferred for its
clients and serves the titles directly to Plex clients. A separate Plex Media
Server cannot play these `.strm` files reliably. Jellyfin, Kodi, and Infuse can
use the authenticated links if they can reach the configured Ether address.
Imported links remain playable when the download entry is removed. Treat the
links as credentials and keep them private.

For a submitted download URL, configure its Newznab or Torznab origin in
Ether. Magnet, torrent file, and NZB file submissions do not need that origin
to be configured. Ether rejects a torrent it cannot resolve during the grab.
For unavailable NZBs, it reports a failed entry to the arr.


## Usenet streaming speed

Open **Sources › Usenet › Streaming speed** to choose a profile or tune
parallelism and the background connection share. The settings apply per node
and take effect without a restart. Size parallelism for the node's bandwidth
and its share of provider connections. Each node still honors its share of
the account limit. [Usenet streaming speed settings](user-guide.md#usenet-streaming-speed)

## Usenet release health

Set `ETHER_RELEASE_BLOCKLIST_URLS` to comma- or newline-separated feed URLs.
These subscriptions are read-only in **Sources › Usenet › Release health**. Owners can add their own feeds by default. Ether uses up to eight
distinct URLs, with operator feeds taking priority. Add
`release-health.owner-blocklists` to the policy file's `disable` list or
`ETHER_POLICY_DISABLE` to disallow owner feeds, including previously saved
ones.

Set `ETHER_RELEASE_HEALTH_HUB_URL` to the base URL of a trusted hub to show it
as read-only. An explicitly empty value locks the hub URL to empty. Ether
uses a single hub. Set `ETHER_RELEASE_HEALTH_DEFAULTS` to a comma-separated
list of `lookup`, `report`, and `playEvents` to turn on the corresponding
switches by default. `playEvents` publishes the `playback.release.outcome`
event for Flows. Switches omitted from the list default to off. Owners
can change each switch in **Sources › Usenet › Release health**,
and saved choices take precedence over the operator defaults.
Hub requests send release digests and provider hostnames. Reports also send
confirmed outcomes and timestamps. See [Usenet release health](user-guide.md#usenet-release-health)
for the feed format, data sharing, and hub endpoints.

## Default debrid service addresses

Set `ETHER_DEBRID_DEFAULT_URLS` to comma-separated `kind=url` entries for
debrid services with configurable addresses, for example
`debridge=http://debridge.internal:8080`. The console prefills the address
and Ether uses it for accounts with an empty `baseUrl`, including existing
accounts. Owners can enter a different address by default. Set
`ETHER_DEBRID_DEFAULT_URLS_LOCKED=true` to make each configured default
read-only and use it for every account of that kind, including accounts with
an existing custom address. The owner still supplies the service token.

## Debridge

Under **Sources › Debrid**, add **Debridge** with the base URL of your running
service as **Service address** and the service token as the API key. Test the
connection before saving. The corresponding provider kind is `debridge` and
its address field is `baseUrl`. Ether uses public-consumer cache checks and
stream requests. It treats a degraded cache answer as unknown and can check
again later. File lists from cache checks are best-effort. Ether can ask for
the stream listing when the cache check has no file list.

Ether matches episodes by path and relays Debridge playback through the server.
It resolves links with a zero validity estimate again for subsequent playback.
Placeholder videos are surfaced as a cache miss, an account problem for the
owner to fix, or a temporary capacity issue, depending on the reason returned
by Debridge. Ether waits at least 90 seconds before trying an account again
after Debridge returns `try_again` or `no_capacity`.

**Test connection** uses the account endpoint. An upstream is usable when it
is enabled and out of cooldown. When none are usable, the test reports the
cooldown reasons if available. With at least one usable upstream, cooldown
details for the others appear in the server log and in the saved account’s
status after testing it. A null monthly byte cap means unlimited usage.

## Operator policy

Set `ETHER_POLICY_FILE` to the path of a JSON file readable by the Ether service.
Ether reads the policy at startup. Restart Ether to apply changes. A missing,
unreadable or invalid policy file prevents startup.

```json
{
  "lock": {
    "server.allowRemoteConsole": false,
    "transcode.videoTranscoding": "off",
    "database.driver": "sqlite"
  },
  "disable": [
    "updates",
    "downloads",
    "cache.persistent",
    "frontend:dlna",
    "plugins.marketplace",
    "external-commands",
    "video-encode",
    "plugins.code",
    "disc-menus.java",
    "livetv"
  ],
  "setup": { "presets": [] },
  "debridKinds": ["torbox", "premiumize", "debridge"]
}
```

Use the exact JSON path and value type from `config.json` for each lock. Lock
individual settings, for example `downloads.enabled`, `cache.mode`, or
`frontends.jellyfin.enabled`. The application rejects edits to fixed values.
The policy applies again on restore, and saves and backups retain the underlying
owner values. On a cluster, supply the policy on every node where it should
apply. A lock conflicts with an existing environment override of the same
setting, for example `database.driver` and `ETHER_DATABASE_URL` or
`server.trustedProxyCIDRs` and `ETHER_TRUSTED_PROXIES`.

| Disabled capability | Effect |
| --- | --- |
| `updates` | Stops release checks and self-updates, including manual requests. An already pending startup rollback can still recover the installation. |
| `downloads` | Blocks Plex sync, queues and direct attachments, Vela offline downloads, and Jellyfin and Emby file and download endpoints, including books. |
| `cache.persistent` | Forces pass-through, disables preload and warming, blocks new persistent segment and plugin media payloads, disables trailer and theme disk caching, and fixes the cache path at `<data dir>/cache` with local storage. Owners cannot select a different path or a shared backend. Other instance data, including artwork and the release library, can still use the data volume. |
| `frontend:<id>` | Stops the named app listener and prevents enabling it. Use `frontend:m3u`, `frontend:xtream` or `frontend:dlna` to disable those listeners independently. |
| `video-encode` | Blocks video encoding in on-demand playback, Live TV, pre-roll conversion, On Air renders and video trims, and generated error slates. Ether can still direct play, remux, convert audio, or convert subtitles. Skips hardware-acceleration probing and GPU telemetry. Transcoder status reports that probing was skipped. Playback that needs a video encode reports why it cannot start. |
| `plugins.code` | Blocks hosted JavaScript and WASM, native remote plugins and their host API, Plugin Studio execution, and plugin conformance checks. Installed code plugins remain installed and appear blocked. Plain Stremio add-on links still work. |
| `disc-menus.java` | Keeps the optional Blu-ray Java menu runtime off, hides its console setting, and prevents runtime downloads. DVD and standard Blu-ray menus remain available. |
| `livetv` | Disables IPTV and Xtream imports and refresh, Xtream VOD search and playback, channel creation, tuning (including plugin-library live tabs), catch-up, and Live TV listing APIs. Also disables both the M3U and Xtream listeners. Sets “Offer Live TV to apps” off and hides Live TV in the console. |
| `plugins.marketplace` | Stops catalogue listing, refresh and installs from the signed catalogue. Existing cached revocations remain in force. |
| `external-commands` | Stops trailer and import extraction through yt-dlp and blocks its installer. Clears and locks the owner-configurable resolver command and arguments. Ether uses its normal executable discovery for FFmpeg, FFprobe and NVEncC instead of owner-supplied paths. |

For simple deployments, `ETHER_POLICY_DISABLE` accepts a comma-separated list
of capability names and adds them to the file's disabled list. Capability
restrictions take precedence over locks. `setup.presets` limits the ready-made
source tiles in setup. The current preset ID is `torrentio`. Owners can still
enter their own source links. `ETHER_POLICY_SETUP_PRESETS` accepts the same
list as comma-separated IDs.

`debridKinds` and `ETHER_POLICY_DEBRID_KINDS` configure the allowlist used by the
debrid provider registry. Ether does not construct blocked providers, offer
them for new accounts in the console, or accept new or modified accounts of
those kinds through settings or imports. The policy combines each file allowlist with its
environment allowlist by intersection. Omit both forms for unrestricted access,
or use an empty JSON list or an explicitly empty environment variable to allow
no entries.

The provider kind IDs for a policy that allows these seven kinds are `debridge`,
`torbox`, `torrin`, `premiumize`, `alldebrid`, `debridlink`, and `offcloud`.
An existing account whose kind is omitted, such as `realdebrid`, stays in the saved
configuration and is inert. Ether skips construction and playback, including
previously saved playback links for that kind.

## Plex registration diagnostics

If plex.tv returns 403 code 1080 from `/api/v2/server/access_tokens`, capture
the build SHA, the Plex registration status in a support bundle, and logs from
startup through the first failed friend sync. For a fresh claim, include the
`claim exchange response shape`, `server claimed` and
`plex.tv requires server token: registration diagnostics` lines. Include the
HTTP status and Plex error code for the failed sync, whether any other running
instance uses the same data directory or machine identifier, and whether
`/library/sections` through the proxy returned 200 or 401 for the Plex client.
Share status codes and equality checks only. Keep tokens, raw exchange
responses, cookies and full request URLs private.
