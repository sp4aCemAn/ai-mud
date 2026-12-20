# Test map — where every test lives and what it guards

Go unit/integration tests sit inside their packages (Go requires the
same package to reach unexported state); this folder collects the
end-to-end scripts, stored smokes, and the index. Paths and gates below
reflect the current tree — if a name here loses its file, grep the path;
nothing is generated.

## Real gates

From the repo root:

    gofmt -l .                                   # must print nothing
    go vet ./...
    go build ./...
    go test ./... -count=1                       # uncached; no DB/LLM needed
    go test -race ./... -count=1                 # make test-race
    STORAGE_INTEGRATION=1 go test ./internal/storage -count=1   # make test-storage
    HARNESS_INTEGRATION=1 go test ./internal/harness -run Integration -v
    go test ./tests/smokes -count=1              # standalone in-process smokes
    GAME_SMOKE_LIVE_ONLY=1 GAME_SMOKE_URL=http://127.0.0.1:8081 \
      AIMUD_ADMIN_TOKEN=... go test ./tests/smokes -count=1   # live contract

Storage integration gate: with `STORAGE_INTEGRATION=1` the storage
suite requires reachable Postgres targets and fails fast (never skips)
on unreachable/guarded DSNs. It uses an isolated `wp19_test_*` schema per
test/run (never the live schema, never broad name-prefix deletes) and
accepts explicit DSN overrides `STORAGE_TEST_POSTGRES_DSN` /
`STORAGE_TEST_DOCUMENT_DSN`; non-loopback hosts are refused unless
`STORAGE_TEST_ALLOW_REMOTE_DSN=1` is explicitly set for a test-scoped
database. `make test-storage` is the same gate; env defaults point at
`localhost:5432`/`:5433`, so expose the compose DB ports via a temporary
loopback override or set explicit DSNs.

`build/dev.sh` scriptifies the loop: `gofmt -l .` (report-only; dirty
files fail the script, they are not rewritten), `go vet ./...`,
`go build ./...`, `go test ./... -count=1`, storage integration when
compose `postgres`/`docdb` are running (loud warning + manual command
when skipped), and smokes — live-contract against `127.0.0.1:8081` when
`/healthz` answers, otherwise standalone. It reads the repo-root `.env`
via compose `--env-file`.

Smoke environment semantics (current tree):

- `tests/smokes` standalone (no `GAME_SMOKE_URL`): spins an in-process
  game + HTTP server on a loopback port with memory state, the pinned
  seed `20260909`, and a fixed test bearer token; no server or database
  needed.
- Live-contract mode: `GAME_SMOKE_URL=http://127.0.0.1:8081` targets the
  deployed server and requires `AIMUD_ADMIN_TOKEN` to match the server's
  configured token (sent as `Authorization: Bearer ...`; `/api/*` fails
  closed without it). Live mode fails loudly (`t.Fatal`, never skips) if
  the URL is unreachable, the token is missing, or
  `GAME_SMOKE_LIVE_ONLY=1` is set without a URL; the server's `/healthz`
  is pinged with a bounded retry first.
- Expect smokes (`tests/smoke/*.exp`) need a running SSH server on
  `127.0.0.1:2525` (the compose stack); they are not Go tests. They use
  prompt anchors (no sleeps), unique names, and require the clean SSH
  close marker + zero exit status before `eof` (no false-pass on a bare
  `eof` or timeout).

## CI workflows: `.github/workflows/`

| File | Trigger | Purpose |
|---|---|---|
| `linter.yaml` | push/PR to main | golangci-lint action `v2.13.1` (matches the repo's Go 1.25 target; actions pinned to commit SHAs, read-only permissions). |
| `ci.yml` | every push/PR, manual | `unit` job: gofmt check, build, vet, `go test ./... -count=1`; `race` job: full-tree `go test -race ./... -count=1`; `storage-integration` job calls the reusable `_storage-tests.yml` with `go test ./internal/storage -count=1`; `secret-scan` job rejects tracked forbidden secret/scratch paths (allowing `.env.example`) and secret-pattern hits. |
| `_storage-tests.yml` | reusable `workflow_call` | Pinned `postgres:17-alpine` service containers for relational (host 5432) and docdb (host 5433); sets `STORAGE_INTEGRATION=1` and DSNs; runs the input `test-command` against real databases. |
| `smoke.yml` | push to main, nightly, manual | Creates an ephemeral `.env` (secrets or generated/masked `AIMUD_ADMIN_TOKEN`), builds + boots the compose stack (`up -d --build`), waits for `/healthz`, runs `go test ./tests/smokes -count=1` in live-contract mode (`GAME_SMOKE_URL`, `GAME_SMOKE_LIVE_ONLY=1`, token via `GITHUB_ENV`), removes the ephemeral env, and uploads `/api/world` snapshot + gamemaster logs on failure. |
| `smoke-expect.yml` | push to main, manual | Installs `expect`, creates an ephemeral `.env`, boots compose, waits for `/healthz` and SSH `2525`, runs `ui_smoke.exp` and `auth_smoke.exp` once each (no retry-once; scripts are prompt-anchored and fail loud), removes the ephemeral env, and uploads transcripts/gamemaster logs on failure. |
| `harness-mock.yml` | every push/PR, manual | Pinned Postgres/docdb services, ephemeral admin token, boots the real server against `tests/harness_mock` (fixed OpenAI-compatible mock LLM), waits for `/healthz`, runs the live-contract smoke suite, and uploads server/mock logs on failure. |
| `nightly.yml` | cron 04:00, manual | `race` job via the reusable `_storage-tests.yml` (full-tree `go test -race ./... -count=1` with storage integration), `govulncheck` (Go 1.25.0), and `fresh-world-replay`: ephemeral compose env, SQL-insert a world + object, restart gamemaster, assert `/api/world` replays dims/content, upload logs on failure. |

Supply-chain: `uses:` pins are commit SHAs with release tags in comments;
workflows use read-only permissions, `persist-credentials: false`, concurrency
groups, and timeouts. `.github/dependabot.yml` groups weekly actions and gomod
updates and runs monthly Docker updates for `build/gamemaster`.

## End-to-end: `tests/smoke/`

| Script | What it drives |
|---|---|
| `ui_smoke.exp` | Two SSH paths against `127.0.0.1:2525` using prompt anchors (no sleeps): guest gate → Join World → auth screen → GameScreen (stats visible), relative movement (captures settled spawn coords, asserts `j` moves one adjacent tile), pack open (`i`) shows placeholder content and closes (`esc`); and the New Character wizard (invalid-name rejection, valid unique name, class selection, confirm, one-time-password reveal, Enter acks and enters world). Requires the clean SSH close marker + zero status before `eof`. Terminal pinned to rows 30 / columns 100. |
| `auth_smoke.exp` | Four auth paths using prompt anchors and clean-close checks (no sleeps): (1) anonymous guest wizard → account mint → 25-char one-time-password reveal captured from the reveal pane → world entry; (2) guest gate → log back in with name + captured password; (3) real SSH key connect → auto-mint → `Play as` recall; (4) password login from a keyed device pulls the fingerprint binding to the named account, and the next keyed connect recalls that account. Mints its throwaway key at `/tmp/ai_mud_smoke_key` if missing. |

Run them against a live stack:

    expect tests/smoke/ui_smoke.exp
    expect tests/smoke/auth_smoke.exp

Helpers the smokes rely on:

- Keyless connects pass through the keyboard-interactive guest gate
  ("press enter to continue" instruction and "user name" prompt before the
  landing); both scripts answer it explicitly.
- Rebuild with a real materialization when the image changed:
  `docker compose --env-file .env -f build/compose.yaml up -d --build gamemaster`
  from the repo root (or `--env-file ../.env` from `build/`). Compose
  expects repo-root `.env` with `POSTGRES_USER`, `POSTGRES_PASSWORD`,
  `AIMUD_ADMIN_TOKEN`; `compose start` silently reuses the old image.
- Expect patterns must use `[a-zA-Z0-9-]+`: account names can start with
  a capital (e.g. `Kil…`), and Tcl's `[a-z0-9-]` will not match it.
- The expect scripts use unique account names and anchored prompts; if a
  previous run's guest is still within the <30s reap window, restart the
  stack or wait briefly before rerunning rather than relying on retries.

## Stored API-level smokes: `tests/smokes/` + `tests/smoketest/`

| File | What it drives |
|---|---|
| `tests/smokes/suite_test.go` | `TestSmokeSuite` — registered scenarios against the HTTP tool surface (`/api/world/*`): `healthz_and_world_summary`, `spawn_group_reflects_world` (readback by ID, not count arithmetic), `announce_accepted`, `despawn_removed`, `persisted_world_marker` (create/update/remove row + live apply + version bumps), authored placements (object place readback, terrain glyph patch + bad-payload 400, PATCH update readback, DELETE remove + idempotent 404), and town-store authoring (`town_store_authored_counter`, `town_store_namespace_rejected` → 400, `door_tile_rejects_hostile_anchor` → 400). Ends with `no_residue_after_run`; all authored names carry a unique `smk<hex>:` run prefix and use `t.Cleanup` despawn/remove helpers. |
| `tests/smokes/helpers.go` | Unique run-prefix naming (`newRunPrefix`, `uniqueName`), readback/spawn/place/cleanup helpers (`worldEnemies`, `spawnRef`, `cleanupEnemy`, `worldObjects`, `cleanupObject`, `placeObject`, `placeVillage`, terrain/tile helpers, `expectAPIError`, `assertNoResidue`). |
| `tests/smoketest/env.go` | `Env` client: live deployed server when `GAME_SMOKE_URL` is set, otherwise an in-process standalone game + httpapi stack with memory state, pinned seed `20260909`, and fixed test token; `GAME_SMOKE_LIVE_ONLY=1` forbids the standalone path. Live mode fails loudly if the URL is unreachable, `AIMUD_ADMIN_TOKEN` is missing, or the URL is empty with live-only set; sends `AIMUD_ADMIN_TOKEN` as bearer auth, pings `/healthz` with bounded retries first, supports expected-status assertions. SSH-level smokes stay in `tests/smoke/*.exp`. |
| `tests/harness_mock/main.go` | Tiny OpenAI-compatible mock (`GET /v1/models`, `POST /v1/chat/completions`) used by `harness-mock.yml` to boot the real server + harness without a model. |

Run the stored smokes:

    go test ./tests/smokes -count=1
    GAME_SMOKE_LIVE_ONLY=1 GAME_SMOKE_URL=http://127.0.0.1:8081 \
      AIMUD_ADMIN_TOKEN=... go test ./tests/smokes -count=1

## Go tests (in-package, committed where the code lives)

| File | Package | Covers |
|---|---|---|
| `internal/auth/auth_test.go` | auth | SSH fingerprint derivation (`Fingerprint` nil/key) and guest-key prefix detection (`IsGuestKey`). |
| `internal/auth/accounts_test.go` | auth | Account core: auto-account minting + crypto-random passwords, unique per-session guest identities (`guest:<random>`), login/verify/rename/set-password/ack atomic flows, password policy, login backoff/throttle (per-account/per-source, bounded memory/decay, env config), concurrent verified identify/login, single-hash atomic SetPassword, key-steal on password login, guest never attaches guest key. |
| `internal/game/combat_test.go` | game | Shared-enemy kill pays reward once total, stale/dead enemy fight pays no reward, open fight ignores missing/dead enemy. |
| `internal/game/concurrency_test.go` | game | Fake slow world/narr stores: authoring/narr I/O off `playersMu`, bounded timeout returns promptly, broadcast blocked writer doesn't block attach/detach, detach keeps newer session, resize clears invalid fights, concurrent resize/reads and mixed game operations are race/deadlock clean, attach narr store concurrent with talk. |
| `internal/game/events_test.go` | game | `SpawnEnemyGroup` validation/clamps, anchored + random walkable placement, water-anchor rejection + dry replacement, `Announce`/`WorldSummary`, despawn during fight clears fight. |
| `internal/game/frontier_test.go` | game | Late/absorbed chunk settlement cap + despawn release, frontier spot exclusions (players/NPCs/enemies/gates), GM spawn defer/past-cap determinism + occupancy, GM raise village collision suffix/cap, deterministic safe GM name/payload, deterministic village roster, debug flatten resets state and debug hooks return copies, concurrent debug-hook race safety. |
| `internal/game/gm_test.go` | game | GM roundup ring cap/overflow, Observe non-deadlock, town cards, announce rune-safe 200-byte cap, location-bearing announce, spawn clamps/announce, raise village + spawn tracking copy, frontier chunk visit wakes GM, frontier spots ride settled deck. |
| `internal/game/grant_lock_test.go` | game | Town view unknown fallback without deadlock, town removed while inside returns player cleanly, stale fight after enemy removal clears, lock helper coverage, concurrent town views race-safe. |
| `internal/game/item_test.go` | game | Item effect bounds, apply-effect clamping, village item-spec validation bounds, per-server registry isolation/read defense, pack potion order/use consistency, registry concurrent access race safety. |
| `internal/game/persist_test.go` | game | World loader/replay: authored enemy/merchant/edit rows, spawn never water, resize/growth keeps persisted content, replay during fight preserves live enemy IDs, village gate survives terrain edit, replay order determinism, negative anchors + terrain edits, extreme dims clamped, malformed rows/spawn safe. |
| `internal/game/player_test.go` | game | Join idempotency/spawn/stats, roam past old bounds grows world, unknown-player moves, stale reaper, Leave, copyPlayer deep copies, Leave/reap/respawn overlay+townRef cleanup, command refreshes lastSeen, join takeover cleanup, Result independent copies, invalid deltas / out-of-range buy-use args rejected, concurrent lifecycle. |
| `internal/game/stay_test.go` | game | Inn stay flow: charge → pinned sleep ticks → full heal, early cancel, innkeep bump dispatch, accept uses offer cost once, insufficient/stale/mismatched rejection, per-stay stage timing, cancel clears offer/stay, gating blocks commands/movement, town removal mid-sleep doesn't heal, authored `stay_cost` parsing/clamping/offer use. |
| `internal/game/store_test.go` | game | Economy/store: negative price adds no coins, nil inventory/stacking, per-server isolated catalogs, concurrent catalog reads, global + local potion buy/drop/use consistency, persisted invalid village items skipped on replay, unsupported gear refused/refunded, pitch copy lines. |
| `internal/game/talk_test.go` | game | Talk/quests: canned fallback, payload convo quest grant, kill progress/completion, docdb narration override, quest bounds/whitelist/negative rejection, duplicate/active/done/log cap, empty lines/open guards, seed policy preserves existing narration + error handling, bump/command dispatch, close/done flow. |
| `internal/game/testutil_test.go` | game | Shared deterministic test helpers/fixtures (fixed-seed servers, flattened world, cradlehold/supplyhold rows, town joins). |
| `internal/game/text_test.go` | game | Sanitization/names: control/ANSI stripping + truncation, rune-safe truncate, valid display names, announce sanitize/cap, spawn/place/terrain/village name validation, talk/quest sanitization, GM village name validation. |
| `internal/game/tools_test.go` | game | Authoring verbs against fake store: place/persist/apply, terrain edit, update/remove round-trip, bad-spec rejection, seed flow memory-only, asymmetric anchor rejection, village removal/update frees player + clears overlays, update/remove enemy during fight clears stale fights, village item validation + roster/quest bounds, village-on-village rejection, kind-transition cleanup. |
| `internal/game/town_test.go` | game | Town layout/doors/roster, enter/exit round-trip, co-presence + fight block, enter blocked mid-fight, tool-placed village door, gates survive growth, collision-safe monotonic/state-sensitive town versions, roster cap/dedupe/bounds, malformed payload/huge radius safety, free-spot fallback, player spreading, refresh/drop clears town state, doorway exit/vanish clears overlays, deterministic `townAt` on anchor collision, refresh assigns fresh version. |
| `internal/game/tstore_test.go` | game | Town store: authored wares resolution, empty counter falls to talk, public-counter sessions keyed per store with per-player buys, namespace rejection, PATCH refreshes counter, unsortable gear refused, hostile anchor on door tile rejected. |
| `internal/game/world_test.go` | game | Terrain reachability over 30 seeds, water blocking, fight lifecycle, death/respawn, store purchase, tick regen, memory-mode growth preserves edits/gates, all-water spawn fallback/landSpawnRing, region prefers spawn component, diagonal growth fresh band, huge growth clamp, terrain determinism across negative seams + chunk cache eviction, ragged blurPass guards, runtime negative terrain edit. |
| `internal/harness/client_test.go` | harness | OpenAI-compatible client against httptest stub: endpoints, server errors, usage capture, temperature 0 serialization, bounded retries on transient statuses/timeouts/context cancel, oversized response rejection, sanitized URL logging/secrets, config defaults/env overrides/validation/bounds/cooldown. |
| `internal/harness/config_test.go` | harness | Repo `configs/harness.yaml` matches documented defaults/fields/comments, omitted-field defaults, env override precedence + validation ordering, validation errors, tool schema bounds match loop/game rails. |
| `internal/harness/integration_test.go` | harness | Real OpenAI-compatible endpoint check (models + chat) gated by `HARNESS_INTEGRATION=1`; skipped otherwise. |
| `internal/harness/loop_test.go` | harness | Scripted two-stage loop: parse/announce, prose-noise no-op, tolerant action parse, two-stage persona→tool_calls apply, event durability on model failure/context cancel, legacy Observe fallback, empty tool_calls → parseActions fallback, interpreter provider defaults/separate key, tool-name type enforcement/whitelist, maxActions cap, prompt-injection escaping/truncation, ledger interpreter model usage, token budget skips interpreter, real-server Peek/Ack. |
| `internal/httpapi/server_test.go` | httpapi | Healthz open, default config/env parsing, bearer auth matrix (401), fail-closed 503 without token, valid token works, nil game server fails closed, request hardening (content-type/body/method/path/oversize), strict path IDs, server timeouts, request logging omits tokens, world summary, spawn/despawn, announce, object/terrain tool routes. |
| `internal/storage/storage_test.go` | storage | Unit: retry/attempt guards, zero-attempt connect errors, list-limit clamp, nil-backend guards. Integration (`STORAGE_INTEGRATION=1`): relational/doc account CRUD, credential conflicts/rename, steal/idempotent re-attach, unverified reaper typed time, separate containers, concurrent atomic document writes, constraints. |
| `internal/storage/testutil_test.go` | storage | Isolated schema integration harness (per-run test schema, `search_path` DSN, DSN safety guard, exact-schema cleanup, TestMain leftover-schema check) plus unit pins for schema-name/drop/search-path/DSN validation and an integration isolation/cleanup check. |
| `internal/storage/world_test.go` | storage | Unit: world/object/JSON validation, narr lock key, SQL error mapping, zero-recipient guards. Integration: worlds/objects/state/snapshots, narr commit chain + concurrent atomic tip, ordered listing/validation/concurrency, additive schema constraints/migration, duplicate-precheck stops destructive migration. |
| `internal/ui/kit_test.go` | ui | Layout primitives: Panel title/content/width wrapping/padding/clamping/ANSI/wide glyphs, Bar proportions, Overlay centering/tall-foreground/ANSI/width wrapping/alignment/control stripping, cell sanitization. |
| `internal/ui/ui_test.go` | ui | Full user loop with deterministic flat world/test world: router landing/wizard/reveal/esc, route-A auth narration → GameScreen, keyed wizard/reveal/guest identity, movement/inventory/view, camera pan/clamp/dots, gate glyph render, town door/store overlay/unmount, single tick chain + identity swap, verify shortcuts/shared-account persistence, stateTick stay refresh, shop `i` closes server session, render sanitization, window-size debounce, modal key dispatch, verify errors/quit guard, async login pending/errors/backoff/char limits. |

## World persistence & authoring (current)

- `internal/game/persist.go`: `NewServerWorld(WorldSpec)` boots terrain from
  the record's seed and replays authored `world_objects` — enemy groups
  with payload stats, merchant/village/friendly rows projected to
  walkable dots, `kind=edit` terrain patches applied after regeneration.
  Negative anchors/edits expand the served rect instead of being dropped;
  persisted dims are clamped; malformed rows/spawns fall back safely
  (spawn always walkable). Growth/resize rebuilds content from the same
  record and preserves tool rows. `cmd/app/server/main.go` prefers the
  active persisted world row (`ActiveWorld` → load → `AttachWorldStore` +
  narr store); no active world uses the classic `W_SEED` flow.
- `internal/game/tools.go`: `PlaceObject` / `TerrainEdit` / `UpdateObject` /
  `RemoveObject` / `Objects(kinds…)` write through `WorldStore` first,
  then apply live (`applyObject`); memory mode keeps negative ephemeral
  IDs so patch/remove stay addressable without SQL. Guarantees: anchors
  are both-or-neither and validated in-bounds/walkable (edits skip anchor
  checks and carry `{x,y,g}` deltas); anchor-less placements land on a
  region spot and record real coords; removal is idempotent/404 on
  second call; village roster/items/quests are validated; village
  update/removal clears affected players' town/overlay state and fights.
  `SpawnEnemyGroup` writes its row and `DespawnEnemy` drops it, so
  restart/resize replay keeps tool content.
- HTTP (`internal/httpapi`): `/healthz` is open; all `/api/*` routes require
  `Authorization: Bearer $AIMUD_ADMIN_TOKEN` and fail closed with 503 when
  the token is unset. The tool surface is `GET /api/world`,
  `GET/POST /api/world/enemies`, `DELETE /api/world/enemies/{id}`,
  `POST /api/world/announce`, `GET/POST /api/world/objects`,
  `PATCH/DELETE /api/world/objects/{id}`, `POST /api/world/terrain`, and
  `GET /api/world/tile?x=&y=`.
- Tests: `persist_test.go`, `events_test.go`, `tools_test.go`,
  `tstore_test.go`, `httpapi/server_test.go`, `tests/smokes/`, and
  `storage/world_test.go` integration coverage.

## Camera (viewport windowing)

- `internal/ui/game.go`: the field pane is a **camera window** into the
  world, not the whole world. `camX/camY` is the window's top-left in
  absolute coords; it pans only when the player leaves a `camPad=3`
  dead-zone near a viewport edge (lazy, clamped to the served rect).
  Worlds smaller than the pane render whole (cam pinned at 0,0).
- The terrain cache keys on `(version, camX, camY, paneW, paneH)`; enemy
  dots (`x`), merchant (`$`), town gates/NPCs composite into the slice.
- Resize decoupling: the world only grows to fit a bigger pane
  (`Resize(max(field, curW))`); a smaller pane keeps the world and pans.
  Persisted/wide worlds (e.g. 98×25 or 120×60 spans) render windowed on
  smaller terminals instead of being regenerated to fit.
- Tests (in `ui_test.go`): `TestCameraPansWithPlayer`,
  `TestCameraSmallWorldStaysPut`, `TestCameraFieldRendersDots`.

## Infinite world (chunked plane)

- `internal/game/terrain.go`: unbounded plane of chunks (`chunkSize=32`).
  Every tile is a pure function of (world seed, absolute coords) —
  splitmix64 hash noise + bilinear coarse lattice + two separable blur
  passes per axis with the shared `blurKernel`/`blurPass` and
  `heightGlyph` thresholds. `blurPass` clamps ragged/partial fields;
  chunk cache size is bounded/evicted with deterministic regeneration.
- `internal/game/grow.go`: `absorbInto` grows the served rect in whole
  chunks per direction; absolute coordinates never shift (rect origin
  moves), preserved tiles copy verbatim, authored edits/gates re-apply,
  region recomputes to absolute coords. `guaranteeBeach` forces a
  walkable strip through the fresh band along the step direction;
  `landSpawnRing` carves the spawn tile + 4-neighborhood on every boot
  path; all-water spawn fallback is safe.
- `internal/game/player.go`: movement absorbs into the plane when
  crossing the rect, then walks (water still blocks);
  `TestMoveExploresPastOldBounds` pins east/north roam + growth.
- `internal/game/persist.go`: `spawnWorldBase` boots any world as a slice
  of the same plane; resize only grows the rect and replays content.
  `World` snapshots include `OriginX/OriginY`.
- `internal/ui/game.go`: camera math works in absolute coords; negative
  absolute columns are legal; wide glyphs are padded so rows stay
  aligned (the gate glyph `町` renders as `#` per the data-vs-render
  bail-out, while width-aware math still handles wide runes).
- Tests: `world_test.go` (reachability, water, growth/gates, all-water
  fallback, region preference, diagonal growth, huge-growth rejection,
  determinism/negative seams/eviction, blur guards, runtime negative
  edit), `player_test.go` (`TestMoveExploresPastOldBounds`),
  `frontier_test.go` (late chunk cap/terrain), `persist_test.go`.

## Towns, talks, stays, items & stores

- **Towns** (`internal/game/town.go`): one authored `village` row
  materializes a nested coordinate space — walled rect clamped from
  `radius`, doorway pair on the west rim (`=` + Entry inside),
  authored interior patches (controls/bounds ignored), roster projected
  to walkable `npc_town` dots (≤32 NPCs, deduped/unique names, bounds
  checked). `buildTownWith` registers local goods into the Server's own
  item registry. `Player.townRef` is per-player nesting; entry/exit is
  walk-only through the doorway; death/respawn clears the ref. Town
  versions come from a collision-safe monotonic sequence + state
  signature. Refresh/removal clears stores/talks/stays/stayOffers and
  affected player refs. Tests: `town_test.go`, `tools_test.go`,
  `grant_lock_test.go` (`TestTownEnterExitRoundtrip`,
  `TestTownEnterRoundtripPlacedFromTool`, `TestGatesSurviveGrowth`,
  `TestTownVersionDistinctCollisionSafeAndStateSensitive`,
  `TestTownRosterCapDedupeBoundsAndTrafficFree`, etc.).
- **Talks & quests** (`internal/game/talk.go`): bumping a town NPC opens a
  talk session keyed by fingerprint; lines resolve from docdb narr
  commits (`narr_revisions` via `NarrStore`/`NarrCommits`, seeded safely
  without clobbering existing narration) → row payload `convo` entries →
  canned pool. Closing may grant a quest with bounded count/reward and
  whitelisted target/objective (one active per title, duplicate/done/log
  rules, kill-target progress pays coins+XP through `checkLevel`). Tests:
  `talk_test.go`, `concurrency_test.go` (narr off-lock/seed policy),
  `storage/world_test.go` (narr commits integration).
- **Stays** (`internal/game/stay.go`): bumping an innkeep opens a standing
  offer at the town/offer cost (`stay_cost` payload default 5, clamped
  0..10000, negative falls back). Accept charges once (rejects
  insufficient/stale/mismatched offers); the running stay advances on
  game ticks, pins movement/commands via gating, then restores HP/mana;
  `esc` cancels without healing; town removal mid-sleep doesn't heal.
  Tests: `stay_test.go`.
- **Items & stores** (`internal/game/item.go`, `store.go`): per-Server
  `ItemRegistry` seeded from immutable global templates (four evergreen
  goods) plus town-local items from village `data.items`. Validation
  bounds: price 0..10000, kinds potion/gear, effects `atk/def:+1..+5` and
  `hp/mana:+1..+50`, ≤32 local items, namespaced unique IDs
  (`<town>:<thing>`), safe non-colliding inventory keys; persisted
  invalid rows log-and-skip; unsupported gear effects refuse/refund.
  Pack potion order derives from the registry (`PackPotions`). Stores
  are keyed by counter (`Server.stores`) with per-player browsing refs
  (`storeOf`); the world merchant uses globals, town storekeeps build
  from touched dot wares; `esc`/stepping away closes. Narration commits
  are append-only revisions in relational `narr_revisions` with atomic
  tip commit. Hostile anchors on claimed town door tiles are rejected at
  tool time and projected off on replay. Tests: `item_test.go`,
  `store_test.go`, `tstore_test.go`, `world_test.go`,
  `storage/world_test.go` (`TestIntegrationNarrCommits`), `ui_test.go`
  (`TestUIStoreOverlayInTown`, `TestUIStoreOverlayUnmountsOnClose`),
  `tests/smokes/`.

## SSH surface cheat-sheet (what the servers actually require)

- Two-lane auth: `wish.WithPublicKeyAuth(accept-all)` +
  `NoClientAuthCallback` returning
  `PartialSuccessError{Next: {PublicKeyCallback, KeyboardInteractiveCallback}}`
  — keyed clients authenticate via publickey without prompting; keyless
  clients pass the keyboard-interactive guest gate (press-enter instruction +
  "user name" prompt; smokes answer both) and get a unique per-session guest
  identity (`guest:<random>`, `Identity.IsGuest`) rather than a shared guest
  player slot.
- `x/crypto` ≥0.35 for `NoClientAuthCallback`/`PartialSuccessError`
  (module is on v0.53; charm ssh v0.0.0-2025… overlays its pub key
  handler AFTER the ServerConfigCallback config — the callback wins).
- Accounts live in the document backend (memory fallback with nil DB);
  passwords use crypto/rand, policy/throttle/atomic SetPassword and
  key-steal behavior are exercised in `internal/auth/accounts_test.go`.

## Harness: the AI game master, two-stage (cactus)

- **Game seam** (`internal/game/gm.go`, `frontier.go`): `GMEvent` roundup
  ring (cap 256, seq cursor) with `gmNote` hooks (login/death/kill/quest/
  announce/explore); `DrainGMEvents` (legacy draining) plus durable
  `PeekGMEvents`/`PeekReadout` + `AckGMEvents`; `Observe()` must never
  double-take `playersMu` (`TestGMObserveDoesNotDeadlock`); `Towns()`
  cards; `GMAnnounce` (200-byte rune-safe cap, sanitized); `Announce`
  fans out to every player and notes the ring. `Terrain()` reports
  frontier/settled stats.
- **The frontier queue** (`internal/game/frontier.go`): exploration-driven
  trigger; seed-settled boot rect chunks at `settleCap=3`; `chunkVisit`
  fires one explore event per fresh first visit and pokes the coalescing
  `gmWake` door; `bumpSettled` enforces the cap for late/absorbed chunks
  (despawn releases capacity); `frontierSpots`/`GMFrontierSpot` exclude
  occupied tiles (players/NPCs/enemies/gates), grow the plane when
  needed, rank by distance with spread filter, and gate anchors with
  `walkableAt`/`absNearServed` (negative absolute coords legal, huge
  jumps rejected); GM spawn/raise check occupancy and cap, produce
  deterministic safe payload/names under fixed seed, and return
  actionable errors. Cadence ticker is only a heartbeat floor; an idle
  world doesn't spend LLM budget. `debug.go` exposes copy-returning test
  hooks and `DebugFlattenWorld`/`DebugSetPlayer`/`DebugTownRef` full resets.
- **Two-stage loop** (`internal/harness/loop.go`, `actions.go`):
  STAGE 1 = PERSONA turn — pure lore, no tool schema (config
  `system_prompt` seed; text-protocol suffix only in single-stage
  fallback). STAGE 2 = INTERPRETER turn — verb card
  (`configs/gm_tools.json`, OpenAI function-calling format) attached,
  native `tool_calls` parsed with Type taken from tool name and
  whitelisted. Parse priority: structured tool calls → tolerant JSON
  fallback (`parseActions`) → prose no-op. Event durability: `PeekReadout`
  events are acked only after a successful turn; model failure/context
  cancel leaves events pending (bounded harness-side pending buffer for
  legacy draining `Observe`). Rails/caps: maxActions, unknown verbs
  decline at seam, announce cap, per-turn token budget (interpreter
  skipped when spent), response-size cap, retries/backoff, request
  timeout, prompt-injection escaping/truncation, separate interpreter
  key, sanitized URL logging, temperature 0 serialized. The generations
  ledger (`harness.RelationalGeneration`) writes one `gm_cycle` row per
  turn.
- **Provider** (`configs/harness.yaml` + compose env): persona defaults to
  LM Studio `:1234` (`google/gemma-4-e4b`); interpreter is cactus serve
  `google/gemma-4-E2B-it --no-cloud-handoff --port 1243`
  (`gemma-4-e2b-it-cq4`, `HARNESS_INTERPRETER_BASE_URL`/`_MODEL`),
  reachable from containers via `host.docker.internal` (podman override
  re-points `host.containers.internal`). Cloud handoff is pinned OFF;
  fallback when the model fumbles is no-op/narration, never a cloud
  call. Config validation covers enabled/model requirement, field
  defaults/env precedence, numeric bounds, cooldown 0, timeout/temperature/
  max_tokens/retries/backoff/response cap/turn budget, and schema bounds
  matching game rails.
- **Tests**: `internal/harness` (`loop_test.go`, `client_test.go`,
  `config_test.go`, optional `integration_test.go`), `internal/game`
  (`gm_test.go`, `frontier_test.go`), `tests/harness_mock` + CI
  `harness-mock.yml`.
- **Tuning levers** (`configs/harness.yaml` / compose env): cadence
  (heartbeat floor, 45s), `cooldown` (15s), `timeout` 30s, `max_tokens`
  512, `max_turn_tokens` 8192, `max_response_bytes` 1 MiB. `settleCap=3`
  and the per-cycle `maxActions=3` cap are game/loop constants.

## Storage integration isolation (WP-19)

- `STORAGE_INTEGRATION=1` opts into real-DB tests; unit tests run without
  a database. The gate uses isolated per-run/per-test schemas
  (`wp19_test_*`) injected via `search_path` in the DSN so migrations and
  all test writes stay private; the public/live schema (including any
  active world) is never touched.
- DSN safety: requires explicit `POSTGRES_DSN`/`DOCUMENT_DSN` (or
  `STORAGE_TEST_*_DSN` overrides), refuses non-loopback hosts unless
  `STORAGE_TEST_ALLOW_REMOTE_DSN=1` is set for a test-scoped DB, refuses
  system databases, and fails fast when enabled but unreachable.
- Cleanup closes pools and drops only the exact generated schema on a
  fresh bounded context (never broad name-prefix/LIKE deletes); `TestMain`
  verifies no schema with this run's prefix survived when the integration
  gate actually ran. `TestIntegrationSchemaIsolationAndCleanup` exercises
  the isolation/cleanup path.

## Infrastructure & CI gotchas

- Host ports are loopback-published by compose by default: SSH
  `127.0.0.1:2525`, HTTP admin `127.0.0.1:8081`; DB ports are not
  published by default. For host-side integration tests expose them via a
  temporary loopback override (`127.0.0.1:5432:5432` /
  `127.0.0.1:5433:5432`, never `0.0.0.0`).
- Compose requires an untracked repo-root `.env` with `POSTGRES_USER`,
  `POSTGRES_PASSWORD`, `AIMUD_ADMIN_TOKEN`; from `build/` use
  `--env-file ../.env`, from repo root `--env-file .env`. `deploy.sh`
  builds first, compares image IDs, force-recreates gamemaster on
  mismatch, and fails unless `/healthz` succeeds. `dev.sh` checks gofmt
  without rewriting and warns loudly when storage integration is skipped.
- Never use `docker compose start` instead of `up -d --build` after
  binary changes — it silently reuses a stale image. `compose stop
  gamemaster` can leave Docker Desktop holding host ports; stop the
  container and release/change the local port for a simultaneous
  `go run`.
- `W_SEED` pins seed-flow terrain creation (compose pins `20260909`);
  tests use fixed-seed constructors/`NewServerWorld(WorldSpec)` and
  `DebugFlattenWorld` instead of time-seeded `NewServer()`.
- `build/README.md` covers host scripts/env/containers; live operational
  gotchas and historical handoff notes live in `tests/DEBUG_STATE.md`.
