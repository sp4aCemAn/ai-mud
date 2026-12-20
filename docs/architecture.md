# Architecture

Current shape of the system as implemented in this tree. For the player-facing
walkthrough see `user-loop.md`; for operations see `../build/README.md`; for the
test map see `../tests/TESTMAP.md`.

## Components

### 1. SSH compositor — `internal/server/ssh/server.go`

The primary way players connect. Built on [wish](https://github.com/charmbracelet/wish)
(bubbletea middleware): **every SSH session becomes its own bubbletea program**,
so each player gets a live TUI rendered over their connection.

- Listens on `0.0.0.0:2525` by default (`DefaultConfig`; compose publishes the
  host port loopback-only as `127.0.0.1:2525`). The host key is generated at
  `.ssh/ai-mud_host_key` on startup (compose keeps it in the `hostkey` volume).
- Two auth lanes in one negotiated sequence (`NoClientAuthCallback` answers the
  none-probe with `PartialSuccessError`): **publickey** accepts any key —
  possession is identity, the SHA-256 fingerprint fronts an account — and
  **keyless** clients pass through a keyboard-interactive guest gate.
- Connect sequence (`teaSession`): `auth.Fingerprint(s.PublicKey())` →
  `accts.Identify(fp)` → `ui.NewRouterWithAccounts(identity, world, accts)`.
  The router gets the shared `*auth.Accounts`; screens never construct their
  own.
- Authentication/accounts (`internal/auth/accounts.go`):
  - `auth.Accounts` is backed by the storage `DocumentStore` when configured;
    a nil DB runs the same API in memory (tests and DB-less `go run`).
  - Accounts are keyed by name (`account:<name>` docs); SSH credentials live in
    a `cred:<type>:<id>` index. `Identify` looks up a keyed credential and
    auto-mints an account on first sighting (`AutoAccount`: crypto/rand callsign
    + 25-char generated password, Argon2id hash with random salt; plaintext is
    returned once as `Identity.NewPassword`, never stored).
  - Keyless sessions get a fresh **per-session guest identity** via
    `NewGuestIdentity`: fingerprint `guest:<random>` (16 random bytes hex),
    `Identity.IsGuest = true`, `User{ID:"guest", Name:"guest"}`. Guests never
    share a player slot and synthetic guest keys are never persisted as account
    credentials.
  - Verification is either-or: `Identity.Verified` is true when the account is
    password-acked or has an SSH key credential (possession was proved in the
    handshake). User-chosen passwords must be at least 12 runes, non-blank, with
    at least 4 distinct characters (`MinPasswordLength`); generated passwords
    bypass the policy. `SetPassword` checks policy and performs one atomic
    `SetPassword` write (hash + acked); `AckPassword` marks the generated
    password kept.
  - Login uses `LoginThrottleConfig` (defaults: 5 failures → 30s, doubling to a
    5m cap, 30m failure window, bounded entry map; per-account and
    per-credential/source; env `AIMUD_LOGIN_MAX_FAILURES`,
    `AIMUD_LOGIN_LOCKOUT_BASE`, `AIMUD_LOGIN_LOCKOUT_MAX`,
    `AIMUD_LOGIN_FAILURE_WINDOW`). Unknown accounts, wrong passwords and
    throttled attempts all return the same `ErrInvalidCredentials`; a dummy
    Argon2id hash equalizes missing-account timing. A successful password login
    from a keyed device attaches the key to the named account, atomically
    stealing it from any previous owner.
  - The legacy auth subsystem (`GuestProvider`, JSON user store, duplicate
    provider/identify seams) has been removed; only `User`/`Identity`/`Fingerprint`
    and `Accounts` remain. All account store calls are bounded by a 5s timeout.
  - Verify/ack/rename flows are wired through the shared `Accounts` service:
    `RenameAccount` (conflict-safe), `SetPassword`, `AckPassword`, and
    `Login`/`Identify` return updated identities.

The full screen flow is in `user-loop.md`.

### 2. HTTP API — `internal/httpapi`

Admin/operator/tool surface built on the standard library `net/http` mux
(`NewRouterWithConfig`; `chi` remains in `go.mod` but routing is stdlib
method+path patterns).

- Default listen address is loopback-only **`127.0.0.1:8081`**, overridable via
  `AIMUD_HTTP_ADDR` (`Config`/`DefaultConfig`). Compose sets the container
  address to `0.0.0.0:8081` while publishing only `127.0.0.1:8081` on the host.
- `GET /healthz` is open and returns `ok\n`.
- Every `/api/*` route requires `Authorization: Bearer <AIMUD_ADMIN_TOKEN>`.
  Both sides are SHA-256 hashed and compared with `subtle.ConstantTimeCompare`.
  If the token is unset, `/api/*` **fails closed with 503**; a missing/wrong
  token gets 401 with `WWW-Authenticate: Bearer`; a nil game server gets 503.
- Server hardening: `ReadHeaderTimeout` 5s, `ReadTimeout` 15s, `WriteTimeout`
  30s, `IdleTimeout` 60s, 1 MiB max header bytes; JSON request bodies require
  `Content-Type: application/json` (415 otherwise), are capped at 1 MiB (413),
  and empty/malformed JSON is 400. Path IDs are strict integers. Request logs
  record method/path/status only — never headers, tokens, or query strings.
  Graceful shutdown uses a 5s context on parent cancellation.
- Routes:
  - `GET /api/world` (summary; `?fp=<fingerprint>` scopes the in-town view)
  - `GET /api/world/enemies`, `POST /api/world/enemies`
  - `DELETE /api/world/enemies/{id}`
  - `POST /api/world/announce` (shared sanitize + 200-byte cap)
  - `GET /api/world/objects`, `POST /api/world/objects`
  - `PATCH /api/world/objects/{id}`, `DELETE /api/world/objects/{id}`
  - `POST /api/world/terrain`
  - `GET /api/world/tile?x=&y=`
- All mutations route into `internal/game` rails/validation; the HTTP layer
  only transports JSON.

### 3. Game server — `internal/game`

Owns world state and simulation; transport-agnostic through `game.PlayerView`
(`Join`/`State`/`Move`) and `game.CombatView` used by the UI, and the `Session`
write interface (sessions are attached/detached; the UI polls state rather than
consuming pushed events yet).

- **Players**: keyed by identity string — the SSH key fingerprint for keyed
  accounts, or the unique per-session `guest:<random>` key for guests. `Join`
  is idempotent (a rejoin is a session takeover: overlays clear and a
  town-nested player returns to their world anchor); players silent for 30s
  (`staleAfter`) are reaped as the disconnect stand-in. Returns are deep copies
  (`copyPlayer`, `resultLocked` copies Fight/Talk/Stay/Shop/World/Quests), step
  deltas must be one cardinal unit, and buy/use args are range-checked. Leave,
  reap, respawn and join-takeover clear every per-player map entry and overlay.
  Death respawns at spawn with half the purse; replaying/restoring keeps the
  world's state.
- **World (infinite-plane chunks)**: 32×32 chunks generated deterministically
  from `(seed, absolute coordinates)` via splitmix-style hash noise + shared
  blur kernel; the served rect starts at the default 40×12 boot size (clamped
  `24..120 × 8..60` for resize/persisted records) and grows in whole chunks as
  players cross it. Absolute coordinates never shift, negative coordinates are
  legal, growth re-applies authored edits/gates and preserves positions,
  `guaranteeBeach` carves a walkable strip through fresh bands in the step's
  direction (never terraforming old terrain on a diagonal growth);
  `landSpawnRing` carves the spawn tile and its neighbours; all-water seeds
  fall back to a carved walkable spawn; and the chunk cache is bounded/evicted.
  Persisted-world replay (`NewServerWorld`) clamps dimensions before allocating,
  validates/skips malformed rows, expands for negative anchors/edits, applies
  terrain edits then village gates (gates win), preserves live enemy IDs across
  replay, and resolves a walkable spawn. Memory-mode growth re-applies authored
  edits/gates too.
- **Tick loop**: 500ms — reaps stale players, advances stays, regenerates 1 HP
  every 4s and 1 mana every 8s, and respawns dead enemy groups after 60s.
  Combat is turn-based (`attack`/`cast`/`flee`, cast costs 3 mana); kills pay
  coins/XP (+ occasional dark potion) and level-ups raise stats. Shared enemies
  use the approved single-reward policy: one reward per enemy-group kill
  credited to the killing blow, and every other open fight on that group is
  cleared immediately (no double payout/quest credit). Stale fights against
  missing/dead enemies end cleanly.
- **Sanitization/injection boundary**: `internal/game/text.go` strips CSI/OSC
  (including OSC 52)/DCS/APC/PM/SOS, invalid UTF-8, C0/C1/DEL and collapses
  whitespace (`SanitizeText`); authored display names are validated (no controls,
  max 32 runes), free text is capped (200 runes), and `Announce`/`GMAnnounce`
  share a rune-safe 200-byte cap. Tool-written village/NPC/quest/item text is
  validated fail-closed; read paths sanitize legacy rows; the UI sanitizes all
  dynamic strings/log/overlay content before rendering.
- **Authoring/verbs**: `PlaceObject`, `TerrainEdit`, `UpdateObject`,
  `RemoveObject`, `Objects`, `SpawnEnemyGroup`, `DespawnEnemy`, `Announce`.
  Anchors are both-or-neither and must be at/one chunk past the served rect;
  negative anchors are absorbed; villages can't claim an existing village anchor
  or town door; terrain edits are bounded delta lists of one non-control rune;
  door-tile hostile anchors are rejected. With a `WorldStore` attached the row
  is written first (off-lock, bounded context, default 3s timeout) and then the
  live world is updated/revalidated; memory mode keeps ephemeral negative IDs.
  Spawn/despawn persist/reconcile `world_objects` rows with soft-fail on storage
  errors.
- **Locking and I/O discipline**: `playersMu` guards world/player state;
  `toolMu` serializes mutating authoring verbs, with lock order `toolMu`
  before `playersMu`. Storage I/O (object upserts/deletes, narration reads and
  seeds) runs as snapshot → unlock → bounded `ioContext` → relock/revalidate,
  never under `playersMu`; `Broadcast` copies the session slice under `RLock`
  and writes unlocked; narration cache/waiters/generation coordinate async
  tip reads and serialized seeds; `AttachNarrStore` is lock-guarded; `Detach`
  keeps a newer session with the same ID; resize/replay clears invalid fights.
- **Towns, stays, talk, quests, economy**:
  - `town.go`: one authored `village` row materializes a nested fixed grid
    (radius clamped 0..64) with a west-rim `=` doorway/entry, authored interior
    patches, a gate glyph `町` that survives edits, and a roster capped at 32
    unique, in-bounds, walkable, non-door NPCs (deterministic free-spot fallback).
    Players enter/exit by walking; entry spreads off occupied tiles; other
    players in the same town appear as `player_town` co-presence dots and block
    their tile (outside the town map other players are not rendered).
    Town versions use a process-wide monotonic counter plus exact state
    signature; refresh/removal clears town stores/talks/stays/offers and
    evicts affected players back to their return anchor.
  - `talk.go`: bumping a town NPC opens a modal talk. Lines resolve cached
    narration tip → authored row `convo` → canned pool. Game narration lives in
    append-only relational `narr_revisions` (`NarrCommits`), each commit under a
    per-(world,key) advisory lock inserting `rev = tip+1`, `base_rev = tip`; a
    seed only occurs on a clear not-found tip (existing/empty/malformed tips and
    transient read errors are never overwritten). Closing the final line grants
    an optional quest. Quests are bounded: kill objective only, count 1..20,
    rewards 0..500 coins/XP each, required title/target, one active per title,
    completed titles refused as already complete (never pay twice), log capped
    at 20 (prunes oldest completed; refuses if all active). Completion pays
    coins/XP through `checkLevel` and emits `"<title> COMPLETE — N coins, M xp"`;
    acceptance/duplicate/log-full each emit distinct events.
  - `stay.go`: bumping an innkeep opens a standing offer at the town's authored
    `stay_cost` (default 5, clamped 0..10000, negative falls back). Accepting
    charges the offer's cost exactly once, atomically consumes the offer, and
    rejects already-sleeping/stale/mismatched/wrong-town/town-gone/keeper-gone/
    insufficient-coin cases; ticks advance staged sleep lines (~2s/stage) and
    completion heals fully. Esc cancels without healing (coins stay spent).
    Offer/sleep gating blocks commands/movement/use/buy/attack/interact; town
    removal mid-sleep does not heal.
  - `item.go`/`store.go`: per-`Server` `ItemRegistry` seeded from immutable
    global templates (dark potions, mana draughts, black iron sword, ursa
    shroud) plus namespaced town-local items (`<town>:<thing>`). Validation:
    price 0..10000, kinds potion/gear, effects `atk/def:+1..+5` and
    `hp/mana:+1..+50`, ≤32 local items, unique non-colliding inventory keys;
    persisted invalid rows log-and-skip; unsupported gear refuses/refunds.
    Stores are public counters keyed per store with per-player browsing refs;
    the wander merchant and town storekeeps share one buy path (`esc` closes,
    the UI's `i` closes the server session before opening the pack); potions
    resolve in registry order (globals then local) and combat drops use the
    registry's `Inv` key.
- **Frontier/GM seam (`gm.go`, `frontier.go`, `debug.go`)**:
  - Event roundup ring capped at 256 with monotonic sequence cursors;
    `gmNote` hooks login/death/kill/quest/explore/etc.; `PeekReadout`/
    `PeekGMEvents` + `AckGMEvents` remove exactly a committed batch, while
    legacy `DrainGMEvents`/`Observe` drain.
  - `settleCap = 3` authored entities per chunk; the boot rect starts seeded
    settled (quiet ground), first entry into a new chunk emits an explore event
    and pokes the coalescing 1-buffer `gmWake` door; `bumpSettled`/`unbumpSettled`
    track spawns/despawns with late/absorbed chunk cap enforcement (boot chunks
    stay admin-authorable). Frontier selection excludes occupied players/NPCs/
    enemies/gates/doors, grows the plane when needed, and ranks by distance with
    spread filtering. `GMSpawnEnemies` clamps count 1..4 / level 1..3 and retries
    transient occupancy/cap refusals; `GMRaiseVillage` sanitizes/dedupes names
    with suffixes and lands a deterministic safe roster; GM names/payloads are
    deterministic under the server's seeded selector and announce coordinates.
    Debug hooks return copies and provide full reset/flatten.
- **Proposals not implemented**: multi-character-per-account and the persisted
  character/DB gameplay redesign described in `characters-proposal.md` are
  **not implemented** and that document is prior context only, not
  authorization. Accounts persist; live `Player` state is in memory keyed by
  fingerprint/guest key. Likewise `remediation-plan.md` and
  `work-authorization-proposal.md` are governance records, not runtime specs.

### 4. AI harness — `internal/harness` + `configs/`

Optional two-stage "game master" component. It is **live**, wired from
`cmd/app/server/main.go`, and never takes the server down if the config is
missing/invalid or the LLM is unreachable (main logs "harness disabled" and
skips; an unreachable/rambling model logs and idles).

- **Config** (`configs/harness.yaml`, path overridable via `HARNESS_CONFIG`;
  every field except `system_prompt` has a `HARNESS_*` env override): `enabled`,
  `base_url`, `api_key`, `model`, `interpreter_base_url`, `interpreter_model`,
  `interpreter_api_key`, `timeout` (30s, max 10m), `temperature` [0,2],
  `max_tokens` [1,32768], `max_retries` [-1..10, 0 = default 2],
  `retry_backoff` (500ms base, exponential capped 5s, 0 disables),
  `max_response_bytes` (default 1 MiB, max 64 MiB; error bodies capped 4 KiB),
  `max_turn_tokens` (default 8192, max 1,000,000), `cadence` (45s heartbeat
  floor), `cooldown` (15s poke-storm rail, 0 disables), `tools_path`
  (`configs/gm_tools.json`; missing/unreadable degrades to single-stage
  text-protocol mode), `system_prompt` (YAML only, 16 KiB cap). Env keys:
  `HARNESS_ENABLED`, `HARNESS_BASE_URL`, `HARNESS_MODEL`, `HARNESS_API_KEY`,
  `HARNESS_INTERPRETER_BASE_URL`, `HARNESS_INTERPRETER_MODEL`,
  `HARNESS_INTERPRETER_API_KEY`, `HARNESS_TIMEOUT`, `HARNESS_TEMPERATURE`,
  `HARNESS_MAX_TOKENS`, `HARNESS_CADENCE`, `HARNESS_COOLDOWN`,
  `HARNESS_TOOLS_PATH`, `HARNESS_MAX_RETRIES`, `HARNESS_RETRY_BACKOFF`,
  `HARNESS_MAX_RESPONSE_BYTES`, `HARNESS_MAX_TURN_TOKENS`. Defaults apply
  first, env overrides next, then validation runs together (enabled requires a
  model; base URL must be http/https; numeric/duration bounds). A separate
  interpreter provider defaults `interpreter_model` to `model`; when its host
  differs from the persona host the persona API key is never forwarded.
- **Client** (`client.go`): OpenAI-compatible HTTP client (`GET /models`,
  `POST /chat/completions`, `/completions`, `/responses`, `/embeddings`) with
  per-request timeout, bounded retries on 408/429/5xx/network with context-aware
  exponential backoff, response-size caps, usage capture, temperature 0 always
  serialized, and URL/key redaction in logs/errors. Covers any
  OpenAI-compatible server (local examples: LM Studio persona on `:1234`,
  Cactus interpreter on `:1243`, Ollama/vLLM).
- **Loop** (`loop.go`, `actions.go`; game seam in `internal/game/gm.go`):
  - Triggered by the frontier `Poke()` door plus a cadence heartbeat floor;
    turns coalesce (one in flight, post-turn `cooldown`); an idle world (no
    events) skips the prompt; startup pings `/models` and warns/idles on
    failure.
  - **Two stages**: STAGE 1 persona writes lore/decision prose with no tool
    schema (`system_prompt` seed, single-stage suffix only when no verb card);
    STAGE 2 interpreter attaches the verb card and converts the decision to
    native `tool_calls` (tool description names whitelist
    `announce`/`spawn_enemies`/`raise_village`; the tool name always wins over
    arguments' `type`; per-cycle `maxActions = 3`). Parse priority: native tool
    calls → tolerant text JSON fallback (`parseActions`, used on tools-ignored
    empty `tool_calls`/interpreter failure/legacy mode) → prose no-op. Unknown
    verbs are declined at the seam; removal/destructive verbs are never on the
    card.
  - **Event durability**: `PeekReadout()`/`PeekGMEvents()` snapshot without
    draining; `AckGMEvents()` commits exactly that batch only after a
    successful turn. Model failure/context cancel leaves events pending. A
    bounded (256) harness-side pending buffer wraps legacy draining `Observe`
    games.
  - **Rails/limits**: token budget across persona+interpreter (interpreter
    skipped once spent), response-size cap, per-stage timeouts, prompt data
    limits (untrusted event/town text quoted/escaped as JSON string literals
    and rune-capped; prompt 8 KiB cap, decision 4 KiB cap), ledger row per
    turn (`gm_cycle` generation via `RelationalGeneration` when wired;
    interpreter model/provider host recorded with secrets redacted).
  - **Verb card** (`configs/gm_tools.json`): OpenAI function-calling schema —
    `announce` (`text` 1..200), `spawn_enemies` (`count` 1..4, `level` 1..3),
    `raise_village` (`name` 1..32), required fields and
    `additionalProperties: false`; config tests pin bounds to loop/game rails.
- **Provider wiring**: compose mounts `../configs:/configs:ro`, sets
  `HARNESS_BASE_URL=http://host.docker.internal:1234/v1` (LM Studio, persona) and
  `HARNESS_INTERPRETER_BASE_URL=http://host.docker.internal:1243/v1` (Cactus)
  plus models (`google/gemma-4-e4b`, `gemma-4-e2b-it-cq4`); the podman override
  re-points to `host.containers.internal` and documents `CACTUS_HOST=0.0.0.0` on
  Linux. Cactus runs on the host via `build/cactus.sh` with
  `--no-cloud-handoff` (cloud handoff pinned off); API keys are supplied only
  via untracked `.env`/environment `HARNESS_API_KEY` /
  `HARNESS_INTERPRETER_API_KEY`, never committed.

### 5. Storage — `internal/storage`

Two PostgreSQL containers (one engine/driver `pgx/v5`; two data models),
connected together by `storage.Connect` before the server starts.

| Backend | Compose service | Model | Tables/documents | Interface |
|---|---|---|---|---|
| Relational | `postgres` | schema + SQL | `generations`, `worlds`, `world_objects`, `object_state`, `world_snapshots`, `narr_revisions` | `RelationalStore` |
| Document | `docdb` | `jsonb` documents | `documents` (`account:<name>`, `cred:<type>:<id>`) | `DocumentStore` |

- **Connection/bootstrap**: `storage.Connect` opens both pools with the shared
  `connectPool`/`retry` helper (WP-22), runs idempotent migrations, and fails
  startup if either target is unreachable; `retry` returns an explicit error for
  non-positive attempts (never panics with a nil pool). `ConfigFromEnv` reads
  `POSTGRES_DSN`/`DOCUMENT_DSN` (host defaults `localhost:5432`/`:5433`) and
  `STORAGE_MAX_RETRIES`; compose builds both DSNs from required
  `POSTGRES_USER`/`POSTGRES_PASSWORD` with `sslmode=disable` as a documented
  loopback-only local/dev exception (OA-5).
- **Relational schema**: `generations` (`id`, kind/model/prompt/output/
  created_at + kind/created indexes) is the AI turn ledger; `worlds` (unique
  name, `is_active` with partial unique index enforcing one active world);
  `world_objects` (world FK cascade, kind/name/seed/home/radius/tiles/data
  JSONB + indexes); `object_state` (object FK cascade); `world_snapshots`;
  `narr_revisions` (world FK cascade, `(world_id,key,rev)` unique, `base_rev`,
  payload JSONB, author).
- **Atomicity/validation/ordering (WP-09/WP-13/WP-22)**: worlds validate
  dimensions/spawn before SQL (`ww` 24..120, `wh` 8..60) and objects validate
  known kind, radius 0..64, JSON syntax/shape and 256 KiB size cap; `ListObjects`
  is `ORDER BY id` (deterministic replay); `ActivateWorld` uses a transaction +
  advisory lock to preserve the one-active invariant; `PutNarrDoc` commits
  `rev = tip+1`, `base_rev = tip` atomically under a per-(world,key)
  transaction advisory lock (no overwrites), and `NarrDocByKey` reads the tip;
  SQL errors map unique→`ErrConflict` and FK→`ErrNotFound`; list limits clamp
  to 500 (non-positive yields empty). `CreateAccount` uses one transaction with
  insert-if-absent account + sorted credential keys; `RenameAccount` claims the
  new doc, reindexes credentials and deletes the old doc atomically;
  `SetPassword` atomically updates `password_hash` + `password_acked` in one
  `jsonb_set` update (other fields preserved); `SetPasswordHash`/`AckPassword`
  are atomic too; `AttachCredential` strips a stolen credential from its old
  owner and re-points the index in one transaction;
  `ListUnverifiedBefore` compares the table `created_at` as `TIMESTAMPTZ`
  (`created_at < $1`), filters unacked accounts, orders oldest-first and binds
  a clamped `LIMIT`. All account mutations serialize on a fixed transaction
  advisory lock plus conditional SQL (`ON CONFLICT DO NOTHING`, `FOR UPDATE`,
  affected-row checks).
- **Additive constraints/precheck/rollback**: migrations are additive only —
  `worlds_dims_check` (`ww 24..120 AND wh 8..60`) and
  `world_objects_radius_check` (`radius 0..64`) are added as `NOT VALID`
  inside idempotent guards, and partial/unique indexes are created with
  `IF NOT EXISTS`. Before applying constraints, `precheckUniqueInvariants`
  checks duplicate `worlds.name`, active worlds, and narr revision keys and
  refuses migration with an explicit error if duplicates exist (never
  auto-deletes; OA-6 owner cleanup). A check constraint is validated only when
  zero existing rows violate it; otherwise it is left `NOT VALID` with a
  warning. No column/table drops or data rewrites occur. Rollback for the
  schema additions is manual if ever needed:
  `ALTER TABLE worlds DROP CONSTRAINT IF EXISTS worlds_dims_check;` and
  `ALTER TABLE world_objects DROP CONSTRAINT IF EXISTS world_objects_radius_check;`
  (indexes can be dropped similarly by name); code rollback is a normal revert.
- **Document quirks**: `documents` is `key TEXT PRIMARY KEY`, `doc JSONB`,
  timestamptz envelope columns, plus a partial unverified-account index. Payload
  shape changes need no schema migration. Legacy document narration helpers
  remain for the non-game seam; game narration uses relational `NarrCommits`.
- **Integration tests**: `STORAGE_INTEGRATION=1 go test ./internal/storage
  -count=1` (also `make test-storage` / `build/dev.sh` when host DSNs reach the
  containers) opts into real-DB tests; default unit runs need no database.
  WP-19 gives each integration test an isolated `wp19_test_*` schema via a
  `search_path` DSN, drops only exact generated schema names on fresh bounded
  contexts, verifies no run-prefixed leftovers in `TestMain`, refuses
  non-loopback/system-database targets unless `STORAGE_TEST_ALLOW_REMOTE_DSN=1`,
  and fails fast (never skips) when enabled but unreachable. `STORAGE_INTEGRATION`
  is exercised by `build/dev.sh`, Makefile, and CI's reusable storage workflow.

## Process model — `cmd/app/server/main.go`

One OS process, components as goroutines:

- `signal.NotifyContext` turns SIGINT/SIGTERM into context cancellation.
- `storage.Connect` runs first; failure takes the process down (infrastructure
  that exists must work). When an `ActiveWorld` row exists, `main` loads it with
  `ListObjects` into `game.NewServerWorld`, attaches the relational world store
  for tool persistence and `NarrCommits` for narration; otherwise it runs the
  classic `W_SEED` flow (`game.NewServer`).
- Accounts are `auth.NewAccounts(store.Document)`; the shared service goes to
  the SSH compositor/router.
- `errgroup.WithContext` runs SSH, HTTP, the game loop, and (when
  `harness.LoadConfig` succeeds) the harness; any component returning an error
  cancels the shared context and tears down the others. The harness is optional
  and logs/skips on missing or invalid config — it never blocks startup.
- Each server installs a goroutine waiting on `ctx.Done()` to call graceful
  `Shutdown` with a 5s timeout; `ListenAndServe` returning `ErrServerClosed` is
  treated as success.

When adding a component: write `Run(ctx, cfg) error` and add it as another
`g.Go(...)` in `main`.

## Config

| Area | Knob | Current behavior |
|---|---|---|
| SSH | `sshserver.DefaultConfig` | Listen `0.0.0.0:2525` (compose host publish loopback `127.0.0.1:2525`), host key `.ssh/ai-mud_host_key` (compose `hostkey:/.ssh` volume). |
| HTTP | `AIMUD_HTTP_ADDR` | Default `127.0.0.1:8081`; compose container `0.0.0.0:8081` behind loopback publish. |
| HTTP auth | `AIMUD_ADMIN_TOKEN` | Bearer token for `/api/*`; unset disables `/api/*` with 503, `/healthz` stays open. |
| Storage | `POSTGRES_DSN`, `DOCUMENT_DSN`, `STORAGE_MAX_RETRIES` | Defaults target localhost `:5432`/`:5433`; compose builds from `.env` on the compose network (`postgres`/`docdb`). |
| Compose env | `POSTGRES_USER`, `POSTGRES_PASSWORD`, `AIMUD_ADMIN_TOKEN` | Required in untracked repo-root `.env` (copy `.env.example`); no YAML defaults; use `--env-file` as documented in `build/README.md`. Password should be URL-safe or percent-encoded for the DSN. |
| Login throttle | `AIMUD_LOGIN_MAX_FAILURES`, `AIMUD_LOGIN_LOCKOUT_BASE`, `AIMUD_LOGIN_LOCKOUT_MAX`, `AIMUD_LOGIN_FAILURE_WINDOW` | Defaults 5 failures, 30s base, 5m max, 30m window (per account/source). |
| World seed | `W_SEED` | Pins seed-flow terrain; compose pins `20260909`. Persisted worlds boot from their record's seed/dims/content. |
| Harness config | `HARNESS_CONFIG` + `HARNESS_*` overrides | `configs/harness.yaml` (enabled, persona/interpreter URLs/models/keys, timeouts, temperature/max tokens, retries/backoff, response/turn budgets, cadence/cooldown, tools path, prompt) and `configs/gm_tools.json`; env keys listed above; API keys via untracked `.env`/environment only. |

## Build, test & docs map

- **Layout**: `cmd/app/server` (entrypoint); `internal/server/ssh`,
  `internal/httpapi`, `internal/auth`, `internal/game`, `internal/ui`,
  `internal/harness`, `internal/storage`; `configs/` (`harness.yaml`,
  `gm_tools.json`); `build/` (`compose.yaml`, `compose.podman.yaml`,
  `gamemaster/Dockerfile`, scripts `install.sh`/`dev.sh`/`deploy.sh`/`cactus.sh`,
  ops README); `tests/` (`smoke/*.exp`, `smokes/`, `smoketest/`,
  `harness_mock/`, `TESTMAP.md`, `DEBUG_STATE.md`); `docs/`. The old scratch
  directories and probe/tmp artefacts are removed — only shipped packages and
  tests remain.
- **Gates** (from repo root): `gofmt -l .` (must be empty), `go vet ./...`,
  `go build ./...`, `go test ./... -count=1` (uncached; no DB/LLM needed),
  `go test -race ./... -count=1`, and
  `STORAGE_INTEGRATION=1 go test ./internal/storage -count=1` against isolated
  schemas (see `build/README.md` for host DSN/loopback notes).
- **Smoke/integration gates**: standalone `go test ./tests/smokes -count=1`
  spins an in-process memory stack with a pinned seed and fixed test token;
  live contract is
  `GAME_SMOKE_LIVE_ONLY=1 GAME_SMOKE_URL=http://127.0.0.1:8081 AIMUD_ADMIN_TOKEN=... go test ./tests/smokes -count=1`
  and fails loudly on missing URL/token or unreachable target. Expect scripts
  `tests/smoke/ui_smoke.exp` and `tests/smoke/auth_smoke.exp` run against a
  live SSH server on `127.0.0.1:2525`, use prompt anchors (no sleeps), require
  the clean SSH close marker + exit status, and pin terminal rows/columns.
  Optional `HARNESS_INTEGRATION=1 go test ./internal/harness -run Integration -v`
  checks a real OpenAI-compatible endpoint. `build/dev.sh`, `make build/test/
  test-race/test-storage/fmt/lint/tidy`, and `build/deploy.sh` scriptify the
  loop/deploy; see `build/README.md`.
- **CI workflows** (`.github/workflows/`): `linter.yaml` runs golangci-lint
  v2.13.1 on push/PR; `ci.yml` runs gofmt/build/vet/unit tests, full-tree race,
  `storage-integration` via the reusable `_storage-tests.yml`, and a
  secret/scratch-path scan; `_storage-tests.yml` is the reusable workflow_call
  with pinned `postgres:17-alpine` service containers (`STORAGE_INTEGRATION=1`,
  DSNs); `smoke.yml` (push main, nightly, manual) creates an ephemeral `.env`
  (secrets or generated, masked), boots compose `up -d --build`, waits for
  `/healthz`, runs live-contract smokes, and uploads world/log artifacts on
  failure; `smoke-expect.yml` runs the two expect scripts once each (no retry)
  against the booted stack and uploads transcripts/logs on failure;
  `harness-mock.yml` boots real server + `tests/harness_mock` against pinned
  Postgres/docdb services and runs the live-contract smoke; `nightly.yml` runs
  full-tree race through `_storage-tests.yml`, `govulncheck` (Go 1.25.0), and a
  fresh-world SQL-insert → restart → `/api/world` replay assertion. Workflows
  use read-only permissions, SHA-pinned actions, `persist-credentials: false`,
  concurrency groups/timeouts; `.github/dependabot.yml` groups weekly
  actions/gomod updates and monthly Docker updates for `build/gamemaster`.
- **Docs map**: `architecture.md` (this file), `user-loop.md` (SSH/UI flow),
  `../README.md` (quickstart/status), `../build/README.md` (ops/scripts/config),
  `../tests/TESTMAP.md` (authoritative test/smoke/CI map),
  `../tests/DEBUG_STATE.md` (superseded historical session notes),
  `characters-proposal.md` (prior multi-character proposal, not implemented),
  and the governance records `remediation-plan.md` /
  `work-authorization-proposal.md`.
