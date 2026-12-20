# DEBUG STATE — historical session handoff (superseded)

> **Historical note.** This file records a 2026-09-10 perf-hunt and auth
> hardening session. It is kept for context, not as a current spec:
> several paths, tools, and behaviors mentioned below changed or were
> deleted during the later remediation work (WP-01 hygiene purge, WP-02
> HTTP lockdown, WP-10 auth core, WP-13 chunked world, WP-19 storage
> isolation, WP-23 build scripts, etc.). For current tests/gates see
> `tests/TESTMAP.md`; for current host/build operations see
> `build/README.md`; the source is authoritative.

## Outcome from that session

### The 2-second frame bug — FIXED
- **Root cause**: `GameScreen.apply(r game.Result)` was a **value
  receiver** (`internal/ui/game.go`). Keystroke results never reached the
  visible model; the screen only refreshed when the 2s `stateTick`
  re-pulled server state.
- **Fix**: pointer receiver on `apply` (still in place).

### Verification at the time
- Key→frame latency over SSH into the container dropped to 24–60 ms.
  The latency probe lived at `tests/tmp/latency.exp`; `tests/tmp/`
  scratch artifacts are no longer in the tree — do not look for or wipe
  them here.
- `tests/smoke/ui_smoke.exp` and `tests/smoke/auth_smoke.exp` were green
  (current smoke behavior is documented in `tests/TESTMAP.md`).
- `go test ./... -count=1` passed at that point.

### How the hunt got there (historical evidence)
- `tests/perf_repro/{mini,routerflow,bigflow}` cloned the stack and
  exonerated the wish/bubbletea/router/Goto/Init shape, output size,
  altscreen, and FPS. Those scratch mains and logs were deleted by the
  WP-01 hygiene purge; they are not part of the current tree.
- `DBGVHASH` frame-hash probes in `GameScreen.View` showed View ran
  instantly but returned stale content, pointing at `apply()`. Debug
  instrumentation was removed after the finding.

## Auth fixes from that session

1. **Accounts silently not persisting.** `NewRouterDirectGame` had
   minted into a throwaway `auth.NewAccounts(nil)`. Production wiring now
   uses the shared `*auth.Accounts`; `NewRouterDirectGame` remains a
   documented test hook (with accounts injection). Later WP-10 auth-core
   work added crypto/rand passwords, password policy, throttling,
   atomic SetPassword, and per-session guest isolation (`Identity.IsGuest`,
   `guest:<random>`).
2. **Keyed SSH logins never reached the app.** A bare "none" accept
   ended the handshake before keys were offered. Fix:
   `NoClientAuthCallback` answers the none-probe with
   `PartialSuccessError{Next: ...}` re-advertising two lanes in ONE auth
   sequence:
   - publickey (accept-all; key stashed in charm's
     `gliderlabs/ssh.PublicKey` permissions extension so
     `s.PublicKey()` works), and
   - keyboard-interactive (press-enter guest lane).
   Requires x/crypto ≥0.35 APIs; module is on v0.53.
3. **Fingerprint steal on password login.** A proven password login
   from a previously-keyed device now MOVES the fingerprint binding:
   docdb `AttachCredential` strips the credential from the old account
   inside the same transaction and re-points the `cred:` index; the
   memory mirror does the same.
   - Unit: `internal/auth` `TestLoginStealsKeyBoundToAnotherAccount`.
   - Integration: `internal/storage` (`STORAGE_INTEGRATION=1`) covers
     same-owner re-attach idempotency + steal strip/re-point using
     isolated schemas.
   - e2e: PATH 4 of `tests/smoke/auth_smoke.exp` (keyed login pulls the
     fingerprint, next keyed connect recalls the named account).

## Smoke ecology notes (still useful)

- `ui_smoke.exp` movement is **relative**: it waits out the
  resize/regen burst, captures the settled spawn coords, then asserts
  moving one tile is that coord ±1. Hardcoded coordinates break across
  seeds/regens.
- Still flaky if run immediately after another smoke leaves a guest on
  the spawn tile (<30s reap) or mid-regen — spacing runs ~40s+ (or
  restarting the container first) keeps them green.
- **expect regex gotcha**: account names from the smoke can start with a
  capital `K`. `[a-z0-9-]+` does NOT match `K` in Tcl (it does in some
  greps!) — use `[a-zA-Z0-9-]+` in expect patterns.
- **down-scrolling through expect**: the one-time password must be
  captured from its pane, NOT from a `log_user 1` replay of the whole
  stream — terrain rows can match the password regex.

## Historical snapshot (superseded — do not treat as uncommitted work)

At the end of that session the following were described as uncommitted:
the perf fix, auth two-lane SSH + steal semantics + DirectGame accounts
fix, render-cache/debounced-resize/world version changes, smoke updates,
`docs/characters-proposal.md`, and retained hooks/probes
(`NewRouterDirectGame`, `tests/perf_repro/`, `tests/tmp/`). Since then:

- All of those code/docs changes were committed; the working tree is not
  carrying that old session's patch.
- `tests/perf_repro/` and `tests/tmp/` were removed by WP-01; there is
  nothing there to wipe or reuse. `NewRouterDirectGame` remains as a
  documented test hook.
- World persistence Parts 1–4 (worlds/world_objects/object_state/
  snapshots, loader/replay, authored tool verbs, restart replay) are
  implemented and tested; see `tests/TESTMAP.md`.

## Tool-call surface (as of that session; current state below)

That session documented `internal/game/events.go` verbs
`SpawnEnemyGroup(SpawnEnemyGroupSpec)`, `DespawnEnemy(id)`,
`Announce(text)`, readbacks `WorldSummary()` / `Enemies()`, and an
`internal/httpapi` surface with only world/enemies/announce routes.

Current state (check the source for the authoritative list):

- `internal/httpapi`: `/healthz` is open; `/api/*` requires
  `Authorization: Bearer $AIMUD_ADMIN_TOKEN` (constant-time compare) and
  fails closed with 503 when the token is unset; default bind is
  `127.0.0.1:8081` (`AIMUD_HTTP_ADDR`). Routes now include world summary,
  enemies spawn/despawn, announce, objects `GET/POST/PATCH/DELETE`, and
  `POST /terrain`; request timeouts/body limits/content-type checks and
  token-redacting request logs were added.
- Game/authoring surface: spawn/despawn/announce, authored world objects
  (`PlaceObject`, `TerrainEdit`, `UpdateObject`, `RemoveObject`,
  `Objects`), world summary/terrain, town/talk/stay/store systems, and
  the durable GM event ring (`PeekReadout`/`PeekGMEvents`/`AckGMEvents`
  plus legacy `DrainGMEvents`).
- `cmd/app/server/main.go`: boots seed world or active persisted world
  (`ActiveWorld` + `world_objects` replay), attaches the relational world
  store and narr store, wires the docdb-backed accounts, and optionally
  runs the two-stage harness with the generations ledger. Chi is still in
  `go.mod` but HTTP routing uses the stdlib mux.

## Infrastructure gotchas (recap — verify against current scripts)

- Host ports are loopback-published by compose by default: **SSH
  `127.0.0.1:2525`**, **HTTP admin `127.0.0.1:8081`**. DB ports are not
  published by default; expose them only via a temporary loopback
  override (`127.0.0.1:5432:5432` / `127.0.0.1:5433:5432`, never
  `0.0.0.0`) or use `docker compose exec postgres psql ...`.
- Compose requires an untracked repo-root `.env` with `POSTGRES_USER`,
  `POSTGRES_PASSWORD`, `AIMUD_ADMIN_TOKEN` (no hardcoded credential
  defaults in YAML). From `build/` pass `--env-file ../.env`; from repo
  root `--env-file .env`. Services remain `gamemaster` + `postgres`
  (relational) + `docdb` (jsonb documents); `POSTGRES_DSN`/`DOCUMENT_DSN`
  are wired by compose on the private network.
- Storage tests gate on `STORAGE_INTEGRATION=1` and now require explicit
  DSNs with fail-fast isolation (per-run `wp19_test_*` schemas, DSN safety
  guard, exact-schema cleanup) — never delete rows by broad name prefixes.
- `docker compose -f build/compose.yaml up -d --build gamemaster` DOES
  rebuild; **`docker compose start` does NOT** — a bisect run with
  `start` silently reused an old image and poisoned an afternoon. Use
  `build/deploy.sh`, which builds first, verifies image IDs, and
  force-recreates gamemaster on mismatch. ALWAYS `up -d --build` when
  binaries changed.
- After container rebuilds: `ssh-keygen -R "[localhost]:2525"` or use
  `-o UserKnownHostsFile=/dev/null`.
- `docker compose stop gamemaster` can leave Docker Desktop holding
  :2525/:8081 — a simultaneous `go run` fails with address-in-use. Stop
  the container AND use a different port for the local variant, or
  release the port first.
- Auth model: accounts keyed by name in the document backend with a
  credential index (`cred:<type>:<id>` → account); keyed SSH connections
  auto-mint accounts; verify is either-or (pubkey or password-acked);
  password login from a keyed device STEALS the fingerprint; passwords
  are crypto/rand-generated with policy/throttling; keyless guests get
  unique per-session identities (`guest:<random>`).
- The world is an unbounded chunked plane (32-tile chunks, deterministic
  from seed + absolute coords). The served rect grows in whole chunks as
  players roam; resize only grows the rect to fit a bigger terminal (a
  smaller pane pans instead of regenerating); players keep their
  positions and authored edits/gates replay. `W_SEED` pins seed-flow
  terrain creation (compose pins `20260909`); persisted worlds boot from
  their `worlds` row seed/content. (This replaces the old "resize
  regenerates with `W_SEED + regenCount`" behavior described in earlier
  revisions of this file.)
- Guest SSH gate: keyless connects pass through one
  keyboard-interactive prompt ("press enter") before the landing —
  smokes handle it; interactive users see it once.
