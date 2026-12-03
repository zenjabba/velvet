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
  } else {
    throw new Error(`Unknown E2E_STEP: ${step}`);
  }
}

main().catch((err) => {
  console.error(err?.stack || String(err));
  process.exitCode = 1;
});
