# Verna roadmap

**Next feature — scheduled jobs.** The active release pointer is in place.
The deploy hook, readiness and watchdog settings, and maintenance work can
proceed independently. The sections below give the suggested implementation
order. See the [README](README.md) for current usage.

## Release status

### Released through v0.8.0

- **Deployment and systemd.** Verna initializes servers and apps, deploys
  immutable releases over SSH, and health-checks blue/green deploys and
  rollbacks. It manages environment variables, setup scripts, validated
  systemd units, resource limits, user drop-ins, logs, app inventory and
  status, deletion, and automatic release retention.
- **Caddy lifecycle and concurrency (v0.7.0).** Verna supports external,
  package, and custom installations, package auto-updates, transactional
  custom binary upgrades and rollback, build manifests, hosted downloads,
  update checks, and scoped route sync. Remote locks and revision checks
  protect [server state](README.md#server-state). Sync uses conditional
  Caddy updates and refuses ambiguous slot changes.
- **[Structured action auditing](README.md#audit-mutating-actions) (v0.8.0).**
  Mutating commands record best-effort start and finish events in journald.
  Events identify the actor and operation and omit or fingerprint sensitive
  inputs. `server audit` supports filters, JSON output, and follow mode.
  Journal retention and tamper resistance remain host policy.

### Implemented on master since v0.8.0

[On-demand TLS for customer domains](README.md#on-demand-tls-for-customer-domains)
is implemented in `11d90f0`. It requires one app on a dedicated Caddy 2.8+
instance with the HTTP permission module and a Verna-created HTTP server
on ports 80 and 443.

- `app init` validates the server before provisioning the app. The first
  healthy deploy activates the HTTPS catch-all. HTTP redirects to HTTPS,
  and the public route blocks the private ask path.
- Deploy, rollback, live path or domain changes, and sync repairs check
  that the app approves every required domain with 2xx and denies a random
  name under `example.invalid` with 403 or 404. The route, permission
  endpoint, and TLS policies switch together in one conditional update.
- Mixed `app config set` changes update Caddy before running setup scripts
  or changing systemd. Sync detects TLS drift and can prune confirmed
  orphaned TLS objects. Deletion requires successful Caddy cleanup.
- **Compatibility.** Upgrade all clients before enabling this mode.
  On-demand apps store `on_demand_tls_ask` and `domains.required`. Verna
  v0.8.0 rejects this state, even for reads. Disabling on-demand TLS
  restores the fixed-domain array and routing.

#### 1. Active release pointer (complete)

[Deploy](internal/deploy/deploy.go) and [rollback](cmd/verna/rollback.go)
atomically publish [`slots/active`](README.md#server-layout) as a relative
link to `blue` or `green` only after `CommitAppSwitch` succeeds. The link
is absent before the first successful deployment. Failed switches leave
it untouched. A link update failure warns on stderr without undoing the
switch. After the first deploy, `app status` reports link drift read-only.
[`StateLock.EnsureActiveReleaseLink`](internal/server/active_release.go)
also repairs missing or incorrect links from the authoritative
`active_slot` in `verna.json` without a redeploy.

### Outstanding verification

Local tests passed with the race detector, including the live Caddy 2.11.7
test using a local issuer. The full SSH lifecycle remains unverified on
Ubuntu. Run [the integration suite](README.md#integration-tests) on a
disposable Ubuntu 24.04 host. Check the active link on first and subsequent
deploys, rollback, failed rollback, and drift reporting. `TestFullLifecycle/OnDemandTLS`
also covers a rejected first deployment, switching slots, rollback, rejected
mixed configuration changes, sync repair, disable/re-enable, and deletion.
Without `VERNA_TEST_SSH_HOST` the suite skips the remote lifecycle.

## Planned work

For new mutating commands, follow the existing state-locking, revision,
and audit conventions. Keep secrets and raw executable arguments out of
audit records. Document new commands and cover their failure paths.

### 2. Scheduled jobs

Run commands from the active release using systemd timers. The proposed
CLI is shown below.

```text
verna app timer set --name <name> --on-calendar <expr> \
  [--randomized-delay <duration>] -- <exec-path> [args...]
verna app timer list
verna app timer run <name>
verna app timer unset <name>
```

- Store each job's name, calendar expression, executable path, arguments,
  and optional randomized delay in the app's state. Validate these inputs
  and the generated units before installation.
- In `timer set`, call `StateLock.EnsureActiveReleaseLink` before enabling
  the timer so existing apps can adopt jobs without redeploying. Test
  repair of both missing and incorrect links.
- Prevent scheduled jobs from running an uncommitted release if the link
  goes stale and a later deploy reuses the inactive slot.
- Generate a oneshot service and timer per job. Resolve the working
  directory, executable, and `.verna/env/runtime.env` through `slots/active`.
  Reuse the app unit's user, sandbox, and resource settings through shared
  [systemd helpers](internal/systemd/systemd.go).
- Set `Persistent=true` and start the timer when enabling it. Keep one
  service instance per job to prevent overlapping timer activations.
  Warn if the first deployment has yet to create the active link and
  runtime environment.
- Show the configured schedule and systemd's next and last run times in
  `timer list`. Use `timer run` to trigger the service immediately.
- Disable and remove both units on `timer unset`. Remove all of the app's
  timers and job services on `app delete`.
- Test state and unit generation. In the integration suite, run a job
  before and after a deploy and verify which release each run used.

### 3. Deploy hook

Run a release-local command for migrations or similar deployment work.
The existing setup script provisions the host as root when its content
changes. The hook runs as the app user on each deploy.

- Store the executable and arguments in `verna.json` and expose them
  through `app config`.
- Generate `<app>-deploy-hook@.service` as a oneshot unit using
  `slots/%i`, the target slot's environment, the app's sandbox and
  resource limits, and journal logging.
- Run the hook after preparing the target environment and units and
  completing any pending setup script, before starting the target app.
  Skip the hook during rollback.
- Document idempotency and compatibility with both releases. Test success
  and failure. A non-zero exit must leave the previous slot serving
  traffic, with its Caddy route, TLS permission endpoint, `active_slot`,
  and active link unchanged.

### 4. Optional systemd readiness and watchdog

- Add `app config set --startup-notify=true|false` for apps that implement
  `sd_notify`. Enabled units use `Type=notify` and `NotifyAccess=main`.
  Keep `Type=exec` as the default.
- Accept `--watchdog-sec <duration>` only with startup notification and
  render `WatchdogSec=`.
- Keep HTTP health checks and any configured TLS permission probes in
  the traffic switch path.
- Cover both settings in config list/get, unit reconciliation, validation,
  documentation, and unit and integration tests.

### 5. Independent reliability and maintenance improvements

#### Check health after environment changes

[`app env set` and `app env unset`](cmd/verna/env.go) save state and restart
the active slot without checking its health. Reuse the post-restart check
from [`app config set`](cmd/verna/config_set.go). Keep the saved settings
on restart or health failure and return an error with recovery and log
instructions. Preserve the existing save-only behavior before first deploy.

#### Retry brief upstream restarts

Add bounded `lb_try_duration` and `lb_try_interval` values to the
[built-in Caddy proxy presets](internal/caddy/presets.go) and the
[template fallback](internal/caddy/caddy.go). Test a brief connection
refusal during a systemd restart. Preserve custom handle templates and
existing deploy routing behavior.

#### Manual release pruning

Successful deploys already prune old releases. Add `verna app prune` using
the existing [retention selection logic](internal/deploy/deploy.go).
Preserve releases referenced by either slot and report the releases
actually removed.

## Deferred or out of scope

- Retain health-checked blue/green deployment. Socket activation would
  add an application contract and handoff complexity.
- Keep Verna-generated systemd units with user drop-ins. Defer full
  user-supplied units, journald namespaces, path units, and enabling
  `MemoryDenyWriteExecute=yes` by default. Apps can opt in via a drop-in.
- Build custom Caddy binaries on the client or in CI. Keep production
  hosts free of xcaddy builds during installation and upgrade.
- Continue using the official package's `caddy-api.service` and support
  files. Leave the legacy `server install-caddy` command retired and
  exclude a Verna-maintained Caddy service and standalone GitHub-release
  installer.
- Keep Caddy upgrades separate from app deploys because they affect
  the whole instance.
- Defer advisory module checks for handle templates. Caddy validates
  submitted routes, and custom builds are checked against the live
  configuration before activation.
