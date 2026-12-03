# Self-hosting Velvet with Docker Compose

This directory is the standard way to install Velvet: Velvet Server, the Web app and gateway,
PostgreSQL and Valkey, run with Docker Compose. It runs the published images
`ghcr.io/velvet-project/velvet-server` and `ghcr.io/velvet-project/velvet-web` (amd64 and arm64),
software-only by default. Velvet reads your media read-only at `/media`; everything it writes
(database, generated assets, backups) stays under a separate data path. The repository's
[README](../../README.md#install) walks through a first install step by step; this file is the
reference for each file and setting.

| File | What it is |
| --- | --- |
| `compose.yaml` | The stack. Web publishes no host port; Server, PostgreSQL and Valkey stay on an internal network. |
| `compose.proxy.yaml` | Optional: attach Web to your reverse proxy's Docker network. |
| `compose.loopback.yaml` | Optional: publish Web on the host's `127.0.0.1` (nginx on the host, or no proxy). |
| `compose.gpu.yaml` | Optional: map one GPU render node (Intel or AMD) for hardware decoding and encoding. |
| `compose.remote-transcode.yaml` | Optional: publish Velvet Server's source listener and mount worker keys for remote GPU playback transcoding. |
| `compose.worker.yaml` | Standalone Compose file for a remote GPU transcode worker host (`velvet-server transcode-worker`). |
| `.env.example` | Every setting, commented. `scripts/generate-secrets.sh` turns it into your `.env`. |
| `preflight.sh` | Checks `.env` (secrets, paths, sign-in, the GPU overlay) before you start the stack. |
| `build-local-images.sh` | For developers: builds both images from this checkout and pins them in `release.env`. |
| `run-smoke.sh` | For developers: a disposable clean-install rehearsal with synthetic media. |

Select overlays with `COMPOSE_FILE` in `.env`, so every `docker compose` command uses them, for
example `COMPOSE_FILE=compose.yaml:compose.proxy.yaml:compose.gpu.yaml`.

## Native and browser origin

Use `https://velvet.<domain>` as the origin for both Web and native clients. The external TLS
proxy must preserve the `Velvet-API-Version: v1` and `Authorization` headers and route to Web's
existing port 3000. Web forwards `/api/v1` and its descendants with that exact version header
to `http://velvet-server:8080` before browser session handling. It streams the caller's request
without substituting a browser token or the shared gateway token. Server owns native discovery,
authentication, permissions, and API error responses.

Requests without that version header go through the Web gateway and browser sign-in; scopes and
session settings are in [the OIDC provider guide](../../apps/web/docs/oidc-providers.md). Do not publish port 8080 or attach Server to the external
proxy network; Compose keeps it private. Native clients must send the header on API requests,
including discovery and media calls. Any outer access gateway must permit those native requests
to reach Velvet without requiring a browser-only login; the header itself is not authentication.
Transport uses a 30-minute idle timeout to accommodate long Server import/restore operations;
align outer proxy timeouts if those operations are needed. Responses stream without retries.

## Client addresses behind a proxy or CDN

**First, the trust boundary: with `VELVET_WEB_BEHIND_PROXY=true`, every peer that can reach Web's
port is treated as the proxy.** Such a peer chooses its own client address, which keys the
personalization PIN, sign-in, media player credential, API and hub budgets, and its own protocol
and host. That lets it pick its rate-limit key; it is not an authentication bypass. Web warns
once about a peer with a public address, but trusts loopback, private (RFC 1918), Docker bridge
(a host-published port arrives from the bridge gateway, such as `172.17.0.1`), carrier-grade NAT
and unique-local peers silently: only the deployment can keep them out.

In the default stack, Web's peers on the internal `velvet-private` network are Velvet's own
services: `velvet-server`, `postgres`, `valkey` and `data-init`. A compromised one could reach Web's
port directly and choose its rate-limit key. Keep only the proxy and Velvet's own services on
Web's networks.

`VELVET_WEB_HOST` sets the one address Web listens on (its container healthcheck follows it). Leave
it empty with the tracked overlays. Docker assigns Web's address on each network when the
container is created and may assign a different one on the next recreate, so a copied address
stops existing and Web exits with `EADDRNOTAVAIL`. Set it only together with a static address
that you pin yourself, in your untracked `compose.override.yaml`, on the network the proxy uses:

```yaml
# compose.override.yaml (yours, untracked): pin Web's proxy-network address, then set
# VELVET_WEB_HOST=192.0.2.10 in .env. The address must be inside that network's subnet.
services:
  velvet-web:
    networks:
      velvet-proxy:
        ipv4_address: 192.0.2.10
```

Never set it to Web's `velvet-private` address: the healthcheck would pass while the proxy, which
reaches Web on the proxy network, is refused.

There are two ways for a proxy to reach Web. Web publishes no host port by default.

- **A proxy in Docker** (Traefik or nginx in a container): put Web on the proxy's existing Docker
  network with `compose.proxy.yaml`, which attaches Web, and only Web, to the network named by
  `VELVET_PROXY_NETWORK`. The proxy then reaches `velvet-web:3000` there. Keep anything else off
  that network.
- **nginx on the host:** publish Web on `127.0.0.1` only, with `compose.loopback.yaml`. Every local
  user and process on the host then counts as the proxy.

Select the overlay in `.env`, so every `docker compose` command uses it:

```sh
COMPOSE_FILE=compose.yaml:compose.proxy.yaml      # proxy in Docker (set VELVET_PROXY_NETWORK too)
COMPOSE_FILE=compose.yaml:compose.loopback.yaml   # nginx on the host
```

Anything site-specific, such as an extra network, belongs in your own `compose.override.yaml` in
this directory. It is never tracked (`.gitignore`); list it in `COMPOSE_FILE` after the overlay
(Compose loads it on its own only when `COMPOSE_FILE` is unset). For example, to also attach Web to
an overlay network you manage, such as an overlay VPN's network, use your own placeholder
names:

```yaml
# compose.override.yaml (yours, untracked): an example only
services:
  velvet-web:
    networks:
      my-overlay: {}
networks:
  my-overlay:
    external: true
    name: my-overlay-network
```

Every peer on such a network can reach Web's port too, so let only the proxy reach it there (for
an overlay VPN, through its access policy), or narrow `VELVET_WEB_HOST`. Where you cannot keep
neighbors off the network, authenticate the proxy hop instead (below).

Web decides who may speak for a client from these settings. It logs the mode it uses at startup,
with the same condition.

| Settings                                                    | Client address                                                            | Protocol and host                                              |
| ----------------------------------------------------------- | ------------------------------------------------------------------------- | -------------------------------------------------------------- |
| Neither (the default)                                       | the direct peer                                                           | the socket's protocol, the `Host` header                       |
| `VELVET_WEB_BEHIND_PROXY=true`                              | rightmost `X-Forwarded-For` entry                                         | rightmost `X-Forwarded-Proto` / `X-Forwarded-Host`             |
| Behind-proxy plus `VELVET_WEB_TRUSTED_PROXIES` (CDN ranges) | walk `X-Forwarded-For` left past listed addresses; the first unlisted one | the proxy's rightmost `X-Forwarded-Proto` / `X-Forwarded-Host` |
| `VELVET_WEB_TRUSTED_PROXIES` only                           | as above, but only when the direct peer is listed                         | the listed peer's rightmost values                             |
| A proxy hop value (`VELVET_WEB_PROXY_SECRET_FILE`)          | as behind-proxy, but only on a request carrying the value                 | as behind-proxy, on the same requests                          |
| Hop value plus `VELVET_WEB_TRUSTED_PROXIES` only            | as list-only, and only with the value **and** a listed peer               | the listed peer's rightmost values, on the same requests       |
| Hop value plus behind-proxy plus the list (CDN ranges)      | as behind-proxy with CDN ranges, only on a request carrying the value     | as behind-proxy, on the same requests                          |

Precedence: without a hop value the first four rows apply exactly as before. With one, the value
is required on every request whose forwarded headers Web believes, whatever else is set; the
list then pins the peer's address too, unless behind-proxy is on, which keeps the list meaning CDN
ranges. Behind-proxy on its own adds nothing to a hop value. A request without the value is never
refused: Web serves it as from its direct peer and ignores its forwarded headers.

- **`VELVET_WEB_BEHIND_PROXY=true`** (also `1` or `yes`; leave it unset otherwise, any other value
  fails startup) is the setting for Web behind Traefik or nginx. The directly connected peer is
  treated as one trusted reverse proxy whatever its address, so Docker network addresses can
  change. Web takes the entries that proxy wrote, the rightmost ones, and trusts no hop beyond it.
- **`VELVET_WEB_TRUSTED_PROXIES`** is optional: IP addresses or CIDR prefixes (comma- or
  space-separated; `/0` is refused). With behind-proxy it lists a CDN's egress ranges, the hops
  between the user and the proxy. On its own it keeps the earlier list-only behavior.
- **Neither set** trusts no forwarded header: clients share the proxy's rate-limit budgets, the
  session cookie is never `Secure`, and the same-origin check accepts only `PUBLIC_URL`'s origin
  (and `ALLOWED_ORIGINS`).

The client address keys every rate limit (sign-in, API browse and playback, the personalization
PIN, media player sign-in on DeoVR and Jellyfin, the hub tracker, CSP reports, the viewport beacon)
and is sent to Server as the player's source. The protocol sets the session cookie's `Secure` flag
(and the flag logout clears it with) and the protocol half of the same-origin check.

**The host is not taken from the proxy** for sign-in or the same-origin check. The same-origin
check accepts `PUBLIC_URL`'s origin, or the request's protocol with its own `Host` header. The OIDC
callback URL is built from `PUBLIC_URL` alone. The logout redirect uses `PUBLIC_URL` when it is set,
and only otherwise the protocol with the request's own `Host`. Only the hub's media base URL (when
`WEBXR_MEDIA_BASE_URL` and `PUBLIC_URL` are both unset) uses the trusted rightmost
`X-Forwarded-Host`.

### Authenticate the proxy hop (shared networks)

A proxy often reaches Web over a container network that unrelated containers share, for example
the network of a tunnel or overlay-network sidecar. With behind-proxy, or a list covering that
network, any neighbor there can choose its client address. Pinning the proxy's address in
`VELVET_WEB_TRUSTED_PROXIES` works but is brittle, and the peer Web sees may be a sidecar between
the proxy and Web rather than the proxy itself.

Instead, let the proxy prove each hop: it sets one request header to a value only it and Web
know, and **overwrites whatever a client sent under that name**. Web believes `X-Forwarded-For`,
`X-Forwarded-Proto` and `X-Forwarded-Host` only on a request carrying exactly that value (its
digest is compared in constant time). Any other request (a wrong, missing, empty or repeated value) is still served,
as from its direct peer, so a neighbor can only spend its own budget. This is the supported setup
behind a proxy on a shared network; the address pin becomes optional (with a list and no
behind-proxy, Web requires both).

The header is removed from every request before Web logs it, routes it or forwards anything to
Velvet Server, so clients and Server never see it, and the value never appears in Web's logs.

1. Generate the value into a file only the proxy and Web can read. Web runs as `PUID`:`PGID`, so
   that user must be able to read it:

   ```sh
   openssl rand -hex 32 > /srv/velvet/secrets/web-proxy-hop
   chmod 0440 /srv/velvet/secrets/web-proxy-hop
   ```

   Web refuses to start on a value shorter than 32 characters, one with spaces, commas or other
   characters outside `A-Z a-z 0-9 . _ ~ + / = -`, or one with fewer than 8 distinct characters.

2. Mount it into Web as a file in your untracked `compose.override.yaml`, and point Web at it in
   `.env`:

   ```yaml
   # compose.override.yaml (yours, untracked)
   services:
     velvet-web:
       secrets: [web-proxy-hop]
   secrets:
     web-proxy-hop:
       file: /srv/velvet/secrets/web-proxy-hop
   ```

   ```sh
   # .env
   VELVET_WEB_PROXY_SECRET_FILE=/run/secrets/web-proxy-hop
   # VELVET_WEB_PROXY_SECRET_HEADER=X-Velvet-Proxy-Secret   # the default name
   ```

   `VELVET_WEB_PROXY_SECRET` (the value itself) also works where secret files cannot be mounted,
   but it is visible in the container's environment; setting both fails startup.

3. Make the proxy set the header on every request it sends to Web, replacing any client value.
   Never append: a proxy that adds its value after a client's gives Web two values, and Web then
   falls back to the peer for every request.

   **Traefik** (a `headers` middleware sets, and so overwrites, each custom request header). Keep
   the value out of container labels, which anyone who can inspect containers can read; use the
   file provider's dynamic configuration, readable only by Traefik:

   ```yaml
   # Traefik dynamic configuration (file provider)
   http:
     middlewares:
       velvet-hop:
         headers:
           customRequestHeaders:
             X-Velvet-Proxy-Secret: "<the value>"
   ```

   and attach it to Web's router: `traefik.http.routers.velvet.middlewares=velvet-hop@file`.

   **Caddy** (`header_up` replaces the header; never use the `+` form, which appends). Read the
   value from Caddy's own environment:

   ```caddyfile
   velvet.example.com {
       reverse_proxy velvet-web:3000 {
           header_up X-Velvet-Proxy-Secret {env.VELVET_PROXY_HOP_VALUE}
       }
   }
   ```

   **nginx** (`proxy_set_header` replaces the client's header of the same name). Keep the line in
   an included file readable only by nginx:

   ```nginx
   location / {
       proxy_pass http://velvet-web:3000;
       include /etc/nginx/velvet-proxy-hop.conf;  # proxy_set_header X-Velvet-Proxy-Secret "<the value>";
       proxy_set_header Host $host;
       proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
       proxy_set_header X-Forwarded-Proto $scheme;
       proxy_set_header X-Forwarded-Host $host;
   }
   ```

   The proxy's own `X-Forwarded-*` settings still matter exactly as described for Traefik and nginx
   below: the value only says the request came through the proxy.

4. Restart Web, and check that its `Gateway trust` startup line names the reverse proxy hop value
   and the header (`header X-Velvet-Proxy-Secret`).

To rotate the value, change the file and the proxy's setting, then restart both. In between, Web
serves requests as from the proxy's address (shared budgets), never refuses them.

The value travels in plain HTTP between the proxy and Web. It stops neighbors that can connect
to Web, not one that can read the proxy's traffic on that network.

**`VELVET_PUBLIC_URL` is required, and must be the public `https://` origin** (Compose passes it to
Web as `PUBLIC_URL`). Unset, this profile passes the loopback `http://127.0.0.1:13000` (Web on its
own falls back to `http://localhost:3000`), so the OIDC callback URL points at a loopback address,
and behind a proxy that rewrites `Host`, browser POSTs from the public origin fail the same-origin
check with 403.

### Traefik

```yaml
# Traefik joins the network named by VELVET_PROXY_NETWORK (compose.proxy.yaml puts Web on it;
# here VELVET_PROXY_NETWORK=my-proxy-network, a name from `docker network ls`, not the Compose
# key velvet-proxy) and
# routes to Web's port 3000; Web publishes no host port. These labels go on velvet-web, in your
# own compose.override.yaml.
labels:
  - traefik.enable=true
  - traefik.docker.network=my-proxy-network # the Docker network name: the same value as VELVET_PROXY_NETWORK
  - traefik.http.routers.velvet.rule=Host(`velvet.example.com`)
  - traefik.http.routers.velvet.entrypoints=websecure
  - traefik.http.routers.velvet.tls=true
  - traefik.http.services.velvet.loadbalancer.server.port=3000
# Web: VELVET_WEB_BEHIND_PROXY=true
```

Traefik's entry point drops every incoming `X-Forwarded-*` header from a peer that is not in
`forwardedHeaders.trustedIPs`, sets `X-Forwarded-Proto` and `X-Forwarded-Host` from its own
connection, and then **appends** the address it saw to `X-Forwarded-For`. Without a CDN that
address is the user, the rightmost entry Web reads. On a TLS WebSocket upgrade it sends
`X-Forwarded-Proto: wss`, which Web reads as `https` (`ws` as `http`).

Unsafe Traefik settings (keep the defaults):

- `forwardedHeaders.insecure` must stay `false`. With `true` Traefik keeps the client's own
  `X-Forwarded-Proto` and `X-Forwarded-Host`, so a client can make Web's host `evil.example` and
  mint a session cookie without `Secure`.
- `forwardedHeaders.trustedIPs` must be empty, or list only your CDN's egress ranges. A range users
  can connect from is the same as `insecure` for them.
- `forwardedHeaders.notAppendXForwardedFor` must stay `false`: otherwise the rightmost
  `X-Forwarded-For` entry is whatever the client sent.

### nginx

```nginx
location / {
    proxy_pass http://velvet-web:3000;   # nginx in Docker on VELVET_PROXY_NETWORK
    # proxy_pass http://127.0.0.1:13000; # nginx on the host, with compose.loopback.yaml
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;  # appends $remote_addr
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Forwarded-Host $host;
}
# Web: VELVET_WEB_BEHIND_PROXY=true
```

`$proxy_add_x_forwarded_for` appends `$remote_addr`, so the rightmost entry is the peer nginx saw;
anything a client wrote further left is ignored. `X-Forwarded-Proto` and `X-Forwarded-Host` are
replaced, not appended.

Unsafe nginx settings: nginx passes request headers it is not told to set through unchanged.

- Set `X-Forwarded-For` to `$proxy_add_x_forwarded_for` or `$remote_addr`. Never leave it unset and
  never use `$http_x_forwarded_for`: either passes the client's header through, and its rightmost
  entry, which the client wrote, wins.
- Always set `X-Forwarded-Proto $scheme` and `X-Forwarded-Host $host`; unset, the client's own
  values reach Web.

### With a CDN in front (user → CDN → proxy → Web)

The proxy's peer is then a CDN edge, so the rightmost `X-Forwarded-For` entry is that edge, not the
user. Two ways to get the user:

- **(a) List the CDN's egress ranges in Web.** Set `VELVET_WEB_BEHIND_PROXY=true` and
  `VELVET_WEB_TRUSTED_PROXIES=<the CDN's published egress ranges>`; Web walks left past them and
  stops at the first unlisted address. With Traefik, put the same ranges in the entry point's
  `forwardedHeaders.trustedIPs`: only then does Traefik keep the CDN's `X-Forwarded-For` (and its
  `X-Forwarded-Proto`) and append the edge after them, giving `user, cdn-edge`. Without it Traefik
  drops the CDN's headers and the user is lost before Web sees the request. With nginx,
  `$proxy_add_x_forwarded_for` already gives `user, cdn-edge`.
- **(b) Have the proxy resolve the real client first** (nginx), so Web needs only behind-proxy:

  ```nginx
  set_real_ip_from 198.51.100.0/24;   # each CDN egress range
  real_ip_header X-Forwarded-For;     # or the CDN's own header, e.g. CF-Connecting-IP
  real_ip_recursive on;
  ```

  `$remote_addr` is then the user, and the `proxy_set_header` lines above pass it on as the
  rightmost entry.

Keep the CDN ranges current: a missing range makes every user behind that edge share one budget.
If the CDN reaches the proxy over plain HTTP, the proxy's own `$scheme` is `http`. Forward the
CDN's `X-Forwarded-Proto` instead only when the proxy accepts traffic from the CDN alone.

**Upgrading from a deployment that trusted forwarded headers implicitly:** set
`VELVET_WEB_BEHIND_PROXY=true` in the same deploy. Until a trust setting is on, HTTPS is not
detected and all clients share the proxy's rate-limit budgets. `VELVET_WEB_TRUST_PROXY` is no
longer read; Web names it at startup if it is still set.

## Install

First install and upgrades: follow the [repository README](../../README.md#install). From this
directory:

```sh
./preflight.sh && docker compose pull && docker compose up -d --wait
```

For setup without a proxy, select `compose.loopback.yaml` and open `http://127.0.0.1:13000` on the
host or through an SSH tunnel.

Sign-in is on by default. On a trusted local box only, it may be turned off with
`VELVET_DISABLE_AUTH=true` and `VELVET_ALLOW_INSECURE_DEV_AUTH=true` together: Web runs with
`NODE_ENV=production` and refuses to start with sign-in off without the second. Never expose such
an instance. The images never bake sign-in off.

Valkey persists to `$VELVET_DATA_PATH/valkey` with an append-only file and evicts only keys that
carry a TTL (caches and sessions), so sessions survive restarts. Media player credentials and
device pairing (Settings → Devices) need `VELVET_DEVICE_CREDENTIAL_KEY` and
`VELVET_PROTOCOL_SERVICE_TOKEN`, which the secrets helper sets; without them pairing answers 503.
Jellyfin and DeoVR adapters stay disabled in this stack; see `apps/web/docs/device-tokens.md`
before enabling them.

Recreate only Web after changing how it is reached, without restarting background workers:

```sh
docker compose up -d --no-deps --wait velvet-web
```

### Building the images yourself

`./build-local-images.sh` builds both applications from the same clean revision of this checkout,
then runs the release vulnerability gate (`make scan-images`, see `docs/ci.md`) on both images and
the apps' lockfiles, and writes `release.env`. While `release.env` exists, `preflight.sh` checks
exactly those images; start them with `docker compose --env-file .env --env-file release.env up -d
--wait`, which uses them instead of `VELVET_VERSION`. Delete `release.env` to go back to the
published images. The published server image bundles the first-party plugins; without a
`velvet-plugins` checkout (`VELVET_PLUGINS_REPO`, by default beside this repository) the script
builds the server with `--build-arg BUNDLED_PLUGINS=optional`, an image with no bundled plugins
that otherwise works the same. `./run-smoke.sh` is a disposable clean-install rehearsal: it never
reuses or deletes the configured data path, uses only `-f compose.yaml`, and turns sign-in off for
itself.

`release.env` pins both application images to the same source commit and to immutable local image
IDs, and records the exact PostgreSQL, Valkey and init image IDs. Neither it nor `.env` is
committed. Server, PostgreSQL and Valkey stay on an internal network; Web additionally joins a
dedicated edge bridge for outbound connections, which is also where `compose.loopback.yaml`
publishes its loopback-only port. Provider and plugin bridges are disabled, the media mount is
read-only, and with `compose.gpu.yaml` only the selected render node (never the whole DRI device
tree) is exposed to Velvet Server.

## Custom name and logo

Web can show a customer name and logo instead of the Velvet name and mark. Both settings are optional. With neither set, Web is unchanged. When either is set, the login page adds a small "Powered by Velvet" line.

- `VITE_CUSTOM_APP_NAME`: the display name used in the header, browser title, and login page.
- `VELVET_CUSTOM_LOGO`: the absolute container path to a PNG, SVG, or WebP file of at most 512 KiB on a read-only mount. Web reads the type from the file content, validates the file once at startup, and serves it only at `/branding/logo`. SVG logos are served with a script-blocking Content Security Policy. Remote URLs are not accepted. A missing or invalid file is logged, and Web keeps the Velvet mark. Restart Web after replacing the file.

Add both to your own untracked `compose.override.yaml` (listed in `COMPOSE_FILE`). The file must be readable by `PUID`/`PGID`:

```yaml
services:
  velvet-web:
    environment:
      VITE_CUSTOM_APP_NAME: "Example Media"
      VELVET_CUSTOM_LOGO: /branding/logo.svg
    volumes:
      - type: bind
        source: /srv/velvet/branding
        target: /branding
        read_only: true
```

Then recreate only Web:

```sh
docker compose up -d --no-deps --wait velvet-web
```
