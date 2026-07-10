# Systemd Integration Improvements

Plan for hardening Verna's systemd usage and deepening the integration (timers,
drop-ins, readiness notification, deploy hooks). Follows on from the completed
phases in PLAN.md.

## Context

The current per-app template unit (`internal/systemd/systemd.go`) is a solid
baseline (`NoNewPrivileges`, `PrivateTmp`, `ProtectSystem=strict`,
`ProtectHome`) but leaves substantial headroom: verna targets compiled Go/Rust
binaries that bind a single high TCP port as a dedicated non-root user, so the
default sandbox can be aggressive. There are also a few correctness issues in
how the unit is generated, and several systemd features (timers, drop-ins,
sd_notify) that fit verna's model naturally.

**Decided against (see "Rejected / deferred" at the bottom):** socket
activation, full user-supplied unit templates, journald log namespaces.

---

## Phase 1: Unit template hardening ✅ (completed 2026-07-10)

Replace the template in `internal/systemd/systemd.go` with:

```ini
[Unit]
Description={{.AppName}} (%i)
After=network.target
StartLimitIntervalSec=0

[Service]
Type=exec
User={{.User}}
Group={{.Group}}
WorkingDirectory={{.RootDir}}/apps/{{.AppName}}/slots/%i
EnvironmentFile={{.RootDir}}/apps/{{.AppName}}/slots/%i/.verna/env/runtime.env
ExecStart={{.RootDir}}/apps/{{.AppName}}/slots/%i/{{.ExecPath}}{{.ExecArgsSuffix}}
Environment=VERNA_APP={{.AppName}}
Environment=VERNA_SLOT=%i
Restart=always
RestartSec=2
TimeoutStopSec=30
SyslogIdentifier={{.AppName}}-%i

# Resources
LimitNOFILE=65536
TasksMax=4096

# Sandboxing
NoNewPrivileges=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectSystem=strict
ProtectHome=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
ProtectProc=invisible
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
RemoveIPC=yes
CapabilityBoundingSet=
SystemCallFilter=@system-service
SystemCallErrorNumber=EPERM
SystemCallArchitectures=native
UMask=0077
ReadWritePaths={{.RootDir}}/apps/{{.AppName}}/shared

[Install]
WantedBy=multi-user.target
```

Rationale for the notable changes:

- **`Type=exec`** (was `simple`) — `simple` marks the unit started before
  `exec()` runs, so a missing/non-executable binary only surfaces as a
  health-check timeout. With `exec`, `systemctl restart` fails immediately
  with the real error.
- **`EnvironmentFile=` without the `-` prefix** — verna always writes
  `runtime.env` before starting a unit; a missing file means the app would run
  without `PORT`. Fail loudly instead of silently.
- **`StartLimitIntervalSec=0`** — with `Restart=always` + `RestartSec=2`, the
  default start limit (5 starts / 10 s) puts a crash-looping app into
  permanent `failed` state after ~10 seconds. A production web app's
  supervisor should never give up. (Optional later: `RestartSteps=` /
  `RestartMaxDelaySec=` backoff, systemd ≥ 254.)
- **`TimeoutStopSec=30`** — the app contract requires SIGTERM handling; the
  default 90 s wait before SIGKILL just slows stuck deploys.
- **`SyslogIdentifier={{.AppName}}-%i`** — otherwise the journal identifier is
  the executable basename (often something generic like `server`).
- **`LimitNOFILE=65536`** — Go raises its soft fd limit automatically
  (≥ 1.19); Rust and others don't, and 1024 is a production landmine.
- **`CapabilityBoundingSet=` (empty) + `SystemCallFilter=@system-service`** —
  the app binds a high port as a non-root user and needs no capabilities.
  These are the two biggest wins on `systemd-analyze security`.

Deliberately **excluded** (users can add via drop-in, Phase 4):

- `MemoryDenyWriteExecute=yes` — fine for Go/Rust, breaks JIT runtimes.
- `IPAddressAllow=`/`IPAddressDeny=` — too app-dependent.

Tasks:
- [x] Update template and `UnitConfig` as needed (`UnitConfig` needed no
      changes)
- [x] Update `internal/systemd/systemd_test.go` expectations (including the
      PLAN.md test note that asserted the `EnvironmentFile=-` prefix — now
      asserts its absence)
- [x] Update the unit sample in PLAN.md / README.md (README has no unit
      sample; PLAN.md updated)
- [x] Integration test: deployed unit starts and passes health check under the
      new sandbox (existing `DeployFirst` health check); new
      `SystemdSecurityScore` subtest asserts
      `systemd-analyze security <app>@blue.service` exposure < 3.0 "OK".
      Written but not yet run against a real server.

## Phase 2: Unit generation correctness ✅ (completed 2026-07-10)

Fixes for how the unit file is built and applied:

- [x] **Escape `ExecArgs` and `ExecPath` for systemd.** Currently args are
      joined with spaces, unquoted and unescaped: spaces split args, `%` is
      interpreted as a specifier (`%i` expands to the slot name!), and a
      newline could inject unit directives into a root-owned file. Quote each
      arg (`"..."`, escape `\` and `"`), double `%` → `%%`. Apply the same
      escaping to `ExecPath` in `ExecStart=`. (Implemented as
      `UnitConfig.ExecStartValue`; newline/CR/tab additionally become C-style
      escapes, which systemd command lines support inside quoted words. Unit
      files are now also written via stdin streaming instead of a shell
      heredoc, closing the same injection vector at the transport layer.)
- [x] **Validate `--exec-path`** at `app init` / `app config set`: relative
      path, no `..` traversal, no newline. (Server-side existence check
      already happens at deploy.) (`systemd.ValidateExecPath`; rejects all
      control characters.)
- [x] **Reserve the `VERNA_` env prefix** in `app env set`/`unset` (PORT is
      already reserved). `EnvironmentFile=` always overrides `Environment=`
      lines regardless of order, so a user-set `VERNA_SLOT` would silently
      clobber the real value.
- [x] **Verify units before activating them.** After writing the unit file (or
      a drop-in, Phase 4), run `systemd-analyze verify <unit>` server-side
      before `daemon-reload`/restart; abort with the verifier's output on
      failure. (`systemd.VerifyUnit` verifies a copy under a temp dir *before*
      the real unit is written, so a bad unit never reaches
      `/etc/systemd/system`. The copy is written as a concrete
      `<app>@verify.service` instance — loadable by any systemd version, no
      dummy-instance support needed — and its `Exec*=` lines get the `-`
      prefix so verification doesn't fail on the executable not existing
      before the first deploy; syntax and directive values are still fully
      checked.)
- [x] **Health-check after `app config set` restarts.** `config set
      --exec-path/--exec-arg` restarts the *active* slot — the one place a bad
      value causes downtime with no blue/green protection. After the restart,
      run the same health check as deploy; on failure, print a loud error with
      remediation hint (fix the setting or `verna app deploy` a known-good
      release). The unit template is shared by both slots, so deferring the
      restart wouldn't protect the next deploy either — check-and-report is
      the honest behavior. (State is still written on failure — the setting
      *was* applied. Covered by the `ConfigSetBadExecPath` integration test:
      bad exec path → loud failure, setting saved; restore → healthy again.
      Note: `app env set/unset` also restarts the active slot and has no
      health check yet — same treatment is a candidate follow-up.)

New/updated tests: escaping and `ValidateExecPath` unit tests in
`internal/systemd`, `validateEnvKey` unit test in `cmd/verna`, and integration
subtests (CLI rejection of invalid exec paths and reserved env keys;
`ConfigSetBadExecPath` round-trip). Integration tests written but not yet run
against a real server.

## Phase 2.5: Unit reconciliation on deploy (upgrade path for existing apps) ✅ (completed 2026-07-10)

Unit files are currently written once at `app init` and rewritten only by
`app config set --exec-path/--exec-arg`. Without a migration mechanism,
existing apps never receive the Phase 1 template (or any future template
improvement) — new verna releases would only benefit newly-initialized apps.

Approach: treat the unit file as **derived state and reconcile it on every
deploy**, immediately before enabling/restarting the target slot's unit:

- [x] Render the unit from the current template + `AppState`; compare against
      a stored hash of the last-written unit in `verna.json`
      (`unit_content_hash` per app); if different (template changed, or the
      file was never stamped — the pre-upgrade case), rewrite the unit,
      `systemd-analyze verify`, `daemon-reload`, and update the hash
      (deploy step 9; the generate/verify/install/reload sequence is now the
      shared `systemd.InstallTemplateUnit`, used by `app init`, `app config
      set`, and deploy. If the deploy aborts after reconciling, the hash is
      not persisted — the next deploy just rewrites the identical unit again;
      reconciliation is idempotent.)
- [x] `app config set` keeps regenerating immediately, as today (and stamps
      the same hash); `app init` stamps the hash at creation
- [x] `verna status` flags an app whose stored hash doesn't match what the
      current verna version would render ("unit out of date — will update on
      next deploy")

Why deploy-time is the right moment — the upgrade is blue/green-gated:

- The rewritten template first takes effect when the **inactive** slot is
  restarted; the health check gates the traffic switch. A running process is
  unaffected by unit-file changes on disk, so if the new sandbox breaks the
  app, the deploy aborts and the old slot keeps serving under the old
  settings. Template upgrades get the same fail-safe as release upgrades.
- User drop-ins (Phase 4) live in `<app>@.service.d/` and are untouched by
  base-unit rewrites — reconciliation never clobbers user customization
  (a further argument for drop-ins over full user templates).

Caveat to document: after a deploy that upgraded the unit, a subsequent
`rollback` restarts the previous *release* under the *new* unit settings. If
the new sandbox itself is the problem, rollback's health check also fails and
the rollback aborts. Remediation: relax via drop-in, then deploy/rollback.

Alternative considered: an explicit `verna app sync` command. Rejected as the
primary mechanism (users forget to run it; reconcile-on-deploy is idempotent
and self-healing), but the `status` warning above keeps the pending change
visible.

New/updated tests: `TestTemplateUnitHash` in `internal/systemd`; integration
subtest `UnitReconciliation` (drop the stored hash + plant an old-style unit
file, `status` flags it, deploy rewrites the unit and stamps the hash, `status`
clears). Integration tests written but not yet run against a real server.

## Phase 3: Resource limit settings ✅ (completed 2026-07-10)

App-level resource controls, emitted into the unit only when set:

- [x] `app init` / `app config set`: `--memory-max` (→ `MemoryMax=`),
      `--cpu-quota` (→ `CPUQuota=`)
- [x] Store in `AppState` (`memory_max`, `cpu_quota`), pass values through
      verbatim (systemd validates via Phase 2's `systemd-analyze verify`;
      client-side, `systemd.ValidateResourceValue` rejects only control
      characters — the directive-injection vector. `%` is deliberately *not*
      escaped: systemd does no specifier expansion on cgroup directives, so
      `150%`/`80%` must pass through literally)
- [x] Changing them regenerates the unit + restarts, same path as
      `--exec-path` (shares the `needSystemdUpdate` path in `config set`,
      including the active-slot health check; setting a value to `""` removes
      the directive)
- [x] Show in `app config list` / `get` (`memory-max`, `cpu-quota` keys)

New/updated tests: `TestGenerateTemplateUnitResourceLimits` and
`TestValidateResourceValue` in `internal/systemd`; integration subtest
`ResourceLimits` (set limits, observe `MemoryMax`/`CPUQuotaPerSecUSec` in
effect via `systemctl show`, config get round-trip, clear limits, observe
`infinity`, app stays healthy). Integration suite run against a real server —
all passing.

## Phase 4: User drop-in support ✅ (completed 2026-07-10)

Let users extend/override the unit via a systemd drop-in rather than replacing
the template. Verna's base unit stays authoritative for the deployment
contract (`ExecStart` through the slot symlink, `EnvironmentFile` for `PORT`,
`User=`); users get full flexibility on top — add `WatchdogSec=`, extra
`ReadWritePaths=`, relax `RestrictAddressFamilies=`, clear list settings with
an empty assignment, etc. Verna's future hardening improvements still reach
every app.

- [x] `app config set --systemd-dropin-path <local-file>` reads the file
      locally (same pattern as the Caddy handle template), writes it to
      `/etc/systemd/system/<app>@.service.d/50-verna-user.conf`,
      `daemon-reload`, `systemd-analyze verify`, restart active slot +
      health check (`systemd.InstallUserDropIn`; verification runs *before*
      the drop-in reaches `/etc/systemd/system` — the drop-in copy is written
      as `<app>@.service.d/50-verna-user.conf` under `VerifyUnit`'s temp dir,
      which systemd-analyze prepends to the unit load path, so it applies to
      the verify instance and shadows any already-installed drop-in of the
      same name)
- [x] Store the drop-in content in `verna.json` (per-app,
      `systemd_dropin`) so `status` can detect drift between state and disk,
      and so it survives inspection (`status` prints "Drop-in: out of sync
      with verna.json" on mismatch; `config get systemd-dropin` prints the
      stored content)
- [x] `app config set --systemd-dropin-path ""` removes the drop-in directory
- [x] `app delete` removes `/etc/systemd/system/<app>@.service.d/`
- [x] Document the mechanism and a worked example (e.g. enabling
      `MemoryDenyWriteExecute=yes` for a pure-Go app) (README "Systemd
      drop-in" section)

Implementation notes discovered along the way:

- `systemd-analyze verify` (through at least systemd 255) exits **zero** for
  drop-in parse errors, unknown keys, and invalid directive values — only
  main-unit load failures are fatal. `VerifyUnit` therefore also fails on any
  diagnostic line referencing the temp dir under verification (diagnostics
  always carry a `path:line:` prefix; other units' diagnostics don't match
  the temp path and pass through). This retroactively strengthens the Phase
  2/3 gates too: e.g. `--memory-max banana` previously passed verification.
- The `-` ignore-failure prefix added to `Exec*` lines in the verify copy is
  now prefix-aware (`prefixExecIgnoreFailure`): user drop-ins may already
  carry `-`/`@`/`+`/`!` prefixes (doubling `-` is a parse error) or use an
  empty `ExecStartPre=` as a list reset, which must not get a prefix.
- Base-unit verification (`InstallTemplateUnit`, used by init/config
  set/deploy) now passes the stored drop-in along, so the combination systemd
  will actually load is what gets verified.

New/updated tests: `TestUserDropInPath` and `TestPrefixExecIgnoreFailure` in
`internal/systemd`; integration subtest `SystemdDropIn` (verify gate rejects
an invalid drop-in before it reaches disk; valid drop-in round-trip with
`TasksMax` override observed via `systemctl show`; status drift detection;
unset removes the directory and restores the base value; `app delete` cleans
up the drop-in dir). Integration suite run against a real server — all
passing.

## Phase 5: `slots/active` symlink

Foundation for timers (Phase 6), and useful on its own for humans and other
tooling on the box.

- [ ] Maintain `apps/<app>/slots/active -> <slot dir>` updated at the moment
      traffic switches: deploy step 12 (Caddy switch) and the rollback
      equivalent
- [ ] `verna.json` remains the source of truth; the symlink is derived state.
      `server init`-style repair: deploy/rollback always rewrite it
      (`ln -sfn`), never read it
- [ ] Backfill for pre-existing apps: apps deployed before this phase have no
      `slots/active` until their next deploy/rollback. `timer set` (Phase 6)
      creates it from `active_slot` in `verna.json` if missing, so timers
      don't require a redeploy first
- [ ] Document in the directory-layout section of PLAN.md / README.md

## Phase 6: Scheduled jobs (timer units)

"Cron that runs the currently-deployed release" — the natural next unit type.
Job services resolve through `slots/active`, so they are automatically correct
across deploys and rollbacks. Oneshot semantics give a free singleton
guarantee: a timer never starts a job that is still running.

CLI:

- [ ] `verna app timer set --name <name> --on-calendar <expr>
      [--randomized-delay <sec>] -- <exec-path> [args...]`
      — name validated like app names; exec path relative to the release,
      validated/escaped per Phase 2
- [ ] `verna app timer list` — names, schedules, next/last run
      (`systemctl list-timers`)
- [ ] `verna app timer run <name>` — trigger immediately
      (`systemctl start <app>-<name>.service`), for testing
- [ ] `verna app timer unset <name>` — stop/disable timer, remove both units

Generated units, e.g. `<app>-cleanup.service`:

```ini
[Unit]
Description=myapp cleanup job

[Service]
Type=oneshot
User=/Group=            # same as app
WorkingDirectory={{.RootDir}}/apps/{{.AppName}}/slots/active
EnvironmentFile={{.RootDir}}/apps/{{.AppName}}/slots/active/.verna/env/runtime.env
ExecStart={{.RootDir}}/apps/{{.AppName}}/slots/active/<exec-path> <args>
Environment=VERNA_APP=... 
SyslogIdentifier={{.AppName}}-cleanup
# + the full Phase 1 sandbox block
```

and `<app>-cleanup.timer`:

```ini
[Timer]
OnCalendar=<expr>
Persistent=true          # catch up on runs missed while the server was down
RandomizedDelaySec=<n>   # optional
[Install]
WantedBy=timers.target
```

Tasks:
- [ ] Timer/job unit generation in `internal/systemd` (share the sandbox block
      with the main template)
- [ ] Store timers in `verna.json` under the app:
      `timers: { <name>: { on_calendar, exec_path, exec_args, randomized_delay_sec } }`
- [ ] `timer set` writes both units, `daemon-reload`, `systemd-analyze verify`,
      `systemctl enable --now <timer>`
- [ ] `app delete` stops and removes all timer units for the app
- [ ] Timers require an active deployment to run usefully; a job firing before
      the first deploy fails on the missing `slots/active` — acceptable, but
      `timer set` should warn if the app has never been deployed
- [ ] Integration test: set a timer with a near-future `OnCalendar` (or use
      `timer run`), verify the job executed against the active release and
      logged to the journal

## Phase 7: Readiness notification (`Type=notify`, opt-in)

For apps willing to call `sd_notify(READY=1)` (one line with a library in
Go/Rust), `systemctl restart` blocks until the app declares readiness, so
startup failures surface immediately rather than via health-check polling.
The HTTP health check still owns the traffic-switch decision.

- [ ] `app config set --startup-notify=true|false` → `Type=notify` +
      `NotifyAccess=main` (default remains `Type=exec`)
- [ ] `app config set --watchdog-sec <n>` (requires `--startup-notify`) →
      `WatchdogSec=` — systemd restarts the app if it stops petting the
      watchdog; documents runtime hang detection
- [ ] Document the extended app contract for apps that opt in

## Phase 8: Deploy hook (migrations)

Run a one-off command from the *new* release (e.g. DB migrations) after
unpack, before the app starts and before traffic switches — with the same
environment, sandboxing, and journal logging as the app, rather than a bare
SSH command.

- [ ] `app config set --deploy-hook -- <exec-path> [args...]` (empty to unset),
      stored in `verna.json`
- [ ] Generated template unit `<app>-deploy-hook@.service`: `Type=oneshot`,
      same env/sandbox as the app, `ExecStart` through `slots/%i` (the target
      slot, not `active` — it must run against the new release)
- [ ] Deploy runs it between runtime.env write (step 8) and unit restart
      (step 10): `systemctl start <app>-deploy-hook@<slot>` (oneshot start
      blocks until completion); non-zero exit aborts the deploy — old slot
      stays live
- [ ] Rollback does *not* run the hook (rolling back a release must not re-run
      its migrations); document that hooks must be idempotent/backward-safe,
      as with any blue/green migration strategy

---

## Related improvement (Caddy, not systemd)

Crash-restart continuity without socket activation: during the ~2 s
`Restart=always` window, Caddy currently gets connection-refused. Add
`lb_try_duration` / `lb_try_interval` to the `reverse_proxy` handle in the
default presets (`internal/caddy/presets.go`) so Caddy retries the upstream
for a bounded window and papers over restart blips. Small, independent change.

---

## Rejected / deferred

- **Socket activation** — solves restart continuity (connections queue in the
  kernel backlog during a restart) but not deploy safety: with a single
  process slot there is no health-gated cutover and no instant rollback, and
  building two-instance validation on top of socket handoff (fd store,
  `SO_REUSEPORT`) reimplements blue/green with more exotic machinery. It also
  heaviers the app contract from "read `PORT`" (universal) to `LISTEN_FDS`
  inheritance (nonstandard). The one real benefit — crash-restart continuity —
  is mostly recoverable at the proxy layer (`lb_try_duration`, above).
  Decided against; per-slot socket units could be revisited if a concrete
  need appears.
- **Full user-supplied unit templates** — deferred in favor of drop-ins
  (Phase 4). The unit encodes verna's deployment contract, and the template
  unit is shared by both slots so unit changes are inherently not
  blue/green-deployable; a full template would inherit that invisibly.
  Drop-ins cover approximately all real cases. Revisit only on demand.
- **Journald log namespaces** (`LogNamespace=`) — per-app journal isolation;
  complicates `verna logs` for little gain at this scale.
- **Path units** — no identified use case.
- **`MemoryDenyWriteExecute=yes` by default** — breaks JIT runtimes; available
  via drop-in.

## Sequencing

1. Phases 1–2.5 (hardening + generation fixes + reconciliation) — one release:
   they touch the same file and tests, and shipping the new template without
   the reconciliation path would strand existing apps on the old unit
2. Phase 3 (resource limits) — small, rides on the same regenerate-unit path
3. Phase 4 (drop-ins) — the escape hatch; nice to land close behind Phase 1's
   stricter sandbox
4. Phase 5 + 6 (active symlink + timers) — the biggest user-visible feature
5. Phase 7 (notify) and Phase 8 (deploy hook) — independent, either order

## Testing notes

Unit tests (pure logic):
- systemd arg/path escaping: spaces, quotes, backslashes, `%`, newlines
- Template rendering includes/excludes optional directives (`MemoryMax=`,
  `Type=notify`, `WatchdogSec=`) based on config
- Timer/job/hook unit generation
- `VERNA_` prefix rejection in env commands

Integration tests (real server, extend `integration_test/`):
- Deployed app runs and passes health check under the hardened sandbox;
  `systemd-analyze security` score threshold
- Upgrade path: install an app with the old unit template (no stored hash),
  deploy with the new verna, verify the unit was rewritten and the deploy
  succeeded; verify a deploy whose new unit fails health check leaves the old
  slot serving
- `systemd-analyze verify` gate rejects a syntactically invalid drop-in
- Drop-in round-trip: set, observe directive in effect
  (`systemctl show -p <prop>`), unset, `app delete` cleans up
- Timer: set, `timer run`, verify execution against active release; survives
  a deploy (job uses new release afterward)
- Deploy hook: failing hook aborts deploy with old slot still live
