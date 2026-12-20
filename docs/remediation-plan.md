# ai-mud Structural Remediation Plan

Proposal for owner review · worktree `remediation-plan` · no code/config changes in this document-only branch.

## 1. Executive summary

A 14-agent read-only audit scored ai-mud **4.8/10 overall** (Architecture 5, Code 5, DRY 5, Security 2, Robustness 4, Tests 5, Build/CI/Docs 6, Hygiene 2). The repo has a working SSH MUD, Bubble Tea UI, Postgres/docdb storage, optional two-stage LLM harness, and HTTP world-admin API, but the findings are structural: an unauthenticated destructive HTTP API on `0.0.0.0:8081`, committed dev secrets/binaries/transcripts still in origin history, crash/deadlock paths in game state, broken account wiring in the UI, non-atomic storage operations, injection via unvalidated names/text, economy exploits, stale tests that enshrine bugs, and drifted docs/CI.

This proposal fixes all 13 audit findings in **26 small work packages (WPs) across 8 phases (0–7)**, ordered by risk and dependency. Each WP is scoped to one subagent/worktree/branch, names exact files owned, requires ranges/behavior acceptance checks, and has a rollback path. Hot files (`internal/ui/router.go`, `internal/game/game.go`, storage interfaces, `configs/harness.yaml`, `.github/workflows`, test helpers) are touched only in declared order with append-only/small-hunk edits.

**Target end-state (proposal, not a promise):** Architecture 8, Code 8, DRY 7.5, Security 8, Robustness 8, Tests 8, Build/CI/Docs 8.5, Hygiene 9 → **~8.2/10**. Outcomes: no known plaintext credentials in working tree or origin; admin API fails closed unless a token is configured and binds loopback by default; game has no known nil-deref/deadlock paths and race-clean tests; accounts persist for all UI paths and use crypto/rand + throttling + atomic store operations; all user/model text is length- and control-character-sanitized; economy/quest/town inputs are bounded; harness loses no events and has timeouts/retry/budget/size limits; tests assert behavior against real Postgres in CI; docs match code.

## 2. Guiding principles & constraints

- **Local-dev first:** keep memory-mode (`nil` DB), seed-env world, and local Docker/podman workflows working. Defaults stay safe for localhost; production-like hardening is opt-in via env.
- **Single-owner `main`:** each WP is a separate worktree/branch merged in the stated order; no long-lived feature branches. No WP edits `docs/architecture.md` or `docs/user-loop.md` mid-flight — the coordinator updates them in WP-26 after code merges.
- **Append-only/small-hunk hot files:** rebase just before merge; edits to listed hot files are restricted to the named hunks. Do not opportunistically reformat or rename symbols outside scope.
- **Gate every commit:** run the phase gate plus WP-specific tests before commit; never weaken, delete, or skip a test to make a gate green. Fix the code or add an explicit justified skip with owner approval.
- **Fail closed for security:** missing admin token disables destructive routes, not the reverse. Never log secrets/tokens, never put credentials in compose YAML defaults.
- **Stop and escalate:** if a WP needs a destructive migration, changes an API contract, finds a real credential, or conflicts with repo reality, stop and report; do not change code outside scope.
- **No new dependencies without approval:** prefer stdlib, existing deps, and existing CI/repo tools. No cost-bearing cloud services.
- **Owner actions stay owner actions:** history purge/force-push, secret rotations, destructive DB migrations, and final doc sign-off are never agented.

## 3. Phased work plan

Every phase gate runs: `gofmt -l .` (empty), `go vet ./...`, `go build ./...`, `go test ./... -count=1`, `git diff --check`, plus the listed WP tests. From WP-05 onward add targeted `go test -race <pkg> -count=1`. Storage integration gate: `STORAGE_INTEGRATION=1 go test ./internal/storage -count=1` against compose Postgres. Rollback is always `git revert <merge-commit>` (or revert the single WP commit) unless a migration note says otherwise.

### Phase 0 — Incident response & repo hygiene

**WP-01 · Repo hygiene purge & ignore guards** — Size S · Deps: owner OA-2 · Branch `remediation/wp-01-hygiene`
- Owns: `.gitignore`, new `.dockerignore`, deletions of `tests/perf_repro/logs/host_server` (~18 MB binary), `opencodechats/` (10 tracked transcripts ~1.6 MB), `tests/tmp/`, `tests/smoke/probes/`, and `tests/perf_repro/{mini,bigflow,routerflow}/main.go` scratch mains.
- Changes: extend `.gitignore` for transcript/scratch patterns (`opencodechats/`, `tests/smoke/probes/`, `tests/perf_repro/logs/`, `*.exp` scratch under `tests/tmp/` is already guarded), keep password guards; add `.dockerignore` excluding `.git`, `.ssh`, `.env*`, `opencodechats/`, `tests/`, `*.key`, `*.pem`, `bin/`, `data/`; verify `git ls-files` no longer contains secrets/binaries.
- Conflict: `.dockerignore` consumed by WP-03; no overlap with other Phase 0/1 files. Deleting tracked transcripts is destructive to repo history — schedule with OA-1/OA-2.
- Acceptance/tests: `git ls-files | grep -E 'opencodechats|tests/tmp|probes|host_server'` empty; `du` shows repo source-only; `.dockerignore` exists; no source/config edits.
- Risk/rollback: owner may want transcripts archived before deletion; revert restores HEAD files. History still needs OA-1.

### Phase 1 — Security boundary

**WP-02 · HTTP admin API lockdown & server hardening** — Size M · Deps: none · Branch `remediation/wp-02-http-auth`
- Owns: `internal/httpapi/server.go`, `internal/httpapi/tools.go`, `internal/httpapi/server_test.go`, `cmd/app/server/main.go` (config/env wiring only), new `.env.example` if needed.
- Changes: make `Config.Addr` env-configurable with safe default `127.0.0.1:8081`; require `AIMUD_ADMIN_TOKEN` bearer auth (constant-time compare) on `/api/*`; if token unset, serve only `/healthz` and return 503 for `/api/*` (fail closed); add `ReadTimeout`, `WriteTimeout`, `IdleTimeout`, `MaxHeaderBytes`, `ReadHeaderTimeout`, limit request bodies (already 1 MiB, reject oversized), require `Content-Type: application/json` on mutations, log method/path/status without tokens; update `server_test.go` for 401/503/2xx cases.
- Conflict: `cmd/app/server/main.go` is shared with harness wiring; keep hunks to `httpapi.DefaultConfig`/env only. WP-03 sets compose env for the token.
- Acceptance/tests: table tests unauthenticated GET/POST/DELETE `/api/*` → 401; no token configured → 503; malformed/oversized body → 400/413; `/healthz` stays open; existing smoke suite updated to send token (WP-21/24).
- Gate: package `go test ./internal/httpapi -count=1`; standard gate.
- Risk/rollback: breaks existing operator/smoke scripts until token is set; once WP-03/24 set `AIMUD_ADMIN_TOKEN`, document in README. Revert restores old behavior.

**WP-03 · Compose/container hardening & credential defaults** — Size M · Deps: WP-01, WP-02, owner OA-3/4/5 · Branch `remediation/wp-03-compose-hardening`
- Owns: `build/compose.yaml`, `build/compose.podman.yaml`, `build/gamemaster/Dockerfile`.
- Changes: bind published ports to `127.0.0.1` (or drop DB port publishing by default; keep optional `docker compose --profile dev` ports for local psql), replace hardcoded `aimud:aimud` with env interpolation from untracked `.env` and fail-fast if unset, pass `AIMUD_ADMIN_TOKEN` to gamemaster, remove `sslmode=disable` from network DSNs or document loopback-only exception (OA-5), add `read_only`, `no-new-privileges`, `cap_drop`, non-root user, tmpfs; pin `postgres:17-alpine` by digest (matching WP-24); Dockerfile: pin builder/base digests, add CA certs + non-root user to final image, copy only needed source/binaries, expose actual ports (`2525`, `8081`), respect `.dockerignore` from WP-01.
- Conflict: `build/compose.yaml` is referenced by CI service blocks (WP-24) and docs (WP-26); do not edit `.github/workflows` here. Changing `POSTGRES_PASSWORD` does **not** update existing `pgdata` volumes — destructive migration decision for OA-4.
- Acceptance/tests: `docker compose config` renders without secrets (using a test `.env` in temp, not committed); `docker inspect` shows no 0.0.0.0 published ports except SSH if owner chooses; container runs non-root; image builds with `.dockerignore` (no `.ssh`/`.env`/transcripts in context); local stack boots and `/healthz` works.
- Risk/rollback: owner volume migration/credential change required; revert compose/Dockerfile restores previous local flow.

**WP-04 · Input sanitization, announce limits & injection boundary** — Size M · Deps: none · Branch `remediation/wp-04-input-sanitize`
- Owns: new `internal/game/text.go`, `internal/game/events.go` (validation/announce only), `internal/game/gm.go` (`GMAnnounce`), `internal/game/*_test.go` new `text_test.go`.
- Changes: central display-text sanitizer rejecting/stripping C0/C1 controls, ANSI CSI/OSC (`\x1b]`, OSC52), DEL, invalid UTF-8, and collapsing whitespace; enforce rune/byte caps (names 3–16/32 as existing; events/announce ≤200 bytes or runes — define rune-safe `truncateUTF8`; `GMAnnounce` must never byte-slice UTF-8); route `Announce` and HTTP `/api/world/announce` through the same capped/ sanitized path; validate all player/object/enemy/village/NPC names and payload text fields (`SpawnEnemyGroupSpec.valid`, `PlaceObject`, `validateVillageData`, `GMRaiseVillage`, quest text/target, talk lines) for emptiness + controls + max length.
- Conflict: `internal/game/events.go` is re-edited by WP-06/WP-11/WP-15; land these hunks first. UI rendering defense-in-depth (`ui/game.go` log/overlays) noted for WP-07. Harness prompt escaping (player names in LLM prompt) in WP-17.
- Acceptance/tests: tests for ESC/OSC52/control chars rejected or stripped in names/announces/talk/quest text; HTTP announce over 200 bytes is capped same as GM; multi-byte UTF-8 truncation yields valid UTF-8; rendered UI never receives raw controls.
- Gate: `go test ./internal/game -run 'TestSanitize|TestAnnounce|TestName' -count=1`; standard gate.
- Risk/rollback: stricter validation may reject existing seeded/authored names in DB; log-and-skip on replay rather than panic; revert restores old behavior.

### Phase 2 — Crash/deadlock cluster & UI/account wiring

**WP-05 · Town/lock/fight nil-safety core** — Size M · Deps: WP-04 · Branch `remediation/wp-05-town-lock-safety`
- Owns: `internal/game/town.go`, `internal/game/combat.go`, targeted tests in `internal/game/town_test.go`/new `grant_lock_test.go` (append-only).
- Changes: fix recursive `playersMu` deadlock by splitting `TownView`/`WorldView`/`currentWorld` into lock-taking public methods and `*Locked` helpers (`townViewLocked`, `worldSnapshot`, `outDotsLocked`, `townVersionLocked`), so `WorldView`/`Result` never re-lock; make `inTownInteract` nil-safe when `townRef`'s town vanished (`townOrBuild` nil → return player to return anchor with event); add `clearFightsForEnemyLocked(enemyID)` and `clearFightsLocked()` helpers and nil-guard `runFight` when `w.fights[fp]` has nil/missing enemy (clear fight, return event, no panic); ensure `outDots`/`townVersion` assume lock held and never read `s.players` unlocked.
- Conflict: `town.go`/`combat.go` are touched again by WP-12 and WP-16 — merge WP-05 first; helpers are designed for reuse. WP-06 calls the fight-clear helpers.
- Acceptance/tests: race/deadlock test with timeout: remove village while player inside, step through door → no panic/deadlock; `TownView` for unknown town falls back without recursive lock; `runFight` with stale fight after enemy despawn returns cleanly; `go test -race ./internal/game -run 'TestTown|TestFight|TestLock' -count=1`.
- Risk/rollback: lock-splitting mistakes can hide state races; keep helpers unexported and run `-race`; revert restores prior locking.

**WP-06 · Tool lifecycle, anchors, replay fights** — Size M · Deps: WP-05 · Branch `remediation/wp-06-tool-lifecycle`
- Owns: `internal/game/tools.go`, `internal/game/events.go`, `internal/game/persist.go`, tests `tools_test.go`/`events_test.go`/`persist_test.go` (append-only).
- Changes: reject asymmetric anchors `{X set, Y nil}` in `PlaceObject` and `toObjectRow` (both-or-neither; no nil deref); on `RemoveObject`/`UpdateObject` village removal, clear affected players' `townRef` + talks/stayOffers/storeOf (use WP-05 helper) and clear `w.fights` for removed enemies; `DespawnEnemy`, `dropLive`, `replayContentReared` must clear fights referencing removed/rebuilt enemies (WP-05 helpers); `UpdateObject` replay must preserve live enemy IDs or cleanly end fights whose enemy disappeared (reuse objID mapping rather than minting new IDs mid-fight); persist village edits ordering safe.
- Conflict: `events.go`/`tools.go`/`persist.go` re-touched by WP-11/WP-13/WP-15; merge in order; only fight/removal/anchor hunks here.
- Acceptance/tests: removing/updating a village while player inside does not panic and frees player; despawn/replay during an active fight leaves no stale `w.fights`; asymmetric anchor rejected with error; `UpdateObject` during fight doesn't leave fight pointing at new/old ID; tests call `s.Move`/`s.Command` after each mutation.
- Gate: `go test -race ./internal/game -run 'TestTown|TestFight|TestPlace|TestDespawn|TestReplay' -count=1`; standard gate.
- Risk/rollback: replay semantics change could affect persisted worlds; add regression using temp/fake world store; revert commit.

**WP-07 · UI/account wiring & UX flow fixes** — Size L · Deps: WP-04 (UI sanitization helper) · Branch `remediation/wp-07-ui-wiring`
- Owns: `internal/ui/router.go`, `internal/ui/game.go`, `internal/ui/newchar.go`, `internal/ui/landing.go`, `internal/ui/ui_test.go` (update enshrined-bug tests only with owner-noted behavior changes).
- Changes: pass shared `*auth.Accounts` into `newGameScreen` from `Router.screenFor` (remove `auth.NewAccounts(nil)`), so verify/rename/set-password/ack persist; fix `NewRouterDirectGame` to land on `ScreenGame` or remove dead path; prevent duplicate tick loops on identity swap (single `stateTick` chain; stop old screen ticks / only re-issue on actual swap, no double `Init` batching); `verifyInput` only dispatches `c/n/p` when `vMode == ""` (typing sends characters to input; enter/esc handled correctly); refresh talk/stay/shop/fight overview during `stateTickMsg` so stay overlay advances; fix reveal+Esc account stranding (create account only on commit and never return to confirm after creation; esc re-shows reveal or keeps account recoverable; enter acks); keyed sessions persist chosen name/class (rename/create as appropriate; store class in account `Body` or session state) and always show fallback password reveal or explicit skip; shop `i` closes server session (`Command("close")`) before opening pack; sanitize strings before rendering logs/overlays; fix guest sentinel collision (`guest` name check uses explicit flag/IsGuest once WP-10 adds it, not `Name == "guest"`).
- Conflict: `ui/game.go` was minimally touched by WP-04; `ui_test.go` also updated by WP-08/WP-20 — merge WP-07 before both. `landing.go`/`newchar.go` guest API depends on WP-10 `Identity.IsGuest`; use temporary local check until WP-10 merges if needed.
- Acceptance/tests: UI tests with memory accounts assert rename/set-password/ack actually mutate account; verify typing "cat" in input doesn't ack/rename; identity swap produces exactly one tick loop (count commands); reveal esc/enter paths never leave orphan account; keyed wizard shows/persists chosen name; stay overlay advances on tick; `go test ./internal/ui -count=1`.
- Risk/rollback: flow changes are user-visible; coordinate with owner on desired reveal behavior (OQ-5); revert restores old flows/tests.

**WP-08 · UI polish & login hardening** — Size S · Deps: WP-07 · Branch `remediation/wp-08-ui-polish`
- Owns: `internal/ui/loginscreen.go`, `internal/ui/kit.go`, `internal/ui/kit_test.go`, `internal/ui/ui_test.go` (append-only).
- Changes: move Argon2 password verification/login off Bubble Tea update loop via `tea.Cmd` async message; add password `CharLimit` and disable submit while pending; add per-session/per-account login backoff hook (shared with WP-10 policy); honor `Panel.Width` (wrap/pad content, clamp to terminal width); wrap/clamp overlay content to terminal width/height (`Overlay` no overflow); tests for width/wrap/login pending.
- Conflict: `ui_test.go` shared with WP-07/WP-20; merge after WP-07. Do not change auth API without WP-10.
- Acceptance/tests: `go test ./internal/ui -count=1`; unit test `Panel{Width:20}` wraps; `Overlay` never exceeds bg width; login submit returns command and pending state.
- Risk/rollback: minor visual diffs may affect expect smokes; run smoke after merge or update WP-21; revert commit.

### Phase 3 — Auth & storage atomicity

**WP-09 · Storage atomicity, validation & ordering** — Size L · Deps: WP-06 (only if replay tests need), owner OA-6 · Branch `remediation/wp-09-storage-atomic`
- Owns: `internal/storage/storage.go` (interface changes), `internal/storage/document.go`, `internal/storage/world.go`, `internal/storage/postgres.go`, `internal/storage/storage_test.go`, `internal/storage/world_test.go`.
- Changes: eliminate check-then-upsert TOCTOU with conditional SQL/unique constraints/transactions + `SELECT ... FOR UPDATE` (CreateAccount insert `ON CONFLICT` / unique credential index, RenameAccount, AttachCredential, SetPasswordHash, AckPassword); add single atomic `SetPassword(ctx, name, hash, acked)` (or equivalent) and update interface docs; `ListUnverifiedBefore` compare `TIMESTAMPTZ` properly (`(doc->>'created_at')::timestamptz < $1` or typed column), bound/limit scan; `SetPassword` double-hash/non-atomic fix; `retry` handles `attempts <= 0` (return explicit error, no nil pool panic) in shared helper/postgres/doc `connect*`; `PutNarrDoc` tip commit atomic (`INSERT ... SELECT COALESCE(MAX(rev),0)+1` with retry on unique conflict, or transaction+row lock); `ListObjects` add `ORDER BY id`/`created_at,id`; validate `CreateWorld` dims within clamp bounds and `UpsertObject` kinds/radius/JSONB sizes/valid JSON; dedupe connect/migrate bootstrap where safe (or leave to WP-22).
- Conflict: interface changes are hot — notify WP-10/WP-22; keep method names compatible or update callers in same WP. Do not rewrite migration tooling beyond additive constraints/indexes.
- Acceptance/tests: concurrency test (parallel create/rename/attach/set-password) against fake/real store returns one winner and no lost updates; `SetPassword` fails/succeeds atomically (hash+acked together); unverified list respects timezone/limits; `PutNarrDoc` concurrent calls produce monotonic unique revs; `ListObjects` deterministic; zero attempts returns error not panic. Real DB tests run with `STORAGE_INTEGRATION=1`.
- Risk/rollback: additive indexes/constraints may fail if existing duplicate rows exist (pre-check query/report; owner OA-6); revert code, constraints may need manual drop (document in WP notes).

**WP-10 · Auth core correctness & guest isolation** — Size M · Deps: WP-09 interface, WP-07 UI expectations · Branch `remediation/wp-10-auth-core`
- Owns: `internal/auth/accounts.go`, `internal/auth/auth.go`, `internal/auth/auth_test.go`, `internal/auth/accounts_test.go`, `internal/server/ssh/server.go`.
- Changes: replace `math/rand/v2` password/name generation with `crypto/rand` (rejection sampling / `crypto/rand.Int`), lock `Verified` path (`a.mu`), add password policy (min length/entropy for user-set passwords), add login throttling/lockout (per account+source fingerprint/session; configurable, constant-time errors preventing user enumeration where feasible); `SetPassword` uses WP-09 atomic API + single hash; remove stale legacy subsystem (`GuestProvider`, `JSONUserStore`, `StoreProvider`, `Provider`/`Identify` duplicate) keeping only shared `User`/`Identity`/`Fingerprint` types in a slim `types.go` or `auth.go`; add `Identity.IsGuest`/guest session key; keyless guests get unique per-session identity (`guest:<random>` fingerprint or session id passed to `GameScreen.Join`) instead of shared `""` Player slot; keyed credentials still accept any key by possession policy; set login/verify context timeouts instead of `context.Background()`.
- Conflict: `ssh/server.go` also touched by WP-07 via UI API; merge WP-09 then WP-10. UI sentinel checks in WP-07 consume `IsGuest` (small follow-up hunk if needed).
- Acceptance/tests: concurrent `Verified`/identify test under `-race`; two keyless SSH sessions get distinct players; generated password has full entropy and no math/rand import; brute-force test hits throttle; legacy auth tests removed/rewritten; `go test -race ./internal/auth ./internal/server/ssh -count=1`.
- Risk/rollback: throttling can lock local owner out during tests; make limits configurable/env and reset on success; revert commit.

### Phase 4 — Game correctness & concurrency

**WP-11 · Locking, I/O discipline, Broadcast & narr concurrency** — Size L · Deps: WP-05/WP-06/WP-09 · Branch `remediation/wp-11-game-locking`
- Owns: `internal/game/game.go`, `internal/game/tools.go`, `internal/game/events.go`, `internal/game/talk.go`, `internal/game/town.go` (narr attach only), tests `events_test.go`, `talk_test.go`, new `concurrency_test.go`.
- Changes: move DB/store I/O (`wstore.UpsertObject/DeleteObject`, narr reads/writes, storage calls) out from under `playersMu` using snapshot → unlock → I/O → relock/revalidate or actor/serialized command pattern, with bounded `context.WithTimeout` (no `context.Background()` in request paths); fix `Broadcast` to copy session slice under `RLock` then write outside lock; fix `regenWorld` unlocked read race on `ww/wh` (lock before read) and ensure resize/fight invalidation clears/ends invalid fights; fix `AttachNarrStore`/narr access race (guard with mutex or attach before serving; locked read/write); keep `gmNote`/state mutations under lock; avoid lock recursion.
- Conflict: heavy hot-file overlap; schedule **after** WP-06 and before WP-12/13/15/16. Use new helper methods rather than moving unrelated code; note WP-15 edits `events.go`/`gm.go` after.
- Acceptance/tests: race test spins concurrent Move/Interact/Command/PlaceObject/RemoveObject/Talk with fake slow store and `-race`, assertions no deadlock/panic; test Broadcast blocked writer doesn't block Attach/Detach; test context cancellation returns promptly; `go test -race ./internal/game -count=1` (all game tests).
- Risk/rollback: largest concurrency change; split into two commits (I/O off-lock; Broadcast/narr/regen) for easier revert; preserve behavior via existing tests.

**WP-12 · Player state safety, session lifecycle & combat rewards** — Size M · Deps: WP-05, WP-11 · Branch `remediation/wp-12-player-safety`
- Owns: `internal/game/player.go`, `internal/game/combat.go`, tests `player_test.go`, `combat_test.go` (new), `town_test.go` (append-only).
- Changes: `copyPlayer` deep-copies `quests`, `townRef`, `Inventory`; `Result` returns copies of `Fight`/`Talk`/`Stay`/`Shop` (no live pointers); `Leave`/`reapStale` delete from `talks`, `stays`, `stayOffers`, `storeOf`, `fights`, and clear player references; fix shared Enemy fight double-reward/duplication (per-player damage/participation or lock enemy HP/reward to single kill; no repeat coin/XP/quest credit for same kill); clamp/validate `Move`/`Interact` deltas (only -1/0/1; reject huge/zero or cap), bound `use`/`buy` args; ensure respawn/Leave clean all overlays/townRef; persist/sync `lastSeen` only under lock.
- Conflict: `combat.go` touched by WP-05/WP-14; `player.go` touched by WP-16 (stay/command gating) — merge WP-12 before WP-16, keep hunks separate.
- Acceptance/tests: two players attacking same Enemy receive reward once total; mutating returned `Result.Fight`/`Quest` doesn't mutate server; `copyPlayer` alias test; Move with delta 100 rejected/capped; Leave/reap removes all map entries (getter tests); `-race` player lifecycle test.
- Risk/rollback: combat reward semantics change; owner should confirm solo-friendly shared-kill rule (OQ-9); revert commit.

**WP-13 · World persistence replay, growth & terrain determinism** — Size M · Deps: WP-06, WP-11 · Branch `remediation/wp-13-world-replay`
- Owns: `internal/game/persist.go`, `internal/game/grow.go`, `internal/game/terrain.go`, `internal/game/world.go`, `internal/game/persist_test.go`, `internal/game/world_test.go`.
- Changes: validate persisted `WW/WH/seed/spawn` before allocation (clamp dims, reject/fallback absurd values; no OOM/panic); replay ordering: reset fights, apply terrain edits after villages/gates or ensure defined order (villages painted before edits bug fixed), preserve negative anchors/terrain edit coordinates (don't `d.X < 0` skip; project into served rect/absorb), ensure replay doesn't leave stale live state; memory-mode growth re-applies authored edits/gates (not only `s.loaded != nil`); fix region recompute disconnect/empty `mainRegion` → guard `Intn(0)` panics; fix diagonal beach terraforming (direction-based band coordinates, include diagonal rules); `landSpawnRing` also carves spawn tile itself; bound/evict terrain chunk cache (LRU/size cap) and make `blurMargin`/`blurKernel` relationship explicit with clamp-safe edge handling; all-water spawn fallback guarantees walkable spawn (carve/fallback) in `pickSpawn`/load path.
- Conflict: `persist.go` touched by WP-06; `world.go` shared helpers may be used by WP-22 DRY; merge after WP-06/WP-11. Do not change `World` JSON contract without UI/smoke updates.
- Acceptance/tests: persisted world with negative edit/anchor round-trips through replay; huge `WW/WH` rejected safely; terrain deterministic across negative coords/chunk seams; growth preserves edits in memory mode and never panics on all-water seed; cache size bounded under many chunks; spawn always walkable; `go test -race ./internal/game -count=1`.
- Risk/rollback: replay order changes may alter existing world visuals (owner note in OQ-10); preserve old rows readability; revert commit.

**WP-14 · Economy & item catalog validation** — Size M · Deps: WP-04, WP-06 · Branch `remediation/wp-14-economy`
- Owns: `internal/game/item.go`, `internal/game/store.go`, `internal/game/tools.go` (`validateVillageData`), `internal/game/combat.go` (drop key only), `internal/game/town.go` (catalog wiring only), tests `store_test.go`/`item_test.go` (new), `tools_test.go` append.
- Changes: per-Server catalog (`worldState`/Server-owned ItemRegistry) instead of package-global mutable `catalog`; remove global leak/never-clear; validate village `data.items`: IDs namespaced + unique, non-empty name, Price in `[0, maxPrice]` (recommend 10,000), Kind in whitelist, Effect in whitelist (`atk:+1..+5`, `def:+1..+5`, potion `hp:+1..+50`, `mana:+1..+50`), Inv non-empty/safe key; reject negative Price (no coin minting), sanitize stats; unify potion inventory key (combat drop uses `spec.Inv`/registry ref, not literal `"potion"`); make `useItem` resolve by pack item ID/inventory name aligned with `PackPotions` (fix local potion unusable/potion index confusion); reject unknown/non-positive purchases safely.
- Conflict: `town.go` catalog hunk overlaps WP-16; merge WP-14 before WP-16. `combat.go` was touched by WP-05/12; only drop-key hunk here.
- Acceptance/tests: buying negative-price item doesn't add coins; malformed village item rejected at tool time and skipped on replay; two servers with different town items don't leak catalog; potions bought/dropped/used consistently for global+local; effect bounds rejection test.
- Risk/rollback: stricter authored-item validation may reject existing rows (log-skip on replay, don't crash boot); owner OQ-8; revert commit.

**WP-15 · Frontier, GM spawn & debug hooks** — Size M · Deps: WP-11, WP-04 · Branch `remediation/wp-15-frontier-gm`
- Owns: `internal/game/frontier.go`, `internal/game/gm.go`, `internal/game/gm_names.go`, `internal/game/events.go` (spawn occupancy/gates only), `internal/game/debug.go`, new `internal/game/frontier_test.go`.
- Changes: enforce `settleCap` for late/absorbed chunks (`bumpSettled` currently returns for unexplored; define ledger rules so cap blocks spawn and GM respects it); `GMFrontierSpot`/`frontierSpots`/`SpawnEnemyGroup`/`GMRaiseVillage` check occupancy (enemies, NPCs, players, town gates/doors) and never spawn on player/gate; fix `gm_names` time-based nondeterminism and `fmt.Sprintf` JSON construction (use `json.Marshal`, deterministic seeded pool or counter); debug hooks full reset/invalidation or clearly test-only safe snapshots (no live pointers from `DebugTown`, reset fights/stores/talks when flattening, note in doc comment); ensure GM spawn/raise errors actionable and capped.
- Conflict: `events.go`/`gm.go` touched by WP-04/06/11/17; merge after WP-11/14. Harness `gm.go` Observe/Drain API is changed in WP-17 — coordinate signatures; leave `DrainGMEvents` compatible until WP-17.
- Acceptance/tests: spawn at/over cap rejected or deferred as defined; frontier spot never returns occupied/player/gate tile; deterministic payload/name under fixed seed or injected clock/rng; debug flatten resets fights/stores/talks; `go test -race ./internal/game -count=1`.
- Risk/rollback: frontier behavior changes GM cadence/smoke enemy counts; adjust smoke expectations in WP-21; revert commit.

**WP-16 · Towns, stays, talk & quests correctness** — Size L · Deps: WP-12, WP-14, WP-06 · Branch `remediation/wp-16-towns-stays-talk`
- Owns: `internal/game/town.go`, `internal/game/stay.go`, `internal/game/talk.go`, `internal/game/player.go` (stay/command gating hunks only), `internal/game/town_test.go`, `stay_test.go`, `talk_test.go`.
- Changes: `townVersion` collision-safe (monotonic version not `base+n` arithmetic collisions; include roster/state hash or counter); cap town roster/NPC count (recommend ≤32, validate unique names, coordinates in-bounds) and resolve entry/door overlap (no NPC on entry/exit/doors; push off or reject); town removal/refresh clears `stores`, `talks`, `stays`, `stayOffers` for that town (not just stores); stay accept uses server/offer cost (not global const blindly), deletes offer atomically, rejects stale/mismatched offer/town, requires coin deduction once (no double accept), gating holes: sleeping/offer/active stay blocks buy/use/close/attack/interact as appropriate; `openTalk` seed-on-read error must not overwrite/ clobber GM narration (only seed on clear not-found, serialize/handle write errors; avoid seeding authored line over existing tip on transient DB error); validate quest spec (count 1..20, rewards 0..500 or bounded, target/objective whitelist/required, truncate text, no negative rewards/unbounded growth; one active per title; no duplicate grants/XP/coin exploits).
- Conflict: `town.go` touched by WP-05/11/14; `player.go` touched by WP-12; merge **after** WP-14 so unique catalog/town changes rebase cleanly. Keep hunks narrow.
- Acceptance/tests: two towns with same dims/player counts get distinct versions; oversized roster clamped/rejected; village removal drops all references; stay accept twice charges once, insufficient/stale offer rejected; staying blocks shop/buy/use paths; talk seed failure preserves existing narration (fake narr store errors); negative/huge quest rewards rejected/clamped; `-race` town/stay/talk tests.
- Risk/rollback: quest bounds may alter existing authored content; replay clamps/ignores invalid; owner OQ-11; revert commit.

### Phase 5 — Harness

**WP-17 · Harness loop/client resilience & event durability** — Size M · Deps: WP-04, WP-14? no, WP-15 (`gm.go` API) · Branch `remediation/wp-17-harness-resilience`
- Owns: `internal/harness/loop.go`, `internal/harness/client.go`, `internal/harness/config.go` (validation/stage typing only; config file in WP-18), `internal/harness/loop_test.go`, `client_test.go`, `integration_test.go`, `internal/game/gm.go` (event ring/Observe ack API only), `tests/harness_mock/main.go` if contract changes.
- Changes: do not lose events on model failure — drain only after successful turn, or add `Observe`/`Peek` + `Ack`/`Commit`/re-queue buffer in harness (bounded/durable enough; bump ring cap/keep pending); tools-ignored empty `tool_calls` path falls back to `parseActions` (currently only error path falls back); interpreter model defaults to `cfg.Model` when only `InterpreterBaseURL` set; `parseToolCalls` must not let JSON args override `Type` (set Type after unmarshal from tool name); remove or implement dead `lastActions` guard; add HTTP retries/backoff (bounded), per-turn usage/cost budget/caps, response-size limit (`io.LimitReader`/MaxBytes), request context timeout; `Temperature` pointer/`omitempty` fix so 0 is sent; separate API key per persona/interpreter host (fields + env); replace brittle `stage == "interpreter turn"` string compare with typed client/stage enum/flag; redact/omit full base_url in logs (log host or sanitized URL); escape/quote player/town/event text in LLM prompt to reduce prompt injection.
- Conflict: `gm.go` also touched by WP-15; merge after WP-15 and keep Observe/Drain API backwards-compatible or update callers/tests in same WP. `config.go` struct fields extended; WP-18 updates YAML/env/docs.
- Acceptance/tests: failing model turn leaves events pending and next successful turn sees them; interpreter returns empty tool_calls with text → fallback actions parsed; only base URL set → interpreter uses persona model; args with `{"type":"hack"}` keep tool name Type; temperature 0 appears in serialized request; oversized/error responses bounded; retry budget/timeouts tested with httptest mock; prompt injection string appears quoted/escaped in prompt; `go test -race ./internal/harness -count=1`.
- Risk/rollback: harness contract changes touch mock CI; keep legacy single-stage mode working; revert commit.

**WP-18 · Harness config & verb-card schema alignment** — Size S · Deps: WP-17, WP-07? no · Branch `remediation/wp-18-harness-config`
- Owns: `configs/harness.yaml`, `configs/gm_tools.json`, `internal/harness/config.go` (env keys only if not in WP-17), new `internal/harness/config_test.go`.
- Changes: update stale comments (system_prompt is used; remove skeleton wording), add missing fields with safe defaults (`interpreter_base_url`, `interpreter_model`, `cooldown`, `tools_path`, `enabled`, timeout/temperature/max_tokens documented), document `HARNESS_API_KEY` / `HARNESS_INTERPRETER_API_KEY` env path (no real secrets committed) and compose env wiring notes; validation ordering: validate env overrides before/after required checks consistently, validate `Enabled` + `Model` requirement, numeric bounds; `gm_tools.json`: add real JSON-schema bounds (`minimum`/`maximum`/`maxLength`/`minLength`, required) matching game rails (count 1..4, level 1..3, name ≤32, text ≤200) and align descriptions.
- Conflict: `configs/harness.yaml` hot for compose/docs; WP-17 may land struct first. `main.go` no change unless env key added.
- Acceptance/tests: `LoadConfig` tests cover env override precedence, invalid duration/cooldown/model missing, YAML parses; compare gm_tools schema bounds to game clamps in test if feasible; no secrets in config.
- Risk/rollback: config behavior changes fail fast on invalid config (owner may need to edit local `.env`/yaml); revert commit.

### Phase 6 — Tests & DRY

**WP-19 · Real-DB test isolation & CI-exercised storage gate** — Size M · Deps: WP-09 · Branch `remediation/wp-19-storage-tests`
- Owns: `internal/storage/storage_test.go`, `internal/storage/world_test.go`, new `internal/storage/testutil_test.go`.
- Changes: stop skipping real DB tests in CI (CI job already sets `STORAGE_INTEGRATION=1`; add local make/dev instruction); create isolated schema/database or unique test namespace per test/run (never delete rows by broad `LIKE 'testworld-%'`/shared DSN patterns); always clean up created rows/temp worlds/objects in `t.Cleanup` with fresh bounded context and restore prior active world; avoid destructive cleanup on arbitrary shared DSN (require explicit test DSN/env guard/prefix); add missing cleanup for leaked rows; tests for new atomic methods/constraints.
- Conflict: storage tests updated by WP-09 already; merge after WP-09 and before WP-24 CI gate changes. No production code edits.
- Acceptance/tests: run twice back-to-back on same DB leaves zero leftover test rows/worlds and preserves live active world; `STORAGE_INTEGRATION=1 go test ./internal/storage -count=1`; tests fail fast if `STORAGE_INTEGRATION=1` and DB unreachable.
- Risk/rollback: test-only; ensure DSN guard doesn't block local dev instructions; revert commit.

**WP-20 · Game/UI test quality & determinism** — Size M · Deps: WP-05..WP-16 (fixed behavior), WP-07/WP-08 · Branch `remediation/wp-20-game-ui-tests`
- Owns: `internal/game/tools_test.go`, `town_test.go`, `talk_test.go`, `events_test.go`, `world_test.go`, `persist_test.go`, `internal/ui/ui_test.go`, `internal/ui/kit_test.go`, new deterministic helper `internal/game/testutil_test.go`.
- Changes: replace tautological/vacuous assertions (`tools_test.go:152-153` payload check, `199-222` seed/water skip branches; `town_test.go:138-143`, `148-165`; `talk_test.go:111-116`; `world_test.go:153-160`) with real assertions on persisted rows, state, positions, rewards; remove skip-masking (`tools_test.go:199-206`, `events_test.go:88-106`) by choosing fixed seeds with water or constructing fixtures; replace time-seeded `NewServer()` in tests with deterministic seed helper (fixed `W_SEED`/constructor option) and avoid `t.Skip` on missing terrain; update Browser tests that enshrine bugs (`ui_test.go:238-246` reveal-esc now asserts new safe behavior; shop/verify/stay tests); add regression tests for every new WP behavior; use shared fixtures once WP-22 lands (or introduce helper here).
- Conflict: tests overlap with WP-07/08/09/16; merge after those behavior WPs so tests assert final behavior. No production code unless a test exposes a bug (then stop/report or open follow-up).
- Acceptance/tests: `go test ./internal/game ./internal/ui -count=1` deterministic across repeated runs and different `W_SEED`; no `t.Skip` in default unit run except explicit integration/external gates; `go test -race ./internal/game ./internal/ui -count=1`.
- Risk/rollback: rewritten tests may fail revealing hidden bugs — report rather than weakening; revert test commit if needed.

**WP-21 · E2E/smoke integrity** — Size M · Deps: WP-02 (token), WP-07/08, WP-20 · Branch `remediation/wp-21-smoke-integrity`
- Owns: `tests/smoketest/env.go`, `tests/smokes/suite_test.go`, `tests/smokes/helpers.go`, `tests/smoke/ui_smoke.exp`, `tests/smoke/auth_smoke.exp`, `tests/harness_mock/main.go`.
- Changes: unreachable `GAME_SMOKE_URL` must fail (not `t.Skip` false green) when live mode requested; default in-process standalone allowed for unit CI, but CI live job sets `GAME_SMOKE_LIVE_ONLY=1` and fails on unreachable; add unique run prefix and cleanup of spawned enemies/objects/edits/terrain in `t.Cleanup` (no leak/mutation of shared live world); avoid fixed names/assumptions based on enemy count (`smokeSpawnReflects` delta arithmetic, `smokeDespawn` smallest-HP selection should target the spawned group); expect scripts: replace sleeps with explicit prompt anchors/bounded expect, verify quit marker before `expect eof` (no false-pass `expect eof`), capture actual coordinates/state instead of timing assumptions; send admin token env where HTTP used; update harness mock for new API/token if needed.
- Conflict: expect smoke files also validated by WP-24 smoke workflows; merge before WP-24. Don't loosen assertions to pass; fix timing via wait-for.
- Acceptance/tests: smoke suite run twice against same live stack passes and leaves no `uX:`/`smoke:` objects; live mode with unreachable URL fails loudly; expect smokes fail on broken UI (negative test by forcing timeout locally); `tests/harness_mock` passes CI config.
- Risk/rollback: expect timing can be flaky across terminals; pin stty rows/cols and anchors; revert commit if environment-specific.

**WP-22 · DRY consolidation** — Size M · Deps: WP-09..WP-20 · Branch `remediation/wp-22-dry`
- Owns: `internal/storage/postgres.go`, `internal/storage/document.go` (shared bootstrap/retry helper), `internal/game/persist.go`, `internal/game/tools.go`, `internal/game/world.go` (shared centroid/project/layout helpers), `internal/game/*_test.go` fixtures (cradlehold/supplyhold helpers into `testutil_test.go`), `internal/ui/*.go` (shared screen/overlay boilerplate if safe).
- Changes: extract shared storage connect/retry/migrate scaffold used by Postgres+Document; dedupe test fixtures (Cradlehold x3, Supplyhold x5+, shared fake store/weather helpers) into one test helper; unify `replayContentReared` and `applyObject` paths (one apply function with flags) so they can't diverge; dedupe `gm_names`/`persist` centroid/project/spawn logic; reduce UI duplicated boilerplate/helpers only where behavior-preserving; delete duplicate Dockerfile if any handled in WP-25.
- Conflict: hot game files — merge after all game fixes (WP-13/14/15/16) and before docs; behavior must not change (pure refactor + existing tests/race gate). Keep public API stable.
- Acceptance/tests: full standard gate + `go test -race ./... -count=1`; diff review confirms no behavior change; test count unchanged or higher; fixture helper used across tests.
- Risk/rollback: refactors can hide behavior changes; split by package commits; revert on any regression.

### Phase 7 — Build/CI/docs/hygiene

**WP-23 · Build scripts & Makefile reliability** — Size S · Deps: WP-03 · Branch `remediation/wp-23-build-scripts`
- Owns: `Makefile`, `build/deploy.sh`, `build/install.sh`, `build/cactus.sh`.
- Changes: Makefile `mkdir -p $(BUILD_DIR)` before build, `go test ./... -count=1` (no cache), maybe `test-race`/`test-storage` targets documented; `deploy.sh` verify built vs running image stamp and force-recreate as documented, fail if `/healthz` never succeeds; `install.sh` don't mask brew failures with `|| say` (fail or explicit optional flag), install/verify Go toolchain per README claim; `cactus.sh` PID-file validation (reuse only live process matching cactus command, stale pid cleanup), ping uses `$MODEL`-matching model/port and handles non-JSON/empty response, stop waits/verifies, no accidental unrelated pkill (narrow pattern/owner confirmation).
- Conflict: scripts only; docs mentioning behavior updated in WP-26. No workflow edits.
- Acceptance/tests: `bash -n build/*.sh`; `make build` creates `bin/`; `make test` runs uncached; mock/static checks for deploy stamp logic; cactus start/stop/status manual sanity on host (no model download forced).
- Risk/rollback: install script may now fail on hosts missing brew components (intended honesty); owner can override flag; revert commit.

**WP-24 · CI/CD workflows & dependabot** — Size M · Deps: WP-02, WP-19, WP-21, WP-03 (digests) · Branch `remediation/wp-24-ci`
- Owns: `.github/workflows/*.yml`/`*.yaml`, `.github/dependabot.yml`.
- Changes: pin Go to `go.mod` version (`1.25.x`, `check-latest` false or explicit) instead of `stable`; pin Postgres image digests matching compose; add job `timeout-minutes` and workflow `concurrency` consistently; set `persist-credentials: false` on checkout (unless needed); add `-race` unit job (or race on `./internal/...`), secret-scan job (gitleaks action pinned SHA) / forbid tracked scratch patterns; dedupe duplicated Postgres/docdb service blocks (composite action or a single storage job / reusable workflow); dependabot: fix directories (root for actions/gomod; `/build/gamemaster` and maybe `/build` compose? Docker ecosystem only scans Dockerfiles, so add correct dirs, remove wrong if any), add grouping/schedule; smoke workflows pass `AIMUD_ADMIN_TOKEN` from secrets/env, fail on unreachable live target (via WP-21), upload logs on failure.
- Conflict: workflows are hot; only one WP touches them. Merge after WP-02/WP-19/WP-21 so CI runs new gates. Avoid adding paid runners/secrets automatically — owner OA-8.
- Acceptance/tests: YAML parse (`actionlint` if available / go-based check), GitHub Actions CI run green on branch (unit, race, storage integration, smoke as configured); dependabot config validated schema; no `persist-credentials` true; no broad write permissions.
- Risk/rollback: CI breakage blocks merges; keep `ci.yml` unit job minimal/stable first; revert workflow commit.

**WP-25 · Dead code & stale test docs cleanup** — Size S · Deps: WP-01, WP-22 · Branch `remediation/wp-25-dead-code-docs`
- Owns: deletions `cmd/app/unit_test/`, `unit_test/`, `internal/util/handler.go`, `build/unit_test/`; docs `tests/TESTMAP.md`, `tests/DEBUG_STATE.md`, `build/README.md` (factual corrections only).
- Changes: verify via grep no references/build deps before deleting dead code (owner confirm in OQ-12); update TESTMAP/DEBUG_STATE to match current tests/scripts (remove stale probes/tmp/ret_* references, document real gates); update build/README inaccuracies (duplicate row, Go install path, compose ports/creds/token, deploy behavior). Do not rewrite architecture/user-loop here (WP-26).
- Conflict: docs/test docs could conflict with WP-26 final doc pass; merge WP-25 before WP-26. Deletions are destructive to `go build ./...` if referenced — verify first.
- Acceptance/tests: `go build ./...`, `go vet ./...`, `go test ./... -count=1` after deletions; `grep` references empty; docs links/paths exist.
- Risk/rollback: if any dead-code candidate is referenced or owner wants kept, leave it and note; revert commit restores.

**WP-26 · Final docs refresh (coordinator-owned after code merges)** — Size S · Deps: all WPs · Branch `remediation/wp-26-docs`
- Owns: `docs/architecture.md`, `docs/user-loop.md`, `README.md`, `build/README.md` (final pass), docs links.
- Changes: update architecture to actual auth flow (Accounts/DocumentStore, guest isolation), HTTP API auth/hardening, game systems, harness two-stage/resilience, storage atomicity; update user-loop walkthrough for fixed verify/rename/reveal/keyed/guest flows; README quickstart/env (`AIMUD_ADMIN_TOKEN`, DB credentials, Go version), remove stale claims/skeleton notes; final doc cross-check with `cmd/app/server/main.go` and WPs.
- Conflict: coordinator executes after feature WPs merge (per brief); no feature branch edits to architecture mid-flight. Merge order explicitly last.
- Acceptance/tests: docs-only gate `git diff --check`; manual read-through against code paths; all code/path references resolve; no secrets/examples with real creds.
- Risk/rollback: doc-only; revert commit.

## 4. Shared-file / merge-order table

| Hot file | WPs touching it (merge order) | Rules |
|---|---|---|
| `internal/ui/router.go` | WP-07 | One owner; keep transitions/account injection append-only; WP-08/20 only consume UI exports. |
| `internal/ui/game.go` | WP-04 (sanitize render), WP-07 (wiring), WP-20 (tests only) | WP-04 minimal sanitizer hunk; WP-07 rebase after; no unrelated UI refactors. |
| `internal/ui/newchar.go`, `landing.go` | WP-07 | One owner; guest flag API from WP-10 integrated via minimal follow-up if signature changes. |
| `internal/game/game.go` | WP-11 | Single owner in phase 4; later WPs avoid unless helper needed (stop/report). |
| `internal/game/events.go` | WP-04, WP-06, WP-11, WP-15 | Strict phase order; each WP edits only its named hunks; append missing helpers/tests, no wholesale rewrite. |
| `internal/game/tools.go` | WP-04, WP-06, WP-11, WP-14 | Same; village validation hunk WP-14, lifecycle/anchor WP-06, I/O WP-11, sanitize WP-04. |
| `internal/game/town.go` | WP-05, WP-11, WP-14, WP-16 | WP-05 lock/townRef, WP-11 narr attach, WP-14 catalog, WP-16 rest; rebase before each. |
| `internal/game/combat.go` | WP-05, WP-12, WP-14 | WP-05 lock/nil, WP-12 rewards/copies, WP-14 potion key only. |
| `internal/game/player.go` | WP-12, WP-16 | WP-12 player safety/clamp; WP-16 narrow command/stay gating after. |
| `internal/game/persist.go` | WP-06, WP-13, WP-22 | WP-06 fights/replay clearing; WP-13 replay/growth; WP-22 DRY after. |
| `internal/game/gm.go` | WP-04, WP-15, WP-17 | WP-04 rune-safe announce; WP-15 GM mediation; WP-17 Observe/Ack ring API last. |
| `internal/game/world.go`, `terrain.go`, `grow.go`, `frontier.go` | WP-13, WP-15, WP-22 | WP-13 terrain/replay growth, WP-15 frontier, WP-22 DRY last. |
| `internal/storage/storage.go` (interfaces) | WP-09 | Single interface-changing WP; WP-09 must update all callers/tests in same PR; later WPs consume, never change signatures. |
| `internal/storage/document.go`, `world.go`, `postgres.go` | WP-09, WP-22 | WP-09 atomicity; WP-22 bootstrap DRY only after tests. |
| `internal/auth/*`, `internal/server/ssh/server.go` | WP-10 | One owner; UI uses API, WP-07 lands before WP-10 (coordinate guest flag). |
| `internal/harness/config.go`, `loop.go`, `client.go` | WP-17, WP-18 | WP-17 logic/struct, WP-18 YAML/env/docs and config validation tests; rebase. |
| `configs/harness.yaml` | WP-18, WP-26 docs | Only WP-18 edits config; compose WP-03 adds env vars only, doc WP-26 references. |
| `.github/workflows/*`, `.github/dependabot.yml` | WP-24 | One owner; after WP-02/19/21; no other WP edits workflows. |
| `tests/*` fixtures/helpers (`tests/smokes`, `tests/smoketest`, `internal/*_test.go` helpers) | WP-01 (deletions), WP-19/20/21 (rewrites), WP-22 (dedupe), WP-25 (docs) | Phase 0 delete scratch first; test WPs after behavior fixes; DRY fixtures last; no weakening assertions. |
| `cmd/app/server/main.go` | WP-02 (http config), WP-17/18 (harness env if needed) | Minimal hunks; owner/coordinator review because entrypoint. |
| `build/compose.yaml`, `build/gamemaster/Dockerfile` | WP-03, WP-24 (image digest references), WP-26 docs | WP-03 owns files; WP-24 keeps CI digests synchronized; don't let CI silently revert compose hardening. |

## 5. Proposed subagent swarm map (later step)

Each WP gets its own worktree and branch (`remediation/wp-NN-slug` names in WP headers), one subagent per WP, with a placeholder model selection by coordinator (no subagent model override is set here). Max **4–5 concurrent agents** to limit hot-file conflicts; merge in WP order at each wave boundary. Do not start a dependent WP until its deps are merged and its branch is rebased on `main`. Agents must stop and report on conflicts/decisions rather than fixing out of scope.

| Wave | Agents (worktrees/branches) | Ordering / notes |
|---|---|---|
| 0 | Owner actions OA-1..OA-12 | No code until approvals for deletions, history purge, token model, compose credentials. |
| 1 (Phase 0–1) | Agent A1 `wp-01-hygiene`; A2 `wp-02-http-auth`; A3 `wp-04-input-sanitize`; then A4 `wp-03-compose-hardening` | A1/A2/A4 mostly disjoint; A3 ahead of WP-06/07. Merge A1 → A2/A3 → A4 (A4 needs A1 `.dockerignore`, A2 token env). |
| 2 (Phase 2) | A5 `wp-05-town-lock-safety`; A6 `wp-07-ui-wiring` (parallel); then A7 `wp-06-tool-lifecycle`; then A8 `wp-08-ui-polish` | WP-05 → WP-06; WP-07 independent of game but consumes WP-04; WP-08 after WP-07. |
| 3 (Phase 3) | A9 `wp-09-storage-atomic`; then A10 `wp-10-auth-core` | Interface change first; WP-10 consumes new storage API. |
| 4 (Phase 4) | A11 `wp-11-game-locking`; then A12 `wp-12-player-safety` and A13 `wp-13-world-replay` (parallel, disjoint after WP-11); then A14 `wp-14-economy`; then A15 `wp-15-frontier-gm`; then A16 `wp-16-towns-stays-talk` | Strict game-file sequence: WP-11 → WP-12/13 → WP-14 → WP-15 → WP-16; rebase before each merge (hot `events.go`/`town.go`/`player.go`). |
| 5 (Phase 5) | A17 `wp-17-harness-resilience`; then A18 `wp-18-harness-config` | WP-17 after WP-15 (`gm.go` API); WP-18 after WP-17. |
| 6 (Phase 6) | A19 `wp-19-storage-tests`; A20 `wp-20-game-ui-tests`; A21 `wp-21-smoke-integrity`; then A22 `wp-22-dry` | Tests after behavior WPs; WP-22 after all tests so fixtures stable. |
| 7 (Phase 7) | A23 `wp-23-build-scripts`; A24 `wp-24-ci`; A25 `wp-25-dead-code-docs`; coordinator `wp-26-docs` | WP-24 after WP-19/21; WP-25 before WP-26; WP-26 only after all merges. |

Model note placeholder: coordinator selects model per agent (same default chat model unless stated); no agent sets a model override itself. Each agent receives: this file, its WP id, exact owned files, gate commands, stop-report rules, and “do not commit until owner approves” if pre-approval workflow is chosen (otherwise commit only its WP branch; coordinator merges).

## 6. Owner-action items (cannot be agented)

- **OA-1 · Finish history purge:** rewrite origin `main` to remove `pawssword.txt`, `tests/tmp/ret_acct`, `tests/tmp/ret_pw`, binary/transcripts, or explicitly accept that origin history retains them and treat dev creds as compromised (already rotated locally). Requires GitHub rule/branch protection change or owner force-push; coordinate with any clones/forks/PRs.
- **OA-2 · Approve destructive hygiene deletions:** delete `opencodechats/` (contains local paths/emails), `tests/perf_repro/logs/host_server`, `tests/tmp/`, `tests/smoke/probes/`; archive privately first if desired.
- **OA-3 · Admin API decision:** approve bearer-token env `AIMUD_ADMIN_TOKEN` + loopback bind default; decide token distribution/rotation and whether HTTP tools stay for local operators only or need mTLS/SSH-tunnel. Provide token to compose/CI secrets as needed.
- **OA-4 · Compose credential migration:** changing Postgres env credentials does not update existing `pgdata`/`docdata` volumes; approve either local volume reset (destructive) or `ALTER USER`/password migration, or keep local-only `.env` change with documented reset. Also approve removing published DB ports.
- **OA-5 · DB TLS / image pinning:** decide `sslmode=disable` acceptable only on loopback/dev, or require TLS; approve digest pins for Postgres/base images.
- **OA-6 · Destructive schema/data review:** review WP-09 additive constraints/indexes and WP-03/WP-09 migration steps against real data; run duplicate-row precheck; approve any data cleanup before production use.
- **OA-7 · UX policy decisions:** approve OQ defaults for keyed account naming/class/reveal, guest isolation model, account reaping, password policy/throttle thresholds, shared-kill rewards, quest/town/economy bounds.
- **OA-8 · CI secrets/runner budget:** approve secret-scan job, real-DB CI gate time, any required GitHub secrets, dependabot directories.
- **OA-9 · Credentials rotation if any escape local:** rotate any key/password ever shared outside local dev; confirm no real cloud/API keys exist in history/transcripts.
- **OA-10 · Dead-code approval:** confirm `cmd/app/unit_test`, `unit_test/`, `internal/util/handler.go`, `build/unit_test/` are unused before WP-25 deletes.
- **OA-11 · Manual UX acceptance:** run Studio-like SSH checklist (Section 7) after Phase 2/3/6; approve behavior changes to revealed-password flow and login/verify text.
- **OA-12 · Final doc approval:** coordinator updates `docs/architecture.md`/`user-loop.md` after merges; owner reviews.

## 7. Test strategy

- **Replace vacuous tests (WP-20):** ban tautological assertions (`json.RawMessage(fmt.Sprint(nil)) == nil` style), skip-on-terrain-skips, and tests that only inspect the same expression they just wrote. Assert persisted rows/fakes, player/enemy/quest state deltas, event logs, and replay outcomes. Every bug fix gets a failing-first regression test (nil/deadlock, negative price, stale fight, ANSI injection, etc.).
- **Determinism:** tests use fixed seeds/constructor option (`NewServerWorld`/seed helper) instead of time-seeded `NewServer()` or `W_SEED` environment leaks; no `t.Skip` for absent water/terrain (construct fixtures or pick deterministic seeds). Fuzz/property tests for sanitizer/UTF-8 truncation and terrain chunk seams are welcome (stdlib `testing/fuzz`).
- **Concurrency/race:** mandatory `go test -race` for `internal/game`, `internal/auth`, `internal/storage`, `internal/harness`, `internal/ui` after each phase; dedicated tests: concurrent create/rename/attach/set-password on real store, concurrent tool mutations vs tick/render, Broadcast blocked writer, store/talk/lock ordering, Leave/reap vs tick. Use timeouts/`goleak`-style goroutine checks if already available; avoid flaky sleeps (channel/sync hooks).
- **Real DB/container gate (WP-19/24):** CI `storage-integration` runs against real Postgres service containers with `STORAGE_INTEGRATION=1` and per-test isolated schema/unique prefix; local `build/dev.sh` / `make test-storage` runs the same. Tests fail loudly if DSN unreachable when gate enabled; cleanup never deletes broadly by `LIKE` or shared prefixes.
- **Smoke/e2e (WP-21/24):** stored API smokes run standalone by default in unit CI and live-only in deploy CI; live mode fails (does not skip) on unreachable URL; smokes clean up created objects/names and use unique prefixes; expect smokes anchor on prompts/state rather than sleeps and verify explicit quit/marker before `expect eof`; run smokes twice locally to catch leaks.
- **Studio-like manual checklist (owner/coordinator):**
  1. SSH with a fresh key → wizard name/class/confirm → reveal password → copy/enter → world entry; reconnect → “Play as <name>” recalls same account; login from second key with password steals/attaches correctly; logout/relogin.
  2. Keyless guest connect ×2 simultaneously → distinct players, no shared/overwriting position or inventory; guest conversion/log from guest works or is clearly explained.
  3. Verify overlay: `v` → `c` ack, `p` set password, `n` rename (including typing `c/n/p` in input); Esc behavior never strands account; overlay/stay stays refreshed during idle tick.
  4. Terminal robustness: resize narrow/wide, wide glyph/町, long overlaid text wraps; send/stay/comms logs never show raw escape sequences (inject ESC/OSC in NPC/talk/name/announce test data).
  5. Town flow: enter/exit town, innkeeper offer accept/decline/insufficient/stale, store buy/close with `i` (server session closes), talk advance/quest grant/complete, village removal while inside returns safely.
  6. Combat/economy: fight attack/cast/flee/death/respawn, two clients same enemy no double reward, potion use/drop keys, negative-price/fake-effect village rejected, town roster/overlap capped.
  7. Admin API: no token → 401/503; wrong token → 401; healthz open; token works; announce capped/sanitized; port only loopback; compose has no secret defaults; Docker context excludes `.ssh`/transcripts.
  8. Harness: stop fake/real LLM → events retained; restart → next turn sees them; empty tool_calls falls back; timeout/retry/budget/size caps observable in logs (without full base_url/secrets).

## 8. Non-goals / explicitly deferred

- New gameplay features, classes/abilities, quests expansion, new UI screens, web frontend, or visual redesign.
- Replacing Postgres/docdb document-store architecture or introducing a full ORM/migration framework (only additive SQL/constraints and shared bootstrap helper in scope).
- Changing SSH acceptance-from-any-key policy to an allowlist/invite system; account recovery/email/password-reset UX (owner decision later).
- Full cloud LLM provider support/cost accounting beyond per-turn caps/timeouts/budget enforcement; model quality tuning.
- Full production deployment/TLS/mTLS/secrets-manager integration beyond local compose hardening and token auth.
- Performance optimization beyond bounded caches/response sizes/event retention and eliminating I/O-under-lock; no protocol/API redesign except auth token on HTTP API.
- Rewriting `docs/architecture.md`/`user-loop.md` mid-flight (deferred to WP-26 coordinator after merges).
- Archiving every historical doc/transcript in repo (owner may archive privately in OA-2).

## 9. Open questions (recommended defaults; owner edit)

1. **History purge:** force-push rewritten `main`/temporary branch-protection bypass, or accept history risk? Default: purge before any public exposure; coordinate clones.
2. **Admin API auth:** bearer token env `AIMUD_ADMIN_TOKEN` with loopback bind, or SSH tunnel-only? Default: token required, `/api/*` disabled (503) if unset; bind `127.0.0.1:8081`; compose sets env from `.env`.
3. **Guests:** per-session ephemeral guest identity (`guest:<random>`) vs require key? Default: unique per-session guest, no shared slot; allow later account creation/login.
4. **Keyed wizard flows:** persist chosen name/class by renaming/creating account on commit? Show generated fallback password even for keyed sessions? Default: persist name and class (`Body["class"]`), show password reveal once with optional skip.
5. **Reveal Esc:** after account creation, Esc should re-show reveal or keep account with message, never go back to confirm/orphan. Default: confirm is last editable step; reveal Esc returns to landing with account retained and a prompt to re-verify/set password.
6. **Account reaping:** existing `ListUnverifiedBefore` reaper policy/threshold? Default: 24h TTL only for unacked accounts with no active login/credentials? Confirm or disable until defined.
7. **Password/login policy:** min length/entropy, throttle thresholds, lockout reset. Default: user-set passwords ≥12 chars, Argon2id existing params, per-account backoff 5 failures→30s increasing, configurable env.
8. **Economy bounds:** max price/effect/gear stat limits and item count per village. Default: price 0..10,000, atk/def +1..+5, potion hp 1..50/mana 1..50, ≤32 items/village.
9. **Shared Enemy rewards:** one reward per kill or participation-based? Default: one reward per enemy group kill credited to killer (or split/last-hit documented); no duplication; owner may choose participation model.
10. **Replay visual compatibility:** negative anchors/edits and village-vs-edit order may change layout of existing persisted worlds; default: preserve documented authored intent (edits after gates), warn owner before applying to live world.
11. **Town/stay/quest limits:** max town NPCs 32, quest count 1..20, reward 0..500 coins/xp, stay cost from town/offer; confirm defaults.
12. **Dead code:** confirm deleting `cmd/app/unit_test`, `unit_test/`, `internal/util/handler.go`, `build/unit_test/`; any hidden usage? Default: delete if grep/build clean.
13. **CI/DB gate:** accept CI cost of real Postgres/race jobs and added secret scan; default: yes for `main` and PRs.

## 10. Traceability appendix (audit findings → WPs)

| Audit finding | Covered by |
|---|---|
| 1 Secrets/hygiene (deleted HEAD creds still in history; 19MB binary; opencodechats; tmp/probes; .gitignore gaps; no .dockerignore) | WP-01, OA-1/OA-2/OA-9; `.dockerignore` consumed WP-03; secret scan WP-24; docs/OA-12 |
| 2 Unauth HTTP admin API, hardening, compose hardcoded creds/0.0.0.0/sslmode | WP-02, WP-03, OA-3/4/5; CI token/smoke WP-21/24 |
| 3 Crash/deadlock cluster (village removal townRef nil; TownView↔WorldView recursive lock; fights not cleared on despawn/drop/replay; asymmetric anchors; UpdateObject replay IDs mid-fight) | WP-05, WP-06 |
| 4 Broken UI/account wiring (newGameScreen Accounts; DirectGame route; duplicate ticks; verifyInput dispatch; stay refresh; reveal+Esc; keyed name/class/fallback password; shop `i` session) | WP-07; UI polish WP-08; regression tests WP-20 |
| 5 Auth weaknesses (math/rand passwords; unlocked Verified; throttling/policy; shared guest slot; legacy auth race/panic; double-hash/non-atomic SetPassword) | WP-10, WP-09 (atomic API), WP-07/08 tests; OA-7 |
| 6 Economy exploits (village validation, negative price, arbitrary effects, global catalog leak, potion confusion, drop key) | WP-14; tests WP-20 |
| 7 Injection (HTTP announce bypass cap; names/text only emptiness; raw UI rendering; LLM prompt player names; GMAnnounce byte-slice UTF-8) | WP-04, WP-07 (render sanitize), WP-17 (LLM escaping), WP-15 (quest/talk validation), tests WP-20 |
| 8 Persistence/concurrency (DocumentStore TOCTOU; ListUnverified timestamp/scan; retry<=0; PutNarrDoc non-atomic; ListObjects no ORDER BY; arbitrary dims/JSONB; DB I/O under lock/context.Background; WW/WH unvalidated; negative anchors/edits; villages-before-edits; replay fights; regen read race; resize/fight; Broadcast lock; AttachNarrStore race; copyPlayer aliases; Result live pointers; Leave/reap leaks; shared Enemy rewards; unbounded Move/Interact deltas) | WP-09, WP-11, WP-12, WP-13, WP-06; tests WP-19/20 |
| 9 Harness (drained events lost; empty tool_calls fallback; interpreter model ""; tool args override Type; dead lastActions; retries/usage/budget/size; temperature 0; shared API key; validation ordering; stage string compare; base_url logging) | WP-17, WP-18; mocks/smokes WP-21 |
| 10 Game/frontier/towns/stays/talk (late chunk cap; spawn occupancy; townVersion; roster caps/overlap; removal cleanup; stay cost/delete/stale/gating; talk seed clobber; quest bounds; memory growth edits/gates; region recompute/Intn(0); diagonal beach; landSpawnRing spawn; terrain cache bound; blurMargin/kernel; all-water spawn; gm_names; debug hooks partial reset; shop `i`; Panel Width/overlay wrap; loginscreen sync Argon2/CharLimit; guest sentinel) | WP-13, WP-15, WP-16, WP-07, WP-08, WP-10 (guest flag); tests WP-20 |
| 11 Tests (default-skipped storage; destructive cleanup/shared DSN; row leaks; tautological/vacuous assertions; skipped masking; time-seeded servers; Browser tests enshrine bugs; smoke env false-green skips; expect sleeps/false-pass eof; smoke mutates/leaks; probes/tmp stale; dead code; TESTMAP/DEBUG stale) | WP-19, WP-20, WP-21, WP-01, WP-22, WP-25; OA-10 |
| 12 Build/CI/docs (compose/Dockerfile root/no CA/digests/COPY; duplicate unit_test Dockerfile; deploy/install/cactus; build README; Makefile; CI go-version/postgres tags/timeouts/concurrency/persist-credentials/dependabot/service duplication; architecture/user-loop stale; harness.yaml stale; gm_tools prose bounds) | WP-03, WP-18, WP-23, WP-24, WP-25, WP-26; OA-3/4/5/8/12 |
| 13 DRY (storage bootstrap; test fixtures cradlehold/supplyhold/helpers; UI boilerplate; Dockerfile duplication; CI service blocks; two auth architectures; gmf/persist centroid/project; replay vs applyObject divergence) | WP-22, WP-10, WP-24, WP-25 |
