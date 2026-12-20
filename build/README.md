# Building & Running ai-mud

One-stop doc for the host scripts and the container stack. The test
chart (what guards what, and the real gates) lives in `tests/TESTMAP.md`;
historical session notes live in `tests/DEBUG_STATE.md`. This file covers
**operating the thing**: install → develop → play → deploy.

## The stack, in one picture

```
Host machine (your Mac)
├── cactus serve :1243        the game master's local brain (host binary,
│                              NOT a container — Metal/CPU kernels live here)
└── docker compose (stack; needs repo-root .env with
   POSTGRES_USER, POSTGRES_PASSWORD, AIMUD_ADMIN_TOKEN)
    ├── postgres   :5432 inside   relational: worlds, world_objects,
    │                             object_state, world_snapshots, generations
    │                             ledger, narr_revisions (lore commits)
    ├── docdb      :5432 inside   jsonb docs: accounts + credentials
    └── gamemaster  SSH :2525 · HTTP :8081
        (built from build/gamemaster/Dockerfile — CGO_ENABLED=0 static
         binary on Alpine, non-root UID 10001, read-only rootfs)
```

Only SSH and HTTP are published to the host, both on loopback by default
(`127.0.0.1:2525`, `127.0.0.1:8081`). Database ports are **not**
published by default; use `docker compose ... exec postgres psql ...` for
psql, or a temporary loopback override when host-side storage integration
tests need `localhost:5432`/`:5433`:

```yaml
# temporary override, never commit:
services:
  postgres:
    ports: ["127.0.0.1:5432:5432"]
  docdb:
    ports: ["127.0.0.1:5433:5432"]
```

## Required environment (repo-root `.env`)

Compose interpolation fails fast when required variables are missing.
Create an untracked **repo-root** `.env` (never commit it or real secrets):

```sh
POSTGRES_USER=aimud
POSTGRES_PASSWORD=<long random secret; URL-safe, or percent-encode for DSN>
AIMUD_ADMIN_TOKEN=<long random bearer token>
```

`.env.example` in the repo root has placeholders for all three required
keys plus the `AIMUD_HTTP_ADDR` comment; `cp .env.example .env` and
replace the placeholders (never commit `.env`). From `build/` pass
`--env-file ../.env`; from the repo root pass `--env-file .env`.
`build/deploy.sh` and `build/dev.sh` handle this convention for you.

## Scripts

| Script | What it does |
|---|---|
| `build/install.sh` | Installs the HOST dependencies via Homebrew: Go toolchain (installs `go` if missing and verifies it meets the `go.mod` version), cactus (the GM engine; `--skip-cactus` explicitly opts out), expect (SSH UX smokes), golangci-lint (checks against CI pin v2.13.1), and Docker (skipped when present). Failed installs abort with an error rather than being masked. (Linux: install cactus from source — see the header of `build/cactus.sh`.) |
| `build/compose.yaml` | Canonical local/dev stack: env-interpolated DB credentials + `AIMUD_ADMIN_TOKEN`, loopback-only host ports, no DB ports by default, read-only/non-root/cap-drop/no-new-privileges/tmpfs container hardening, healthcheck-gated startup, pinned Postgres/Go digests, host `../configs` read-only mount + named hostkey volume. Existing pgdata/docdata volumes keep their original credentials (no automated volume reset; see the OA-4 note in the file). |
| `build/compose.podman.yaml` | **Podman override** — layer it on the base compose (`podman-compose -f compose.yaml -f compose.podman.yaml up -d --build gamemaster`, or docker with `-f` too). Carries ONLY the podman deltas: env re-pointed to `host.containers.internal`, `extra_hosts` gateway entries, and the note that cactus must bind `0.0.0.0` on Linux. Docker merges it harmlessly for testing. |
| `build/cactus.sh` | `start / stop / status / models / ping / log` for the GM engine (`cactus serve google/gemma-4-E2B-it --no-cloud-handoff --port 1243`). Portable macOS + Linux: finds the binary (brew paths or PATH), pid-file at `~/.cactus-serve.pid`, log at `~/.cactus-serve.log` (`log [n]` tails it). Default bind is loopback `127.0.0.1`; setting `CACTUS_HOST=0.0.0.0` warns loudly (unauthenticated API). PID safety: `start`/`stop`/`status` trust the pidfile only when it holds a live process owned by this user whose command is `cactus ... serve`; stale/mismatched pidfiles are removed, and `stop` waits/verifies only that validated PID (no broad `pkill` of unrelated processes). `ping` matches the configured `CACTUS_MODEL` in `/v1/models`, errors on non-JSON/empty responses, and sends a small chat completion. Cloud handoff is **pinned OFF**. **On Linux + podman raise it with `CACTUS_HOST=0.0.0.0`** — rootless podman's bridge reaches the host's gateway IP, not its loopback. |
| `build/deploy.sh` | Rebuilds + deploys the stack. Validates compose config and required env (fails fast if repo-root `.env` is missing and vars are unset). **The compose-cache gotcha**: it runs a real `compose build` FIRST, compares the running gamemaster image ID to the just-built one and force-recreates gamemaster on mismatch, then waits/requires `/healthz` (printing gamemaster logs and exiting nonzero on failure). Tells you whether cactus is up. |
| `build/dev.sh` | The TESTMAP verification stack, scriptified: `gofmt -l .` (report-only; dirty files fail the script — it does **not** rewrite them), vet, build, `go test ./... -count=1`, then — if compose `postgres`/`docdb` are running — storage integration against the live containers (the test connects via `POSTGRES_DSN`/`DOCUMENT_DSN`; defaults target `localhost:5432`/`:5433`, so expose DB ports via a temporary loopback override and export DSNs matching `.env`; an enabled run fails fast if the targets are unreachable); when Docker/compose/services are unavailable it **warns loudly** that storage integration was skipped and prints the manual command. Finally runs the live-contract smoke suite if `/healthz` answers (reading `AIMUD_ADMIN_TOKEN` from the environment or repo-root `.env`), otherwise standalone smokes. Uses repo-root `.env` via compose `--env-file`. |

Make targets: `make build`, `make test` (`go test ./... -count=1`),
`make test-race` (`go test -race ./... -count=1`), `make test-storage`
(`STORAGE_INTEGRATION=1 go test ./internal/storage -count=1`), `make fmt`,
`make lint`, `make tidy`.

## Fresh-machine quickstart

```sh
build/install.sh                 # Go 1.25 check + docker, cactus, expect, golangci-lint
cp .env.example .env             # edit untracked repo-root .env: POSTGRES_USER,
                                 # POSTGRES_PASSWORD (URL-safe or percent-encoded), AIMUD_ADMIN_TOKEN
build/cactus.sh start            # the GM engine boots + downloads the model once (~2.5G)
build/cactus.sh ping             # "ok" — the engine talks
build/deploy.sh                  # validates env, builds, boots, requires /healthz
# play:
ssh localhost -p 2525            # (or any key — auto-mints an account)
curl -H "Authorization: Bearer $AIMUD_ADMIN_TOKEN" \
  http://127.0.0.1:8081/api/world   # ops readback (bearer token required)

# the verification loop (after every change):
build/dev.sh                     # gofmt check, vet, unit tests, +integration/smokes as available
```

**Linux / podman instead of Docker Desktop:**

```sh
# 1) the engine smiles at the bridge, not its loopback:
CACTUS_HOST=0.0.0.0 build/cactus.sh start
# 2) the stack layers the podman override (env re-pointing + gateway DNS):
cd build
podman-compose --env-file ../.env -f compose.yaml -f compose.podman.yaml up -d --build
#    (or docker/podman via socket: DOCKER_HOST=unix:///run/user/$UID/podman/podman.sock
#     docker compose --env-file ../.env -f compose.yaml -f compose.podman.yaml up -d --build)
```

> `deploy.sh`/`dev.sh` shell out to `docker compose`; on podman either
> swap the engine by exporting `DOCKER_HOST` to the podman socket, or
> invoke the two `-f`-layered forms by hand (the override makes both
> engines read the same stack).

## Day-to-day

- **Code changed**: `build/dev.sh` → `build/deploy.sh`. The deploy script
  nails the stale-image trap; the dev script keeps fmt/vet/tests green.
- **Deploy without touching the DB**: `docker compose --env-file .env
  -f build/compose.yaml restart gamemaster` (from the repo root) reboots
  the game only (rows replay, players drop).
- **Config lives in `configs/`**: harness persona/model (`harness.yaml`,
  including interpreter stage, timeout/token/retry/response caps and
  cooldown), the GM's verb card (`gm_tools.json` — OpenAI
  function-calling format with rail-matched bounds; the interpreter
  stage reads it; removal-class verbs are deliberately NOT exposed to any
  model).
- **Junk ecology**: older/aborted smoke runs may have left `smk<hex>:...`
  rows/villages (or older `smoke:*` / `uX:harness-test-group` names) in a
  live world. Current smokes namespace every authored name under a per-run
  `smk<8hex>:` prefix and clean up through `t.Cleanup` + a no-residue check.
  Sweep leftovers by SQL with an explicit whitelist (do NOT delete with
  bare `... like 'smoke%'` — the world row is NAMED smokeworld, and a strip
  like that once nearly ate it).

## Environment knobs (compose env / harness config)

| Knob | Meaning | Today's value |
|---|---|---|
| `POSTGRES_USER` / `POSTGRES_PASSWORD` | DB credentials (required in repo-root `.env`; compose interpolates both DSNs) | no YAML defaults; fail fast if unset |
| `AIMUD_ADMIN_TOKEN` | Bearer token for `/api/*` (required in repo-root `.env`; `/healthz` stays open; `/api/*` returns 503 when unset) | no YAML default; fail fast if unset |
| `AIMUD_HTTP_ADDR` | Host HTTP listen address (config default loopback; compose sets container-internal `0.0.0.0:8081` behind the loopback publish) | `127.0.0.1:8081` default; compose `0.0.0.0:8081` |
| `POSTGRES_DSN` / `DOCUMENT_DSN` | the two DB backends | compose builds from `.env` on the compose network (`postgres`/`docdb`); host defaults `localhost:5432`/`:5433` |
| `AIMUD_LOGIN_MAX_FAILURES` / `AIMUD_LOGIN_LOCKOUT_BASE` / `AIMUD_LOGIN_LOCKOUT_MAX` / `AIMUD_LOGIN_FAILURE_WINDOW` | Password-login backoff (per account + per source) | defaults 5 failures / 30s base / 5m max / 30m window |
| `HARNESS_BASE_URL` | the GM persona stage (OpenAI-compatible) | compose `http://host.docker.internal:1234/v1`; config default `http://localhost:1234/v1` (LM Studio, `google/gemma-4-e4b`) |
| `HARNESS_INTERPRETER_BASE_URL` | the tool-call interpreter stage | compose `http://host.docker.internal:1243/v1` (cactus); config default empty (= same as persona) |
| `HARNESS_MODEL` / `HARNESS_INTERPRETER_MODEL` | the two models | `google/gemma-4-e4b` / `gemma-4-e2b-it-cq4` (compose) |
| `HARNESS_API_KEY` / `HARNESS_INTERPRETER_API_KEY` | optional bearer keys for separate providers | empty in tracked config; supply via untracked `.env`/environment when needed |
| `HARNESS_COOLDOWN` | the shortest interval between two GM turns | 15s (the poke-storm rail; raise it to slow the GM's world-building) |
| `HARNESS_CADENCE` | the heartbeat floor | 45s (the trigger is the EXPLORE event — see TESTMAP's frontier section) |
| `HARNESS_TOOLS_PATH` | the verb card | `configs/gm_tools.json` (empty/missing degrades to single-stage text protocol) |
| other `HARNESS_*` overrides | enabled, timeout, temperature, max_tokens, max_retries, retry_backoff, max_response_bytes, max_turn_tokens | defaults + validation documented in `configs/harness.yaml`; env overrides applied before validation |
| `W_SEED` | seed-flow world's seed | `20260909` (smoke-map pinned) |

## Where the game master's logs live

| Surface | What you see | Where |
|---|---|---|
| Game master loop | every cycle: `cycle begins` (events/players/towns), `decision` (persona turn landed), `gm spawned` / `gm raised a village` (rails placed content — with coords), `announces` (what players heard), reject reasons | **`docker compose --env-file .env -f build/compose.yaml logs -f gamemaster`** from repo root (gamemaster's stdout/stderr; slog stderr — everything greppable) |
| The turn ledger | one audit row per GM turn (model, prompt, output note: no-op / applied=N / declined) | **`docker compose --env-file .env -f build/compose.yaml exec postgres psql -U "${POSTGRES_USER:-aimud}" -d aimud -c "select * from generations order by id desc limit 10;"`** |
| Cactus (interpreter) | the servant process: model loads, request starts, `tool_calls` replies | **`~/.cactus-serve.log`** (started by `build/cactus.sh start`; `build/cactus.sh ping` = quick smoke) |
| LM Studio (persona) | prompt cache, reasoning time, the persona's prose + tool_calls shape | the **LM Studio desktop app**'s server console (it intros the `/v1/chat/completions` traffic + model runs) |
| In-world debug rails | content verbs announce coordinates: `(at x,y) a band of … stirs` / `(at x,y) the gates of NAME rise…` | the SSH event pane (and the announce lines land in both container logs and players' event logs) |

## What lives where (packaging story, briefly)

- **The Go server ships as a static `CGO_ENABLED=0` binary in a small
  Alpine runtime container** (`build/gamemaster/Dockerfile`): builder
  image pinned by digest downloads modules into BuildKit cache during the
  build (no vendor directory and no module-cache mount at runtime); final
  stage adds CA certificates and a non-root user (UID 10001), exposes
  `2525`/`8081`, and runs under compose's read-only rootfs, tmpfs,
  `cap_drop: ALL`, and `no-new-privileges`. The deployment surface is one
  compose service + two Postgres containers.
- **Cactus never enters a container.** It needs host Metal/CPU kernels;
  it runs on the Mac, and `host.docker.internal` carries the traffic.
  Packaging: the brew tap formula (`install.sh` installs it) — the
  license attribution (MIT) and Gemma model terms are charted in the
  README.
- **Nobody bind-mounts binaries**: configs are a read-only
  `../configs:/configs` mount; the SSH host key is a named volume
  (stable across rebuilds so clients' `known_hosts` stay valid; the
  non-root UID owns `/.ssh` in fresh volumes, existing root-owned
  hostkey volumes need a one-time owner-run chown — no volume reset).
