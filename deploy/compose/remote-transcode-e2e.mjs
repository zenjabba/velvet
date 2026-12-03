import { randomUUID } from "node:crypto";
import { createSmokeClient } from "/opt/velvet-smoke/smoke.mjs";

function checkID(value) {
  if (typeof value !== "string" || !/^[a-zA-Z0-9-]{1,80}$/.test(value)) {
    throw new Error(`Invalid identifier: ${String(value)}`);
  }
  return encodeURIComponent(value);
}

function nonCommentLines(playlist) {
  return playlist
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter((line) => line && !line.startsWith("#"));
}

function extractMapURI(playlist) {
  const match = /#EXT-X-MAP:[^\r\n]*URI="([^"]+)"/.exec(playlist);
  return match ? match[1] : "";
}

async function sleep(ms) {
  await new Promise((resolve) => setTimeout(resolve, ms));
}

async function pollUntil(deadline, label, fn) {
  while (Date.now() < deadline) {
    const result = await fn();
    if (result !== undefined) {
      return result;
    }
    await sleep(500);
  }
  throw new Error(`Timed out waiting for ${label}`);
}

async function fetchMediaBytes(client, url, deadline, label) {
  return pollUntil(deadline, label, async () => {
    const response = await client.request(
      url,
      {},
      [200, 425, 503],
      "bytes",
      32 * 1024 * 1024,
    );
    if (response.status === 425 || response.status === 503) {
      return undefined;
    }
    if (
      response.bytes.length === 0 ||
      !/^(video\/|application\/octet-stream)/.test(response.type)
    ) {
      throw new Error(
        `Invalid ${label}: ${response.bytes.length} bytes, type=${response.type}`,
      );
    }
    return response;
  });
}

async function verifyPlaybackSession(client, sceneID, maxWidth, maxHeight, deadline) {
  const plan = await client.request(
    `/api/v1/scenes/${checkID(sceneID)}/playback-plans`,
    {
      method: "POST",
      body: JSON.stringify({
        capabilities: {
          containers: ["mp4", "mov,mp4,m4a,3gp,3g2,mj2"],
          videoCodecs: ["h264"],
          audioCodecs: ["aac"],
          subtitleFormats: ["webvtt"],
          hdrFormats: ["sdr"],
          maxWidth,
          maxHeight,
          maxBitrate: 20000000,
          projections: ["rectilinear"],
          stereoLayouts: ["mono"],
          vrViewModes: ["viewport_2d"],
          preferredSourceIds: [],
          allowRemux: true,
          allowTranscode: true,
        },
      }),
    },
    [200],
  );
  if (!plan.sessionId) {
    throw new Error("Playback plan returned no sessionId");
  }
  if (plan.intent !== "transcode") {
    throw new Error(`Expected transcode intent for HEVC->H.264, got ${plan.intent}`);
  }

  const sessionID = plan.sessionId;
  const masterURL = new URL(
    `/api/v1/playback-sessions/${checkID(sessionID)}/master.m3u8`,
    client.base,
  );
  const master = await pollUntil(deadline, `master playlist (${sessionID})`, async () => {
    const session = await client.request(`/api/v1/playback-sessions/${checkID(sessionID)}`);
    if (["failed", "cancelled"].includes(session.status)) {
      throw new Error(`Playback session ${sessionID} ended with status=${session.status}`);
    }
    const response = await client.request(masterURL, {}, [200, 425], "bytes", 1024 * 1024);
    if (response.status === 425) {
      return undefined;
    }
    return response.bytes.toString("utf8");
  });
  if (!master.startsWith("#EXTM3U")) {
    throw new Error("Invalid HLS master playlist");
  }
  const masterResources = nonCommentLines(master);
  if (masterResources.length === 0) {
    throw new Error("HLS master playlist listed no media playlist");
  }
  const playlistURL = new URL(masterResources[0], masterURL);

  const { playlist, segments } = await pollUntil(
    deadline,
    `media playlist with >= 3 segments (${sessionID})`,
    async () => {
      const response = await client.request(playlistURL, {}, [200, 425], "bytes", 2 * 1024 * 1024);
      if (response.status === 425) {
        return undefined;
      }
      const text = response.bytes.toString("utf8");
      if (!text.startsWith("#EXTM3U")) {
        throw new Error("Invalid HLS media playlist");
      }
      const lines = nonCommentLines(text);
      if (lines.length < 3) {
        return undefined;
      }
      return { playlist: text, segments: lines };
    },
  );

  const mapURI = extractMapURI(playlist);
  if (mapURI) {
    await fetchMediaBytes(client, new URL(mapURI, playlistURL), deadline, "init segment");
  }

  for (let i = 0; i < 3; i++) {
    const segmentURL = new URL(segments[i], playlistURL);
    await fetchMediaBytes(client, segmentURL, deadline, `segment ${i}`);
  }

  return sessionID;
}

async function runSetupAndRemote(client, deadline) {
  await client.request("/healthz");
  const library = await client.request(
    "/api/v1/libraries",
    { method: "POST", body: JSON.stringify({ name: `Remote transcode E2E ${randomUUID()}` }) },
    [201],
  );
  await client.request(
    `/api/v1/libraries/${checkID(library.id)}/sources`,
    {
      method: "POST",
      body: JSON.stringify({
        name: "Synthetic HEVC fixture",
        kind: "filesystem",
        locator: "/media",
        enabled: true,
      }),
    },
    [201],
  );
  const scan = await client.request(
    `/api/v1/libraries/${checkID(library.id)}/scans`,
    { method: "POST", body: "{}" },
    [202],
  );
  await pollUntil(deadline, "library scan", async () => {
    const status = await client.request(
      `/api/v1/libraries/${checkID(library.id)}/scans/${checkID(scan.id)}`,
    );
    if (status.status === "completed") return status;
    if (["failed", "cancelled"].includes(status.status)) {
      throw new Error(`Library scan ended with status=${status.status}`);
    }
    return undefined;
  });
  const scenes = await pollUntil(deadline, "scanned scene", async () => {
    const page = await client.request(`/api/v1/libraries/${checkID(library.id)}/scenes?limit=100`);
    return page.items?.length > 0 ? page : undefined;
  });
  await pollUntil(deadline, "file inspection", async () => {
    const files = await client.request(`/api/v1/libraries/${checkID(library.id)}/files?limit=200`);
    if (
      files.items?.length > 0 &&
      files.items.every((file) => file.inspection?.status === "completed")
    ) {
      return files;
    }
    return undefined;
  });

  const sceneID = scenes.items[0].id;
  const sessionID = await verifyPlaybackSession(client, sceneID, 1920, 1080, deadline);
  console.log(`LIBRARY_ID=${library.id}`);
  console.log(`SCENE_ID=${sceneID}`);
  console.log(`SESSION_ID=${sessionID}`);
}

// generateAsset requests one generated asset on demand, waits until it is
// ready, and checks that its content is the kind of file asked for.
async function generateAsset(client, libraryID, path, body, magic, deadline) {
  const started = await client.request(
    `/api/v1/libraries/${checkID(libraryID)}/generated-assets/${path}`,
    { method: "POST", body: JSON.stringify(body) },
    [200, 202],
  );
  const assetID = started.asset?.id;
  if (started.created !== true) {
    // An asset that already existed says nothing about where this run makes one.
    throw new Error(`Generated asset ${assetID} already existed`);
  }
  const assetURL = `/api/v1/libraries/${checkID(libraryID)}/generated-assets/${checkID(assetID)}`;
  const asset = await pollUntil(deadline, `generated ${body.type || "thumbnail"} ${assetID}`, async () => {
    const current = await client.request(assetURL);
    if (current.status === "ready") return current;
    if (current.status === "failed") {
      throw new Error(`Generated asset ${assetID} failed: ${JSON.stringify(current)}`);
    }
    return undefined;
  });
  const content = await client.request(`${assetURL}/content`, {}, [200], "bytes", 64 * 1024 * 1024);
  if (!magic(content.bytes)) {
    throw new Error(`Generated asset ${assetID} is not the file asked for (${content.type}, ${content.bytes.length} bytes)`);
  }
  return asset.id;
}

const isJPEG = (bytes) => bytes.length > 3 && bytes[0] === 0xff && bytes[1] === 0xd8 && bytes[2] === 0xff;
const isMP4 = (bytes) => bytes.length > 12 && bytes.subarray(4, 8).toString("latin1") === "ftyp";

// runGenerate makes a still, a scrubber sprite and a hover preview of the
// scene, one after another. E2E_VARIANT changes their sizes, so a second run
// makes new assets instead of finding the first run's.
async function runGenerate(client, deadline) {
  const libraryID = process.env.E2E_LIBRARY_ID;
  const sceneID = process.env.E2E_SCENE_ID;
  const variant = Number(process.env.E2E_VARIANT || 0);
  if (!libraryID || !sceneID) {
    throw new Error("E2E_LIBRARY_ID and E2E_SCENE_ID are required for the generate step");
  }
  const scene = await client.request(`/api/v1/scenes/${checkID(sceneID)}`);
  const rendition = scene.editions?.[0]?.presentations?.[0]?.renditions?.[0];
  const blobID = rendition?.blob?.id;
  if (!rendition?.id || !blobID) {
    throw new Error("Scene has no rendition with a blob");
  }
  // Sizes the presentation walk does not ask for, so each request makes a new asset.
  const [width, height] = variant ? [256, 144] : [384, 216];
  const key = `e2e-${variant}-${randomUUID()}`;
  const thumbnail = await generateAsset(client, libraryID, "thumbnails",
    { blobId: blobID, idempotencyKey: `${key}-thumbnail`, width, height, timestampMs: 12000 + variant * 1000 },
    isJPEG, deadline);
  console.log(`ASSET_thumbnail=${thumbnail}`);
  // Ten 5 s tiles cover the 40 s fixture.
  const sprite = await generateAsset(client, libraryID, "seek",
    { blobId: blobID, renditionId: rendition.id, type: "sprite", idempotencyKey: `${key}-sprite`,
      width: width / 2, height: height / 2, intervalMs: 5000, columns: 5, rows: 2 },
    isJPEG, deadline);
  console.log(`ASSET_sprite=${sprite}`);
  // The first run's preview samples the whole rendition; the second's is
  // one cut.
  const cut = variant ? { startMs: 6000, durationMs: 3000 } : { startMs: 0, durationMs: 10000 };
  const preview = await generateAsset(client, libraryID, "seek",
    { blobId: blobID, renditionId: rendition.id, type: "preview", idempotencyKey: `${key}-preview`,
      width, height, ...cut },
    isMP4, deadline);
  console.log(`ASSET_preview=${preview}`);
}

// runBackground waits for the scene cover the presentation walk queues in the
// background after the scan, and prints every generated still, sprite and
// preview of the library (all of them background work, as this step runs
// before any is asked for).
async function runBackground(client, deadline) {
  const libraryID = process.env.E2E_LIBRARY_ID;
  if (!libraryID) {
    throw new Error("E2E_LIBRARY_ID is required for the background step");
  }
  const assets = await pollUntil(deadline, "the background scene cover", async () => {
    const page = await client.request(`/api/v1/libraries/${checkID(libraryID)}/generated-assets?limit=100`);
    const failed = page.items?.find((asset) => asset.type === "thumbnail" && asset.status === "failed");
    if (failed) {
      throw new Error(`Background cover ${failed.id} failed`);
    }
    return page.items?.some((asset) => asset.type === "thumbnail" && asset.status === "ready") ? page.items : undefined;
  });
  for (const asset of assets) {
    if (["thumbnail", "sprite", "preview"].includes(asset.type) && asset.status === "ready") {
      console.log(`BACKGROUND_${asset.type}=${asset.id}`);
    }
  }
}

async function runFallback(client, deadline) {
  const sceneID = process.env.E2E_SCENE_ID;
  if (!sceneID) {
    throw new Error("E2E_SCENE_ID is required for fallback step");
  }
  const sessionID = await verifyPlaybackSession(client, sceneID, 1280, 720, deadline);
  console.log(`SESSION_ID=${sessionID}`);
}

async function main() {
  const timeoutMs = Number(process.env.E2E_TIMEOUT_MS || 180000);
  const deadline = Date.now() + timeoutMs;
  const client = createSmokeClient({
    base: process.env.E2E_BASE_URL || "http://127.0.0.1:3000",
    readonly: false,
    timeoutMs: 30000,
    maxBytes: 32 * 1024 * 1024,
  });
  const step = process.env.E2E_STEP || "";
  if (step === "setup-and-remote") {
    await runSetupAndRemote(client, deadline);
  } else if (step === "fallback") {
    await runFallback(client, deadline);
  } else if (step === "generate") {
    await runGenerate(client, deadline);
  } else if (step === "background") {
    await runBackground(client, deadline);
  } else {
    throw new Error(`Unknown E2E_STEP: ${step}`);
  }
}

main().catch((err) => {
  console.error(err?.stack || String(err));
  process.exitCode = 1;
});
