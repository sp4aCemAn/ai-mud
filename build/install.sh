#!/usr/bin/env bash
# ai-mud dependency installer (macOS host).
#
# Installs everything the stack needs OUTSIDE the docker containers:
#   Go toolchain (required to build/test the server from the host) +
#   docker desktop engine (compose) + cactus (the local LLM engine the
#   game master runs through: OpenAI-compatible serve + native tool
#   calling) + expect (the SSH UX smokes) + golangci-lint (the lint CI
#   parity). Module deps are fetched by `go build ./...` / build/dev.sh
#   — Homebrew is required for this installer.
#
# Usage: build/install.sh [--skip-cactus]
#   --skip-cactus  explicitly allow installing without the cactus engine
#                  (otherwise a failed brew install aborts with an error).
set -euo pipefail

say() { printf '\n\033[1;36m==>\033[0m %s\n' "$1"; }
die() { printf 'error: %s\n' "$1" >&2; exit 1; }

SKIP_CACTUS=0
for arg in "$@"; do
    case "$arg" in
        --skip-cactus) SKIP_CACTUS=1 ;;
        -h|--help)
            echo "usage: $0 [--skip-cactus]"
            exit 0
            ;;
        *)
            echo "error: unknown argument: $arg" >&2
            echo "usage: $0 [--skip-cactus]" >&2
            exit 2
            ;;
    esac
done

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$REPO_ROOT"

if ! command -v brew >/dev/null 2>&1; then
    say "Homebrew is missing — install it first: https://brew.sh"
    exit 1
fi

LINTER_VERSION="v2.13.1"

say "Go toolchain (go.mod target: $(awk '/^go /{print $2; exit}' go.mod))"
if command -v go >/dev/null 2>&1; then
    say "go already present: $(go version)"
else
    say "go is missing — installing golang via Homebrew"
    brew install go || die "failed to install Go via Homebrew; install from https://go.dev/dl/ and retry"
fi
command -v go >/dev/null 2>&1 || die "go is not on PATH after install; add Homebrew/go bin to PATH (e.g. export PATH=\"\$(go env GOPATH)/bin:\$PATH\") and retry"
if ! go version >/dev/null 2>&1; then
    die "'go version' failed; check your Go installation"
fi
required_go="$(awk '/^go /{print $2; exit}' go.mod)"
installed_go="$(go version | awk '{print $3}')"
installed_go="${installed_go#go}"
if [ -n "$required_go" ] && [ -n "$installed_go" ]; then
    if ! awk -v have="$installed_go" -v need="$required_go" '
        BEGIN {
            n = split(have, h, ".")
            m = split(need, r, ".")
            for (i = 1; i <= 3; i++) {
                hv = (i <= n ? h[i] + 0 : 0)
                rv = (i <= m ? r[i] + 0 : 0)
                if (hv > rv) exit 0
                if (hv < rv) exit 1
            }
            exit 0
        }'; then
        die "go $installed_go is older than go.mod requires (go $required_go); upgrade Go (brew upgrade go) and retry"
    fi
fi
echo "  go toolchain ready: go $installed_go (go.mod requires $required_go)"

if [ "$SKIP_CACTUS" -eq 1 ]; then
    say "Cactus SKIPPED (--skip-cactus): build/cactus.sh start and harness interpreter turns will need it later"
    echo "  install later with: brew install cactus-compute/cactus/cactus"
else
    say "Cactus (local GM inference: brew tap, MIT — see README credits)"
    if ! brew install cactus-compute/cactus/cactus; then
        die "cactus install failed; check https://docs.cactuscompute.com (or rerun with --skip-cactus)"
    fi
    command -v cactus >/dev/null 2>&1 || die "cactus installed but not on PATH; check your Homebrew bin path"
fi

say "expect (+tcl) for the SSH UX smokes"
brew install expect || die "failed to install expect; install it via Homebrew and retry"
command -v expect >/dev/null 2>&1 || die "expect is not on PATH after install"

say "golangci-lint (CI pins ${LINTER_VERSION})"
if command -v golangci-lint >/dev/null 2>&1; then
    say "golangci-lint already present"
else
    brew install golangci-lint || die "failed to install golangci-lint; install it via Homebrew or 'go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${LINTER_VERSION}'"
fi
if command -v golangci-lint >/dev/null 2>&1; then
    linter_have="$(golangci-lint version 2>/dev/null || true)"
    case "$linter_have" in
        *"${LINTER_VERSION#v}"*)
            echo "  golangci-lint matches CI: $(printf '%s' "$linter_have" | sed -n '1p')"
            ;;
        *)
            echo "  WARNING: installed golangci-lint does not match CI pin ${LINTER_VERSION}: $(printf '%s' "$linter_have" | sed -n '1p')"
            echo "  install the exact CI version with: go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${LINTER_VERSION}"
            ;;
    esac
else
    die "golangci-lint is not on PATH after install"
fi

# Docker Desktop: skip install if the engine is already present
if command -v docker >/dev/null 2>&1; then
    say "docker already present: $(docker --version)"
else
    say "installing docker (needs Docker Desktop app or colima on the PATH)"
    brew install --cask docker || die "failed to install Docker Desktop; install Docker Desktop or colima and retry"
fi
command -v docker >/dev/null 2>&1 || die "docker is not on PATH after install; open Docker Desktop or start colima and ensure docker is on PATH"
if ! docker compose version >/dev/null 2>&1; then
    die "docker compose v2 plugin is not available; install/start Docker Desktop (or colima with the compose plugin) and check 'docker compose version'"
fi
echo "  $(docker compose version)"
if ! docker info >/dev/null 2>&1; then
    echo "  NOTE: docker daemon is not reachable yet — start Docker Desktop (or 'colima start') before build/deploy.sh"
fi

say "optional: pre-warm the default GM model (downloads the CQ4 bundle once)"
say "    cactus serve google/gemma-4-E2B-it --no-cloud-handoff --port 1243"
say "    (or let build/cactus.sh start|stop it — same flags, tracked pid)"

say "done — next: build/dev.sh (deps+vets), build/deploy.sh (the stack)"
