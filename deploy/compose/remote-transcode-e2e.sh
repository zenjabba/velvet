#!/bin/sh
# End-to-end Docker test for remote playback transcoding, remote generation of
# stills, sprites and previews, and local fallback for both.
# Runs from a clean checkout on a host with Docker and nothing else.
# Never modifies or deletes Docker images, volumes, or data it did not create.
set -eu

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(CDPATH= cd -- "$SCRIPT_DIR/../.." && pwd)

PROJECT="velvet-remote-e2e-$$"
SERVER_IMAGE="velvet-server:remote-e2e-$$"
WEB_IMAGE="velvet-web:remote-e2e-$$"
BUILT_SERVER_IMAGE=0
BUILT_WEB_IMAGE=0
E2E_ROOT=$(mktemp -d "${TMPDIR:-/tmp}/velvet-remote-e2e.XXXXXX")
E2E_ENV="$E2E_ROOT/e2e.env"

PASS_COUNT=0
FAIL_COUNT=0

pass() {
  PASS_COUNT=$((PASS_COUNT + 1))
  printf 'PASS: %s\n' "$1"
}

fail() {
  FAIL_COUNT=$((FAIL_COUNT + 1))
  printf 'FAIL: %s\n' "$1" >&2
}

random_hex() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex "$1"
  else
    od -An -N "$1" -tx1 /dev/urandom | tr -d ' \n'
    echo
  fi
}

random_key() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -base64 32 | tr -d '\n'
  else
    head -c 32 /dev/urandom | base64 | tr -d '\n'
  fi
}

compose() {
  docker compose \
    --project-name "$PROJECT" \
    --env-file "$E2E_ENV" \
    -f "$SCRIPT_DIR/compose.yaml" \
    -f "$SCRIPT_DIR/compose.remote-transcode-e2e.yaml" \
    "$@"
}

cleanup() {
  if [ -f "$E2E_ENV" ]; then
    compose down -v --remove-orphans >/dev/null 2>&1 || true
    # PostgreSQL and Valkey own their data directories as their container users;
    # remove those as root in the init image the stack already uses.
    compose run --rm -T --no-deps --entrypoint rm data-init -rf /data/postgres /data/valkey >/dev/null 2>&1 || true
  fi
  if [ "$BUILT_SERVER_IMAGE" -eq 1 ]; then
    docker image rm -f "$SERVER_IMAGE" >/dev/null 2>&1 || true
  fi
  if [ "$BUILT_WEB_IMAGE" -eq 1 ]; then
    docker image rm -f "$WEB_IMAGE" >/dev/null 2>&1 || true
  fi
  # Cleanup never changes the result the run already reached.
  rm -rf "$E2E_ROOT" 2>/dev/null || printf 'WARN: could not remove %s\n' "$E2E_ROOT" >&2
}
trap cleanup EXIT INT TERM

HOST_UID=$(id -u)
HOST_GID=$(id -g)
if [ "$HOST_UID" -gt 0 ] && [ "$HOST_GID" -gt 0 ]; then
  PUID="$HOST_UID"
  PGID="$HOST_GID"
else
  PUID=1000
  PGID=1000
fi

echo "==> Building velvet-server and velvet-web images from working tree"
docker build \
  --target production \
  --build-arg BUNDLED_PLUGINS=optional \
  -t "$SERVER_IMAGE" \
  "$REPO_ROOT/apps/server"
BUILT_SERVER_IMAGE=1

docker build \
  --target production \
  -t "$WEB_IMAGE" \
  "$REPO_ROOT/apps/web"
BUILT_WEB_IMAGE=1
pass "built server and web images"

mkdir -p "$E2E_ROOT/data" "$E2E_ROOT/media" "$E2E_ROOT/worker-scratch" "$E2E_ROOT/secrets"
chmod 0750 "$E2E_ROOT/worker-scratch" "$E2E_ROOT/secrets"

echo "==> Generating 40 s 1920x1080 HEVC+AAC MP4 fixture with the image FFmpeg"
if [ "$HOST_UID" -eq 0 ]; then
  chown -R "$PUID:$PGID" "$E2E_ROOT/media" "$E2E_ROOT/worker-scratch" "$E2E_ROOT/secrets"
fi
docker run --rm \
  --user "$PUID:$PGID" \
  --entrypoint /opt/velvet-media/bin/ffmpeg \
  -v "$E2E_ROOT/media:/out" \
  "$SERVER_IMAGE" \
  -hide_banner -loglevel error -y \
  -f lavfi -i "testsrc2=size=1920x1080:rate=24" \
  -f lavfi -i "sine=frequency=440:sample_rate=48000" \
  -t 40 \
  -c:v libx265 -preset ultrafast -pix_fmt yuv420p \
  -c:a aac -b:a 128k \
  -movflags +faststart \
  /out/fixture-hevc.mp4
test -s "$E2E_ROOT/media/fixture-hevc.mp4"
pass "generated synthetic 40 s 1080p HEVC+AAC fixture"

umask 077
WORKER_KEY=$(random_key)
printf 'worker1=%s\n' "$WORKER_KEY" > "$E2E_ROOT/secrets/remote-transcode-keys"
printf '%s\n' "$WORKER_KEY" > "$E2E_ROOT/secrets/worker1-key"
chmod 0400 "$E2E_ROOT/secrets/remote-transcode-keys" "$E2E_ROOT/secrets/worker1-key"
if [ "$HOST_UID" -eq 0 ]; then
  chown "$PUID:$PGID" "$E2E_ROOT/secrets/remote-transcode-keys" "$E2E_ROOT/secrets/worker1-key"
fi

cat > "$E2E_ENV" <<EOF
PUID=$PUID
PGID=$PGID
VELVET_SERVER_IMAGE=$SERVER_IMAGE
VELVET_WEB_IMAGE=$WEB_IMAGE
VELVET_DATA_PATH=$E2E_ROOT/data
VELVET_MEDIA_PATH=$E2E_ROOT/media
VELVET_WEB_PORT=0
VELVET_WEB_HOST=0.0.0.0
VELVET_DISABLE_AUTH=true
VELVET_ALLOW_INSECURE_DEV_AUTH=true
VELVET_POSTGRES_PASSWORD=$(random_hex 32)
VELVET_BOOTSTRAP_DEVICE_TOKEN=$(random_hex 32)
VELVET_DEVICE_TOKEN_SECRET=$(random_hex 32)
VELVET_PROTOCOL_SERVICE_TOKEN=$(random_hex 32)
VELVET_METADATA_CREDENTIAL_KEY=$(random_key)
VELVET_DEVICE_CREDENTIAL_KEY=$(random_key)
VELVET_BACKUP_ENCRYPTION_KEY=$(random_key)
VELVET_WEB_SESSION_SECRET=$(random_hex 64)
VELVET_WEB_ENCRYPTION_KEY=$(random_key)
VELVET_E2E_KEYS_FILE=$E2E_ROOT/secrets/remote-transcode-keys
VELVET_E2E_WORKER_KEY_FILE=$E2E_ROOT/secrets/worker1-key
VELVET_E2E_WORKER_SCRATCH=$E2E_ROOT/worker-scratch
EOF

echo "==> Starting compose stack with velvet-transcode-worker"
compose run --rm -T --no-deps data-init
compose up -d --wait

echo "==> Waiting for velvet-server to accept worker1"
ACCEPTED=0
WAIT_ATTEMPT=0
while [ "$WAIT_ATTEMPT" -lt 60 ]; do
  if compose logs --no-color velvet-server 2>&1 | grep -q 'remote transcode worker accepted'; then
    ACCEPTED=1
    break
  fi
  WAIT_ATTEMPT=$((WAIT_ATTEMPT + 1))
  sleep 1
done
if [ "$ACCEPTED" -ne 1 ]; then
  fail "velvet-server did not accept worker1 within 60 s"
  compose logs --no-color velvet-server velvet-transcode-worker >&2 || true
  exit 1
fi
pass "velvet-server accepted worker1"

echo "==> Running scan and remote playback transcode (1080p H.264)"
REMOTE_OUTPUT=$(compose exec -T -e E2E_STEP=setup-and-remote velvet-web node /opt/velvet-smoke/remote-transcode-e2e.mjs)
SCENE_ID=$(printf '%s\n' "$REMOTE_OUTPUT" | sed -n 's/^SCENE_ID=//p' | tail -n 1)
REMOTE_SESSION_ID=$(printf '%s\n' "$REMOTE_OUTPUT" | sed -n 's/^SESSION_ID=//p' | tail -n 1)
test -n "$SCENE_ID"
test -n "$REMOTE_SESSION_ID"
pass "remote playback delivered master, media playlist, and >= 3 segments (session $REMOTE_SESSION_ID)"

WORKER_LOGS=$(compose logs --no-color velvet-transcode-worker 2>&1)
SERVER_LOGS=$(compose logs --no-color velvet-server 2>&1)

if printf '%s\n' "$WORKER_LOGS" | grep -q 'running remote transcode job'; then
  pass "worker log recorded the remote transcode job"
else
  fail "worker log missing 'running remote transcode job'"
fi

if printf '%s\n' "$SERVER_LOGS" | grep 'running remote playback transcode' | grep -qF "$REMOTE_SESSION_ID"; then
  pass "server log recorded remote playback transcode for session $REMOTE_SESSION_ID"
else
  fail "server log missing 'running remote playback transcode' for session $REMOTE_SESSION_ID"
fi

# check_generated_on prints the generate step's asset IDs and checks where
# each one was made: "remote" wants the server's line for it naming the
# worker's software executor, "local" wants no such line.
check_generated_on() {
  where=$1
  output=$2
  logs=$(compose logs --no-color velvet-server 2>&1)
  for asset_type in thumbnail sprite preview; do
    asset_id=$(printf '%s\n' "$output" | sed -n "s/^ASSET_${asset_type}=//p" | tail -n 1)
    if [ -z "$asset_id" ]; then
      fail "generate step returned no $asset_type"
      continue
    fi
    remote_lines=$(printf '%s\n' "$logs" | grep 'generated asset on a remote worker' | grep -F "$asset_id" || true)
    if [ "$where" = remote ]; then
      if printf '%s\n' "$remote_lines" | grep -q 'software'; then
        pass "$asset_type $asset_id was made on worker1's software executor"
      else
        fail "server log has no remote generation of $asset_type $asset_id"
      fi
    elif [ -z "$remote_lines" ]; then
      pass "$asset_type $asset_id was made on this host"
    else
      fail "$asset_type $asset_id was made remotely while the worker was stopped"
    fi
  done
}

LIBRARY_ID=$(printf '%s\n' "$REMOTE_OUTPUT" | sed -n 's/^LIBRARY_ID=//p' | tail -n 1)
test -n "$LIBRARY_ID"

echo "==> Waiting for the background scene cover the scan queued"
BACKGROUND_OUTPUT=$(compose exec -T -e E2E_STEP=background -e E2E_LIBRARY_ID="$LIBRARY_ID" velvet-web \
  node /opt/velvet-smoke/remote-transcode-e2e.mjs)
BACKGROUND_LOGS=$(compose logs --no-color velvet-server 2>&1 | grep 'generated asset on a remote worker' || true)
for line in $(printf '%s\n' "$BACKGROUND_OUTPUT" | sed -n 's/^BACKGROUND_//p'); do
  asset_type=${line%%=*}
  asset_id=${line#*=}
  if printf '%s\n' "$BACKGROUND_LOGS" | grep -F "$asset_id" | grep -q 'software'; then
    made_on="worker1's software executor"
  else
    made_on="this host"
  fi
  if [ "$asset_type" = thumbnail ]; then
    if [ "$made_on" = "this host" ]; then
      fail "background cover $asset_id was made on this host while worker1 was up"
    else
      pass "background cover $asset_id was made on $made_on"
    fi
  else
    # The preview generation policy may keep backlog sprites and previews
    # off GPUs, and so on this host: reported, not checked.
    printf 'INFO: background %s %s was made on %s\n' "$asset_type" "$asset_id" "$made_on"
  fi
done
if ! printf '%s\n' "$BACKGROUND_OUTPUT" | grep -q '^BACKGROUND_thumbnail='; then
  fail "no background cover was made"
fi

echo "==> Generating a still, a sprite and a hover preview on the worker"
GENERATE_OUTPUT=$(compose exec -T -e E2E_STEP=generate -e E2E_LIBRARY_ID="$LIBRARY_ID" -e E2E_SCENE_ID="$SCENE_ID" \
  -e E2E_VARIANT=0 velvet-web node /opt/velvet-smoke/remote-transcode-e2e.mjs)
pass "remote generation delivered a still, a sprite and a preview"
check_generated_on remote "$GENERATE_OUTPUT"

WORKER_LOGS=$(compose logs --no-color velvet-transcode-worker 2>&1)
GENERATION_JOBS=$(printf '%s\n' "$WORKER_LOGS" | grep -c 'remote generation job finished' || true)
if [ "$GENERATION_JOBS" -ge 3 ]; then
  pass "worker log recorded $GENERATION_JOBS finished generation jobs"
else
  fail "worker log recorded $GENERATION_JOBS finished generation jobs, want >= 3"
fi
# The worker logs a job's end before it removes the job's folder, so the
# check waits up to 10 s. It proves something only if the scratch is where
# it looks and every finished job's ID was read from the log.
GENERATION_JOB_IDS=$(printf '%s\n' "$WORKER_LOGS" | grep 'remote generation job finished' |
  sed -n 's/.*job_id[=":]*\([A-Za-z0-9_-]\{22,64\}\).*/\1/p')
PARSED_JOB_IDS=$(printf '%s\n' "$GENERATION_JOB_IDS" | grep -c . || true)
if [ ! -d "$E2E_ROOT/worker-scratch/jobs" ]; then
  fail "worker scratch $E2E_ROOT/worker-scratch/jobs is missing, so its job folders cannot be checked"
fi
if [ "$PARSED_JOB_IDS" -lt "$GENERATION_JOBS" ]; then
  fail "read $PARSED_JOB_IDS job IDs from $GENERATION_JOBS finished generation jobs"
fi
LEFT_FOLDERS=0
for _ in $(seq 1 20); do
  LEFT_FOLDERS=0
  for job_id in $GENERATION_JOB_IDS; do
    if [ -e "$E2E_ROOT/worker-scratch/jobs/$job_id" ]; then
      LEFT_FOLDERS=$((LEFT_FOLDERS + 1))
    fi
  done
  [ "$LEFT_FOLDERS" -eq 0 ] && break
  sleep 0.5
done
if [ "$LEFT_FOLDERS" -eq 0 ]; then
  pass "worker removed the folders of its $PARSED_JOB_IDS generation jobs"
else
  fail "worker left $LEFT_FOLDERS generation job folders in its scratch"
fi

echo "==> Stopping velvet-transcode-worker and verifying local software fallback (720p H.264)"
compose stop velvet-transcode-worker

FALLBACK_OUTPUT=$(compose exec -T -e E2E_STEP=fallback -e E2E_SCENE_ID="$SCENE_ID" velvet-web node /opt/velvet-smoke/remote-transcode-e2e.mjs)
FALLBACK_SESSION_ID=$(printf '%s\n' "$FALLBACK_OUTPUT" | sed -n 's/^SESSION_ID=//p' | tail -n 1)
test -n "$FALLBACK_SESSION_ID"
pass "fallback playback delivered master, media playlist, and >= 3 segments (session $FALLBACK_SESSION_ID)"

SERVER_LOGS_AFTER=$(compose logs --no-color velvet-server 2>&1)
if printf '%s\n' "$SERVER_LOGS_AFTER" | grep 'running local playback transcode' | grep -qF "$FALLBACK_SESSION_ID"; then
  pass "server log recorded local software playback transcode for fallback session $FALLBACK_SESSION_ID"
else
  fail "server log missing 'running local playback transcode' for fallback session $FALLBACK_SESSION_ID"
fi

echo "==> Generating a still, a sprite and a hover preview with the worker stopped"
FALLBACK_GENERATE_OUTPUT=$(compose exec -T -e E2E_STEP=generate -e E2E_LIBRARY_ID="$LIBRARY_ID" \
  -e E2E_SCENE_ID="$SCENE_ID" -e E2E_VARIANT=1 velvet-web node /opt/velvet-smoke/remote-transcode-e2e.mjs)
pass "local generation delivered a still, a sprite and a preview"
check_generated_on local "$FALLBACK_GENERATE_OUTPUT"
SERVER_LOGS_AFTER=$(compose logs --no-color velvet-server 2>&1)

echo "==> Summary: $PASS_COUNT passed, $FAIL_COUNT failed"
if [ "$FAIL_COUNT" -ne 0 ]; then
  echo "--- velvet-server logs ---" >&2
  printf '%s\n' "$SERVER_LOGS_AFTER" >&2
  echo "--- velvet-transcode-worker logs ---" >&2
  printf '%s\n' "$WORKER_LOGS" >&2
  exit 1
fi
echo "PASS: remote transcode and generation E2E and local fallback succeeded."
