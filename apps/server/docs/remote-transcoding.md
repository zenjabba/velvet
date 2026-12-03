# Remote transcoding

Velvet Server can offload playback video transcodes to one or more stateless GPU transcode workers
running on separate hosts on the same LAN. When no workers are configured, Velvet runs unchanged on
the server host.

## What runs remotely and what stays on the server

A transcode worker is the same `velvet-server` binary started as `velvet-server transcode-worker`.
It has no database connection, no Valkey connection, no media mount, and no user credentials.

- **Runs on the worker:** live and on-demand VOD playback video transcodes targeted at a worker's
  probed hardware encoder (or software video transcodes when `VELVET_REMOTE_TRANSCODE_SOFTWARE=true`).
- **Stays on the server:** library scanning, `ffprobe` inspection, perceptual fingerprints,
  thumbnails, sprites, previews, seek videos, direct play, remux/copy-only playback, audio-only
  transcodes, subtitle extraction, package validation, caching, authorization, and client delivery.

The server remains the sole planner and supervisor. It decides the stream plan, constructs the exact
FFmpeg arguments, runs the stall breaker and progressive/VOD publisher, and serves every HLS
manifest and segment to clients.

## Data flow

1. **Discovery:** every 30 seconds the server polls each configured worker's `GET /v1/capabilities`.
   Each worker probes only its own playback hardware encoders (VA-API, QSV, NVENC, AMF,
   VideoToolbox, V4L2M2M) using the same `hwgraph` and `generatedassets` prober as the server, and
   reports its FFmpeg runtime identity, probed devices, encode modes, CPU-decode readiness,
   concurrency limit, and software thread count.
2. **Planning:** eligible remote encoders are appended after local sensed encoders under selectors
   of the form `remote:<worker>:<device-selector>` (for example `remote:gpu1:/dev/dri/renderD128`).
   Local GPUs remain preferred over remote GPUs of the same tier.
3. **Job start:** when playback selects a remote encoder, the server registers the source file in
   its per-job source registry under a fresh opaque `sourceId`, rewrites the FFmpeg input argument
   to the fixed placeholder `velvet-remote-source:`, strips the `remote:<worker>:` prefix from
   device arguments, and sends a signed `POST /v1/jobs` request to the worker.
4. **Source reads:** the worker opens an isolated per-job scratch directory and starts a loopback
   HTTP relay on `127.0.0.1:0` for that job. It rewrites `velvet-remote-source:` to the loopback
   relay URL and runs FFmpeg. As FFmpeg issues `GET`/`HEAD` and `Range`/`If-Range` requests (for
   example reading the MP4 `moov` atom, seeking to `-ss`, and streaming elementary frames), the
   relay forwards each request as a signed request to the server's source listener (`/v1/source/<id>`).
   If a connection drops mid-range, the relay resumes up to three times within 30 seconds before
   aborting the downstream read cleanly so FFmpeg never mistakes a truncated read for EOF.
5. **Streamed outputs:** a watcher polls the job's scratch directory every 50 ms and streams each
   completed output back on the `POST /v1/jobs` response body as framed binary records. Non-`.m3u8`
   files (`init.mp4`, `segment-*.m4s`) are always streamed before `.m3u8` playlists so the server
   never publishes a playlist referencing a missing segment. Each regular media segment is deleted
   from worker scratch as soon as it has been written to the response stream.
6. **Atomic placement:** the server validates every incoming filename, writes it to `<name>.tmp` in
   the session's staging directory, and atomically renames it into place. The existing progressive
   publisher, VOD runner, and stall supervisor consume the staging directory unchanged.
7. **Teardown:** when FFmpeg exits (or when the server cancels the job), the worker flushes any
   final files, sends an exit frame, removes the job's scratch directory, and closes the relay. The
   server immediately revokes the `sourceId`.

## Security model

- **Per-worker symmetric keys and HMAC-SHA256:** every worker has its own pre-shared key (at least
  32 characters). Every request in both directions (`server-to-worker` and `worker-to-server`) is
  signed in `Authorization: Velvet-HMAC-SHA256 key=<worker>,ts=<unix>,nonce=<nonce>,sig=<sig>` over
  the protocol version, worker name, direction, HTTP method, request URI, Unix timestamp, 128-bit
  random nonce, and SHA-256 of the request body. The server refuses a configuration in which two
  workers share a key, since the key is what proves a worker's name. Requests outside a ±120 second clock window or carrying a
  previously seen nonce (tracked in a bounded 100,000-entry, 5-minute replay cache that fails
  closed if full) are rejected with `401`.
- **Mutual response proof:** every authenticated response carries a `Velvet-Proof` header containing
  an HMAC over the request's nonce and response direction (`worker-response` or `server-response`),
  verified in constant time before any capabilities, job frames, or source bytes are trusted.
- **Scoped source grants:** each `sourceId` grants read access to exactly one local file, for one
  job, to one named worker, until the job finishes (or its bounded TTL expires). The server
  re-checks the file's identity, size and modification time on every request and returns `404` if
  the file changed, the grant expired or was revoked, or another worker asks. Ending a grant also
  cuts the reads already in flight under it.
- **Protocol and demuxer confinement:** normal server FFmpeg invocations keep the strict local
  `file,crypto,data` protocol whitelist. Only `internal/remotetranscode` may call
  `mediaexec.RemoteFFmpeg` (enforced by a deployment contract test), which opens the single
  loopback relay input under `-protocol_whitelist http,tcp` while keeping `https`, `hls`,
  `crypto`, `concat`, `data`, and `subfile` disallowed, setting `-format_whitelist` to single-file
  media demuxers so playlist demuxers such as `hls` cannot open nested URLs, and rejecting any
  caller-supplied `-protocol_whitelist`, `-protocol_blacklist`, or `-format_whitelist`.
- **Output confinement:** the server accepts only flat relative filenames (no path separators, no
  `.`, `..`, NUL bytes, leading dot, or `.tmp` suffix; at most 255 bytes) that also match the job's
  allowlist regex (`^(media\.m3u8|init\.mp4|segment-[0-9]{6,}\.m4s)$`) and stays within a 512 MiB
  per-file cap. Each file is written as `<name>.tmp` in the run's own stage directory and renamed
  into place.
- **Playlists are checked before they are placed:** with a local FFmpeg the server wrote the
  playlist itself; a worker's playlist is held to what FFmpeg's HLS muxer writes. It must be at
  most 8 MiB of LF-terminated text, may carry only the muxer's own tags, and may name only this
  job's output files in its segment lines and `EXT-X-MAP` (no other playlist, path or URL). So no
  URI a worker chose reaches a viewer's player or the server's own FFprobe.
- **What the worker trusts:** the worker runs the FFmpeg arguments the server sends, as the server
  runs its own; it holds them only to the single loopback input above. Whoever holds a worker's key
  can therefore run FFmpeg as the worker user. Confine the worker as `compose.worker.yaml` does: a
  non-root user, a read-only root filesystem, no capabilities, `no-new-privileges`, one render
  node, the scratch directory as its only writable storage, and outbound traffic limited to the
  server. Treat the keys file like any other server secret.
- **Bounded I/O:** the worker reads a job request for at most 30 seconds and gives each frame it
  writes 2 minutes, so a peer that stops reading frees the job's slot, scratch files and FFmpeg.
- **No worker-supplied URLs or redirects:** the server only connects to URLs from
  `VELVET_REMOTE_TRANSCODE_WORKERS`, and the worker only connects to
  `VELVET_TRANSCODE_WORKER_SERVER_URL`. Neither side follows HTTP redirects.
- **TLS vs. plain HTTP:** the HMAC authenticates each request and proves who answered, but it does
  not protect a response's body: on plain HTTP, anyone who can modify traffic between the hosts
  can alter capabilities, media and exit status, and can read the media and request metadata.
  Plain HTTP is therefore supported **only** for a trusted private LAN or an encrypted overlay/VPN
  between the server and GPU hosts. On any shared or untrusted network,
  configure TLS certificates and CA bundles on both sides (`VELVET_REMOTE_TRANSCODE_SOURCE_TLS_*`,
  `VELVET_REMOTE_TRANSCODE_CA_FILE`, `VELVET_TRANSCODE_WORKER_TLS_*`, and
  `VELVET_TRANSCODE_WORKER_CA_FILE`).
- **Secret hygiene:** keys, signatures, nonces, and source IDs are never written to logs, error
  messages, API responses, or problem reports. Problem-report device labels strip `remote:<worker>:`
  and report only the normalized backend label.

## Configuration

### Velvet Server (`VELVET_REMOTE_TRANSCODE_*`)

| Variable | Default | Purpose |
| --- | --- | --- |
| `VELVET_REMOTE_TRANSCODE_WORKERS` | empty (disabled) | Comma-separated `name=url` entries, e.g. `gpu1=http://192.0.2.10:8090,gpu2=https://gpu2.example:8090`. Worker names match `^[a-z0-9][a-z0-9-]{0,31}$`. |
| `VELVET_REMOTE_TRANSCODE_KEYS` | empty | Inline comma-separated `name=key` list (minimum 32 characters per key). Set either this or `VELVET_REMOTE_TRANSCODE_KEYS_FILE`, not both. |
| `VELVET_REMOTE_TRANSCODE_KEYS_FILE` | empty | Path to a private file containing one `name=key` per line (blank lines and `#` comments ignored). Preferred over inline keys. |
| `VELVET_REMOTE_TRANSCODE_SOURCE_ADDR` | `:8091` | Listen address for the dedicated source HTTP(S) server that streams source ranges to workers. |
| `VELVET_REMOTE_TRANSCODE_SOURCE_TLS_CERT_FILE` | empty | PEM certificate for the source listener (must be paired with `KEY_FILE`). |
| `VELVET_REMOTE_TRANSCODE_SOURCE_TLS_KEY_FILE` | empty | PEM private key for the source listener (must be paired with `CERT_FILE`). |
| `VELVET_REMOTE_TRANSCODE_CA_FILE` | empty | Optional PEM CA bundle used by the server when dialing `https://` workers. |
| `VELVET_REMOTE_TRANSCODE_SOFTWARE` | `false` | When `true`, software playback video transcodes also offload to a healthy worker with spare capacity (using the worker's reported software thread count). |

Remote transcoding is disallowed in `demo` deployment mode.

### Transcode worker (`VELVET_TRANSCODE_WORKER_*`)

| Variable | Default | Purpose |
| --- | --- | --- |
| `VELVET_TRANSCODE_WORKER_NAME` | required | This worker's name (`^[a-z0-9][a-z0-9-]{0,31}$`); must match the name configured on the server. |
| `VELVET_TRANSCODE_WORKER_KEY` | empty | Inline pre-shared key (minimum 32 characters). Set either this or `VELVET_TRANSCODE_WORKER_KEY_FILE`, not both. |
| `VELVET_TRANSCODE_WORKER_KEY_FILE` | empty | Path to a private file containing the worker's single key. Preferred over inline key. |
| `VELVET_TRANSCODE_WORKER_ADDR` | `:8090` | Listen address for the worker's HTTP(S) server (`/healthz`, `/v1/capabilities`, `/v1/jobs`). |
| `VELVET_TRANSCODE_WORKER_SERVER_URL` | required | Base URL of Velvet Server's source listener, e.g. `http://192.0.2.5:8091` or `https://velvet-host.example:8091`. |
| `VELVET_TRANSCODE_WORKER_SCRATCH_DIR` | `$TMPDIR/velvet-transcode-worker` | Directory for per-job temporary HLS output. Mount a dedicated fast scratch volume here in production. |
| `VELVET_TRANSCODE_WORKER_MAX_JOBS` | `4` | Maximum concurrent transcode jobs accepted by this worker (`1`–`64`). |
| `VELVET_TRANSCODE_WORKER_TLS_CERT_FILE` | empty | PEM certificate for the worker listener (must be paired with `KEY_FILE`). |
| `VELVET_TRANSCODE_WORKER_TLS_KEY_FILE` | empty | PEM private key for the worker listener (must be paired with `CERT_FILE`). |
| `VELVET_TRANSCODE_WORKER_CA_FILE` | empty | Optional PEM CA bundle used by the worker when dialing an `https://` server source listener. |

The worker also honors `VELVET_FFMPEG_PATH`, `VELVET_FFPROBE_PATH`, `VELVET_HARDWARE_DEVICES`,
`VELVET_PLAYBACK_SOFTWARE_THREADS` (default: host CPU count), and `VELVET_LOG_LEVEL` (default: `info`).

## Deployment

### Server host

1. Generate a 32-byte key per worker, for example:

   ```sh
   printf 'gpu1=%s\n' "$(openssl rand -base64 32)" > /srv/velvet/secrets/remote-transcode-keys
   chmod 0400 /srv/velvet/secrets/remote-transcode-keys
   chown "$PUID:$PGID" /srv/velvet/secrets/remote-transcode-keys
   ```

2. Add `compose.remote-transcode.yaml` to `COMPOSE_FILE` in `deploy/compose/.env`, set
   `VELVET_REMOTE_TRANSCODE_WORKERS`, `VELVET_REMOTE_TRANSCODE_KEYS_HOST_PATH`, and bind
   `VELVET_REMOTE_TRANSCODE_SOURCE_PUBLISH` to the server's LAN address (for example
   `192.0.2.5:8091`) instead of `0.0.0.0`.
3. Restrict firewall access to port `8091` so only your GPU worker hosts can reach it.

### GPU worker host

1. Copy `deploy/compose/compose.worker.yaml` to the GPU host and write the worker's single key to a
   private file (mode `0400`, owned by the container's `PUID:PGID`).
2. Identify the GPU render node and its owning group (`ls -l /dev/dri/renderD*` and
   `stat -c %g /dev/dri/renderD<N>`) and set `VELVET_RENDER_DEVICE` and `VELVET_RENDER_GID` (or
   configure NVIDIA Container Toolkit for NVIDIA GPUs). The node keeps its host path inside the
   container, so a worker whose GPU is `/dev/dri/renderD129` reports that selector, and the server
   lists it as `remote:<worker>:/dev/dri/renderD129`. `VELVET_HARDWARE_DEVICES` on the worker uses
   the same path. Nothing assumes `renderD128`.
3. Point `VELVET_TRANSCODE_WORKER_SCRATCH_PATH` at a dedicated scratch directory (for example on an
   NVMe drive) owned by `PUID:PGID`. At startup the worker verifies scratch directory ownership and
   removes everything under `<scratch>/jobs`: the job directories a crashed or killed worker
   (SIGKILL, out of memory, host reboot) left behind. A clean shutdown removes its own. Because media segments are
   deleted as soon as they are streamed to the server, steady-state scratch usage stays small even
   for long films.
4. Bind `VELVET_TRANSCODE_WORKER_PUBLISH` to the GPU host's LAN interface (for example
   `192.0.2.10:8090`) and restrict firewall access to port `8090` so only Velvet Server can reach
   it.
5. Keep both hosts on the same `VELVET_VERSION` release so both run the exact same pinned FFmpeg
   build. If the worker runs with TLS enabled, override the container healthcheck URL in your local
   compose file accordingly.

## Failure and fallback behaviour

- **Runtime mismatch or unready worker:** the pool rejects workers whose protocol version differs,
  whose probes are still running (`ready: false`), or whose FFmpeg version or build configuration
  does not match the server's identified FFmpeg runtime (and logs the reason). Once the worker
  finishes probing or is upgraded, the next 30-second poll accepts it automatically.
- **Worker unreachable, disconnected, or stalled:** a connection failure, mid-stream disconnect, or
  30-second frame-idle timeout (heartbeats arrive every 5 seconds while FFmpeg runs) fails the
  remote command, revokes the source grant, and immediately marks the worker down until a
  subsequent capability poll succeeds.
- **Pre-publication hardware failure:** if a remote GPU run fails before the first HLS snapshot is
  published, Velvet's normal fallback path clears the staging directory and finishes the same
  session using CPU-decode or local software, with no error shown to the viewer.
- **Post-publication failure:** if a remote hardware or remote software run fails after segments
  have already been published, Velvet never splices output from another encoder; it ends the
  session with `playback_restart_required` so the client starts a fresh session at its current
  position.
- **Remote software pre-publication failure:** when `VELVET_REMOTE_TRANSCODE_SOFTWARE=true` and a
  remote software run fails before publication, Velvet clears the staging directory and retries
  locally once.
- **Hardware stall breaker isolation:** remote devices keep their full `remote:<worker>:<device>`
  key in the stall breaker (with VA-API and QSV on the same remote render node sharing one key), so
  tripping a remote GPU never pauses a local GPU or a GPU on another worker.

## Performance expectations

- Job startup incurs one signed `POST /v1/jobs` round trip plus millisecond-level HTTP `Range`
  reads over the LAN to locate container headers and the seek target; the source file is never
  copied in full before transcoding starts.
- Completed fMP4 segments and playlist updates are detected within ~50 ms on the worker, streamed
  over the existing job response connection, and atomically renamed into the server's staging
  directory.
- A gigabit LAN (~115 MB/s) comfortably carries multiple concurrent high-bitrate 4K/8K source
  reads alongside the transcoded HLS output streams.

## Known limitations

- Only playback video transcodes are offloaded; background jobs (fingerprints, thumbnails, sprites,
  previews, seek videos, cached renditions) still run on the server host.
- Server and worker must run an FFmpeg with matching version and build configuration (keep both
  hosts on the same `VELVET_VERSION` image release).
- Workers are statically configured in `VELVET_REMOTE_TRANSCODE_WORKERS`; changing the worker list
  or rotating keys requires restarting the server (and the affected worker).
- The replay cache is in memory: a request captured on the wire can be accepted once more by a
  server or worker that restarted within the ±120 second window. A replayed job request names a
  source grant the restarted server no longer has, so it fails at its first read.
- Output is bounded per file (512 MiB, playlists 8 MiB), not per job: a faulty worker can still
  write many valid segments, as a faulty local FFmpeg can. Watch the stage volume's free space.
- After a stall pauses a remote device, the server's recovery probe cannot reach it, so the device
  page can keep showing the outage. The device itself is used again once its cooldown ends.

## Wire protocol v1 summary

| Endpoint | Direction | Auth | Purpose |
| --- | --- | --- | --- |
| `GET /healthz` | local healthcheck | none | Returns `200 ok` while the worker process is serving. |
| `GET /v1/capabilities` | server → worker | `server-to-worker` + `worker-response` proof | Returns protocol version, worker name, runtime identity, `ready`, `maxJobs`, `activeJobs`, `softwareThreads`, and probed hardware `devices`. |
| `POST /v1/jobs` | server → worker | `server-to-worker` + `worker-response` proof | JSON body `{jobId, arguments, sourceId, timeoutSeconds}` (max 1 MiB). Response is `application/octet-stream` carrying sequential frames. |
| `GET`/`HEAD /v1/source/<sourceId>` | worker → server | `worker-to-server` + `server-response` proof | Serves the job's single registered source file with `Range` and `If-Range` support. |

Each response frame on `POST /v1/jobs` has a 5-byte header: 1-byte ASCII type followed by a 4-byte
big-endian unsigned payload length:

- `O`: stdout chunk (up to 64 KiB).
- `E`: stderr chunk (up to 64 KiB).
- `H`: empty heartbeat (sent every 5 s while idle; server disconnects after 30 s with no frames).
- `F`: completed output file (`uint16` big-endian filename length, UTF-8 filename, raw file bytes;
  up to 512 MiB).
- `X`: final JSON exit record `{"exitCode": <int>, "error": "<string>"}` (up to 64 KiB).
