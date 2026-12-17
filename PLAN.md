# Verna Roadmap

This is the single plan for Verna. `README.md` documents implemented behavior;
Git history preserves the detailed implementation record.

## Current baseline

As of v0.7.0, the original deployment MVP is complete: server and app
initialization, immutable blue/green releases, health-gated deploy and rollback,
environment management, logs, app status/list/delete, automatic release
retention, setup scripts, and atomic server-state updates over SSH.

The planned systemd hardening work is also complete through resource controls
and user drop-ins. Units are validated before installation and reconciled on
deploy.

The Caddy lifecycle plan is complete: external/package/custom ownership,
package auto-updates, scoped route sync, transactional custom binary
install/upgrade/rollback, build manifests, hosted downloads, update checks, and
concurrency control are implemented.

Structured action auditing is complete. Every mutating server/app operation
writes best-effort paired start/finish records over the root-owned,
reference-counted SSH transport using native journald fields and stable
action/operation IDs. The command and audit lifecycle use separate leases, so
completion remains writable after command cleanup without a second SSH
handshake. Logical actor identity is shared with state revisions and Caddy
receipts; secret-bearing inputs are omitted or fingerprinted. Catchable
interruptions at the hidden environment prompt attempt a canceled completion;
an unmatched start denotes an interrupted client with an unknown outcome.
`server audit` provides allowlisted filters, trusted-root provenance matching,
and JSON/follow output, while journald retention and tamper-resistance remain
host policy.

### On-demand TLS for a dedicated Caddy instance

An app can opt in with `--on-demand-tls-ask /internal/tls-ask` at init
or with `app config set`. The path is stored in `on_demand_tls_ask`.
An empty setting restores fixed-domain routing. Caddy's permission is
instance-wide, so this mode requires one app and one Verna-created HTTP
server with the default listeners. Enabling it checks the running Caddy
version (2.8+) and HTTP permission module.

Until the first healthy deployment the server has no app route or TLS
policy. All names, including the required `--domain` entries, use the
same permission check. A TLS connection policy enables HTTPS and a
protocol matcher leaves plaintext requests to Caddy's redirect. Public
requests for the ask path receive a 404 before the app template runs.

Deploy, rollback, live path or domain changes, and sync repairs verify
each configured domain (2xx) and a random name under `example.invalid`
(403 or 404). Verna switches the route, permission, and policies in one
conditional Caddy update. It compensates for a failed state write before
stopping the target. Sync reports drift and prunes confirmed orphaned
TLS objects together. Deletion requires successful Caddy cleanup.

Dedicated server validation precedes app provisioning. Mixed configuration
changes apply Caddy first so a rejected route cannot leave an unrecorded
systemd change or run a setup script. On-demand state uses `domains.required`
to prevent older clients from rewriting it as fixed-domain routing.

## Remaining work

### 1. Active release pointer

Add a stable path for tooling that must follow the currently deployed release:

```text
/var/lib/verna/apps/<app>/slots/active -> blue|green
```

- Update `slots/active` after a deploy or rollback successfully commits both
  the Caddy route and `verna.json`.
- Treat the link as derived state. Deploy and rollback always rewrite it from
  `active_slot`; they never use it to determine deployment state.
- Repair or create it from `active_slot` when configuring a scheduled job, so
  existing apps do not require a new deploy first.
- Leave it absent before the first successful deployment.
- Document it in the server directory layout and cover deploy, rollback, and
  repair behavior in integration tests.

### 2. Scheduled jobs

Add systemd timers for commands that should always run from the active release.

Command surface:

```text
verna app timer set --name <name> --on-calendar <expr> \
  [--randomized-delay <duration>] -- <exec-path> [args...]
verna app timer list
verna app timer run <name>
verna app timer unset <name>
```

- Store timer definitions per app in `verna.json`: name, calendar expression,
  executable path and arguments, and optional randomized delay.
- Generate a oneshot service and timer for each job. The service uses
  `slots/active` for its working directory, executable, and runtime environment.
- Run jobs as the app user with the app unit's sandbox and resource settings.
  Share unit-generation helpers rather than duplicating the sandbox block.
- Set `Persistent=true`; enabling a timer starts it immediately. A oneshot
  service provides the singleton guarantee for overlapping timer events.
- Validate names, paths, arguments, schedules, and generated units before
  installing them.
- `timer list` reports the configured schedule plus systemd's next and last run
  data. `timer run` provides an immediate test path.
- Warn when enabling a timer before the first deployment; the job cannot
  succeed until `slots/active` and its runtime environment exist.
- `timer unset` disables and removes both units. `app delete` removes every
  timer owned by the app.
- Add unit tests for state and unit generation, plus an integration test that
  runs a job before and after a deploy and observes the corresponding release.

### 3. Deploy hook

Support a health-gated, release-local command for database migrations and
similar deployment work.

- Add app configuration for a hook executable and arguments, stored in
  `verna.json` and exposed through `app config`.
- Generate `<app>-deploy-hook@.service` as a oneshot unit. It runs as the app
  user through `slots/%i`, with the target slot's runtime environment,
  sandboxing, resource limits, and journal logging.
- During deploy, run the hook after the target runtime environment and units
  are ready, but before starting the target app. A non-zero exit aborts the
  deploy while the old slot remains live.
- Do not run the hook during rollback.
- Document that hooks must be idempotent and compatible with both application
  versions during a blue/green transition.
- Test successful and failing hooks, including the guarantee that a failed hook
  leaves traffic and authoritative state on the old slot.

This is separate from the existing setup script: setup scripts provision the
host as root when their content changes; deploy hooks run from every new release
as the app user.

### 4. Optional systemd readiness and watchdog

Allow applications that implement `sd_notify` to opt into systemd-native
readiness:

- Add `app config set --startup-notify=true|false`. Enabled units use
  `Type=notify` and `NotifyAccess=main`; the default remains `Type=exec`.
- Add `--watchdog-sec <duration>`, valid only with startup notification, and
  render `WatchdogSec=`.
- Keep the HTTP health check as the authority for switching traffic.
- Include both settings in config list/get, unit reconciliation, validation,
  documentation, and unit/integration tests.

### 5. Small reliability and maintenance improvements

#### Health-check environment changes

`app env set` and `app env unset` currently restart the active slot without
checking it. After restart, run the same health check used by `app config set`.
The environment setting remains saved if restart or health checking fails, but
the command must return a loud error with remediation and log hints.

#### Retry brief upstream restarts

Add bounded `lb_try_duration` and `lb_try_interval` values to the default Caddy
reverse-proxy presets. This should cover the short connection-refused window
while systemd restarts a crashed app without changing deploy routing semantics.
Verify that custom handle templates remain untouched.

#### Manual release pruning

Successful deploys already prune releases beyond the configured retention
limit. Add `verna app prune` so an operator can apply the same selection logic
without deploying. It must preserve every release referenced by either slot
and report what it removed.

## Suggested order

1. Active release pointer and scheduled jobs.
2. Deploy hook.
3. Readiness notification and watchdog.
4. The independent reliability and maintenance improvements.

The active pointer is a prerequisite for timers. The other groups can be
implemented independently.

## Deferred or out of scope

- Socket activation: the added application contract and handoff complexity do
  not replace health-gated blue/green deployment.
- Full user-supplied systemd units: drop-ins provide the intended escape hatch
  while Verna retains its deployment contract.
- Journald namespaces, path units, and `MemoryDenyWriteExecute=yes` by default:
  revisit only for a concrete use case; the latter is already available via a
  drop-in.
- Building Caddy with xcaddy on production hosts or during upgrade: custom
  builds remain client/CI artifacts uploaded transactionally.
- A Verna-maintained Caddy service, the legacy `server install-caddy` command,
  and a standalone GitHub-release installer: managed modes continue to use the
  official package's `caddy-api.service` and support files.
- Automatic Caddy upgrades during app deploys: Caddy is server-wide and keeps
  an explicit lifecycle.
- Advisory handle-template module checks: Caddy's route API safely rejects an
  invalid handler, while candidate-against-live-config validation remains the
  authoritative custom-build check.
