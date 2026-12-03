# Media transcoding

Velvet resolves playback from canonical rendition facts and declared client capabilities. First-party
playback always receives an authorized HLS master manifest. A `direct` decision means the compatible
elementary streams are copied into HLS segments; it never exposes the source file to the player.

## Stream decisions

The planner evaluates video, audio, and subtitle streams independently:

Version 1 selects the primary video track, primary audio track, and primary subtitle track recorded by
inspection. Additional tracks are never accidentally processed under the primary track's codec decision;
explicit multi-track selection is a separate client capability extension.

- `direct` copies all selected streams into HLS without codec conversion.
- `remux` copies compatible streams while changing only the delivery container/package.
- `transcode` converts only incompatible streams. For example, Velvet may copy H.264 video while
  converting DTS audio to AAC and omitting an unsupported subtitle stream.
- HDR is preserved only when the client declares the source HDR format. Otherwise the video plan
  records tone mapping and converts to SDR.

The versioned playback response contains the selected stream actions and the ordered same-presentation
fallbacks. Live packaging writes into an isolated runtime directory and publishes completed segments
through an append-only EVENT playlist. If a hardware attempt fails before publication, Velvet may restart the complete operation
with the CPU decoding for the same GPU's encoder (when that device's CPU-decode probe passed), then with
software. It never joins segments produced by different executors.

A session starts on the CPU-decode step without trying the GPU decoder when that decoder is not trusted
with the source (profile or size, such as H.264 High 10 or H.264 wider than 4096), when the file is on
the GPU quarantine list (at the GPU's full size, not the software rung), or when a session of the same
file on the same device fell back within the last hour; a remembered software fallback starts in
software. The last is kept in memory only.

## Startup and progressive delivery

Web prepares one speculative session after a 250 ms hover, keyboard-focus, or touch dwell on a scene
link. Passing pointers and scrolling touches do not warm. Idle sessions expire after 30 seconds;
active players acquire a lease instead of creating another session, and a brief remount revalidates
and reuses it. A failed or interrupted retained session is replaced. Card warming shares the scene
detail query and default rendition selection with the player. Capability and rendition checks prevent
adopting the wrong selection. Identity changes and logout
clear the memory-only cache. No session URLs are persisted. The first five seconds of readiness
checks poll at 250 ms, then back off to one second within a two-minute deadline.

After source identity verification, FFmpeg emits atomic complete fMP4 segments and EVENT playlists.
New transcodes use two-second keyframes and low-latency software encoding; copied streams retain their
original keyframe spacing. The first finite snapshot is probed before publication. Authorized master
and resource requests can succeed while the session remains `running`; `425` means no playable
snapshot exists yet. Native clients should test the master URL, not wait for `status=ready`.
Playlists explicitly start at zero, and grow until the final verified package gains `ENDLIST`.
For scrub thumbnails in system players, the master also lists an I-frame playlist
(`EXT-X-I-FRAME-STREAM-INF`) of byte ranges over each segment's leading keyframe. It needs no extra
encode, grows with the media playlist, and covers AVC and HEVC. If a segment cannot be parsed, the
master omits it.
The master's `BANDWIDTH` and `AVERAGE-BANDWIDTH` describe the delivered output, video and audio.
A finished package declares what its segments measure (the peak over segments of at least 1 s).
While a package grows, the average is the expected output (a conversion's target plus its audio, or
the source's rate for copied video) until 30 s of media is measured, and the peak keeps 25% headroom
over it: players read the master once, usually before most segments exist.
When the scene has markers, the master also lists them as chapters in Apple's JSON format
(`EXT-X-SESSION-DATA:DATA-ID="com.apple.hls.chapters"`). Times use the edition's marker timings on
scene time, and it is listed only when published with that master. Each title is listed in its
marker's language and again as `und`, so players that ask by language and players that fall back to
`und` both find every chapter. A marker's language comes from its provider plugin's manifest, or
from the editor (`titleLanguage` when creating or retitling a marker). A new title sent without one
is undetermined. Older provider markers get their plugin's language in the background.
Seeking beyond produced media still waits for encoding. Cold source hashing, encoder throughput,
storage speed and existing keyframe spacing remain real startup limits.

## Copied video from a position

A plan's `startPositionMs` also applies to a session that copies its video (direct, remux, or a
transcode of audio only). The planner reads the source keyframe at or before it (ffprobe with the
same input seek FFmpeg uses), and the session starts there: the plan echoes that keyframe, gap
segments cover 0 to it, and `EXT-X-START` points at it. FFmpeg seeks just past the keyframe and
keeps scene time (`-copyts -start_at_zero`, `movflags=+frag_discont`), so fragments carry the same
decode times as a package from 0, and chapters, captions, I-frames and resume need no mapping.
Copied audio from before the keyframe is dropped (`-copypriorss:a 0`), so no track starts before
the playlist position (hls.js takes its time base from the earliest track). MPEG-TS and MPEG-PS
sources have no seek index and start at 0 (`offset_start_unseekable_container`), as does a
keyframe that cannot be read (`offset_start_keyframe_unknown`). Downloads always start at 0. An
offset package is cached under its start, never as a package from 0.

`startPositionSupported` on the plan says whether a session planned like it would honor a later
start. Older servers lack it and start copied video at 0.

## On-demand VOD (`VELVET_PLAYBACK_VOD`)

On by default (`VELVET_PLAYBACK_VOD=false` turns it off). A stream session that transcodes video, from a seekable container (not
MPEG-TS or MPEG-PS) and up to 5 hours long, publishes a complete VOD playlist up front: every 2 s
segment of the whole duration, `EXT-X-PLAYLIST-TYPE:VOD` and `EXT-X-ENDLIST`. The planner converts
its copied audio to AAC, as for a later start; without AAC the session keeps the EVENT playlist.
Remux, direct and download sessions keep their current behavior.

Segments are encoded on demand. A request for a segment that is not encoded yet waits up to 6 s
while the encoder catches up, then answers `503 playback_segment_pending` with `Retry-After: 1`.
A request more than 12 s ahead of the encoder, or behind where it started, restarts FFmpeg at that
segment (`-ss` on the 2 s grid, `-copyts -start_at_zero`, `-start_number`), so segments keep scene
time and their listed index; a join between runs differs by at most one frame. If another viewer of
the same encode requested from it in the last 10 s, the seek answers `409
playback_restart_required` instead, and the client starts its own session there. The encoder and
GPU slots stay held across restarts. After a run reaches the end, the encoder fills the remaining
gaps; once every segment exists the session is `ready` and a package from 0 is cached as usual.
The master lists an I-frame playlist only once every segment exists. AVFoundation loads the
`EXT-X-GAP` entries of an I-frame playlist anyway (a 404 there fails the item), and trick play past
the end of a shorter one fails too; without one it fast-forwards on full segments. For the same
reason a session that starts later (gap placeholders before `EXT-X-START`) lists none. Players skip
the gaps of its media playlist.
A start position only sets `EXT-X-START` and where the first run begins.

The resource index is owner-scoped throughout. Manifest revisions are immutable files behind stable
opaque IDs; segments cannot be replaced after publication. Failures or revocation deny further reads.
On restart, an interrupted session with published resources fails closed and requires a fresh session;
unpublished pending work can be recovered. No encoder fallback splices new output into a published
session. Completed packages remain reusable across restarts.

Completed, verified packages are cached internally by source SHA-256, full stream plan, geometry,
executor and generator version. Concurrent viewers subscribe to the same growing package, with separate
authorized indexes; they do not occupy additional encoder slots. Canceling one viewer does not interrupt
the others; canceling the final viewer stops production. Admission is bounded to 1,000 sessions.
Per-key serialization avoids duplicate encodes for completed-package misses.
New sessions get fresh authorized indexes; cached bytes never carry another user's session URLs or
timed-action permissions. Cache adoption validates file sizes and uses stored checksums of immutable
generated bytes, avoiding repeated full-media reads. Hard links reuse bytes on the same filesystem.
The cache retains up to 32 packages / 20 GiB, with a 24-hour idle TTL; active packages are protected
during eviction, so limits can temporarily be exceeded during concurrent builds. Oversized packages
are served but not cached. Existing encoder concurrency and timeout limits still apply.

## Derived 2D (VR on flat screens)

Clients without a VR view get a `derived_2d` transcode: one eye of a packed frame, and for a sphere
projection a flat view of its center. The picture keeps the derived size the planner reports
(`Derived2DFrameSize` fitted into the client's box, 2:1 for a 180° or 360° eye). The view spans
100° across the longer side and the other side follows the picture's aspect, so nothing is
stretched; it never reaches past the presentation's stored field of view. v360 renders straight at
the output size, from only the part of the eye the view sees (plus a small margin). On a GPU decode
that region is cropped, and shrunk where the view allows, on the GPU before it is copied off
(VAAPI and VideoToolbox crop for free, QSV with `vpp_qsv`); NVIDIA shrinks the whole frame there
and crops the region on the CPU. Backends without a GPU scaler, and HDR sources that are tone
mapped, crop on the CPU.

## Hardware policy

Hardware is eligible only after an exact operation probe for the selected device and stream tuple.
Generated and live H.264 transcodes currently schedule NVIDIA, Intel QSV, or VideoToolbox when that exact
path is Packaged, Visible, Usable, Healthy, and Eligible. Unsupported or unhealthy accelerators remain
diagnostic-only and software is always the safe fallback. Attempt history records the sanitized capability
key so failures can be attributed without exposing device paths.

CPU CI publishes `transcode-conformance-cpu.json` with stream selection, HLS packaging, deterministic
identity, corruption rejection, cancellation, and software fallback evidence. The manually dispatched
hardware-lab workflow publishes the same JSON evidence for each supported backend and asserts:

1. the exact device/tuple probe succeeds;
2. the planned encoder and selected device appear in the invocation;
3. the output decodes and matches the expected duration, geometry, codecs, HDR behavior, and HLS manifest;
4. an induced pre-publication hardware failure restarts the whole operation with software; and
5. attributable failures degrade and quarantine only the affected capability key.

Playback video transcoding can also be offloaded to stateless GPU workers on other hosts over HTTP(S)
without mounting media on the worker or exposing the database; see
[remote transcoding](remote-transcoding.md) for architecture, security, configuration, and
deployment.

## Cached renditions

Administrators can request a durable `transcoded_rendition` asset for a canonical rendition and capability
set. Its identity includes the source SHA-256, generator version, technical parameters, and complete stream
plan. Repeating the request converges on the same asset and job; changed source bytes or parameters produce
a new identity. The cached MP4 is an internal reusable intermediate. Client playback still packages it
behind an authorized HLS session.

Short generated assets retain the bounded `VELVET_GENERATED_ASSET_TIMEOUT` deadline. Full cached renditions
use `VELVET_GENERATED_TRANSCODE_TIMEOUT` (six hours by default, twenty-four hours maximum), while durable job
heartbeats renew the worker lease. Cancellation stops FFmpeg through `context.Context`; incomplete output
stays outside the persistent generated-media namespace.
