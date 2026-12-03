# Remote transcoding

Velvet Server can offload playback video transcodes, and the generation of stills, scrubber sprites
and hover previews, to one or more stateless GPU transcode workers running on separate hosts on the
same LAN. When no workers are configured, Velvet runs unchanged on the server host.

## What runs remotely and what stays on the server

A transcode worker is the same `velvet-server` binary started as `velvet-server transcode-worker`.
It has no database connection, no Valkey connection, no media mount, and no user credentials.

- **Runs on the worker:** live and on-demand VOD playback video transcodes targeted at a worker's
  probed hardware encoder (or software video transcodes when `VELVET_REMOTE_TRANSCODE_SOFTWARE=true`),
  and JPEG stills, scrubber sprite sheets, hover previews and stereo previews, on a worker GPU whose
  generation graphs passed the worker's probe (or on its CPU when
  `VELVET_REMOTE_TRANSCODE_SOFTWARE=true`). See [Generated stills, sprites and previews](#generated-stills-sprites-and-previews).
- **Stays on the server:** library scanning, `ffprobe` inspection, perceptual fingerprints, PNG,
  cropped and square stills, seek videos, WebVTT cue files, cached renditions, direct play,
  remux/copy-only playback, audio-only transcodes, subtitle extraction, package validation, caching,
  authorization, and client delivery.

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

## Generated stills, sprites and previews

A generation job is not a list of FFmpeg arguments. The server sends a structured job: the asset
type (`thumbnail`, `sprite`, `preview` or `preview_stereo`), its parameters (size, timestamps,
sprite grid, preview cuts, stereo crop plan), and the worker device to run it on. The worker runs
the same `generatedassets` generators the server would run, against the job's loopback relay
source, and returns exactly one file.

- **Which devices:** each worker probes the generation graphs of its own GPUs, as the server probes
  its own, and reports the devices that passed in `GET /v1/capabilities` (`generation`). The server
  plans those devices first, then each worker's CPU when `VELVET_REMOTE_TRANSCODE_SOFTWARE=true`,
  then its own executors as before. A worker GPU is skipped while its stall breaker is open, for a
  file the breaker quarantined, for a heavy source this host runs on its CPU alone, and while
  `VELVET_BACKGROUND_HARDWARE_DEVICE` pins this host's decodes; worker CPUs still take those jobs.
  Backlog work the preview policy keeps off GPUs, and stills that are PNG, cropped or square, run
  only on this host.
- **Slots:** a worker accepts a generation job only while it keeps one job slot free for playback
  (`activeJobs + 1 < maxJobs`), checked by the server when it plans and again when the job starts,
  and by the worker. The server runs at most one generation job at a time on each remote device
  (`remote:<worker>:<selector>`, the key playback and the stall breaker use, so VA-API and QSV on
  one render node share it), and the worker holds each device to one generation job until its
  generator has returned, so a job the server gave up on cannot overlap the next. A job that waits
  more than 30 seconds for the device runs on the next executor instead. Background jobs wait for the processing controls before they
  start, as local ones do, so none starts while background processing is paused (one already
  running finishes), and each also takes that remote device's background slot. On-demand work
  waits for neither.
- **What comes back:** one file, `generated.jpg` for a still or sprite sheet (at most 64 MiB) or
  `generated.mp4` for a preview (at most 512 MiB). The server refuses any other name, a second
  file, or a larger one. It writes the file into a private folder beside the job's output and
  moves it into place only once the worker's exit frame reports success and nothing but a heartbeat
  follows it, then validates it as it validates local output (image size, sheet geometry, preview
  duration and streams) before the asset is stored.
- **Scratch:** a generation job's folder on the worker (sprite tiles, preview parts and the output)
  is measured every second; a job whose folder holds more than 2 GiB is stopped.
- **Failures:** an exit frame carries a failure class. `media_damaged` and `media_undecodable` fail
  the job as a local run would, without reading the source again on this host, provided the worker
  read the source: a worker that reports damage without having asked for any of it is not
  believed. A refusal before the worker read anything (the worker or device busy, the last slot
  kept) lets the next device run, a worker's or this host's. Any other failure after the worker
  read the source (a stall, an unsupported stream, output that fails validation, a lost
  connection) skips the remaining worker devices: this host makes the asset, so a job's source is
  read by one worker at most.
- **Logs:** the server logs `generating asset on a remote worker` and `generated asset on a remote
  worker` (or `remote asset generation failed`, or `a remote worker classified the source as
  damaged` when the worker's class ends the job) with the asset ID, type, worker and executor, and
  `remote generation source reads` with the bytes the source listener served for the job. The
  worker logs `running remote generation job` and `remote generation job finished` with the bytes
  its relay received and passed to FFmpeg.

### Source reads

A remote generation job reads no more than the same job reads locally, apart from one case
described below, and never the whole file unless the job needs all of it. Its source grant serves only GETs of one bounded range of at most 4 MiB,
without `If-Range`, and answers anything else, a request without a range or an open-ended one
included, with `416`; the relay refuses the same requests from FFmpeg before they reach the server.
The worker's FFmpeg asks its relay for bounded 32 KiB ranges on demand
(`-multiple_requests 1 -initial_request_size 32768 -request_size 32768`), each only once it has read
the last: the blocks a local FFmpeg reads a file in. The relay passes each range through exactly
until a stream of ranges that follow one another has read 4 MiB. Past that it reads ahead along the
stream in proportion to what FFmpeg has already read on it, a sixteenth of it, between the range
asked for and 4 MiB, so a long sequential read costs few source requests. Stills, scene covers and
other short reads are therefore read exactly as FFmpeg asks. The one case that can read more than
local is a long stream FFmpeg leaves part way (it seeks, or it is done): the unread rest of its
last window was read for nothing, at most a sixteenth of what FFmpeg read on that stream past its
first 4 MiB. Each job keeps at most four streams open, and they close when the job ends. Socket buffers on the
source listener and the relay are bounded to 512 KiB, so little that FFmpeg has not asked for is in
flight when it seeks.

Some jobs read parts of a file more than once, on the server host as on a worker: a scene cover
runs FFmpeg once per candidate frame, and a sprite that grabs each tile seeks and decodes from the
keyframe before each one. Measured on a 7.1 MB, 30-second 640x360 H.264 file with a keyframe every
10 seconds:

| Job | Read locally | Read by the source listener for the worker |
| --- | --- | --- |
| Still at 12 s | 688,128 bytes | 688,128 bytes in 21 requests |
| Scene cover, 5 candidates | 9,830,400 bytes | 9,732,096 bytes in 297 requests |
| Sprite sheet, 3 tiles on keyframes (one pass) | 7,131,488 bytes (the whole file) | 7,131,488 bytes in 137 requests |
| Sprite sheet, 15 tiles (the pass ends short; each tile grabbed) | 34.7–35.6 MB | 31.8–32.0 MB in about 895 requests |
| Preview, three 1 s cuts | 1,536,155 bytes | 1,212,416 bytes in 37 requests |

The 15-tile sprite's figures vary from run to run, on both sides; the others did not vary over three
runs. These are bytes read through the file system, by FFmpeg locally and by the source listener
for the worker; the file system client's own readahead applies on both sides and is not counted.

A job that falls back to this host after a remote failure reads the source again here, except
where the worker refused it before reading (busy, no free slot) or reported the source damaged.
A failure FFmpeg reports without a class (an error that is neither damage nor a stall) is read
again here, as a local failure of the same kind is retried. A remote attempt that runs until the
job's deadline leaves this host no time to make the asset in that attempt; the job fails with a
timeout and is retried later, as a local one is.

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

- Of generated assets, only JPEG stills, sprite sheets and previews are offloaded; fingerprints,
  seek videos, PNG stills and cached renditions still run on the server host.
- A long sequential stream that FFmpeg leaves part way can read up to a sixteenth more than FFmpeg
  read on it past its first 4 MiB (see [Source reads](#source-reads)); shorter reads are exact.
  A job that falls back after a remote failure reads the source again on the server host (one
  worker read at most, then this host's).
- A worker's `media_damaged` or `media_undecodable` class ends the job on the worker's word, once
  it has read the source: the server does not decode the source again to confirm it. The server
  logs `a remote worker classified the source as damaged` with the worker, so a wrong call can be
  traced. As for local damage, the asset is not permanent at once: scene opens never retry it, but
  the background presentation walk queues it again on its passes until it has failed
  `AutomaticPresentationAssetAttemptLimit` (6) times, each attempt reading the source again; after
  that it stays failed until the file is replaced, its source is reopened, or it is regenerated by
  hand.
- The server cannot tell a worker to stop offering generation; remove the worker, or leave
  `VELVET_REMOTE_TRANSCODE_SOFTWARE` unset to keep worker CPUs out of it.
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

## Wire protocol v2 summary

Version 2 adds generation. Server and worker must run the same protocol version; the pool refuses
a worker on another.

| Endpoint | Direction | Auth | Purpose |
| --- | --- | --- | --- |
| `GET /healthz` | local healthcheck | none | Returns `200 ok` while the worker process is serving. |
| `GET /v1/capabilities` | server → worker | `server-to-worker` + `worker-response` proof | Returns protocol version, worker name, runtime identity, `ready`, `maxJobs`, `activeJobs`, `softwareThreads`, probed hardware `devices`, and `generation`: each device whose generation graphs passed, with its asset types. |
| `POST /v1/jobs` | server → worker | `server-to-worker` + `worker-response` proof | JSON body `{jobId, arguments, sourceId, timeoutSeconds}` (max 1 MiB). Response is `application/octet-stream` carrying sequential frames. |
| `POST /v1/generate` | server → worker | `server-to-worker` + `worker-response` proof | JSON body `{jobId, sourceId, timeoutSeconds, backend, selector, job: {assetType, params}}`. `503` when the worker has no slot to spare. Response frames as for `/v1/jobs`, with one `F` frame. |
| `GET`/`HEAD /v1/source/<sourceId>` | worker → server | `worker-to-server` + `server-response` proof | Serves the job's single registered source file with `Range` and `If-Range` support. |

Each response frame on `POST /v1/jobs` has a 5-byte header: 1-byte ASCII type followed by a 4-byte
big-endian unsigned payload length:

- `O`: stdout chunk (up to 64 KiB).
- `E`: stderr chunk (up to 64 KiB).
- `H`: empty heartbeat (sent every 5 s while idle; server disconnects after 30 s with no frames).
- `F`: completed output file (`uint16` big-endian filename length, UTF-8 filename, raw file bytes;
  up to 512 MiB).
- `X`: final JSON exit record `{"exitCode": <int>, "error": "<string>", "class": "<string>"}` (up to
  64 KiB). `class` names a failed generation job's failure class and is left out otherwise.
