# Verna

A blue/green deployment tool for compiled web applications managed by systemd and listening behind a Caddy reverse-proxy.

Verna deploys pre-compiled binaries (Go, Rust, C, etc.) to Ubuntu servers using systemd, Caddy, and SSH. No Docker, no buildpacks, no server-side compilation.

Verna was designed for my deployment preferences. If your needs are the same, verna may work for you. Otherwise, verna will likely not be useful to you.

## How it works

Verna manages two **slots** per application (blue and green), each backed by a systemd service instance listening on a fixed local port. At any time, only one slot is live — Caddy reverse-proxies traffic to it. Deploying targets the inactive slot, and Caddy switches over only after a health check passes. The previous slot remains available for instant rollback.

### Deploy sequence

1. Determine the inactive slot and repair any stale `slots/active` symlink
2. Upload the tarball artifact
3. Unpack into an immutable release directory
4. Check the web, deploy hook and scheduled job executables
5. Point the target slot at the release and write its runtime environment and Caddy template
6. Reconcile the systemd units
7. Run the app's setup script if its content changed since its last successful run
8. Run the [deploy hook](#deploy-hook) if configured and wait for it to succeed
9. Restart the target slot's systemd unit
10. Health check the new instance
11. Switch Caddy's upstream to the new slot
12. Atomically persist the new active-slot state
13. Atomically point `slots/active` at the new slot
14. Stop the old slot
15. Prune old releases beyond the retention limit

If the target fails to start or pass its health check, Verna stops and
disables it. The old slot stays live. If the state write after a traffic
switch fails, Verna restores the old route before stopping and disabling
the target. If restoration fails, Verna leaves the target running because
Caddy may still route requests to it.

Verna refreshes the systemd unit before the restart and health check.
This gives unit template upgrades the same blue/green protection as the
release itself. `verna app status` reports pending unit upgrades.

## Installation

Download from Github Releases or install with `go install`:

```sh
go install github.com/jackc/verna/cmd/verna@latest
```

## Configuration

There is no local configuration file. Server connection is specified via CLI flags on every command:

```sh
verna --ssh-host myserver.example.com <command>
```

Global flags:
- `--ssh-host` — server hostname (required)
- `--ssh-user` — SSH user (default: root)
- `--ssh-port` — SSH port (default: 22)
- `--ssh-key-file` — path to SSH private key (optional, also tries SSH agent)
- `--actor` — logical operator identity written to state and audit events
  (defaults to the local OS username)

All global flags support `VERNA_` environment variable equivalents (e.g. `VERNA_SSH_HOST`). The `--app` flag supports `VERNA_APP`.

All app configuration (domains, env vars, health check settings, ports) lives on the server in `/var/lib/verna/verna.json`. Configuration is set via CLI commands like `verna app init` and `verna app config set`.

### Server state

The server state file `/var/lib/verna/verna.json` tracks all app configuration and deployment state. It also records Caddy lifecycle ownership (`external`, `package`, or `custom`), the desired installation, the receipt from the last successful installation, and whether Verna created each Caddy HTTP server.

State files created before Caddy ownership tracking are migrated conservatively: the Caddy installation and any already-referenced HTTP servers are treated as externally managed. Reading status never changes this state.

Port pairs are auto-assigned during `app init`. Environment variables are managed via `verna app env set` and written to each slot's `.verna/env/runtime.env` automatically.

Every state revision records both the local client username and the logical
actor. For interactive use they are normally identical. CI should set a stable
service identity while retaining the runner account separately:

```sh
VERNA_ACTOR=production-release-pipeline \
  verna --ssh-host myserver app --app myapp deploy myapp.tar.gz
```

## Application contract

Your application must:

- **Read the `PORT` environment variable** and listen on it
- **Serve a health check endpoint** (`GET /health` by default) that returns HTTP 200 when ready
- **Handle `SIGTERM`** for graceful shutdown

## Usage

### Initialize the server

This must be the first server operation so Verna has somewhere to persist server-wide ownership and installation receipts:

```sh
verna --ssh-host myserver server init
```

Creates `/var/lib/verna/` and an empty `verna.json` on the server. This is a one-time setup step.

### Provide Caddy

Caddy is required. On a fresh server, have Verna install the official stable
Debian/Ubuntu package after `server init`:

```sh
verna --ssh-host myserver server caddy install --source package
```

Package mode installs the official Cloudsmith stable repository and its
signing key, installs Caddy and `unattended-upgrades`, disables
`caddy.service`, and enables the package-provided `caddy-api.service`. Verna
does not write or replace either Caddy systemd unit.

Automatic package updates are part of package mode's contract. Verna writes
the additive `/etc/apt/apt.conf.d/52verna-caddy` drop-in, enables daily package
list refresh and unattended upgrades, adds
`cloudsmith/caddy/stable:any-version` to the existing allowed origins, and
enables Ubuntu's `apt-daily.timer` and `apt-daily-upgrade.timer`. This turns
the host's unattended-upgrade scheduler on for all origins already allowed by
the administrator or distribution, not only Caddy. The installer checks the
effective `apt-config` output and runs `unattended-upgrade --dry-run --debug`
before recording a successful installation receipt.

An installation without an explicit lifecycle record is `external`. Verna
continues to manage only its own routes through the admin API, but it never
changes that installation's binary, packages, or units. Package installation
therefore refuses if any Caddy binary, process, service, or package already
exists. To adopt an existing official-package layout, first ensure that
`caddy.service` is disabled and stopped, while `caddy-api.service` is active,
executes `/usr/bin/caddy`, and exposes the admin API at
`127.0.0.1:2019`, then run:

```sh
verna --ssh-host myserver server caddy adopt --management package
```

Adoption verifies that `/usr/bin/caddy` belongs to the `caddy` package before
establishing ownership and configuring the same stable repository and update
policy. Other external layouts must be migrated explicitly; importing only a
binary would not preserve their service environment or certificate storage.

To apply the repository's current candidate immediately:

```sh
verna --ssh-host myserver server caddy upgrade
```

For a custom build produced locally or in CI (for example with `xcaddy`), use
binary mode:

```sh
verna --ssh-host myserver server caddy install \
  --source binary --binary ./caddy

# Later, supply every replacement artifact explicitly
verna --ssh-host myserver server caddy upgrade --binary ./caddy-new

# Return to the previously selected retained custom artifact
verna --ssh-host myserver server caddy rollback
```

An optional build manifest makes Verna verify the declared core version and
the exact non-standard module package set before activating a BYO binary:

```json
{
  "caddy_version": "v2.11.3",
  "modules": [
    "github.com/caddy-dns/cloudflare@v0.2.2"
  ]
}
```

```sh
verna --ssh-host myserver server caddy install \
  --source binary --binary ./caddy --manifest-path ./caddy.json
```

Unknown manifest fields, duplicate module packages, unqualified module paths,
and mismatched core or module versions are rejected. A BYO manifest must pin
the core as `vX.Y.Z`; a module without `@version` asserts presence but does
not pin the resolved version.

For publicly registered modules, Verna can instead request a custom artifact
from Caddy's hosted download service:

```json
{
  "caddy_version": "latest",
  "modules": [
    "github.com/caddy-dns/cloudflare@v0.2.2"
  ]
}
```

```sh
verna --ssh-host myserver server caddy install \
  --source download-api --manifest-path ./caddy.json

# Rebuild the stored manifest against the latest Caddy core
verna --ssh-host myserver server caddy upgrade

# Or replace the stored build policy
verna --ssh-host myserver server caddy upgrade \
  --manifest-path ./caddy-new.json
```

Hosted manifests must use `"caddy_version": "latest"`. Module versions may be
omitted or pinned to a semantic version. The client detects the target
server's Linux architecture, streams the response to a private local
temporary file, verifies its ELF architecture, inspects the core and resolved
modules after SSH upload, and then uses the same transactional activation as
binary mode. The exact resolved core, modules, and SHA-256 digest are stored
in the successful installation receipt; the manifest policy is stored as
desired state for later upgrades.

The hosted service is a build service, not an independently signed artifact
repository. SHA-256 protects the subsequent local-to-server transfer and
detects drift, but does not authenticate what the builder produced. The trust
boundary therefore includes `caddyserver.com` and the public plugin sources.
BYO binaries remain the path for private modules, patched forks, Go
`replace` directives, and fully reproducible builds.

Custom mode is layered on the same official package scaffolding and
`caddy-api.service`. Verna applies the package's documented `dpkg-divert` and
`update-alternatives` arrangement, stores artifacts by SHA-256 under
`/usr/local/lib/verna/caddy/<sha256>/caddy`, and always pins the selected
alternative in manual mode. Reinstalling the same artifact does not restart
Caddy. The package and unattended updates continue maintaining support files
and `/usr/bin/caddy.default`; they do not rebuild or replace the selected
custom artifact.

Before an activation, Verna reads the complete live `/config/` through the
admin API and refuses to proceed if any `verna_*` route disagrees with
`verna.json`. It retains the snapshot under
`/usr/local/lib/verna/caddy/snapshots/`, then runs the candidate's `caddy
validate` as the Caddy service user with the running service's environment.
Validation can provision third-party modules and therefore may have
plugin-specific side effects. After restart, the complete configuration
(including administrator-owned routes) and the selected/running digests must
match. Any restart, configuration, digest, or state-receipt failure
automatically reselects the previous binary and reloads the saved snapshot if
needed. If `--resume` cannot bring the admin API up, Verna restores the
snapshot to the autosave path obtained from filtered `caddy environ` output
and retries; the filter emits the path, not the service's other environment
values.

Rollback works for both uploaded and hosted custom artifacts and validates
the retained binary against the current live config before switching.
`server caddy rollback --force` bypasses only that pre-switch validation
failure; snapshot and post-restart recovery checks still run.
Lifecycle operations use a kernel-released remote `flock`, so concurrent
install, adopt, upgrade, or rollback commands fail instead of overlapping.

To return a custom installation to the official package binary while retaining
the diversion for future safe package upgrades:

```sh
verna --ssh-host myserver server caddy install --source package
```

Custom adoption is deliberately narrow. An existing installation must already
use the official package's `caddy-api.service`, the documented
`/usr/bin/caddy.default` diversion, and `update-alternatives`, with the API
healthy at `127.0.0.1:2019`:

```sh
verna --ssh-host myserver server caddy adopt --management custom
```

Verna imports the selected binary into its content-addressed store before
recording ownership. Other custom units or storage layouts remain external
until an administrator migrates them explicitly.

### Inspect Caddy lifecycle status

```sh
verna --ssh-host myserver server caddy status
```

Reports the configured management mode, source and service, the resolved `ExecStart` binary, selected and running versions and SHA-256 digests, non-standard modules, admin API health, local package/update configuration, and drift between desired state, the last successful installation receipt, and the live host. If an older external state has no configured service, Verna attempts read-only discovery from the process listening on the admin endpoint.

Online checks are explicit:

```sh
verna --ssh-host myserver server caddy status --check-update
```

Package mode refreshes the configured apt metadata in an isolated remote
temporary directory, compares the installed package with the stable
repository candidate using Debian's version policy, and removes the temporary
metadata afterward. Custom mode queries the latest release from Caddy's
official upstream repository and explains whether the stored download
manifest can be rebuilt or a new BYO binary is required. External mode reports
the same upstream core version for information only and never claims lifecycle
authority. Plain `status`, `doctor`, app status, deploys, and rollbacks do not
perform these online checks.

### Reconcile Caddy routes

```sh
# Compare and classify without changing Caddy
verna --ssh-host myserver server caddy sync --dry-run

# Repair missing routes and unambiguous drift
verna --ssh-host myserver server caddy sync

# Also remove stale Verna route and TLS IDs (prompts for confirmation)
verna --ssh-host myserver server caddy sync --prune
```

Sync rebuilds the application routes and on-demand TLS settings declared by `verna.json` and preserves unrelated Caddy configuration. Before repairing a deployed app's route, it verifies that the state-declared service and health endpoint are healthy. A route pointing at the other blue/green slot is treated as ambiguous and is never overwritten automatically.

Missing HTTP servers are recreated only when `caddy_servers` records that Verna created the server and includes its original bootstrap listeners. Verna never guesses listeners or TLS settings for an external server. Concurrent Caddy changes are protected by ETag/`If-Match` checks and bounded retries.

Route IDs beginning with `verna_` are reserved for Verna. Normal sync preserves stale IDs in that namespace and reports them; `--prune` is the explicit, confirmed operation that removes the exact IDs shown in its preview. A reserved ID that appears concurrently after confirmation is preserved for the next run. Non-`verna_` routes are never pruned.

Every `verna.json` write carries a monotonically increasing `revision`.
Verna performs the revision comparison and atomic rename while holding a
kernel-released remote `flock`; a stale concurrent command is rejected with
the expected and current revisions instead of overwriting another operator's
change. Read-only commands do not take this lock. The state lock is separate
from the longer-lived Caddy lifecycle lease that prevents two
install/upgrade/rollback transactions from overlapping.

### Check server prerequisites

```sh
verna --ssh-host myserver server doctor
```

Verifies that the server has all required prerequisites: systemd, Caddy
running with its admin API, curl, `journalctl`, and native structured input
support in `logger --journald`. It also checks
selected-versus-running Caddy binary drift and, for Verna-managed modes, the
installed package, active stable repository, `unattended-upgrades`, periodic
configuration, apt timers, and allowed Caddy origin. `doctor` is offline and
does not query upstream releases.

### Audit mutating actions

Every mutating Verna command makes a best-effort attempt to write paired
`started` and `finished` records to the target server's system journal over a
root-owned SSH transport shared with the command. Both records share a UUID
operation ID. Completion records use `success`, `failure`, or `canceled`;
declining an app deletion or a Caddy prune confirmation is recorded as
canceled. Read-only commands, including `server caddy sync --dry-run`, do not
produce audit records.

An unavailable SSH audit connection, journald, or `logger --journald` produces
a warning on stderr. It never blocks, rolls back, or changes the result of the
requested action. The root retains its transport lease until after the
command's lease and state locks have closed, so the completion record can still
be written without opening a second authenticated SSH connection.

Catchable termination signals received while Verna is waiting at the hidden
`app env set KEY` prompt restore the terminal and make a best-effort canceled
completion write before exit. Abrupt termination, including `SIGKILL`, a client
crash, or loss of connectivity, can still leave a `started` record without a
matching `finished` record; treat that as an interrupted operation whose final
outcome is unknown.

Query the audit stream without exposing arbitrary `journalctl` passthrough
arguments:

```sh
# Latest 50 records, with no pager
verna --ssh-host myserver server audit

# One app/action and time range
verna --ssh-host myserver server audit \
  --app myapp --actor production-release-pipeline \
  --action app.deploy --phase finished --outcome failure \
  --since 2026-07-29T00:00:00Z --until "2 hours ago"

# Both records for a known operation
verna --ssh-host myserver server audit \
  --operation-id 2d018bcb-9c65-4ed9-8712-b07d4ca0dba8

# Follow native journal JSON lines
verna --ssh-host myserver server audit --json --follow
```

Supported filters are `--app`, `--action`, `--actor`, `--phase`, `--outcome`,
`--operation-id`, `--since`, and `--until`; `-n` controls the number of initial
records and `-f` follows. Times accept RFC3339,
`YYYY-MM-DD`, `YYYY-MM-DD HH:MM:SS`, or constrained relative forms such as
`2 hours ago`.

Queries always require journald's trusted `_UID=0` metadata in addition to the
Verna fields, so records submitted by unprivileged local users are excluded.
The stable journal fields are:

| Field | Meaning |
|-------|---------|
| `_UID=0` | Trusted journald metadata proving the sender ran as root |
| `SYSLOG_IDENTIFIER=verna` | Verna audit stream identifier |
| `MESSAGE_ID=6e9f1f3b79e94fbebf89c8f72e6dfe76` | Stable Verna action event ID |
| `VERNA_EVENT_SCHEMA=1` | Event schema version |
| `VERNA_OPERATION_ID` | UUID shared by the start and finish records |
| `VERNA_ACTION` | Stable action name such as `app.deploy` |
| `VERNA_PHASE` | `started` or `finished` |
| `VERNA_OUTCOME` | Completion result: `success`, `failure`, or `canceled` |
| `VERNA_ACTOR` | Logical identity from `--actor` / `VERNA_ACTOR` |
| `VERNA_CLIENT_USERNAME` | Local OS username running the CLI |
| `VERNA_VERSION` | Verna client version |
| `VERNA_APP` | Application name, when the action is app-scoped |
| `VERNA_STATE_REVISION_BEFORE`, `VERNA_STATE_REVISION_AFTER` | Optional authoritative state revisions |
| `VERNA_DETAILS` | Optional deterministic, single-line JSON with safe action details |

Audit records never contain raw CLI arguments, SSH commands, environment
values, setup-script or systemd drop-in contents, local artifact paths, or raw
error strings. Environment operations record key names only. Potentially
secret-bearing exec arguments, Caddy templates, scripts, drop-ins, and module
lists are represented only by counts and SHA-256 hashes. Safe operational
values may include domains, in-artifact executable and health paths, health
settings, resource limits, releases, slots, ports, and Caddy lifecycle
metadata.

This trail is operational visibility, not an immutable security ledger.
Journal retention, persistent storage, forwarding, sealing, administrator
access, and tamper resistance remain host policy. A root administrator can
alter or remove local journal data.

### Initialize an app

```sh
verna --ssh-host myserver app --app myapp init --domain myapp.example.com --exec-path bin/myapp
```

Creates the directory structure, system user and systemd template unit, and registers the app in `verna.json` with auto-assigned ports.

For fixed domains, Caddy returns HTTP 503 until the first deployment passes its health check. This keeps the domain configured for automatic HTTPS while the app starts. If an older Verna client already set up a proxy to blue, the first deploy or `server caddy sync` replaces it with the 503 response. On-demand TLS apps have no public route until the first healthy deployment.

Options:
- `--exec-path` (required) — relative path to the executable within the artifact directory (e.g. `bin/myapp`); must not be absolute or contain `..`
- `--domain` (required, repeatable) — domain name(s) for the app
- `--on-demand-tls-ask` — private certificate permission path for an app on a dedicated Caddy instance
- `--health-check-path` — health check endpoint path (default: `/health`)
- `--exec-arg` — arguments appended to the executable in ExecStart (repeatable)
- `--memory-max` — systemd `MemoryMax=` value (e.g. `512M`, `80%`); unset by default
- `--cpu-quota` — systemd `CPUQuota=` value (e.g. `150%`); unset by default

#### On-demand TLS

Applications can dynamically authorize certificate issuance for domains
without requiring a new deployment. This mode requires Caddy 2.8+
with `tls.permission.http`, one app, and a single Verna-created HTTP
server on `:80` and `:443`. Verna refuses conflicting routes or TLS
policies. Upgrade all Verna clients before enabling this feature.
On-demand apps store the required names in `domains.required` in
`verna.json`. Verna 0.8.0 expects an array and will reject this file,
even for read-only commands. Disabling on-demand TLS restores the array.

```sh
verna --ssh-host myserver app --app hub init --exec-path bin/hub \
  --domain hub.example.com --on-demand-tls-ask /internal/tls-ask

# Enable or change the path on an existing app
verna --ssh-host myserver app --app hub config set --on-demand-tls-ask /internal/tls-ask
verna --ssh-host myserver app --app hub config get on-demand-tls-ask
verna --ssh-host myserver app --app hub status

# Restore fixed routing for the configured --domain names
verna --ssh-host myserver app --app hub config set --on-demand-tls-ask ''
```

Supply a clean absolute path without a query, fragment, wildcard, or
percent escape. Bind the app to loopback and implement
`GET /internal/tls-ask?domain=NAME` on its slot port. Return a 2xx response
only for domains you have verified and currently serve. Return 403 or
404 for unknown and disabled domains. Keep this check fast and protect
it against excessive request volume. Verna blocks the configured path
and its descendants on the public HTTPS route before running your
handle template. Keep the endpoint private in your app as well.

The first healthy deployment activates the HTTPS catch-all and HTTP
redirect. Caddy obtains certificates on demand, including for every
`--domain` name. Verna checks each of those names and a random unknown
name under `example.invalid` before deploys, rollbacks, live path or
domain changes, and sync repairs. Redirects, timeouts, server errors,
or unexpected responses abort the switch. Disabling and deleting skip
these probes. Use `server caddy sync --dry-run` to inspect drift.

The route and permission endpoint switch together to the active port.
**Check the request host against your approved domains on every request.**
Removing a domain from the approval list leaves cached certificates
usable. Disabling this feature restores fixed routing and removes
Verna's TLS policies and permission without deleting stored certificates.

#### Caddy handle template

The Caddy handle template is a Go `text/template` that produces a JSON
array of Caddy handlers. `verna app deploy` reads it locally from
`deploy/caddy-handle-template.json`. Override the path with
`--caddy-handle-template-path` or `VERNA_CADDY_HANDLE_TEMPLATE_PATH`.
If the file is missing, Verna prompts you to create it from a preset.
For unattended deploys, make the file available in the CI workspace.

Template variables: `{{.Dial}}` (e.g. `127.0.0.1:18001`) and `{{.SlotDir}}` (e.g. `/var/lib/verna/apps/myapp/slots/blue`).

**Available presets:**

| Preset | Description |
|--------|-------------|
| `proxy` | Reverse proxy only (default). For API-only apps with no static file serving. |
| `static-proxy` | Try static files from `public/` first, fall back to reverse proxy. Includes precompressed file support (gzip, zstd, brotli). |
| `spa-proxy` | SPA with reverse-proxied API. Serves `/assets/*` with immutable cache headers, proxies `/api/*` to the backend, and falls back to `index.html` for client-side routing. For SvelteKit (adapter-static) or similar SPA frameworks. |

Verna saves the template with each release and records it in the slot’s configuration. Rollback restores the previous deployment's routing configuration.

### List apps

```sh
verna --ssh-host myserver app list
```

```
APP     DOMAINS                ACTIVE            RELEASE                          DEPLOYED
blog    blog.example.com       blue (port 18001)  20260307T120102Z-a1b2c3d4e5f6   2026-03-07T12:01:15Z
myapp   myapp.example.com      green (port 18004) 20260306T221500Z-f6e5d4c3b2a1   2026-03-06T22:15:12Z
staging staging.example.com    -                  -                                -
```

Reads `verna.json` only — no per-app service or health probing, so it stays a single round trip. Use `app status` for detail on one app. `--quiet`/`-q` prints just the app names, one per line, for scripting.

### Manage app configuration

```sh
# List all settings
verna --ssh-host myserver app --app myapp config list

# Get a single setting
verna --ssh-host myserver app --app myapp config get exec-path

# Update settings (regenerates systemd unit and Caddy route as needed)
verna --ssh-host myserver app --app myapp config set --domain newdomain.example.com --health-check-timeout 30
```

When a command combines routing changes with a setup script or systemd
changes, Verna updates Caddy first. If the probes or Caddy update fail,
the script, unit, drop-in, and running service remain untouched.

Regenerated systemd units are checked with `systemd-analyze verify` before they are installed. Changing `--exec-path`, `--exec-arg`, `--memory-max`, `--cpu-quota`, or `--systemd-dropin-path` restarts the active slot and then runs the app's health check — unlike a deploy, this restart has no blue/green protection, so a failing health check is reported loudly (the setting is still saved; fix it or deploy a known-good release).

Resource limits (`--memory-max` → `MemoryMax=`, `--cpu-quota` → `CPUQuota=`) are passed through to systemd verbatim and emitted into the unit only when set; setting one to an empty string removes the limit.

#### Systemd drop-in

Verna generates each app's systemd unit from its own template, and that template stays authoritative — it encodes the deployment contract (`ExecStart` through the slot symlink, `EnvironmentFile` for `PORT`, `User=`, the sandbox), and future verna releases upgrade it on deploy. To extend or override the unit without giving that up, install a [systemd drop-in](https://www.freedesktop.org/software/systemd/man/latest/systemd.unit.html):

```sh
# dropin.conf — e.g. tighten the sandbox for a pure-Go app (no JIT):
cat > dropin.conf <<'EOF'
[Service]
MemoryDenyWriteExecute=yes
EOF

verna --ssh-host myserver app --app myapp config set --systemd-dropin-path dropin.conf
```

The file is read locally, verified together with the base unit via `systemd-analyze verify` (an invalid drop-in is rejected before it reaches the server's `/etc/systemd/system`), written to `/etc/systemd/system/<app>@.service.d/50-verna-user.conf` where it applies to both slots, and stored in `verna.json`. `verna app status` warns if the file on disk drifts from `verna.json` (e.g. manual edits); reapply with `config set --systemd-dropin-path` to resolve. Setting the path to an empty string (`--systemd-dropin-path ""`) removes the drop-in directory, and `app delete` cleans it up as well.

Anything the base unit sets can be overridden — add `WatchdogSec=`, extra `ReadWritePaths=`, relax `RestrictAddressFamilies=`, or clear a list setting with an empty assignment (e.g. `SystemCallFilter=` on a line by itself). Note that a drop-in applies to both slots as soon as the active slot restarts, so unlike a deploy it is not blue/green-gated — the post-restart health check is the safety net.

#### Systemd readiness and watchdog

The default web service uses `Type=exec`. For apps that implement
[systemd notifications](https://www.freedesktop.org/software/systemd/man/255/systemd.service.html),
add these settings to the [drop-in](#systemd-drop-in). Omit `WatchdogSec`
if the app only signals readiness.

```ini
[Service]
Type=notify
NotifyAccess=main
TimeoutStartSec=30s
WatchdogSec=20s
```

The main process must send `READY=1` when startup finishes. Verna waits
for systemd to finish the restart before starting the HTTP health check.
`TimeoutStartSec` and `--health-check-timeout` apply separately. Deploy
and rollback still require HTTP health and any configured TLS permission
checks before switching traffic.

With the watchdog enabled, the main process should send `WATCHDOG=1`
[every half interval](https://www.freedesktop.org/software/systemd/man/latest/sd_watchdog_enabled.html)
while the app is making progress. For the example above, that means every
10 seconds. Read `WATCHDOG_USEC` to follow the configured interval. If
heartbeats stop, systemd terminates and restarts the service.

**Check both releases before enabling these settings.** The drop-in
restarts the live slot immediately and also applies on rollback. A release
that never signals readiness will time out. One that signals readiness
but never sends heartbeats can pass deployment checks and then restart
repeatedly. Restore the previous drop-in to recover.

#### Setup script (host provisioning)

Some apps need host-level dependencies the artifact cannot carry — shared libraries from apt for headless Chromium, ImageMagick, ffmpeg, fonts, etc. The setup script is verna's sanctioned, tracked way to provision the host per app. It runs *as root on the host*, outside the app's sandbox — distinct from anything running from a release as the app user.

```sh
# setup.sh — e.g. install image processing dependencies:
cat > setup.sh <<'EOF'
#!/bin/sh
set -e
apt-get install -y --no-install-recommends imagemagick
EOF

verna --ssh-host myserver app --app myapp config set --setup-script-path setup.sh
```

The script is read locally and stored in `verna.json`. Setting it runs it immediately: it is uploaded to a temp file, made executable, and executed as root (the shebang picks the interpreter) with `VERNA_APP` and `VERNA_APP_DIR` (`/var/lib/verna/apps/<app>`) in the environment, output streaming to your terminal. On success the script's content hash is stamped as run; each deploy re-runs the script whenever the stored content no longer matches the stamped hash (the script changed, or a previous run failed), *before* the new slot is started — a failing script aborts the deploy while the old slot is still serving. `verna app status` shows a pending script, and `verna app setup run` executes it immediately regardless of hash state (useful for re-provisioning after manual host changes). Setting the path to an empty string (`--setup-script-path ""`) removes the script.

The script must be **idempotent** — it re-runs on every content change and on `setup run`. For pinned tool installs, version-keyed paths work well (e.g. install to `$VERNA_APP_DIR/deps/<tool>-<version>/` and point an `app env set` variable at it): since each slot's environment file is written at deploy time, the previous slot keeps its old value across deploy and rollback. Two caveats: rollback does *not* re-run earlier script versions, and `app delete` does not undo provisioning (installed packages and files outside the app directory persist).

#### Deploy hook

Use a deploy hook for work that needs the incoming release, such as a
database migration. Package the executable in the tarball with execute
permission. For example, to run `bin/myapp migrate --apply` on every deploy
with `VERNA_APP` and `VERNA_SSH_HOST` set, use

```sh
verna app config set --deploy-hook bin/myapp \
  --deploy-hook-arg migrate --deploy-hook-arg=--apply
verna app config get deploy-hook
verna app config get deploy-hook-args
verna app deploy myapp.tar.gz
```

Each `--deploy-hook` replaces the whole command. Omit the arguments to
clear them, or use `verna app config set --deploy-hook ""` to remove the
hook and its unit. Changing just the hook does not restart the app.
The path is relative to the release. Each `--deploy-hook-arg` passes one
literal argument, including spaces, empty strings, dollar signs and percent
signs. `config list` and `config get deploy-hook-args` show arguments as a
JSON array. Keep secrets in the app environment. The command is visible in
configuration, systemd and the process list. Audit records use a count and
SHA-256 fingerprint.

By default the hook runs as the app user. To run migrations as an existing
OS account, set `--deploy-hook-user` alongside the command or separately.

```sh
verna app config set --deploy-hook bin/hub --deploy-hook-user hub-migrate \
  --deploy-hook-arg migrate \
  --deploy-hook-arg='--database-url=postgres://hub_owner@/hub?host=/var/run/postgresql'
verna app config get deploy-hook-user
```

Verna checks the account when you configure it and before each deploy.
The hook uses that account's primary and supplementary groups. Verna never
creates or deletes the account. You can select `root` or `postgres`. Only
use a privileged account if you trust the release code and its inputs,
including the app environment and any files it loads from `shared/`.

Hook users can read and execute the incoming artifact without joining the
app group. The hook retains the same sandbox exception for `shared/` as
the app. Filesystem permissions determine which files it can write there.

`app status`, `config list` and `config get deploy-hook-user` show the
effective user. Changing the command preserves the selected account.
Use `verna app config set --deploy-hook-user ""` to restore the default.
Removing the hook also clears its user. Changes retire the old unit while
idle and take effect on the next deploy. Upgrade all Verna clients before
setting a user, since older versions cannot read state with this option.

Deploy checks the executable before reusing the inactive slot. Verna
installs a oneshot unit, finishes any pending root setup script, then runs
the hook **before starting the target app**. Its working
directory is the incoming release. It gets the target's `runtime.env`,
`PORT`, `VERNA_APP` and `VERNA_SLOT`, plus the app's built-in sandbox and
resource limits. Hooks set `RemoveIPC=no` so that stopping a hook does
not request cleanup of IPC objects belonging to other processes running
under the same account. The web unit's custom drop-in applies only to the web
service. `verna app status` shows the configured unit and reports any hook
still running.

A nonzero exit aborts deployment. The previous app continues serving with
its Caddy route, TLS permission endpoint, committed slot and active link.
On a first deploy the link remains absent. When clearing the hook, Verna
saves the configuration before removing the old unit. If cleanup fails,
repeat `verna app config set --deploy-hook ""` after fixing the error.

**Recovering a stuck hook.** Verna sends SSH keepalives every 30 seconds,
but systemd can keep running the hook after a disconnect. There is no
automatic time limit. While a hook runs, Verna blocks deploy, rollback,
hook replacement or removal, and app deletion. Inspect the named instance
on the server. For example, for the blue slot of `myapp`, run

```sh
systemctl status myapp-deploy-hook@blue.service
journalctl -u myapp-deploy-hook@blue.service
```

If the migration is stuck and safe to interrupt, run
`systemctl stop myapp-deploy-hook@blue.service` on the server. Check for
partial changes before retrying the deploy or rolling back.

**Make hooks idempotent and compatible with both releases.** Every deploy
attempt that reaches this step runs the hook, even if a previous attempt
completed it and later failed a health check. Rollback skips the hook.
Neither failure nor rollback undoes database changes. For example, add a
new column first and drop the old one only after all releases that need
it have aged out of the rollback window.

**Upgrade all clients that access the server before configuring a hook.**
With a hook, `exec_path` in `verna.json` contains both `web` and
`deploy_hook` paths. Older clients reject this state, which prevents them
from skipping a migration or discarding the setting. Removing the hook
restores the original string form.

### Manage environment variables

```sh
# Set one or more variables (restarts the active slot)
verna --ssh-host myserver app --app myapp env set DATABASE_URL=postgres://localhost/myapp SECRET_KEY=hunter2

# Set a secret without putting it on the command line — prompts, echo disabled
verna --ssh-host myserver app --app myapp env set SECRET_KEY

# ...or pipe the value in (any command, file, or password manager)
pass show myapp/secret-key | verna --ssh-host myserver app --app myapp env set SECRET_KEY

# List all variables
verna --ssh-host myserver app --app myapp env list

# Get a single variable (scriptable)
verna --ssh-host myserver app --app myapp env get DATABASE_URL

# Remove a variable (restarts the active slot)
verna --ssh-host myserver app --app myapp env unset SECRET_KEY
```

Before the first deployment, `env set` and `env unset` only save state.
After deployment they restart the active slot in place and wait for its
HTTP health check. If the restart or check fails, the command returns an
error and the changes remain saved. Check `verna app logs` and correct
the environment with `verna app env set` or `verna app env unset`.

Environment variables are stored in `verna.json` and written to each slot's `.verna/env/runtime.env` file. The `PORT` variable and the `VERNA_` name prefix (e.g. `VERNA_APP`, `VERNA_SLOT`) are reserved and managed automatically by verna. Names must be letters, digits and underscores and may not start with a digit, matching what systemd accepts. Values may not contain newlines, since `runtime.env` is line-oriented.

An argument without an `=` is a **bare key**: its value is read from stdin rather than the command line, keeping secrets out of your shell history and out of the process table. If stdin is a terminal, verna prompts for the value with echo disabled; otherwise it reads stdin to EOF, stripping one trailing newline. Only one bare key is allowed per invocation when stdin is not a terminal, since a pipe carries no delimiter between values. An empty stdin is an error rather than an empty value, so a bare key in a script with nothing piped in cannot silently wipe a secret; use `KEY=` (with the `=`) to set the empty string.

### Scheduled jobs

Use `app timer` to run a command from the active release. For example, if
your artifact contains `bin/myapp` with a `cleanup` subcommand, schedule it
daily at 02:00 UTC with up to five minutes of random delay.

```sh
export VERNA_SSH_HOST=myserver VERNA_APP=myapp
verna app timer set --name cleanup --on-calendar '*-*-* 02:00:00 UTC' \
  --randomized-delay 5min -- bin/myapp cleanup --older-than 30d
verna app timer list
verna app timer run cleanup
verna app timer unset cleanup
```

- **Set** creates or replaces the entire job. Use lowercase letters, digits
  and hyphens in the name, starting with a letter and ending with a letter
  or digit. The server validates systemd calendar expressions and optional
  delay durations. Times default to the server's time zone. Verna verifies
  both units before saving, then enables and starts the persistent timer.
  If installation or activation fails after saving, repeat `timer set` or
  remove the job with `timer unset`.
- **List** shows the configured schedule, delay, systemd state and next
  and last timer trigger times. A trigger does not imply successful
  completion. Manual starts do not count as timer triggers.
- **Run** starts the same oneshot service immediately and waits for its
  result while holding Verna's server state lock. If systemd cannot load
  the service after a partial installation, repeat `timer set` with the
  schedule and command. Each job has one service,
  so concurrent starts cannot run two copies. Automatic runs do not take
  the state lock. Inspect output on the server with
  `journalctl -u verna-myapp.cleanup.service`.
- **Unset** stops the timer and any running job, removes both units and
  clears the persistent timer timestamp and failed-unit state. App deletion
  does this for every job.

After `--`, pass a release-relative executable and literal arguments.
Keep secrets in the app environment. Command arguments appear in state
and systemd unit files. The `app.timer.set` audit event records only a
count and fingerprint for the command. The other audited actions are
`app.timer.run` and `app.timer.unset`.

Jobs use the app user, group, sandbox, memory and CPU limits. The web
service's custom drop-in applies only to the web service. Jobs start in
`slots/active` with `VERNA_APP` and the active release's
`.verna/env/runtime.env`, including `PORT`. They should leave that port
to the web app. Write persistent output under the app's `shared/` directory.

Deploy rejects a release missing any configured job executable before
replacing the inactive slot. Remove or update an obsolete job first.
Rollback warns if a previous release lacks an executable so an emergency
rollback can still proceed. Check affected jobs after rolling back.

`app status` flags missing or outdated job service files. Deploy checks
them independently of the web service and replaces only changed or missing
services, without restarting timers or interrupting running jobs.

Before the first deploy, Verna warns and scheduled activations are skipped.
Once deployed, `timer set` and `timer run` repair the active link and check
the executable. Deploy and rollback publish the new release after commit.
If a switch occurs between reading the environment and entering the working
directory, the job fails on a slot port mismatch. An already running job
can continue across a deploy. Allow enough release retention for long jobs
that still need files from their starting release. Systemd's `Persistent=true`
can trigger one catch-up run after downtime.

**Upgrade every client that accesses the server before adding a timer.**
While an app has timers, its `active_slot` in `verna.json` is an object
such as `{"name":"blue"}`. Older clients reject the file, which protects
the schedules and prevents unsafe slot reuse. Removing the last timer on
the app restores the string representation.

### Deploy

```sh
# Build your binary and create a tarball, then deploy it
mkdir -p dist/bin
GOOS=linux GOARCH=amd64 go build -o dist/bin/myapp .
tar czf myapp.tar.gz -C dist .
verna --ssh-host myserver app --app myapp deploy myapp.tar.gz
```

Verna validates the local [Caddy handle template](#caddy-handle-template),
uploads the tarball and checks the configured executables before reusing
the inactive slot. See the [deploy sequence](#deploy-sequence) for the
order of health checks, traffic switching and recovery on failure.

Old releases beyond the retention limit (default 5) are automatically pruned after each successful deploy.

### Check status

```sh
verna --ssh-host myserver app --app myapp status
```

```
App:        myapp
Domains:    myapp.example.com

Active:     blue (port 18001)
Release:    20260307T120102Z-a1b2c3d4e5f6
Deployed:   2026-03-07T12:01:15Z
Service:    active
Health:     200

Inactive:   green (port 18002)
Release:    20260306T221500Z-f6e5d4c3b2a1
Deployed:   2026-03-06T22:15:12Z
Service:    inactive
```

### Rollback

```sh
verna --ssh-host myserver app --app myapp rollback
```

Restarts the previous slot, checks its health, then switches Caddy back. Once Verna saves the new active slot, it updates [`slots/active`](#server-layout) and stops the old service.

### View logs

```sh
verna --ssh-host myserver app --app myapp logs              # both slots (interleaved by timestamp)
verna --ssh-host myserver app --app myapp logs --slot blue   # specific slot
verna --ssh-host myserver app --app myapp logs -f            # follow
verna --ssh-host myserver app --app myapp logs -n 100        # last 100 lines
```

Extra arguments after `--` are passed through to journalctl:

```sh
verna --ssh-host myserver app --app myapp logs -- --since "1 hour ago"
verna --ssh-host myserver app --app myapp logs -- --grep "panic" --priority err
```

### Delete an app

```sh
verna --ssh-host myserver app --app myapp delete
```

Stops the app and its jobs, removes the timers, service units, app drop-in,
Caddy route, app directory, and state entry. Prompts for confirmation
(use `--yes` to skip). Timer cleanup happens before route removal. If
timer cleanup fails, the route stays in place. If deletion stops during
timer cleanup or Caddy refuses on-demand TLS removal, Verna attempts to
restore previously active timers it already removed.

## Server layout

```
/var/lib/verna/
  verna.json                         # server-wide deployment state
  apps/
    myapp/
      releases/
        20260307T120102Z-a1b2c3d4e5f6/  # immutable release
          bin/myapp
          public/
          .verna/env/runtime.env
          .verna/caddy-handle-template.json
        20260306T221500Z-f6e5d4c3b2a1/
          ...
      slots/
        active -> blue
        blue -> /var/lib/verna/apps/myapp/releases/20260307T120102Z-a1b2c3d4e5f6
        green -> /var/lib/verna/apps/myapp/releases/20260306T221500Z-f6e5d4c3b2a1
      shared/                        # persistent mutable data
```

New release artifacts are owned by `root:root` and readable by all local
users. Only root can modify them. Use `shared/` for writable data. Existing
artifacts retain their original permissions, including on rollback.

Verna writes generated files separately. The Caddy template is readable
only by root (`0600`). The app group can also read `runtime.env` (`0640`)
so scheduled jobs can check the active slot's port. Systemd passes the
environment to the hook even when its user cannot read the file directly.

Tools can use `/var/lib/verna/apps/myapp/slots/active` to reach the current
release. The link appears on the first successful deploy. It points to
`blue` or `green`, which in turn points to the release directory.

The app's `active_slot` in `verna.json` is authoritative. Deploy and rollback
replace the link atomically after Caddy and the state file both update
successfully. If a health check, TLS probe, Caddy update, or state write
fails, Verna does not publish the target through the link. Before reusing
the inactive slot, deploy and rollback repair a stale symlink from committed
state. Deploy also requires a working link for previously deployed apps
with jobs or a deploy hook. Rollback restores the target
slot's recorded release if a failed deploy left a different build there.

If the link update itself fails, Verna writes a warning to stderr and
keeps the committed traffic switch. Scheduled jobs may still use the previous
release until the link is repaired. After the first deployment, `app status`
reports a missing, broken, or incorrect link without changing it. For example,

```text
Active link: out of sync — points to green, expected blue
```

The next successful deploy or rollback recreates a missing or stale link,
including for apps deployed with older clients. If a regular file or
directory occupies `slots/active`, inspect and move it aside first.

## Server prerequisites

- **Ubuntu** with systemd and journald
- **Caddy** running with the admin API enabled (default on `localhost:2019`)
- **Root SSH access** from your local machine to the server
- **curl** on the server (used for health checks in `status`)
- **journalctl** and util-linux **logger** with `--journald` support (used for
  structured action auditing)

## Artifact format

Package your app as a `.tar.gz` archive. Include the executable specified
by `--exec-path` and any configured deploy hook and scheduled job executables.
Their paths are relative to the archive root. The [Caddy handle template](#caddy-handle-template)
is supplied separately at deploy time.

Keep the top-level `.verna/` path free for generated metadata. Symlinks
must be relative and resolve to existing targets inside the release.

**Keep secrets out of the archive.** Verna sets directories and executable
files to `0755` and other regular files to `0644`. Even files packaged as
`0600` become readable by other accounts on the server. Use `verna app env`
for secrets.

Release IDs are generated automatically from the deploy timestamp and a SHA-256 hash prefix of the tarball contents (e.g. `20260307T120102Z-a1b2c3d4e5f6`).

## CI example

```sh
# In your CI pipeline:
mkdir -p dist/bin
GOOS=linux GOARCH=amd64 go build -o dist/bin/myapp .
cp -r templates dist/templates  # include extra files as needed
tar czf myapp.tar.gz -C dist .
VERNA_ACTOR=production-release-pipeline \
  verna --ssh-host myserver app --app myapp deploy myapp.tar.gz
```

## Design decisions

- **SSH-only, no server daemon** — all operations run over SSH from the local CLI
- **No local config file** — connection info via CLI flags; all app config lives server-side
- **`golang.org/x/crypto/ssh`** — pure Go SSH client; supports SSH agent and key file auth
- **cobra for CLI** — subcommand support (`server init`, `app init`), built-in help and flag parsing
- **Server-wide `verna.json`** — single source of truth for all app config and deployment state
- **Auto-assigned port pairs** — ports allocated from a starting range during `app init`
- **Caddy admin API** — atomic upstream switching without config file rewriting
- **Pre-built tarballs** — build system produces `.tar.gz`; Verna uploads, unpacks, and validates
- **Immutable releases** — rollback reuses the previous slot's release without uploading it again

## Testing

Unit tests run without any special setup:

```sh
go test ./...
```

To exercise the generated configuration locally with a temporary Caddy
issuer and loopback listeners, run
`VERNA_TEST_CADDY_BIN="$(command -v caddy)" go test ./internal/caddy -run TestLiveCaddyOnDemand -v`.

### Integration tests

Integration tests connect to a real server over SSH and exercise the full verna workflow: server init, Caddy install, app lifecycle, deploy hook success and failure, scheduled jobs across deploy and rollback, and cleanup. The test server must be a **fresh Ubuntu 24.04** machine — the tests install Caddy, create systemd units, and manage system users.

#### Test server setup

1. Create a marker file on the server so the tests know it's safe to use. Without this file, tests will abort to avoid accidentally damaging another host:

    ```sh
    # On the test server (as root):
    touch /verna-integration-test-target
    ```

2. Ensure root SSH access from the machine running the tests. If you don't already have a key:

    ```sh
    ssh-keygen -t ed25519 -f ~/.ssh/verna-test -N ""
    ssh-copy-id -i ~/.ssh/verna-test root@<test-server-ip>
    ```

#### Running the integration tests

If your SSH agent already has a key for the test server:

```sh
VERNA_TEST_SSH_HOST=<ip> go test -v -timeout 300s ./integration_test/
```

Or with an explicit key file:

```sh
VERNA_TEST_SSH_HOST=<ip> VERNA_TEST_SSH_KEY_FILE=~/.ssh/verna-test go test -v -timeout 300s ./integration_test/
```

Environment variables:

| Variable | Required | Default | Description |
|----------|----------|---------|-------------|
| `VERNA_TEST_SSH_HOST` | Yes | — | Test server IP or hostname |
| `VERNA_TEST_SSH_PORT` | No | `22` | SSH port |
| `VERNA_TEST_SSH_KEY_FILE` | No | — | Path to SSH private key (falls back to SSH agent) |
| `VERNA_TEST_GOARCH` | No | `amd64` | Architecture for cross-compiling the test app binary |

The tests clean up all verna files when done and return the server to its original state.

#### SSH from a devcontainer

If you're developing inside a devcontainer that cannot directly reach the test server, you can use `socat` on the host to relay the SSH connection. For example, if the test server is at `192.168.1.100` and your devcontainer maps port 2222:

```sh
# On the host machine:
socat TCP-LISTEN:2222,fork,reuseaddr TCP:192.168.1.100:22
```

Then from inside the devcontainer:

```sh
VERNA_TEST_SSH_HOST=host.docker.internal VERNA_TEST_SSH_PORT=2222 go test -v -timeout 300s ./integration_test/
```

## Contributing

verna is open source, but closed contribution. It's designed for my personal needs and preferences. You may submit issues, but unless your needs and preferences align exactly with mine it is unlikely they will be accepted. Please do not submit PR's. In the unlikely event that a suggested change is accepted, then I will implement it myself.

## License

MIT
