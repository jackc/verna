# Verna roadmap

The active release pointer, scheduled jobs, deploy hook and deployment
safety fixes are in place. Dedicated systemd readiness and watchdog
flags are [deferred](#optional-systemd-readiness-and-watchdog).
See the [README](README.md) for current usage.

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
is absent before the first successful deployment. Failed switches never
publish the target slot. A link update failure warns on stderr without undoing the
switch. After the first deploy, `app status` reports link drift read-only.
[`StateLock.EnsureActiveReleaseLink`](internal/server/active_release.go)
also repairs missing or incorrect links from the authoritative
`active_slot` in `verna.json` without a redeploy.

#### 2. Scheduled jobs (complete)

[`app timer set/list/run/unset`](README.md#scheduled-jobs) manage one
persistent systemd timer and one oneshot service per job. Verna verifies
the pair before saving configuration and enabling the timer. The service
uses the app sandbox, resource limits and active slot's environment.
Status reports job service drift. Deploy and resource limit changes
refresh missing or outdated services without restarting timers. Deploy
checks all configured executables before slot reuse. Manual runs use the
same service as timed activations. Unset and app deletion stop and remove
both units and clear persistent timestamps and failed-unit state.

- Timer setup and manual runs repair `slots/active` from committed state.
  Deploy repairs it before reusing a slot for apps with jobs. Rollback
  checks the slot against the recorded release after failed deployments.
- The job starts relative to the working directory selected through
  `slots/active` and refuses to run if the slot port changed between
  loading the environment and changing directories.
- Upgrade all clients before adding timers. Apps with timers store
  `active_slot` as an object so older clients cannot discard jobs or
  bypass the slot repair step.
- The [SSH suite](README.md#integration-tests) checks pre-deploy setup,
  missing and stale link repair, invalid schedules, job execution across
  deploy, failed deploy and rollback, resource changes, and cleanup.

##### Scheduled job verification

The full SSH lifecycle passed on a disposable Ubuntu 24.04 VM with
systemd 255 and Caddy 2.11.9. After further timer changes, the focused
Ubuntu suite passed again, including independent job service updates,
missing executables, an interrupted installation, failed-unit cleanup
and deletion failures during timer and on-demand TLS removal. A separate
calendar test confirmed automatic execution and removal. Local tests passed with the race detector and
live Caddy, and `go vet ./...` passed.

#### 3. Deploy hook (complete)

[`app config set --deploy-hook`](README.md#deploy-hook) replaces a
release-relative executable and its literal arguments. Deploy checks the
executable before slot reuse, verifies and installs
`<app>-deploy-hook@.service`, then waits for the target slot's oneshot
after setup and before starting the web service. Failure stops deployment
before the traffic switch. Rollback skips the hook.

- Hooks share the app user, sandbox, resource limits and target environment.
  Deploy and rollback refuse to reuse a slot while a hook is still
  running after a disconnect. See [recovery steps](README.md#deploy-hook).
- With a hook configured, `exec_path` stores the web and hook paths together
  so older clients cannot bypass the hook. Upgrade clients before enabling.

##### Deploy hook verification

The focused SSH lifecycle (`ServerInit` and `OnDemandTLS`) passed on
Ubuntu 24.04 with systemd 255 and Caddy 2.11.9. It covered missing
executables, pending setup, literal arguments, both slots, and preservation
of traffic and TLS on failure. It also checked rollback and deletion
during a running hook, rejected mixed configuration changes, cleanup
retries and app deletion. A separate quiet oneshot ran across an SSH
keepalive interval. Local race tests with live Caddy and `go vet ./...`
passed.

#### 4. Deployment and restart safety (complete)

- [Deploy and rollback](internal/deploy/target.go) stop and disable the
  target if enabling, starting or checking it fails. Both cleanup steps
  run even if one fails. A failed Caddy restoration still leaves the
  potentially live target running.
- Fixed domains serve HTTP 503 until the first healthy release. Init,
  pre-deploy domain changes, sync and switch recovery use the same
  response. First deploy replaces older clients' direct blue proxy before
  reusing the slot. On-demand TLS still waits to create a public route.
- [Environment changes](cmd/verna/env.go) use the same
  [post-restart health check](cmd/verna/restart.go) as configuration
  changes. Failures report recovery steps and preserve the saved values.
  Before the first deployment, environment changes only update state.

Local tests passed with the race detector and `go vet ./...` passed.
A live Caddy test confirmed the initial 503 response, a successful switch
to a listening blue slot and restoration of the 503 response. The new
SSH lifecycle cases still need a run on a disposable Ubuntu host.

## Planned work

For new mutating commands, follow the existing state-locking, revision,
and audit conventions. Keep secrets and raw executable arguments out of
audit records. Document new commands and cover their failure paths.

### Retry brief upstream restarts

Add bounded `lb_try_duration` and `lb_try_interval` values to the
[built-in Caddy proxy presets](internal/caddy/presets.go) and the
[template fallback](internal/caddy/caddy.go). Test a brief connection
refusal during a systemd restart. Preserve custom handle templates and
existing deploy routing behavior.

### Manual release pruning

Successful deploys already prune old releases. Add `verna app prune` using
the existing [retention selection logic](internal/deploy/deploy.go).
Preserve releases referenced by either slot and report the releases
actually removed.

## Deferred or out of scope

### Optional systemd readiness and watchdog

**Defer `--startup-notify` and `--watchdog-sec`.** Apps can opt in with a
[systemd drop-in](README.md#systemd-readiness-and-watchdog) today. Verna
already verifies the combined unit, saves the drop-in and reports drift.
Keep `Type=exec` as the default.

- **Readiness** adds the most value at boot and on automatic restarts.
  With `Type=notify`, the blocking restart waits for `READY=1` before
  Verna starts its HTTP check. Deploy and rollback already gate traffic
  on HTTP health and any TLS permission probes. Systemd's startup timeout
  is separate and can extend the time Verna holds the state lock.
- **Watchdog supervision** can recover a hung app after Verna disconnects.
  It requires a heartbeat tied to actual progress. A timer that keeps
  pinging through a deadlock can hide the failure. A missing heartbeat
  can put an otherwise healthy release into a restart loop.
- **Dedicated flags** would improve discoverability, validation and audit
  visibility. Revisit if repeated use justifies maintaining two ways to
  configure the same directives. Older clients silently discard unknown
  state fields, and a valid drop-in can override generated settings without
  a verifier warning. Resolve both before adding flags. Systemd supports
  a watchdog with `Type=exec`, so the two settings can be independent.

### Other deferred work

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
