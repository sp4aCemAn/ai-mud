#!/usr/bin/env bash
# The developer loop: format check, vet, build, unit tests, and integration
# tests (STORAGE_INTEGRATION against the live containers when they're
# up). This is the TESTMAP.md chart's verification stack, scriptified:
#
#     gofmt -l .                (report only, never rewrites; CI parity)
#     go vet ./...
#     go build ./...
#     go test ./... -count=1
#     STORAGE_INTEGRATION=1 go test ./internal/storage -count=1
#     GAME_SMOKE_LIVE_ONLY=1 GAME_SMOKE_URL=... go test ./tests/smokes
#
# Compose env: from build/ compose expects `--env-file ../.env`; from this
# repo root that is `--env-file .env -f build/compose.yaml`. The repo-root
# .env must define POSTGRES_USER, POSTGRES_PASSWORD, AIMUD_ADMIN_TOKEN.
set -euo pipefail

cd "$(dirname "$0")/.."
ROOT="$(pwd)"
ENV_FILE="$ROOT/.env"
COMPOSE_FILE="$ROOT/build/compose.yaml"

say() { printf '\n\033[1;36m==>\033[0m %s\n' "$1"; }
warn() { printf '\n\033[1;33mWARNING:\033[0m %s\n' "$1" >&2; }

say "gofmt (report-only; unformatted files fail this script like CI)"
unformatted="$(gofmt -l .)"
if [ -n "$unformatted" ]; then
    echo "error: unformatted Go files (run 'gofmt -w' on them and re-commit):" >&2
    printf '%s\n' "$unformatted" >&2
    exit 1
fi

say "vet"
go vet ./...

say "build"
go build ./...

say "unit tests (go test ./... -count=1)"
go test ./... -count=1

# Helper: run compose from the repo root with the same env file convention as
# build/deploy.sh (deploy uses --env-file ../.env from build/).
compose() {
    if [ -f "$ENV_FILE" ]; then
        docker compose --env-file "$ENV_FILE" -f "$COMPOSE_FILE" "$@"
    else
        docker compose -f "$COMPOSE_FILE" "$@"
    fi
}

storage_ready=0
storage_skip_reason=""
if ! command -v docker >/dev/null 2>&1; then
    storage_skip_reason="docker is not installed/on PATH"
elif ! docker compose version >/dev/null 2>&1; then
    storage_skip_reason="docker compose plugin is not available"
else
    compose_ps=""
    if ! compose_ps="$(compose ps --status running --services 2>/dev/null)"; then
        compose_ps=""
        storage_skip_reason="could not query compose services (is repo-root .env present with POSTGRES_USER, POSTGRES_PASSWORD, AIMUD_ADMIN_TOKEN?)"
    else
        have_postgres=0
        have_docdb=0
        case $'\n'"$compose_ps"$'\n' in
            *$'\n'postgres$'\n'*) have_postgres=1 ;;
        esac
        case $'\n'"$compose_ps"$'\n' in
            *$'\n'docdb$'\n'*) have_docdb=1 ;;
        esac
        if [ "$have_postgres" -eq 1 ] && [ "$have_docdb" -eq 1 ]; then
            storage_ready=1
        else
            storage_skip_reason="compose services postgres/docdb are not both running (start the stack with build/deploy.sh)"
        fi
    fi
fi

if [ "$storage_ready" -eq 1 ]; then
    say "storage integration vs the live containers"
    STORAGE_INTEGRATION=1 go test ./internal/storage -count=1
else
    warn "SKIPPING storage integration tests: $storage_skip_reason"
    echo "  run manually once DB containers are up: STORAGE_INTEGRATION=1 go test ./internal/storage -count=1" >&2
fi

# Live smokes need the same AIMUD_ADMIN_TOKEN the server was configured
# with (WP-02/WP-21). Read only that key from the untracked repo-root .env
# without executing the file or echoing its value; an exported token wins.
env_admin_token=""
if [ -f "$ENV_FILE" ]; then
    while IFS= read -r line || [ -n "$line" ]; do
        line="${line%$'\r'}"
        case "$line" in
            AIMUD_ADMIN_TOKEN=*) env_admin_token="${line#AIMUD_ADMIN_TOKEN=}" ;;
            "export AIMUD_ADMIN_TOKEN="*) env_admin_token="${line#export AIMUD_ADMIN_TOKEN=}" ;;
        esac
    done < "$ENV_FILE"
    case "$env_admin_token" in
        \"*\") env_admin_token="${env_admin_token#\"}"; env_admin_token="${env_admin_token%\"}" ;;
        \'*\') env_admin_token="${env_admin_token#\'}"; env_admin_token="${env_admin_token%\'}" ;;
    esac
fi
export AIMUD_ADMIN_TOKEN="${AIMUD_ADMIN_TOKEN:-$env_admin_token}"

if curl -fsS -m 2 http://127.0.0.1:8081/healthz >/dev/null 2>&1; then
    say "deployed contract suite (the live stack)"
    if [ -z "${AIMUD_ADMIN_TOKEN:-}" ]; then
        warn "AIMUD_ADMIN_TOKEN is not set and not in $ENV_FILE; live smoke will fail"
    fi
    GAME_SMOKE_LIVE_ONLY=1 GAME_SMOKE_URL=http://127.0.0.1:8081 \
        go test ./tests/smokes -count=1
else
    say "smokes standalone (no live stack detected)"
    go test ./tests/smokes -count=1
fi

say "green."
