#!/usr/bin/env bash
# Start / stop / status the local game-master inference engine.
#
#   cactus serve google/gemma-4-E2B-it --no-cloud-handoff --port 1243
#
# Runs on the HOST (never in a container — it wants the machine's own
# Metal/CPU kernels). Docker/Podman containers reach it via
# host.docker.internal / host.containers.internal on the configured
# port.
#
# CLOUD HANDOFF IS PINNED OFF: the GM stays local and deterministic —
# if a turn can't be handled the harness's no-op ladder answers, never
# a cloud route. Telemetry is off by default; no flag flips it here.
#
# BIND SAFETY: the server is unauthenticated, so the default bind is
# loopback (127.0.0.1). Docker Desktop (macOS) reaches loopback through
# host.docker.internal. Only set CACTUS_HOST=0.0.0.0 on a trusted local
# network when Linux rootless podman's bridge requires it; the script
# warns loudly when exposing the engine on all interfaces.
#
# PID SAFETY: the pidfile is trusted only when it holds a live process
# owned by this user whose command is `cactus ... serve`. Stale/mismatched
# pidfiles are removed; stop never kills unrelated same-user processes.
#
# Portable across macOS and Linux (POSIX shell + curl only):
#   macOS: brew install cactus-compute/cactus/cactus   (see build/install.sh)
#   Linux: see https://docs.cactuscompute.com (source build: `./setup` &
#   `cactus build --python` on Ubuntu/Debian needs python3.12 + cmake)
set -euo pipefail

PORT="${CACTUS_PORT:-1243}"
# The bind address: 127.0.0.1 is what the docker-desktop / podman
# desktop (macOS) gateways reach. On LINUX containers reaching the host
# bridge interface, use CACTUS_HOST=0.0.0.0 (podman's
# host.containers.internal resolves to the host's bridge gateway).
HOST="${CACTUS_HOST:-127.0.0.1}"
MODEL="${CACTUS_MODEL:-google/gemma-4-E2B-it}"
PIDFILE="${CACTUS_PIDFILE:-$HOME/.cactus-serve.pid}"
LOG="${CACTUS_LOG:-$HOME/.cactus-serve.log}"
ENDPOINT="http://127.0.0.1:${PORT}"
START_TIMEOUT="${CACTUS_START_TIMEOUT:-600}"
PING_TIMEOUT="${CACTUS_PING_TIMEOUT:-60}"

# find the cactus binary (brew puts it in /opt/homebrew/bin on arm64,
# /usr/local/bin on x64 macs, $HOME/go/bin or $HOME/.local/bin elsewhere)
find_cactus() {
    if command -v cactus >/dev/null 2>&1; then
        command -v cactus
    elif [ -x /opt/homebrew/bin/cactus ]; then
        echo /opt/homebrew/bin/cactus
    elif [ -x /usr/local/bin/cactus ]; then
        echo /usr/local/bin/cactus
    elif [ -x "$HOME/go/bin/cactus" ]; then
        echo "$HOME/go/bin/cactus"
    elif [ -x "$HOME/.local/bin/cactus" ]; then
        echo "$HOME/.local/bin/cactus"
    else
        echo ""
    fi
}

process_alive() {
    local pid="$1" state
    kill -0 "$pid" 2>/dev/null || return 1
    state="$(ps -ww -p "$pid" -o stat= 2>/dev/null | tr -d '[:space:]' || true)"
    case "$state" in
        ''|Z*) return 1 ;;
    esac
    return 0
}

is_cactus_serve_cmd() {
    local cmd="$1" token base saw_cactus=0
    local -a tokens
    read -r -a tokens <<< "$cmd" || true
    for token in "${tokens[@]}"; do
        base="${token##*/}"
        if [ "$saw_cactus" -eq 0 ]; then
            if [ "$base" = "cactus" ]; then
                saw_cactus=1
            fi
        elif [ "$base" = "serve" ] || [ "$token" = "serve" ]; then
            return 0
        fi
    done
    return 1
}

cleanup_stale_pidfile() {
    local reason="$1"
    if [ -f "$PIDFILE" ]; then
        printf 'note: removing stale cactus pidfile %s (%s)\n' "$PIDFILE" "$reason" >&2
        rm -f "$PIDFILE" 2>/dev/null || true
    fi
}

running_pid() {
    local pid uid_actual cmd_actual
    [ -f "$PIDFILE" ] || return 1
    pid="$(tr -d '[:space:]' < "$PIDFILE" 2>/dev/null || true)"
    case "$pid" in
        ''|*[!0-9]*|0)
            cleanup_stale_pidfile "invalid pid '${pid}'"
            return 1
            ;;
    esac
    if ! process_alive "$pid"; then
        cleanup_stale_pidfile "pid $pid is not running"
        return 1
    fi
    uid_actual="$(ps -ww -p "$pid" -o uid= 2>/dev/null | tr -d '[:space:]' || true)"
    cmd_actual="$(ps -ww -p "$pid" -o command= 2>/dev/null || true)"
    if [ "$uid_actual" != "$(id -u)" ] || ! is_cactus_serve_cmd "$cmd_actual"; then
        cleanup_stale_pidfile "pid $pid is not a live cactus serve process owned by this user"
        return 1
    fi
    printf '%s\n' "$pid"
    return 0
}

extract_model_ids() {
    # flatten typical JSON model-list responses and pull out "id" values
    # without requiring jq/python; non-JSON/empty yields no lines.
    printf '%s' "$1" | tr '\n\r\t' '   ' | sed 's/}/}\n/g' \
        | sed -n 's/.*"id"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p'
}

resolve_model_from_json() {
    local body="$1" wanted="$2" id id_lower wanted_lower base_lower
    local ids
    ids="$(extract_model_ids "$body")"
    [ -n "$ids" ] || return 1
    wanted_lower="$(printf '%s' "$wanted" | tr '[:upper:]' '[:lower:]')"
    base_lower="${wanted##*/}"
    base_lower="$(printf '%s' "$base_lower" | tr '[:upper:]' '[:lower:]')"
    # exact match first
    while IFS= read -r id; do
        [ -n "$id" ] || continue
        if [ "$id" = "$wanted" ]; then
            printf '%s\n' "$id"
            return 0
        fi
    done <<< "$ids"
    # then a served id containing the requested name/basename (e.g.
    # google/gemma-4-E2B-it -> gemma-4-e2b-it-cq4)
    while IFS= read -r id; do
        [ -n "$id" ] || continue
        case "$id" in *'"'*) continue ;; esac
        id_lower="$(printf '%s' "$id" | tr '[:upper:]' '[:lower:]')"
        case "$id_lower" in
            *"$wanted_lower"*|*"$base_lower"*)
                printf '%s\n' "$id"
                return 0
                ;;
        esac
    done <<< "$ids"
    # finally, a served id contained in the requested model name
    while IFS= read -r id; do
        [ -n "$id" ] || continue
        case "$id" in *'"'*) continue ;; esac
        id_lower="$(printf '%s' "$id" | tr '[:upper:]' '[:lower:]')"
        case "$wanted_lower" in
            *"$id_lower"*)
                printf '%s\n' "$id"
                return 0
                ;;
        esac
    done <<< "$ids"
    return 1
}

json_preview() {
    local text
    text="$(printf '%s' "$1" | tr '\n\r\t' '   ')"
    printf '%s' "${text:0:200}"
}

case "${1:-}" in
  start)
    if pid="$(running_pid)"; then
        echo "cactus serve already running (pid $pid)"
        exit 0
    fi
    CA="$(find_cactus)"
    if [ -z "$CA" ]; then
        echo "cactus binary not found on the PATH — install it first:"
        echo "  macOS: brew install cactus-compute/cactus/cactus"
        echo "  Linux: see https://docs.cactuscompute.com/latest/docs/quickstart/"
        exit 1
    fi
    case "$HOST" in
      0.0.0.0|::|'[::]')
        echo "WARNING: CACTUS_HOST=$HOST exposes the unauthenticated cactus API on all interfaces." >&2
        echo "         Prefer 127.0.0.1; only use 0.0.0.0 on a trusted local network (e.g. Linux rootless podman bridge)." >&2
        ;;
    esac
    mkdir -p "$(dirname "$LOG")" "$(dirname "$PIDFILE")"
    echo "starting cactus serve: model=$MODEL bind=$HOST:$PORT (log: $LOG)"
    nohup "$CA" serve "$MODEL" --no-cloud-handoff \
        --host "$HOST" --port "$PORT" --no-access-log >> "$LOG" 2>&1 &
    pid=$!
    printf '%s\n' "$pid" > "$PIDFILE"
    # the bundle downloads on the first start (~2.5G) — poll the port
    # up to START_TIMEOUT seconds for a /v1/models entry matching $MODEL
    echo -n "waiting for the engine"
    SECONDS=0
    last_body=""
    up_model=""
    while :; do
        if ! process_alive "$pid"; then
            echo
            echo "error: cactus serve exited during startup (pid $pid) — last log lines:" >&2
            tail -n 20 "$LOG" 2>/dev/null >&2 || true
            rm -f "$PIDFILE"
            exit 1
        fi
        body=""
        if body="$(curl -fsS -m 2 "${ENDPOINT}/v1/models" 2>/dev/null)" && [ -n "$body" ]; then
            last_body="$body"
            if up_model="$(resolve_model_from_json "$body" "$MODEL")"; then
                break
            fi
        fi
        if [ "$SECONDS" -ge "$START_TIMEOUT" ]; then
            echo
            if [ -n "$last_body" ]; then
                echo "error: timed out after ${START_TIMEOUT}s — server answered but no model matched CACTUS_MODEL=$MODEL at ${ENDPOINT}/v1/models" >&2
                echo "  response: $(json_preview "$last_body")" >&2
            else
                echo "error: timed out after ${START_TIMEOUT}s waiting for ${ENDPOINT}/v1/models (pid $pid still running)" >&2
            fi
            echo "  check $LOG or stop it with: $0 stop" >&2
            exit 1
        fi
        sleep 3
        echo -n "."
    done
    if ! process_alive "$pid"; then
        echo
        echo "error: cactus serve exited right after answering (pid $pid) — last log lines:" >&2
        tail -n 20 "$LOG" 2>/dev/null >&2 || true
        rm -f "$PIDFILE"
        exit 1
    fi
    echo " up (pid $pid, model $up_model)"
    "$0" ping
    ;;
  stop)
    if pid="$(running_pid)"; then
        kill -TERM "$pid" 2>/dev/null || true
        waited=0
        while process_alive "$pid" && [ "$waited" -lt 10 ]; do
            sleep 1
            waited=$((waited + 1))
        done
        if process_alive "$pid"; then
            echo "cactus serve (pid $pid) did not exit after 10s — sending SIGKILL" >&2
            kill -KILL "$pid" 2>/dev/null || true
            slept=0
            while process_alive "$pid" && [ "$slept" -lt 2 ]; do
                sleep 1
                slept=$((slept + 1))
            done
        fi
        if process_alive "$pid"; then
            echo "error: failed to stop cactus serve (pid $pid)" >&2
            exit 1
        fi
        rm -f "$PIDFILE"
        echo "cactus serve stopped (pid $pid)"
    else
        echo "not running (no live tracked cactus process)"
    fi
    ;;
  status)
    if pid="$(running_pid)"; then
        echo "running (pid $pid) on ${HOST}:${PORT}"
    else
        echo "not running"
    fi
    ;;
  models)
    if ! body="$(curl -fsS -m 5 "${ENDPOINT}/v1/models" 2>/dev/null)"; then
        echo "error: cactus not reachable at ${ENDPOINT}/v1/models" >&2
        exit 1
    fi
    if [ -z "$body" ]; then
        echo "error: empty response from ${ENDPOINT}/v1/models" >&2
        exit 1
    fi
    if [ -z "$(extract_model_ids "$body")" ]; then
        echo "error: non-JSON or unexpected response from ${ENDPOINT}/v1/models: $(json_preview "$body")" >&2
        exit 1
    fi
    printf '%s\n' "$body"
    echo
    ;;
  ping)
    if ! body="$(curl -fsS -m 5 "${ENDPOINT}/v1/models" 2>/dev/null)"; then
        echo "error: cactus not reachable at ${ENDPOINT}/v1/models" >&2
        exit 1
    fi
    if [ -z "$body" ]; then
        echo "error: empty response from ${ENDPOINT}/v1/models" >&2
        exit 1
    fi
    if ! model="$(resolve_model_from_json "$body" "$MODEL")"; then
        ids="$(extract_model_ids "$body")"
        if [ -z "$ids" ]; then
            echo "error: non-JSON or unexpected response from ${ENDPOINT}/v1/models: $(json_preview "$body")" >&2
        else
            echo "error: no served model matches CACTUS_MODEL=$MODEL; available: $(printf '%s' "$ids" | tr '\n' ' ')" >&2
        fi
        exit 1
    fi
    payload="{\"model\":\"${model}\",\"messages\":[{\"role\":\"user\",\"content\":\"reply with the single word ok\"}],\"max_tokens\":5}"
    if ! resp="$(curl -fsS -m "$PING_TIMEOUT" -X POST "${ENDPOINT}/v1/chat/completions" \
        -H 'Content-Type: application/json' -d "$payload" 2>/dev/null)"; then
        echo "error: chat completion request failed (model=$model, endpoint=${ENDPOINT})" >&2
        exit 1
    fi
    if [ -z "$resp" ]; then
        echo "error: empty response from ${ENDPOINT}/v1/chat/completions" >&2
        exit 1
    fi
    case "$resp" in
        *'"choices"'*)
            printf '%s\n' "${resp:0:300}"
            ;;
        *)
            echo "error: non-JSON or unexpected response from chat completion: $(json_preview "$resp")" >&2
            exit 1
            ;;
    esac
    ;;
  log)
    tail -n "${2:-40}" "$LOG" 2>/dev/null || echo "no log yet"
    ;;
  *)
    echo "usage: $0 start|stop|status|models|ping|log [n lines]"
    echo "  env:  CACTUS_PORT=$PORT  CACTUS_HOST=$HOST  CACTUS_MODEL=$MODEL"
    echo "        CACTUS_PIDFILE=$PIDFILE  CACTUS_LOG=$LOG"
    echo "        CACTUS_START_TIMEOUT=$START_TIMEOUT  CACTUS_PING_TIMEOUT=$PING_TIMEOUT"
    echo "  note: CACTUS_HOST defaults to 127.0.0.1 (unauthenticated API);"
    echo "        0.0.0.0 is warned and should only be used on a trusted network."
    ;;
esac
