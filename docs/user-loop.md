# The user loop: connect → auth → character → world

How a player goes from a raw TCP connection to sitting in front of the
game. Code references are to the current tree: `internal/server/ssh/server.go`,
`internal/auth/accounts.go`, `internal/ui/`, and `internal/game/`.

## 1. The full path

```
ssh client
   │  tcp :2525 (host publish loopback 127.0.0.1:2525)
   ▼
┌───────────────────────────────────────────────────────────────┐
│ wish server (internal/server/ssh)                             │
│                                                               │
│   two-lane handshake: publickey (possession) │ keyless guest  │
│      │                                        (press-enter)   │
│      ▼                                                        │
│   teaSession(accts, world, s)   ← connect sequence            │
│      │  1. auth.Fingerprint(s.PublicKey())  ("" if no key)    │
│      │  2. accts.Identify(fp)                → auth.Identity  │
│      ▼                                                        │
│   ui.NewRouterWithAccounts(identity, world, accts)            │
│      └── one bubbletea program per session, shared Accounts   │
└───────────────────────────────────────────────────────────────┘
      │
      ▼
┌───────────────────────────────────────────────────────────────┐
│ Screen FSM (internal/ui/router.go)                            │
│                                                               │
│   Landing ──[1] Join World / Play as <name>──▶ authScreen ──▶ GameScreen
│      │                                                        ▲
│      ├──[2] New Character ──▶ charWizard ──▶ [reveal] ────────┤
│      └──[3] Log in / Switch account ──▶ loginScreen ──────────┘
└───────────────────────────────────────────────────────────────┘
```

All entrances end in the playable `GameScreen`:

- **Join World** (guest landing) — the connect flow already minted a unique
  ephemeral per-session guest identity; the auth screen narrates the handshake
  then enters the world as an anonymous body named `guest`.
- **Play as `<name>`** (keyed landing) — an existing key-backed account; the
  auth screen replays the connect narration and enters the world.
- **New Character** — wizard: name → class → confirm. A keyless guest creates
  a named account (`CreateNamed`) and sees its one-time generated password
  reveal. A keyed session renames its handshake account to the chosen name
  (persisted via `RenameAccount`); a fresh keyed account shows its fallback
  generated password reveal once, while an existing keyed account goes straight
  to the world. The selected **class is UI-only today** (not persisted — known
  gap).
- **Log in / Switch account** — name + password for returning accounts; on
  success the connecting machine's SSH key attaches to the account
  (multi-device; if that key belonged to another account it is atomically
  stolen/re-pointed). Synthetic guest keys are never attached.

## 2. Connect sequence — where auth is initialized

`cmd/app/server/main.go`, `internal/server/ssh/server.go`,
`internal/auth/accounts.go`:

1. `main` constructs one shared account service: `auth.NewAccounts(store.Document)`
   backed by the document backend (nil DB → the same API in memory for tests
   and DB-less runs). The SSH compositor and UI router receive that same
   `*auth.Accounts`.
2. The wish server advertises two lanes in one negotiated sequence: any
   **publickey** is accepted (possession IS identity — the fingerprint fronts
   an account on first sighting), and a **keyless** client can pass the
   keyboard-interactive guest gate (the scripts answer the "press enter to
   continue" instruction and "user name" prompt before the landing).
3. For every SSH session, `teaSession` runs the connect sequence:

```go
fp := auth.Fingerprint(s.PublicKey())     // "" if no key was offered
identity, err := accts.Identify(fp)       // guest identity or lookup/mint account
return ui.NewRouterWithAccounts(identity, world, accts), opts
```

`Accounts.Identify` is the canonical sequence:

- `fp == ""` or a synthetic guest key → `NewGuestIdentity()`: a fresh
  per-session guest with fingerprint `guest:<32 hex>`, `User{ID:"guest",
  Name:"guest"}`, and `Identity.IsGuest = true`. Guests are isolated from each
  other and never share a player slot; synthetic keys are never stored.
- Keyed connection: `LookupByCredential("ssh", fp)`; on a miss `AutoAccount`
  mints a callsign (`grim-thistle-91` style) and a 25-char password drawn with
  `crypto/rand` (shell-safe alphabet), storing only the salted Argon2id hash.
  The plaintext appears once as `Identity.NewPassword`.

**Verification is either-or**: possession of a public key is verified by the
handshake itself; an acked/set password is the fallback credential's route to
the same status. `Identity.Verified` is derived from the account's
`PasswordAcked` flag or presence of an SSH credential. A fresh keyed account is
already verified but still surfaces its generated fallback password once during
the wizard (Enter acknowledges it and enters the world; Esc skips the reveal
while keeping the account).

**Password policy and throttling**:

- User-set passwords are at least 12 runes, non-blank, and contain at least 4
  distinct characters (`auth.ValidatePassword`); generated 25-char passwords
  bypass the policy and are hashed with Argon2id (random 16-byte salt).
- `Accounts.Login` applies a shared per-account and per-source/credential
  backoff (defaults: 5 failures → 30s, doubling to 5m, 30m failure window,
  bounded map). Configure via `AIMUD_LOGIN_MAX_FAILURES`,
  `AIMUD_LOGIN_LOCKOUT_BASE`, `AIMUD_LOGIN_LOCKOUT_MAX`, and
  `AIMUD_LOGIN_FAILURE_WINDOW` (Go durations). Unknown account, wrong
  password and blocked attempts all return the same generic
  `ErrInvalidCredentials`; a dummy Argon2id hash keeps missing-account timing
  similar. A successful login clears the failures.
- `SetPassword` validates policy, hashes once, and writes hash + acked=true
  atomically (`DocumentStore.SetPassword`); `AckPassword` atomically marks the
  generated password kept; `RenameAccount` rejects conflicts.
- The old provider/JSON-store stop-gap is gone; there is one `Accounts`
  service and one `Identity` shape.

The SSH server still allows the `none` probe (`NoClientAuth` +
`NoClientAuthCallback` partial success) so keyless clients reach the guest
lane instead of ending the handshake before offering keys.

### The entrances

| Entry | Credential at play |
|---|---|
| Connect with a known key | fingerprint → account; `Play as <name>` recalls it |
| Connect with a new key, then New Character | wizard renames/persists the auto-minted account; fallback password revealed once |
| Join World guest (no key) | per-session `guest:<random>` identity; ephemeral body, no account |
| New Character as guest | `CreateNamed` persists a named account + generated password reveal; no key is stored |
| Log in (name + password) | password; the connecting key attaches on success (stealing it from another account if needed); guest keys are not persisted |

## 3. The screen FSM — how navigation works

`internal/ui/router.go`. One `Router` per SSH session holds the active screen,
the shared `*auth.Accounts`, the `game.PlayerView`, and the player's
`auth.Identity`.

- Screens are plain bubbletea models. **Screens never import each other** — a
  screen asks for a transition by returning a cmd that emits
  `GotoMsg{ID: ScreenX}`. `identitySwapMsg` upgrades session identity (login,
  verify/rename/ack) and can carry a one-shot landing notice.
- The router owns the screen map (`screenFor`) and builds new screens with the
  shared accounts; on every transition it **runs the new screen's `Init()`**
  and returns its cmd (spinner/timer/input cmds are scheduled there).
- `tea.WindowSizeMsg` is stored on the router and replayed into newly created
  screens, so late-built screens render at the right size.
- GameScreen owns one `stateTick` chain (token-keyed); identity swaps cannot
  leave an old tick chain feeding a replaced screen.

Screens today:

| Screen | File | Role |
|---|---|---|
| `Landing` | `landing.go` | ASCII logo, identity header, adaptive menu: guest gets Join World / New Character / Log in; an account gets Play as `<name>` / New Character / Switch account. Unverified accounts show a verify prompt; one-shot notices (e.g. reveal skipped) render above the menu. |
| `authScreen` | `authscreen.go` | Narrates the connect-time handshake steps with a spinner, then enters the game (`GameScreen`). It is presentation of work already done by `teaSession`. |
| `loginScreen` | `loginscreen.go` | Name + password; password input masked, name 32-char/password 128-char limits, Tab/up/down switch fields, Esc back. |
| `charWizard` | `newchar.go` | Name (validated, 3–16 chars starting with a letter, letters/digits/spaces) → class (Warrior/Rogue/Mage) → confirm → reveal for fresh/guest accounts. Esc on reveal skips without deleting the account. |
| `GameScreen` | `game.go` | Playable view: world grid, HUD/stats, event log, overlays (pack, shop, fight, talk, stay, verify), camera viewport. Unverified accounts get a banner and double-Ctrl-C quit guard. |
| `unimplemented` | `unimplemented.go` | Holding screen (no current caller); Esc returns to Landing. |

Key conventions: `ctrl+c` quits from anywhere except the GameScreen's
unverified double-press guard; `q`/`esc` quits on landing; `esc` goes back one
level elsewhere (on login it returns to landing; in-game it closes the active
overlay); direct number keys select menu items.

### Landing and guest/account identity

- Landing menu selection uses the explicit `Identity.IsGuest` flag. A UI helper
  `isGuestIdentity` accepts the flag and also tolerates legacy synthetic test
  identities that look like the old guest sentinel; a real key-backed account
  named `"guest"` is **not** treated as anonymous (it gets the account menu and
  normal verification semantics).
- Guest sessions enter the world under their unique `guest:<random>` fingerprint,
  so two concurrent keyless sessions are distinct players.
- Unverified non-guest accounts see the nudge banner on landing and in-game;
  guest sessions do not (guests have no password account to verify).

### Wizard flows

- **Guest New Character**: confirm → `accts.CreateNamed(name)` persists the
  account with a generated 25-char password → reveal shows it once, `[c]` sends
  an OSC 52 clipboard escape, Enter acks (`AckPassword`) and enters the world,
  Esc calls `skipReveal`: the account remains saved, the one-time password is
  cleared from session state, and the router returns to Landing with a notice to
  join and open verify `[v]` to set/copy a password. Confirm is the last
  editable step, so reveal Esc never re-creates or orphans an account.
- **Keyed New Character**: the chosen name is persisted by renaming the
  handshake account (`RenameAccount`); conflicts return to the name step with an
  error. A fresh keyed account (`NewPassword` present) shows the fallback
  password reveal once with copy/ack/skip; an existing keyed account enters the
  world directly. Class selection is displayed and confirmed but not persisted
  yet (known gap).
- **Login**: submit starts an off-loop `tea.Cmd` so Argon2id never blocks the
  Update loop. While `pending` is true the screen shows "checking..." and
  swallows edits/focus/esc/duplicate enters (Ctrl-C still quits). Failures show a
  generic message and apply both the screen's per-session backoff (5 failures →
  30s, doubling up to 5m, reset on success) and the shared `Accounts` throttle;
  editing clears the stale error. Success swaps identity and lands in
  `GameScreen`.

## 4. The handoff to the game

Every entrance is live:

```
Landing → authScreen ──▶ GameScreen                (guest ephemeral body / Play as keyed account)
Landing → Wizard → [reveal] ──▶ GameScreen         (named account; keyed rename or guest CreateNamed)
Landing → Log in (name+password) ──▶ GameScreen    (returning account, key attached)
```

How the GameScreen is wired:

- **Identity**: `newGameScreen` joins the world with `id.Fingerprint` and
  `id.User.Name`. Keyed accounts use their SSH fingerprint; keyless guests use
  their unique `guest:<random>` key. A guest who creates an account enters the
  world on that session's guest player key; the account itself is recalled by
  name+password (and once a keyed device logs in with it, that key is attached).
- **Interfaces**: `game.PlayerView` (`Join`/`State`/`Move`) plus optional
  `game.CombatView` (`Interact`, `WorldView`, `Resize`, `Command`) — implemented
  by the in-process `*game.Server` today, swappable for a networked client.
- **Movement/state**: arrow keys / wasd / hjkl send cardinal unit deltas; the
  server validates/clamps and returns authoritative state. The world is an
  infinite chunked plane: the served rect starts at a 40×12 default and grows in
  32×32 chunks as players cross it (absolute coords never shift; water blocks).
- **Sync**: `stateTick` polls every 2s via `Command(fp, "noop", 0)` and updates
  player/world plus server-driven overlay snapshots (fight/shop/talk/stay). That
  keepalive prevents the 30s stale reaper from dropping idle-but-connected
  players; reconnect/`Join` is idempotent (session takeover) and reuses the
  body within the reaper window.
- **Overlays**:
  - `i` toggles the pack (Esc/`i` closes); `u`/`m` use the registry-ordered
    potions. While any overlay is open, movement keys don't leak through.
  - Shop: `1`–`4` buy, Esc/Enter close (`Command("close")`), and **`i` closes
    the server-side browse session before opening the pack**. The shop overlay
    unmounts when the server's Result has no shop (step-away/close/death).
  - Fight: `a` attack, `c` cast (3 mana), `f`/Esc flee, `i` opens the pack
    (server state stays authoritative). Two players can attack the same enemy
    group; one kill pays one reward to the killing blow and clears other fights
    on that group.
  - Talk: Enter advances, Esc walks away; a convo's final line may grant a
    bounded quest. Closing a completed quest emits a `"<title> COMPLETE — ..."`
    event; duplicate active/done grants and a full log have distinct messages.
  - Stay: bumping an innkeeper opens an offer (Enter accept, Esc decline);
    accepting charges once and starts staged sleep lines; Esc climbs out without
    healing. The 2s `stateTick` refreshes the stay overlay so stages advance and
    completion clears/heals without a keypress; gating blocks movement/commands
    while an offer/sleep is active.
  - Verify: unverified accounts open `[v]` → chooser `c` ack generated password,
    `p` set own password (≥12 chars policy), `n` rename. Letter shortcuts only
    act in the chooser; while typing in the input step every key goes to the
    text input, Enter saves, Esc cancels. Errors render in the overlay and the
    input is cleared on close/mode switch. A verified/guest identity has no
    verify overlay nudge.
- **Render safety**: game text is sanitized at write/read paths (controls,
  ANSI/OSC escapes rejected/stripped; names/text capped), and the UI also
  sanitizes dynamic strings, logs, panel/overlay content and cell text before
  drawing so legacy/persisted content can't inject terminal sequences.
- **Towns live today**: a village row materializes a nested room entered by
  walking onto its `町` gate (rendered as `#`); inside are innkeeps, storekeeps
  and talkable NPCs, with west-rim exit, room light/fixed grid, and
  co-presence dots for other players in the same town. Other players also block
  the tile they stand on and cannot share an entry tile. This is co-presence,
  not a party/trade/co-op system; outside town the overworld snapshot renders
  only enemies/merchant (other players are not shown). Town removal/refresh
  safely returns inside players to their world anchor and clears overlays.

What is **not** implemented yet (not deferred claims — current gaps):

- Multi-character-per-account and persisted character/gameplay snapshots
  (`docs/characters-proposal.md` is a prior proposal, not authorization).
- Class persistence in the wizard and gameplay effects for classes; live
  `Player` state is in memory keyed by fingerprint/guest key.
- Overworld co-presence, parties, trading, or push-based event sessions (the UI
  polls; `Broadcast` exists for attached sessions).
- Self-serve password reset/account recovery beyond verify-now + login.

The AI game master is **live**: `internal/harness` runs the two-stage
persona → interpreter loop wired in `main` from `configs/harness.yaml` and
`HARNESS_*` env overrides (LM Studio persona on `:1234`, Cactus interpreter on
`:1243` in compose), with event durability, retries/backoff, response/token
budgets, a bounded verb card (`configs/gm_tools.json`), and prompt-injection
escaping. Missing/invalid config or an unreachable model logs and idles — it
never blocks the game; see `architecture.md` for the full contract.

## 5. How this loop is tested

Authoritative map: `tests/TESTMAP.md`. Highlights for this flow:

- **UI/unit (`internal/ui/ui_test.go`, `kit_test.go`)**: router landing/wizard/
  reveal/Esc, route-A auth narration → GameScreen, keyed wizard/reveal/guest
  identity, movement/inventory/camera/town door/store overlays, single tick
  chain + identity swap, verify shortcuts/shared-account persistence,
  stateTick stay refresh, shop `i` closing the server session, render
  sanitization, window-size debounce, modal key dispatch, verify errors/quit
  guard, async login pending/errors/backoff/char limits, panel/overlay width
  wrapping and ANSI/control-cell sanitization. Models are driven directly with
  real in-process game servers and fixed seeds; timers are substituted rather
  than slept.
- **Auth (`internal/auth/auth_test.go`, `accounts_test.go`)**: fingerprint
  derivation, guest identity uniqueness/concurrency, auto-account minting
  (crypto-random passwords/names), identify/login/verify/rename/set-password/
  ack flows, password policy, throttle backoff/env config/bounded memory,
  concurrent verified identify/login, single-hash atomic SetPassword, key-steal
  on login, guest keys never attached.
- **Game (`internal/game/*_test.go`)**: see TESTMAP for player safety, combat
  rewards, town/talk/stay/store/item rules, locking/concurrency/race tests,
  world generation/growth/replay, sanitization, frontier/GM, storage-facing
  fakes.
- **Stored API smokes (`tests/smokes`, `tests/smoketest`)**: `TestSmokeSuite`
  runs standalone in-process (pinned seed, memory state, fixed test token) or
  live against `GAME_SMOKE_URL=http://127.0.0.1:8081` with
  `AIMUD_ADMIN_TOKEN` and `GAME_SMOKE_LIVE_ONLY=1` (live mode fails loudly on
  unreachable/missing token; never silently skips). Scenarios use a unique
  `smk<hex>:` run prefix, `t.Cleanup` despawn/remove helpers, and a final
  no-residue check.
- **Live SSH smokes (`tests/smoke/ui_smoke.exp`, `auth_smoke.exp`)**: run
  against a running server on `127.0.0.1:2525` with expect, prompt anchors (no
  sleeps), unique names, and a clean SSH close marker + exit-status check before
  `eof` (no false-pass). `ui_smoke` covers guest Join World → auth → game
  movement/inventory and wizard invalid-name/class/reveal; `auth_smoke` covers
  guest create/capture password → login, real key auto-account recall, and
  password-login fingerprint steal + next keyed recall.
