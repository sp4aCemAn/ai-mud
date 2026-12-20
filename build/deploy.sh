#!/usr/bin/env bash
# Rebuild and deploy the ai-mud game stack (postgres + docdb + gamemaster).
#
# THE GOTCHA TESTMAP WARNS ABOUT: plain `docker compose up -d --build
# gamemaster` can silently REUSE the old image (the build cache lies on
# compose graph stamps). This script builds FIRST (`compose build` — a
# real materialization), verifies the running container's image ID is the
# one we just built, force-recreates gamemaster (without touching DB
# containers) when the IDs mismatch, and then requires /healthz to
# succeed before claiming success.
#
# Compose reads the untracked repo-root .env (POSTGRES_USER,
# POSTGRES_PASSWORD, AIMUD_ADMIN_TOKEN); from build/ that is
# `--env-file ../.env`. If the file is absent, required variables must
# be exported in the environment, otherwise the script fails fast.
set -euo pipefail

cd "$(dirname "$0")"
SCRIPT_DIR="$(pwd)"

HEALTH_URL="${AIMUD_HEALTH_URL:-http://127.0.0.1:8081/healthz}"
HEALTH_RETRIES="${DEPLOY_HEALTH_RETRIES:-30}"
HEALTH_INTERVAL="${DEPLOY_HEALTH_INTERVAL:-1}"

say() { printf '\n\033[1;36m==>\033[0m %s\n' "$1"; }
die() { printf 'error: %s\n' "$1" >&2; exit 1; }

command -v docker >/dev/null 2>&1 || die "docker is not installed or not on PATH (install Docker Desktop/colima; see build/install.sh)"
docker compose version >/dev/null 2>&1 || die "the 'docker compose' plugin is not available (install Docker Desktop or the compose plugin)"

if [ -f "../.env" ]; then
    COMPOSE=(docker compose --env-file ../.env -f compose.yaml)
else
    missing=()
    for var in POSTGRES_USER POSTGRES_PASSWORD AIMUD_ADMIN_TOKEN; do
        if [ -z "${!var:-}" ]; then
            missing+=("$var")
        fi
    done
    if [ "${#missing[@]}" -gt 0 ]; then
        printf 'error: repo-root .env not found and required variables are unset: %s\n' "${missing[*]}" >&2
        printf '  copy .env.example to repo-root .env and set POSTGRES_USER, POSTGRES_PASSWORD, AIMUD_ADMIN_TOKEN\n' >&2
        exit 1
    fi
    COMPOSE=(docker compose -f compose.yaml)
fi

say "validating compose config and required environment"
if ! config_err="$("${COMPOSE[@]}" config -q 2>&1)"; then
    printf 'error: docker compose configuration is invalid or required env vars are missing:\n' >&2
    printf '%s\n' "$config_err" >&2
    printf '  copy .env.example to repo-root .env and set POSTGRES_USER, POSTGRES_PASSWORD, AIMUD_ADMIN_TOKEN\n' >&2
    exit 1
fi

say "cactus (the GM engine) — the stack needs it only for harness turns"
cactus_status=""
if [ -x "$SCRIPT_DIR/cactus.sh" ]; then
    cactus_status="$("$SCRIPT_DIR/cactus.sh" status 2>/dev/null || true)"
fi
if [[ "$cactus_status" == running* ]]; then
    echo "  $cactus_status"
else
    echo "  NOTE: cactus serve is NOT running — the harness will log-idle."
    echo "  Start it with: build/cactus.sh start"
fi

say "building the gamemaster image (fresh materialization)"
"${COMPOSE[@]}" build gamemaster

built_image_ids="$("${COMPOSE[@]}" images -q gamemaster)"
built_image_id="${built_image_ids%%$'\n'*}"
[ -n "$built_image_id" ] || die "could not determine the built gamemaster image id (docker compose images -q gamemaster returned nothing)"
# Normalize against Docker's image store so short/full ID formats compare equal.
built_image_id="$(docker image inspect --format '{{.Id}}' "$built_image_id")"
[ -n "$built_image_id" ] || die "could not inspect the built gamemaster image id"

say "bringing the stack up (compose recreates when the image id moved)"
"${COMPOSE[@]}" up -d gamemaster

container_ids="$("${COMPOSE[@]}" ps -q gamemaster)"
container_id="${container_ids%%$'\n'*}"
[ -n "$container_id" ] || die "gamemaster container did not start (docker compose ps -q gamemaster returned nothing)"
running_image_id="$(docker inspect --format '{{.Image}}' "$container_id")"

if [ "$running_image_id" != "$built_image_id" ]; then
    say "running container image differs from freshly built image — forcing gamemaster recreation"
    "${COMPOSE[@]}" up -d --force-recreate --no-deps gamemaster
    container_ids="$("${COMPOSE[@]}" ps -q gamemaster)"
    container_id="${container_ids%%$'\n'*}"
    [ -n "$container_id" ] || die "gamemaster container did not restart after force-recreate"
    running_image_id="$(docker inspect --format '{{.Image}}' "$container_id")"
    if [ "$running_image_id" != "$built_image_id" ]; then
        printf 'error: running gamemaster image (%s) still differs from built image (%s) after force-recreate\n' \
            "$running_image_id" "$built_image_id" >&2
        exit 1
    fi
    echo "  running image matches built image ($built_image_id)"
else
    echo "  running image already matches built image ($built_image_id)"
fi

say "waiting for /healthz"
healthy=0
attempt=1
while [ "$attempt" -le "$HEALTH_RETRIES" ]; do
    if curl -fsS -m 2 "$HEALTH_URL" >/dev/null 2>&1; then
        healthy=1
        break
    fi
    attempt=$((attempt + 1))
    if [ "$attempt" -le "$HEALTH_RETRIES" ]; then
        sleep "$HEALTH_INTERVAL"
    fi
done
if [ "$healthy" -ne 1 ]; then
    printf 'error: %s did not become healthy after %s attempts\n' "$HEALTH_URL" "$HEALTH_RETRIES" >&2
    "${COMPOSE[@]}" logs --tail=40 gamemaster >&2 || true
    exit 1
fi
echo "  healthz ok"
curl -fsS -m 3 "$HEALTH_URL"
echo

say "deployed"
docker ps --format 'table {{.Names}}\t{{.Status}}' | sed -n '1,4p'
