# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

Verna is a systemd-native blue/green deployment tool for compiled web applications (Go, Rust, etc.) on Ubuntu servers. It is a local CLI (no server-side daemon) that orchestrates deployments over SSH using systemd, Caddy, and symlink-based slot switching.

**Module:** `github.com/jackc/verna`

## Build and Test Commands

```sh
go build -o verna ./cmd/verna       # build the CLI
go test ./...                       # run all tests
go test ./internal/server/          # run tests for a single package
go test -run TestName ./internal/server/  # run a single test
```

## Architecture

### No local config file
Server connection is specified via CLI flags (`--ssh-host`, `--ssh-user`, `--ssh-port`, `--ssh-key-file`) or corresponding `VERNA_` environment variables. The target app is specified via `--app` flag or `VERNA_APP` env var on the `app` command. All app configuration and deployment state lives server-side in `/var/lib/verna/verna.json`, modified via CLI commands.

### SSH transport
All server operations use `golang.org/x/crypto/ssh`. File uploads stream tarballs into remote commands (no SFTP). State file reads/writes use `cat` and write-to-temp-then-rename over SSH.

Each shared transport sends an SSH keepalive every 30 seconds, including
while a quiet hook runs. Only the final lease stops the keepalive loop.

### Structured action audit trail
Every mutating command is marked with a stable action name. Root command
orchestration opens one SSH transport after global defaults resolve, writes
best-effort paired native structured journald events with `logger --journald`, and gives
the command a reference-counted lease on that same transport. The root lease
stays alive until after command-local cleanup, allowing the finish event to be
written without a second SSH handshake. Audit failures warn but never affect
the requested operation. Declined confirmations finish as canceled; read-only
commands and `server caddy sync --dry-run` are not audited.

Catchable signals at the hidden environment-value prompt restore the terminal
and attempt a canceled finish before exit. An unmatched started event means the
client terminated or lost connectivity before it could record a known outcome;
crashes and `SIGKILL` cannot be paired reliably.

Events never include raw command arguments, SSH commands, environment values,
local artifact paths, script/drop-in contents, or raw error strings.
Potentially secret-bearing content uses only counts and SHA-256 fingerprints.
`--actor` / `VERNA_ACTOR` supplies the logical identity (defaulting to the
local OS username), while the local username is retained separately in both
audit events and backward-compatible state metadata. Query construction for
`server audit` is allowlisted and shell-quoted; it has no journalctl
passthrough and always matches journald's trusted `_UID=0` metadata.

### Blue/green slots
Each app has two slots (blue/green) with auto-assigned ports. Slots are symlinks under `/var/lib/verna/apps/<app>/slots/` pointing to immutable release directories under `releases/`. The relative `slots/active` symlink points to `blue` or `green` after the first successful deployment. Always select slots from `active_slot` in `verna.json`. The read-only `app status` command uses `ActiveReleaseLinkDrift` to flag mismatches. Use `StateLock.EnsureActiveReleaseLink` to repair the link from committed state under the state lock.

### Scheduled jobs
`app timer set` verifies a service and timer together, repairs the active
link under the state lock, and saves ownership before activation. A timer
is named `verna-<app>.<job>.timer` and triggers the matching oneshot service.
Both scheduled and manual starts use the same service. The job launcher
checks the first line of `runtime.env` against the inherited PORT to catch a
slot switch during startup. Keep PORT first. Job arguments are literal and
are fingerprinted in audit events.

Status and deploy compare rendered job service hashes with the installed
files separately from the web unit hash. Deploy and resource changes
refresh stale job services without restarting timers. Reject deploys
missing a configured executable before slot reuse. Rollback warns so a
new job cannot block web recovery. Remove timers before Caddy cleanup
and reset failed units individually.

When an app has timers, `active_slot` uses an object with a `name` field
so older clients cannot discard timers or reuse a stale active link.
Before reusing a slot, deploy must repair the active link or fail. Rollback
restores the recorded target if a failed deploy changed its slot symlink.

### Deploy hook
`app config set --deploy-hook <path> [--deploy-hook-arg <arg> ...]`
replaces the command. An empty path clears it. Apps with hooks encode
`exec_path` as an object containing `web` and `deploy_hook` to keep older
clients from deploying without the hook. Audit only a command fingerprint.
The hook template name is `<app>-deploy-hook@.service`. Check for conflicting
app names on init and configuration.

Deploy checks for a hook still running after an SSH disconnect, protects
the active link and validates the executable before slot reuse. It installs
a fresh verified template for every deployment. Wait for the target slot's
oneshot after pending root setup and before enabling the target web service.
Use the app policy and literal arguments, with no web drop-in or shell.
Rollback checks that the hook is idle before repointing the slot but
never requires the hook executable or runs migrations. Check idleness
before changing a hook. Retire the old unit after the configuration and
Caddy update commit. Repeating a clear only cleans up a marked Verna hook.
App deletion removes the unit and resets failed instances.

### Artifact tarball
The deploy command takes a pre-built `.tar.gz` file as its argument. The build system (goreleaser, Makefile, CI script, etc.) is responsible for producing the tarball. Verna uploads it to the server and unpacks it. The executable path is configured as an app-level setting (`--exec-path` on `app init`/`app config set`) and is a relative path within the tarball. After unpacking, Verna validates that the executable exists and is executable on the server.

### Caddy handle template
Caddy routing is controlled via a handle template file read locally by the verna client during deploy (`--caddy-handle-template-path` flag on `deploy`, default `deploy/caddy-handle-template.json`, env `VERNA_CADDY_HANDLE_TEMPLATE_PATH`). The template is a Go `text/template` producing the JSON `handle` array with `{{.Dial}}` and `{{.SlotDir}}` variables. If the template file doesn't exist locally, the user is prompted to create one from a preset (proxy, static-proxy, spa-proxy). Each deploy writes the template to `.verna/caddy-handle-template.json` in the release directory and stores it per-slot in `verna.json`, so rollback restores the previous deployment's routing config.

### On-demand TLS
`--on-demand-tls-ask` on `app init` or `app config set` reserves a dedicated
Verna-created HTTP server on a single-app Caddy 2.8+ instance. Validate
ownership before app provisioning. Until the first healthy deployment,
the app has no public route. The HTTPS catch-all blocks the ask path
before the handle template runs and leaves HTTP to Caddy's redirect.

`internal/caddy/ask.go` probes the slot directly for every required domain
(2xx) and one random unknown name (403 or 404). Deploy, rollback, live
path/domain updates, and sync repairs use the same checks. In
`ondemand.go`, the route, loopback permission endpoint, automation policy,
and TLS connection policy change together under an ETag on `/config/apps`.
During mixed `config set` operations, run setup and systemd work inside
the switch callback, after Caddy accepts the update. App deletion requires
successful cleanup. Only configured ask paths get audit fingerprints.

On-demand apps store `on_demand_tls_ask` and `domains.required` in state.
The object form prevents clients expecting a fixed array from silently
dropping the setting. Disabling restores the array. For local HTTPS
tests set `VERNA_TEST_CADDY_BIN` to a Caddy executable and run
`go test -run TestLiveCaddyOnDemand ./internal/caddy`.

### `.verna` directory
Verna-managed files within a release/slot directory are stored under a `.verna/` subdirectory to avoid name collisions with artifact contents. This includes:
- `.verna/env/runtime.env` — systemd EnvironmentFile with PORT and user-defined env vars
- `.verna/caddy-handle-template.json` — the Caddy handle template used for this deployment

### Deploy state machine
Before the first deploy, fixed domains serve a static 503 response. Keep
init, config changes, sync and state-write compensation consistent. Deploy
replaces older clients' direct blue proxy before reusing that slot.
On startup or health failure, stop and disable only the uncommitted
target. In-place configuration and environment changes share a health
check and keep the live slot enabled and its new settings saved on failure.

Deploy targets the inactive slot. It uploads and unpacks the tarball, updates the slot symlink, writes the Caddy template and env file to `.verna/`, reconciles systemd units, runs pending setup and waits for any deploy hook. Deploy and rollback restart the target service and check its health before switching Caddy's upstream via its admin API (localhost:2019). If writing `verna.json` fails, Verna restores the route and stops the new target. Only after `CommitAppSwitch` succeeds do both commands atomically replace `slots/active` and stop the old slot. A link update failure warns and leaves the committed switch in place.

### Systemd unit as derived state
The per-app template unit (`<app>@.service`) is generated from the current verna template + app config. `verna.json` stores a `unit_content_hash` per app; every deploy re-renders the unit and, on hash mismatch (template changed in a newer verna, or the app predates stamping), rewrites it (verify + daemon-reload) right before restarting the target slot — so template upgrades are health-check-gated like release upgrades. `systemd.InstallTemplateUnit` is the shared generate/verify/install/reload path used by `app init`, `app config set`, and deploy; `verna status` flags apps whose unit is out of date.

Users extend/override the unit via a drop-in (`app config set --systemd-dropin-path <local-file>`), written to `/etc/systemd/system/<app>@.service.d/50-verna-user.conf` and stored per-app in `verna.json` (`systemd_dropin`); `verna status` flags drift between state and disk, and `--systemd-dropin-path ""` removes it. Verification always covers base unit + drop-in together, in a temp dir before anything reaches `/etc/systemd/system`. Note: `systemd-analyze verify` exits zero for drop-in parse errors and bad directive values, so `systemd.VerifyUnit` additionally fails on any diagnostic referencing the files under verification.

### App setup script (host provisioning)
`app config set --setup-script-path <local-file>` stores a per-app host provisioning script in `verna.json` (`setup_script`) for dependencies the artifact can't carry (apt packages, tool installs); `""` removes it. It runs as root on the host (uploaded to a temp file, shebang respected, `VERNA_APP`/`VERNA_APP_DIR` in the environment, output streamed) — immediately on `config set`, and on deploy whenever `sha256(setup_script)` differs from the stamped `setup_script_run_hash` (stamped only after a successful run, so a failed run retries on the next deploy). The deploy runs it before the target slot's restart, so a failing script aborts while the old slot is still serving. `verna app setup run` executes it regardless of hash state; `verna status` flags a pending script. Scripts must be idempotent; `app delete` does not undo provisioning. Core logic in `internal/server/setup_script.go`.

### Env var input
`app env set` takes `KEY=VAL`, but an argument with no `=` is a *bare key*: its value is read from stdin instead of argv so secrets stay out of shell history and the process table. On a TTY the value is prompted for with echo disabled; otherwise stdin is read to EOF (one trailing newline stripped) so it composes with password managers, and at most one bare key is allowed since a pipe has no delimiter between values. A zero-byte read is an error, not an empty value — a bare key in a non-interactive context (CI, `ssh host 'verna …'`) would otherwise wipe a secret and restart the live slot; `KEY=` is how you ask for the empty string. Terminal handling is `golang.org/x/term`, wrapped in `cmd/verna/tty.go` to also restore terminal state on SIGHUP/SIGINT/SIGQUIT/SIGTERM (`term.ReadPassword` only restores on normal return) so an interrupted prompt can't leave the user's shell with echo off. Values may not contain newlines (`validateEnvValue`) — `runtime.env` is line-oriented and would be corrupted. Names are checked against systemd's own rule (`validateEnvName`: letters/digits/underscore, no leading digit) because systemd drops an invalid assignment silently, which would leave `env list` showing a variable the process never receives; `env unset` deliberately skips that check so a name stored by an older verna is still removable.

Value quoting in `internal/server/env.go` targets systemd's env-file parser, which keeps the backslash of any escape it doesn't recognize — so `%q`-style escaping would deliver a literal `\t`. Only systemd's own specials (`"`, `\`, `` ` ``, `$`) are backslash-escaped; everything else, tabs and control characters included, is written literally inside double quotes. Whether a value is quoted at all is decided by an allowlist (`envValueSafe`), so characters inert to systemd but not to a shell sourcing the file are still quoted.

### Caddy lifecycle state
`verna.json` records Caddy installation ownership separately from route authority. Missing lifecycle state migrates to `external`. Verna manages its reserved routes and on-demand TLS objects through the admin API. `server caddy status` is read-only and compares desired state, the last successful installation receipt, the selected binary, and `/proc/<MainPID>/exe`. Caddy HTTP servers have separate provenance records. App init immediately persists a newly bootstrapped server and its listeners before adding a route.

`server caddy install --source package` owns the stock lifecycle. It installs the official stable Cloudsmith apt repository and package, selects the upstream `caddy-api.service`, and writes the additive `/etc/apt/apt.conf.d/52verna-caddy` policy that enables daily unattended updates and allows the Caddy origin. Existing external installations block install until explicit package adoption. Desired state is persisted before host mutation; the installed receipt is written only after package, service, admin API, selected/running digest, repository, scheduler, timer, and origin verification all pass. `server caddy upgrade` reapplies the current package candidate. The legacy `server install-caddy` static installer no longer exists.

`server caddy install --source binary --binary <path>` installs a BYO build transactionally on top of the package scaffolding. Custom artifacts are SHA-256-addressed under `/usr/local/lib/verna/caddy`, selected through the package-documented diversion/alternatives layout, and validated as the Caddy service user with its running environment against a complete admin-API snapshot. Activation verifies the complete post-restart config plus selected/running digests; any activation or receipt failure restores the previous alternative and loads the recovery snapshot when resume did not preserve it. If resume cannot bring up the API, the autosave path discovered from filtered `caddy environ` output is restored first. `upgrade --binary` uses the same path; `server caddy rollback [--force]` selects the previous retained artifact. Lifecycle mutations hold an SSH-session-backed remote `flock`. Package/custom adoption and custom-to-package transitions accept only the official API unit and documented alternatives layout.

`server caddy sync` treats state as desired route and on-demand TLS configuration. It performs a full read/classification before mutation, refuses other-slot ambiguity, health-checks state-declared active deployments, and changes only the expected route and TLS objects. A missing server is bootstrapped only from a Verna-owned provenance record. Mutations use Caddy ETags with `If-Match` and bounded HTTP 412 retries. Stale reserved IDs are deleted only with explicit `--prune` confirmation.

### CLI
Built with `github.com/spf13/cobra`. Commands: `server init`, `server doctor`,
`server audit`, `server caddy {status,sync,install,adopt,upgrade,rollback}`,
`app init`, `app list`, `app config {list,get,set}`, `app env
{list,get,set,unset}`, `app setup run`, `app timer {set,list,run,unset}`, `deploy`, `status`, `rollback`, and
`logs`.

## Key Design Constraints

- Releases are immutable — never modify a release directory after creation
- Server state (`verna.json`) is a single file for all app config and deployment state, written atomically
- Caddy upstream switching uses the admin API, not config file rewriting
- Verna connects as root over SSH (no sudo needed)
- Applications must read `PORT` env var, serve a health endpoint, and handle `SIGTERM`

## Keep Up To Date

Especially in this initial construction phase, update CLAUDE.md, PLAN.md, and README.md as appropriate. Be sure to make a note of compled phases in PLAN.md.
