# ai-mud

A multiplayer dungeon crawl played over **SSH**, where an **AI game master** observes the world, narrates it, and *builds it* — raising villages, seeding enemy bands on the frontier — while players explore. Written in Go as a learning project.

## Status

**Playable AI-steered world.** Players connect over SSH, land on an infinite chunked plane with authored towns, and explore — the served map grows one chunk at a time, and the game master's frontier queue turns exploration into new content. Two local LLMs drive it: a creative persona (LM Studio) and a tool-call interpreter (Cactus). The HTTP tool surface is admin-token protected on loopback by default.

| Component | State |
| --- | --- |
| SSH compositor | Working — wish + bubbletea, screen-router FSM (landing / auth / wizard / game); keyed and keyless guest lanes |
| Auth | Working — `auth.Accounts` on the document store (memory fallback), crypto/rand + Argon2id passwords, password policy ≥12, login throttling, per-session guest isolation (`guest:<random>`), verify/ack/rename, key attach/steal on login |
| World | **Infinite plane** — 32×32 chunks from deterministic hash noise; served rect grows in whole chunks with fixed absolute coords; authored edits/gates replay; beach/spawn-ring/all-water-spawn guarantees |
| Towns | Nested rooms — a village `world_objects` row is its own gate (`町` door, rendered `#`); enter/exit by walking; in-town NPC talks/quests, innkeeper stays, store counters, town co-presence dots |
| Stores | Per-server item registry — global templates + namespaced town-local items (`<town>:<thing>`), validated prices/effects/caps; `raise_village` rosters include innkeep / storekeep / villager with a wired shop |
| Combat | Working — bump→fight→kill→loot, XP/coins/levels, regen, respawns; shared-enemy kills pay one reward credited to the killing blow; quest bounties from NPC talk lines |
| Storage | Working — relational Postgres (worlds, world_objects, object_state, snapshots, generations ledger, append-only narr_revisions commit chain) + jsonb docdb (accounts/credentials) with atomic account writes, validation, additive constraints, and isolated-schema integration tests |
| HTTP API | Tool surface — `/api/world/*` CRUD for placements, terrain, enemies, announcements, tile readback; loopback by default, bearer `AIMUD_ADMIN_TOKEN` required (503 fail-closed when unset), `/healthz` open |
| AI harness | **Two-stage, live** — persona (LM Studio, lore-only) → interpreter (Cactus, native tool-calling) → rails → game verbs; durable peek/ack event ring (256), retries/backoff, response/token budgets, prompt escaping, verb whitelist; frontier queue triggers turns on exploration plus a cadence floor |

### Known issues / current gaps

- The wizard's chosen class is UI-only and not persisted yet; account names do persist for keyed sessions (via rename) and for guest-created accounts (`CreateNamed`).
- Live gameplay state (`Player`) is in memory keyed by SSH fingerprint or the per-session guest key; it dies on reap/restart. Multi-character-per-account and persisted character snapshots are not implemented (`docs/characters-proposal.md` is prior context, not authorization).
- Multiplayer visibility is town-scoped co-presence (dots + tile blocking); the overworld map still hides other players, and there are no party/trade systems.
- The GM's build cadence leans on persona prompt nudges — sometimes a cycle narrates rather than builds (the rails decline what they can't ground).

## Running it

Prerequisites on the host: macOS with **Homebrew** (the installer), **Go 1.25** (checked by `install.sh`; `go.mod` targets `go 1.25.0`), **Docker Desktop** or **podman** with compose, and **expect** for the SSH smokes. `build/install.sh` installs/verifies the host deps: Go toolchain, cactus, expect, golangci-lint, and Docker (failures abort unless you pass `--skip-cactus` for cactus).

From a fresh machine:

```sh
build/install.sh          # Homebrew deps + Go 1.25 check, cactus, expect, golangci-lint, Docker
cp .env.example .env      # then edit repo-root .env; never commit it
# required in .env: POSTGRES_USER, POSTGRES_PASSWORD (URL-safe or percent-encoded for DSN),
#                   AIMUD_ADMIN_TOKEN (long random bearer token); AIMUD_HTTP_ADDR optional
build/cactus.sh start     # host tool-call interpreter engine (model downloads once, ~2.5G)
build/cactus.sh ping      # "ok" — the engine talks (loopback 127.0.0.1:1243 by default)
build/deploy.sh           # validates env, builds, boots the compose stack, requires /healthz
```

Then:

```sh
ssh localhost -p 2525     # play: any key auto-mints an account; keyless guests get a prompt
curl http://127.0.0.1:8081/healthz
curl -H "Authorization: Bearer $AIMUD_ADMIN_TOKEN" http://127.0.0.1:8081/api/world
```

The dev loop after any change:

```sh
build/dev.sh              # gofmt check (fails on dirty) → vet → build → unit tests → storage integration
                          # when compose postgres/docdb are running (warns loudly + prints manual command
                          # when Docker/services are unavailable; host DSNs must be reachable) → live or standalone smokes
```

Useful Make targets: `make build`, `make test` (`go test ./... -count=1`), `make test-race` (`go test -race ./... -count=1`), `make test-storage` (`STORAGE_INTEGRATION=1 go test ./internal/storage -count=1`), `make fmt`, `make lint`, `make tidy`.

### Ports, env and stack notes

- **Host ports are loopback-only by default**: SSH `127.0.0.1:2525`, HTTP admin `127.0.0.1:8081`. Database ports are **not published by default**; use `docker compose --env-file .env -f build/compose.yaml exec postgres psql ...`, or a temporary loopback override when host-side storage integration tests need `localhost:5432`/`:5433` (see `build/README.md`; never commit overrides). `AIMUD_HTTP_ADDR` defaults to `127.0.0.1:8081`; compose sets the container to `0.0.0.0:8081` behind the loopback host publish.
- Compose interpolates **required** `POSTGRES_USER`, `POSTGRES_PASSWORD`, and `AIMUD_ADMIN_TOKEN` from the untracked repo-root `.env` and fails fast if missing. From `build/` pass `--env-file ../.env`; from the repo root pass `--env-file .env`. `.env.example` has placeholders only.
- **The compose stack is detached** (`deploy.sh` runs `up -d`). Stop it with `docker compose --env-file .env -f build/compose.yaml down` (from the repo root; volumes are kept — do not reset `pgdata`/`docdata` without owner approval). Ctrl-C only stops a foreground process such as a direct `go run` or `build/dev.sh`.
- On startup the server generates an SSH host key at `.ssh/ai-mud_host_key` (host `go run`) or `/.ssh/ai-mud_host_key` inside the container; compose keeps it in the `hostkey` named volume so clients' `known_hosts` survive rebuilds. Existing root-owned hostkey volumes need a one-time owner `chown` (no volume reset).
- Cactus must run on the **host** and be reachable on loopback by default; on Linux rootless podman's bridge, start it with `CACTUS_HOST=0.0.0.0 build/cactus.sh start` and layer `build/compose.podman.yaml` (see `build/README.md`). Cloud handoff is pinned off.
- The full ops doc — stack diagram, scripts, knobs, log locations, podman, packaging — lives in `build/README.md`; the test map in `tests/TESTMAP.md`; current architecture in `docs/architecture.md` and the UI flow in `docs/user-loop.md`.

## The AI game master (how it works)

```
game.Server ──peek/ack (world card, towns, frontier, events)──► harness
   ▲                                                             │
   │  persona turn (LM Studio :1234): decides the beat in LORE   │
   │  ── decision prose ──►  Cactus :1243 (interpreter):          │
   │                         decision → native tool_calls        │
   └── rails apply the verbs ── game verbs: announce, spawn_enemies,
       raise_village ── settlements + bands land at the FRONTIER
       (the dark edge of the explored map — never inside settled country)
```

- **Config** lives in `configs/harness.yaml` (path overridable via `HARNESS_CONFIG`): enabled flag, persona/interpreter base URLs, models, separate API keys, timeout, temperature/max tokens, retries/retry backoff, response-byte cap, per-turn token budget, cadence/cooldown, verb card path, persona prompt. Every field except `system_prompt` has a `HARNESS_*` env override (see the comments in the file and `build/README.md`); compose aims it at the host's LM Studio/Cactus via `host.docker.internal` (podman override uses `host.containers.internal`). API keys are never committed — supply `HARNESS_API_KEY` / `HARNESS_INTERPRETER_API_KEY` via untracked `.env`/environment. The verb card is `configs/gm_tools.json` (OpenAI function-calling schema; bounds match game rails); if the config is missing/invalid or the tools file is unavailable the harness logs/skips or degrades to single-stage text mode and never blocks the game.
- **Event durability**: the game keeps a 256-event GM ring; the harness peeks it and acks exactly the committed batch only after a successful turn, so model failure/cancellation leaves events pending. Coalescing one turn in flight plus a post-turn cooldown prevents poke storms; the queue is exploration-driven (a player first enters a fresh chunk pokes the frontier door) with a 45s cadence floor. A settled chunk (≥3 authored entities) goes quiet. Idle world = zero LLM spend.
- **The model never picks coordinates.** The rails resolve `frontier` anchors to real walkable, unoccupied tiles near the explored edge, cap band sizes (1–4 × level 1–3), dedupe village names, and announce placements with coordinates (`(at x,y) a band of the gutter lantern stirs…`).
- **Two providers, two jobs**: the persona never sees a tool schema; the interpreter is a no-persona converter that returns native `tool_calls` (tool name wins over arguments; only `announce`/`spawn_enemies`/`raise_village` are whitelisted; max 3 actions per cycle). Interpreter failures fall back to tolerant text parsing or leave events pending; the interpreter is skipped if the turn's token budget is spent. Cloud handoff is pinned off.
- **Every GM turn is audited** into the `generations` table (`gm_cycle` rows: model/provider, prompt, applied/declined/no-op note, tokens when reported).
- Removal/destructive verbs are deliberately **not on any model-facing tool card** — an admin/tool-ops concern, not the AI's. The HTTP admin API requires `AIMUD_ADMIN_TOKEN` and fails closed without it.

## Project layout

```
cmd/app/server        entrypoint — connects storage, loads active world or seed flow, runs components via errgroup
internal/server/ssh   SSH compositor: wish + bubbletea middleware, :2525
internal/httpapi      admin/tool surface + /healthz, loopback :8081 (bearer token)
internal/auth         accounts, credentials, guests, password policy/throttling
internal/game         world state, infinite-plane terrain (terrain/grow),
                      towns (town.go), stores (store.go + item.go),
                      frontier population (frontier.go), GM seam (gm.go),
                      harness verbs, narration commits (talk.go), sanitization (text.go)
internal/ui           screen router FSM + bubbles (camera viewport, overlays)
internal/harness      two-stage game master loop/client/config (loop.go, actions.go, client.go)
internal/storage      two Postgres backends; worlds/objects/narration commits; accounts docs
configs/              harness.yaml (persona/interpreter/cadence/limits) + gm_tools.json (verb card)
build/                compose + scripts (install / dev / deploy / cactus) + ops README
tests/                TESTMAP.md (what guards what), smoke suites, DEBUG_STATE
docs/                 architecture.md, user-loop.md, characters-proposal.md (prior proposal),
                      remediation-plan.md + work-authorization-proposal.md (governance records)
```

## Architecture

```
                 ┌──────────────────────────────┐
 ssh :2525 ─────▶│ SSH compositor (wish)        │──┐  PlayerView / CombatView
 http :8081 ────▶│ HTTP API (net/http, bearer)  │  ├─▶ ┌─────────────────────┐
                 └──────────────────────────────┘  │   │ game server         │
                 ┌──────────────────────────────┐  ├─▶ │ tick loop, infinite │
 LM Studio 1234▶│ harness   persona (lore)      │──┘   │ world, towns, GM    │
 cactus    1243▶│ (its own: tool_calls→verbs)   │      └─────────────────────┘
                 └──────────────────────────────┘
                                │
                    relational Postgres (world/object rows, narration
                    commits, generations ledger) · docdb (accounts)
```

Every client — SSH, HTTP tools, and the AI game master — attaches to the game server through the same interfaces (`game.PlayerView`, `game.CombatView`, the GM seam). World logic never depends on how a client is connected.

Docs:
- `docs/architecture.md` — components, storage/auth details, process model, config conventions, build/test/docs map
- `docs/user-loop.md` — the connect → auth → character → world flow
- `tests/TESTMAP.md` — every test, smoke, and gotcha (the authoritative map)
- `build/README.md` — operating the stack: scripts, env knobs, log locations

## Credits & third-party components

- Local game-master inference is served with
  [Cactus](https://github.com/cactus-compute/cactus)
  (cactus-compute/cactus): `cactus serve` runs the gemma-4-E2B model
  family in Cactus's own quantized (CQ4) backend as an
  OpenAI-compatible server with **native function/tool calling** and
  `--no-cloud-handoff` (fully local, deterministic turns). Cactus is
  MIT-licensed.
- The persona model (`google/gemma-4-e4b`) rides LM Studio's
  OpenAI-compatible server; gemma is provided under the Google/Gemma
  model license terms by HuggingFace's `google/gemma-*` releases.
