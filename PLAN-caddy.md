# Caddy Lifecycle Management

Plan for giving Verna a real Caddy lifecycle: ownership tracking, security
updates, custom builds, and transactional upgrades. Follows on from the
completed phases in PLAN.md.

## Implementation progress

- [x] Phase 1: ownership discovery and read-only status
- [x] Phase 2: route/state consistency and scoped sync
- [x] Phase 3: official package foundation and automatic updates
- [x] Phases 4–5: transactional custom binary upgrade and rollback
- [ ] Phase 6: build manifest and hosted download API
- [ ] Phase 7: online update checks
- [ ] Phase 8: concurrency control

## Context

Caddy is the one piece of server-side state Verna installs and then forgets.
Every other managed thing — app config, systemd unit content, setup scripts,
per-slot handle templates — is recorded in `verna.json` and reconciled. Caddy
is not: there is no record of what version is installed, from where, with
which modules, or under whose authority.

Two consequences motivate this plan:

1. **A Verna-installed Caddy is never updated.** `server install-caddy`
   (`cmd/verna/server.go:116`) fetches the latest GitHub release at install
   time and nothing revisits it. Security fixes land upstream and never reach
   the server.
2. **A custom Caddy build cannot be managed.** Users needing DNS-challenge
   providers, custom handlers, or patched forks must install by hand — and
   `install-caddy` will then silently overwrite that binary and its unit with
   the stock build.

The current installer also has defects worth fixing regardless of the
features above (Phase 3).

**Key realization:** the official Caddy Debian package already ships
[`caddy-api.service`](https://github.com/caddyserver/dist/blob/master/init/caddy-api.service),
whose `ExecStart=/usr/bin/caddy run --environ --resume` is almost line-for-line
the unit Verna hand-writes today (`cmd/verna/server.go:193-213`). It is
purpose-built for API-driven configuration, which is exactly Verna's model.
Upstream should own the unit in every Verna-managed mode. Custom builds are
installed on top of the official package using Caddy's documented
`dpkg-divert`/`update-alternatives` arrangement, so they reuse the same
package-managed unit, user, directories, and support files.

**Decided against (see "Rejected / deferred" at the bottom):** running xcaddy
on production servers, building on `caddy upgrade`, a compatibility alias for
`server install-caddy`, automatic Caddy upgrades during app deploys.

---

## Management modes

The management mode describes **installation lifecycle authority**, not route
authority. Verna manages its own `verna_*` routes through the admin API in all
three modes; otherwise an administrator-installed Caddy could not be used for
deployments at all.

| Mode | Selected binary | Package / units | Verna's lifecycle role |
| --- | --- | --- | --- |
| `external` | admin | admin | Observe the installation. Never modify its binary, packages, or units. |
| `package` | official package binary | apt / apt (`caddy-api.service`) | Install the official stable repository, enable automatic updates, select the API service, and report health and drift. |
| `custom` | uploaded or hosted custom build | apt scaffolding / apt (`caddy-api.service`) | Install the official package as scaffolding, then own custom binary activation, upgrade, and rollback through `dpkg-divert`/`update-alternatives`. |

**Existing installations default to `external`.** A missing `caddy` object in
`verna.json` means "unknown, assume external" — never "Verna owns this." On a
host where no Caddy installation is observed, an explicit `server caddy
install` establishes package or custom ownership. If Caddy already exists in
external mode, `install` refuses until an explicit `server caddy adopt`
establishes how it is managed. This prevents the current footgun where
`install-caddy` replaces an administrator's custom build without asking.

The service name is a state field, not a constant. `package` and `custom`
modes use `caddy-api.service`; `external` mode may use anything. Every
`systemctl` call and MainPID lookup must read it rather than assuming
`caddy.service` — the current code hardcodes it at
`cmd/verna/server.go:225-229`. Persisted service names are validated as
systemd unit names before they can reach a remote shell command.

The admin endpoint remains a separate, explicit Verna contract:
`127.0.0.1:2019`. A configurable service name does not imply support for an
arbitrary TCP address or Unix socket. `adopt` verifies this endpoint before
recording the installation.

## State model

Two additions to `ServerState` (`internal/server/state.go:18`).

```json
"caddy": {
  "management": "external|package|custom",
  "service": "caddy-api.service",
  "desired": {
    "source": "package|binary|download-api",
    "caddy_version": "stable|latest|vX.Y.Z",
    "binary_sha256": "...",
    "modules": ["github.com/example/module@vX.Y.Z"],
    "package_automatic_updates": true
  },
  "installed": {
    "caddy_version": "vX.Y.Z",
    "package_version": "...",
    "resolved_modules": [],
    "binary_sha256": "...",
    "installed_at": "...",
    "installed_by": {}
  }
},
"caddy_servers": {
  "verna": {
    "created_by_verna": true,
    "bootstrap": { "listen": [":80", ":443"] }
  }
}
```

**`desired` vs `installed` is the load-bearing split.** `desired` is what the
operator asked for; `installed` is a receipt for the last *successful*
installation, written only after verification passes. Drift between them is
the signal `status` reports. This mirrors the idiom Verna already uses for
setup scripts — `setup_script` (desired) paired with `setup_script_run_hash`
(last successfully applied), `internal/server/state.go:39-40` — and exists for
the same reason: a failed apply must retry rather than be recorded as done.

**Observed facts are collected live, never written by `status`.** The receipt
goes stale the moment apt or an administrator touches the box, and that drift
is precisely what `status` exists to surface. `status` performs no writes,
which makes it safe to run at any time in any mode.

**`caddy_servers` closes an existing gap.** `ResolveCaddyServer`
(`internal/caddy/caddy.go:193-206`) silently creates a server named `verna`
when it finds none, and adopts the sole existing server when it finds exactly
one — recording neither. Without provenance, `caddy sync` cannot honor its own
rule about only bootstrapping Verna-owned servers, and would be entitled to
recreate an administrator's server with guessed listeners and no TLS config.
Servers present at migration time get `created_by_verna: false`; retrofitting
this later is guesswork, so it lands with the state model. Newly created
servers also record the minimal bootstrap JSON needed to recreate them;
ownership alone is not permission to guess contemporary defaults.
`ResolveCaddyServer` must return whether it created the server. App init then
persists that provenance and bootstrap definition as part of the creation
operation; if persistence fails, it removes the newly created empty server
instead of leaving an unowned server that migration would later classify as
external.

**Source-specific desired state.** Package mode follows the official stable
repository and does not pin a package version, because pinning would defeat
the default automatic-update policy. A BYO manifest may pin both core and
module versions. The hosted download API supports versioned public modules
but normally builds the latest Caddy core, so its desired core policy is
`latest`; the exact resolved version belongs in `installed`.

**Lifecycle ordering change.** The README currently documents `install-caddy`
*before* `server init`, but persisting any of the above requires `verna.json`
to exist. `server init` becomes the required first operation. This works
today without modification — `newServerInitCmd` runs `checkPrerequisites`
informationally and does not error on a missing Caddy — but it is a
documented-workflow change and must land in the README alongside Phase 1.

## Command surface

```
verna server caddy status [--check-update]
verna server caddy sync [--dry-run] [--prune]
verna server caddy adopt --management <mode> [--service <unit>]
verna server caddy install --source package
verna server caddy install --source binary --binary ./caddy
verna server caddy install --source download-api --manifest-path caddy.json
verna server caddy upgrade [--binary ./caddy | --manifest-path caddy.json]
verna server caddy rollback
```

Command behavior is mode-specific:

- `external`: lifecycle commands refuse; route sync remains available.
- `package`: `upgrade` asks apt to apply the current repository candidate;
  rollback is unsupported.
- `custom` with `source: binary`: upgrade requires a new `--binary`.
- `custom` with `source: download-api`: upgrade rebuilds from the stored
  manifest, or a replacement supplied with `--manifest-path`.
- `rollback` is custom-only and selects a retained custom alternative.

Transition rules are explicit and unit-tested: fresh host + install is
allowed; existing external + install refuses; package adoption verifies dpkg
ownership and `caddy-api.service`; custom adoption imports the observed binary
into the content-addressed store before selecting it; changing modes is
health-checked and never implicit.

Adoption is not a generic migration engine for arbitrary Caddy layouts. Verna
may automatically migrate its own legacy installer when the existing unit,
user, home/data layout, and binary path match the known legacy fingerprint.
It may also adopt an already-correct official package or alternatives layout.
Any other external layout stays external until the administrator migrates its
service environment and certificate/config storage explicitly; importing only
its binary and live JSON would not preserve opaque module or certificate
state.

`server install-caddy` is renamed, not aliased. The project is pre-1.0 and its
only consumer is `integration_test/integration_test.go:314`.

The build manifest is JSON (the project has no YAML dependency), passed by
path and stored in `verna.json`. This follows the existing precedent set by
the handle template, systemd drop-in, and setup script, and so does not
introduce persistent local configuration.

All manifest module/version strings, service names, and derived remote paths
are validated before use. Remote content-addressed paths are derived only
from lowercase hexadecimal digests, never directly from user input.

---

## Phase 1: Ownership discovery and read-only status

Add the state model above, with conservative migration: absent `caddy` object
→ `external`; existing Caddy servers → `created_by_verna: false`.

Add `server caddy status`, which writes nothing and reports:

- management mode, source, and configured service name
- resolved `ExecStart` executable path
- selected on-disk version and, separately, the **running** version
- selected and running non-standard modules and their versions when the
  selected and running digests differ
- admin API health
- drift: `desired` vs `installed`, and receipt vs observed reality

**Running-vs-disk detection** compares `sha256(/proc/<MainPID>/exe)` against
`sha256(<selected executable>)`. Verna connects as root, so both are readable.
A `readlink`-based `(deleted)` check is not sufficient: it catches apt
replacing a binary in place, but an alternatives switch leaves the old
content-addressed file intact, so `/proc/<pid>/exe` resolves cleanly and the
marker never appears — missing the drift in Verna's own upgrade path. Digest
comparison catches both. Whether a given apt upgrade restarts Caddy is
packaging behavior that should be verified rather than assumed; the digest
comparison is correct either way.

The selected binary is invoked directly for its version and modules. When its
digest differs from the running image, `/proc/<MainPID>/exe version` and
`/proc/<MainPID>/exe list-modules ...` inspect the code actually serving
traffic rather than whichever binary happens to be in `PATH`.

Module inspection uses Caddy's documented structured output:
[`list-modules --packages --versions --skip-standard
--json`](https://caddyserver.com/docs/command-line#caddy-list-modules). Older
external Caddy versions may not support every flag; status falls back
gracefully and reports that structured module details are unavailable instead
of failing the whole check.

Also update `server doctor` (`cmd/verna/server.go:41-49`), which currently
reports only admin API reachability. Plain `doctor` remains offline: it
reports local package/update configuration and running-vs-selected drift but
does not query upstream.

## Phase 2: Route/state consistency and scoped `caddy sync`

### Make state safe to reconcile

`caddy sync` treats `verna.json` as desired state, but deploy and rollback
currently switch the live route and later treat a failed state write as a
warning (`internal/deploy/deploy.go:197`, `cmd/verna/rollback.go:112`). That
can leave state naming the old, now-stopped slot; blindly syncing it would
cause an outage.

Fix that invariant before adding mutating sync:

- After a successful route switch, durably write the new active-slot state
  **before** stopping the old slot.
- If that write fails, switch the route back, stop the new target, and return
  an error. Never report a successful deploy/rollback whose traffic state was
  not persisted.
- A process can still die between the API change and the state write. Sync
  therefore reads the live route first. If it matches the other known slot
  rather than the state-declared slot, the situation is ambiguous: report it
  and require explicit operator resolution instead of overwriting traffic.
- Define the initial app state explicitly: when `ActiveSlot == ""`, the
  expected app-init route is the blue port with the default handle template.
- Before creating or changing a route, verify that a state-declared active
  deployment's service and health endpoint are healthy. An undeployed app's
  initial blue route is the intentional exception.

`--dry-run` performs all comparison and classification without mutation.
Normal sync automatically repairs missing routes and unambiguous drift; it
refuses ambiguous live/state slot disagreement.

Rebuild Verna-owned routes from `verna.json` via the admin API. Verna already
holds everything needed — active slot, domains, Caddy server, stored handle
template — and `UpdateAppRoute` already falls back to create on 404
(`internal/caddy/caddy.go:254-261`).

Scope constraints, all load-bearing:

- Modify only the exact expected `verna_<app>` routes derived from current
  state.
- Preserve all unrelated Caddy configuration.
- Create a missing HTTP server **only** when `caddy_servers` records it as
  Verna-owned, using its recorded bootstrap JSON. Never guess listeners or TLS
  settings for an externally managed server.
- Pruning stale `verna_*` routes is a separate explicit `--prune`.

The `verna_` route-ID prefix is a reserved namespace owned by Verna. Document
this in the README and reject any future user-facing configuration that tries
to assign IDs in that namespace. Existing code has always generated
`verna_<app>` IDs, so migration formalizes the existing convention.
`--prune` may remove prefixed IDs that do not correspond to an app only
because that namespace is now explicitly reserved; it always lists them in
`--dry-run` output and requires the existing destructive-action confirmation
convention before deletion.

Read/compare/mutate API operations use Caddy's ETag and `If-Match` support.
On HTTP 412, retry from a fresh read a bounded number of times. This avoids
overwriting a concurrent route change and is required in this phase rather
than deferred to general state locking. See Caddy's
[concurrent-config-change procedure](https://caddyserver.com/docs/api#concurrent-config-changes).

`--resume` means ordinary restarts do not lose routes. Sync is protection
against lost autosave data, manual intervention, or drift — not a routine
post-restart step.

**Sync must not run inside upgrade verification.** During an upgrade, missing
routes are a verification *failure* that triggers rollback. Auto-syncing there
would conceal exactly the signal that matters: a binary that cannot serve the
existing configuration.

## Phase 3: Official package foundation and automatic updates

Both managed modes start by installing the official stable Caddy repository
and package using the complete upstream procedure: prerequisites, Cloudsmith
signing key, stable source-list entry, `apt update`, and `apt install caddy`.
Plain `apt install caddy` is not sufficient on a fresh Ubuntu host. Follow
Caddy's [official Debian/Ubuntu package
instructions](https://caddyserver.com/docs/install#debian-ubuntu-raspbian).

The package starts the Caddyfile-oriented unit by default, so switch services:

```sh
systemctl disable --now caddy
systemctl enable --now caddy-api
```

Both packaged units are left untouched, so package upgrades keep maintaining
the service hardening. The two units are mutually exclusive; the Caddy docs
are explicit that one is disabled and stopped before the other is enabled.
Installation refuses if an existing external Caddy has not first been
explicitly adopted, so apt never becomes an accidental replacement path.

### Automatic updates are default, not guidance

Ubuntu unattended-upgrades does not consider third-party repositories by
default; Canonical requires explicitly adding their origin. Verna installs
`unattended-upgrades` if needed and writes an additive Verna-owned apt
configuration drop-in that:

- enables daily package-list refresh and unattended upgrades
- adds the stable Caddy repository's signed Release origin
  (`cloudsmith/caddy/stable:any-version`) to `Allowed-Origins`
- does not edit the distribution's `50unattended-upgrades` file or overwrite
  unrelated administrator policy

This deliberately enables Ubuntu's already-configured unattended origins as
well as Caddy if an administrator had disabled the periodic scheduler
globally. That broader effect is stated in command output and the README; it
is accepted here because automatic security updates are the package mode's
default contract. The implementation follows Canonical's
[third-party unattended-upgrade guidance](https://documentation.ubuntu.com/server/how-to/software/automatic-updates/).

After writing it, inspect `apt-config dump` and run an unattended-upgrade dry
run to verify that the Cloudsmith origin is actually eligible. `caddy status`
and `doctor` report if the repository, periodic scheduler, or allowed-origin
configuration later drifts.

Verify package behavior on a real Ubuntu 24.04 host: an unattended Caddy
package upgrade must leave `caddy-api.service` enabled, must not re-enable
`caddy.service`, and must make the new binary the running process. If the
package does not restart the active API unit, install a narrowly scoped
Verna-owned dpkg post-invoke hook that restarts `caddy-api.service` only when
the selected `/usr/bin/caddy` digest differs from
`/proc/<MainPID>/exe`. Package mode is not considered complete until an
automatic update also activates the patched binary.

In custom mode, unattended apt upgrades continue updating the diverted
official default binary and package support files, but intentionally do not
replace the selected custom build. The active custom core and plugins remain
an explicit artifact upgrade responsibility surfaced by
`status --check-update`.

### Remove the unsafe static installer

The package foundation replaces the current GitHub-tarball installer rather
than carrying it forward. Deleting that path removes its predictable
root-owned `/tmp` names, bare-TLS artifact trust, brittle pipe-based release
discovery, non-transactional `mv`/`chmod` sequence, and unconditional restart.

All later custom uploads use a unique remote `mktemp -d` staging directory,
arrive with final permissions before activation, and are idempotent by digest.
BYO binaries are read locally and uploaded over the existing SSH `Upload`.
Hosted custom builds are downloaded and inspected on the client, then
uploaded; this removes server egress for artifact sources, although apt itself
necessarily still requires repository access from the server.

## Phase 4: Transactional upgrade and rollback

Custom mode applies the official package's
[documented diversion](https://caddyserver.com/docs/build#package-support-files-for-custom-builds-for-debianubunturaspbian)
once:

```sh
dpkg-divert --divert /usr/bin/caddy.default --rename /usr/bin/caddy
update-alternatives --install /usr/bin/caddy caddy /usr/bin/caddy.default 10
```

Custom candidates are content-addressed and registered as alternatives:

```sh
/usr/local/lib/verna/caddy/<sha256>/caddy
update-alternatives --install /usr/bin/caddy caddy \
  /usr/local/lib/verna/caddy/<sha256>/caddy 50
update-alternatives --set caddy \
  /usr/local/lib/verna/caddy/<sha256>/caddy
```

The path must be keyed on the digest, not the core version: the same Caddy
version can carry any number of different module sets, so version alone is not
an identity. Alternatives are always placed in manual mode with an explicit
`--set`; priority is not used to choose between custom builds. Retain at least
one previous custom build. Switching from custom back to package mode selects
`/usr/bin/caddy.default`; the diversion remains so future package upgrades
continue updating the default alternative safely.

The upgrade transaction:

1. Stage the candidate with final permissions.
2. Verify the expected checksum or provenance.
3. Inspect version, build info, and resolved modules.
4. Snapshot the live `/config/` **via the admin API**, not from a hardcoded
   `autosave.json` path — external services may customize `HOME` or
   `XDG_CONFIG_HOME`, and `/config/` is live truth in any case.
5. Before changing anything, verify that live Verna routes agree with state.
   Pre-existing disagreement is reported as drift, not blamed on the upgrade.
6. Run the candidate's `caddy validate` against that snapshot, as the Caddy
   service user with an equivalent environment. This is the check that makes
   custom-build upgrades safe: it catches a rebuild that dropped a module the
   live config depends on, before anything restarts.
7. Record the currently selected alternative and retain the configuration
   snapshot as a recovery artifact.
8. Select the candidate alternative and restart `caddy-api.service`.
9. Poll the admin API. Compare the post-restart live configuration with the
   canonicalized pre-upgrade snapshot, including non-Verna routes; checking
   only expected `verna_*` IDs would miss damage to administrator-owned
   configuration.
10. On any failure, reselect the previous alternative and restart. If the old
    binary cannot resume the autosave, restore/load the saved JSON snapshot
    using a package-mode path discovered from the service environment rather
    than a hardcoded filename.
11. Write the `installed` receipt only after all verification succeeds.

Note that `caddy validate` provisions modules as part of validation, so it is
authoritative but not necessarily side-effect-free for every third-party
plugin. Document this and exercise it against supported plugins. Candidate
validation must see the effective environment of the running service,
including drop-ins and secrets, without copying secret values into command
arguments, logs, or state.

Caddy is server-wide while a deploy is app-scoped, so **upgrades never run
automatically during an app deploy.** This is worth stating explicitly because
deploy already reconciles systemd units, and extending that pattern to Caddy
would be a natural-looking mistake.

Rollback uses the same transaction with a retained build as the candidate.
It validates that binary against the **current** live snapshot before
switching, because config may have changed since the build was last active
(for example, a new app may require a newer module). Refuse an incompatible
rollback unless the operator supplies an explicit `--force`; forced rollback
still preserves the current configuration snapshot for recovery.

## Phase 5: BYO custom binary

```
verna server caddy install --source binary --binary ./caddy
```

The primary custom path. Users build with xcaddy locally or in CI where Go
already exists; Verna uploads and records the digest plus resolved module set.
This is the only route that supports private modules, patched forks, and Go
`replace` directives, and it is the reproducible one.

Every custom install is custom-on-package. Phase 3 supplies the upstream unit,
user, directories, and default binary; Phase 4's alternatives transaction is
the only custom activation mechanism. There is no separate Verna-owned unit or
`/usr/local/bin/caddy` symlink backend.

## Phase 6: Build manifest and hosted download API

A JSON manifest is passed by path and stored in state. Its schema is
source-specific:

- A manifest accompanying a BYO binary may declare pinned core and plugin
  versions; installation verifies those claims against the binary.
- A hosted-download manifest declares `caddy_version: "latest"` and may pin
  public plugin versions. The exact core and resolved module versions are
  recorded only after the build is downloaded and inspected.

Record *resolved* build facts after installation, not merely requested ones.

The hosted download service is convenience, not foundation:

- It is a build service, not a repository of independently signed artifacts.
  A digest computed after download verifies subsequent transfer and drift; it
  does **not** authenticate what the builder produced. The trust boundary
  includes the hosted builder.
- The normal flow selects the latest core; do not assume an arbitrary
  `--to vX.Y.Z` can be honored.
- Only publicly registered modules are practical.
- It adds an operational dependency on build service availability.

Uploaded xcaddy artifacts (Phase 5) remain the reproducible escape hatch.
The client, not the server, calls the hosted service, streams the result to a
local temporary file, checks that it is the requested platform and module set,
computes its digest, and uploads it through the same Phase 4 transaction.

## Phase 7: Online update checks

`server caddy status --check-update` and nothing implicit. Update checks never
run during plain `status` or `doctor`: those are the commands people run when
things are broken, and adding latency, rate-limit exposure, and a surprise
outbound network dependency to them is the wrong trade.

Sources by mode: apt candidate policy for `package`; upstream Caddy releases
plus the stored manifest policy for `custom`; informational-only reporting for
`external`. App-level `verna status` stays app-scoped.

Automatic package updates are already configured in Phase 3. The README
documents the installed apt drop-in, how to audit it, and the important custom
mode distinction: apt automatically updates package scaffolding and the
diverted default binary, but cannot rebuild an active custom artifact.

## Phase 8: Concurrency control

`ReadState`/`WriteState` (`internal/server/state.go:88-124`) is an unguarded
read-modify-write, so two concurrent Verna clients can already lose an app
state update today. This is a pre-existing gap, not one this plan introduces,
and read-only status should not block on it. Mutating sync gets API-level ETag
protection in Phase 2; that does not solve state-file concurrency.

It is, however, a prerequisite for calling upgrades concurrency-safe. Minimum:
serialize Caddy install/upgrade/rollback so two lifecycle operations cannot
overlap. A Caddy-specific lock does not address concurrent app-state writes —
the general fix is a state revision counter with compare-and-swap performed
inside an atomic remote critical section in `WriteState`. A revision check
followed by an unlocked rename still has a check/write race and is not CAS.

Use a kernel-released lease rather than a persistent lock directory. Extend
the SSH client with a held session that runs `flock` on a dedicated file and
keeps the remote lock-holder process alive while other sessions perform the
operation. Closing or losing the SSH session releases the lock automatically;
there is no stale PID/timestamp heuristic or unsafe lock stealing. A minimal
Caddy lifecycle lock ships with Phase 4. The general state revision/atomic
write work remains here because it affects every mutating command.

---

## Rejected / deferred

- **Running xcaddy on production servers** — needs a Go toolchain and minutes
  of CPU on a live box, and contradicts the stated "no server-side
  compilation" principle. Build locally or in CI and upload the artifact. A
  thin local xcaddy wrapper is worth reconsidering only after the artifact
  workflow is stable.
- **Building on `caddy upgrade`** — explicitly experimental, replaces the
  binary without restarting the service, and conflicts conceptually with a
  Verna-owned version tree and rollback model. (Note: `ProtectSystem=full` is
  *not* a reason to avoid it — that sandbox constrains the service process,
  while Verna invokes over root SSH outside it.)
- **A deprecated `server install-caddy` alias** — pre-1.0, one consumer.
  Rename and update the test and README.
- **A Verna-maintained Caddy unit in any managed mode** — upstream's
  `caddy-api.service` is the correct unit. Package and custom modes both
  install the official package; custom mode replaces only the selected binary
  through the documented alternatives mechanism.
- **A standalone GitHub-release backend** — Ubuntu is Verna's target and the
  official package gives stock installs authenticated repository updates,
  automatic upgrades, the correct service, user, and filesystem layout. BYO
  and hosted custom artifacts layer on that foundation instead of recreating
  it.
- **Handle-template module validation** — checking rendered `{"handler": "x"}`
  keys against `http.handlers.x` in the installed module list is defensible as
  an advisory diagnostic, but ranks last. Caddy rejects an invalid route PATCH
  without replacing working configuration, so the existing failure is late but
  safe; and the check cannot see storage, TLS, DNS, transport, or
  authentication modules — including the `caddy-dns` providers that motivate
  most custom builds in the first place. Full candidate-against-config
  validation (Phase 4, step 6) is the authoritative check.

## Sequencing

1. Phase 1 (ownership + read-only status) — self-contained, no behavior
   change, establishes the receipt everything else builds on. Includes the
   README lifecycle reordering.
2. Phase 2 (route/state consistency + scoped sync) — establishes the
   authoritative-state invariant and the repair primitive that makes later
   phases verifiable.
3. Phase 3 (official package foundation + automatic updates) — removes the
   unsafe static installer and hands the stock update lifecycle to apt, which
   resolves the original motivating problem for most users.
4. Phases 4 and 5 ship together: the alternatives-based transaction plus the
   BYO candidate source it operates on.
5. Phase 6 adds manifests and the hosted download API.
6. Phase 7 (update checks), Phase 8 (concurrency) — independent, either
   order.

Phases 1–3 are the first shippable increment. Everything after is contingent
on what they reveal.

## Open questions

- **Resolved in Phase 3:** the official package maintainer script runs
  `try-restart` for both packaged units during an upgrade. A package reinstall
  on Ubuntu 24.04 with `caddy-api.service` active left `caddy.service`
  disabled and activated the selected on-disk digest, so no Verna-owned
  post-invoke hook is needed.
- **Resolved in Phase 4:** candidate validation reads the running service's
  NUL-delimited `/proc/<MainPID>/environ` inside a short-lived Bash process,
  exports entries with shell builtins, and then drops to the service UID/GID
  with `setpriv` before executing `caddy validate`. Secret values therefore do
  not enter command arguments, logs, or state. Recovery first restarts the
  previous alternative with `--resume`; if the complete live config differs,
  it reloads the retained admin-API snapshot through `POST /load`. Before the
  switch, Verna also runs the selected binary's `environ` command through a
  remote filter which emits only `caddy.ConfigAutosavePath`. If `--resume`
  cannot bring the admin API up at all, Verna installs the retained snapshot
  at that discovered path and retries the previous binary.

## Testing notes

Unit tests (pure logic):
- State migration: absent `caddy` object → `external`; existing servers →
  `created_by_verna: false`
- `desired` vs `installed` drift detection across modes
- Management/source transition matrix, including refusal to replace an
  unadopted external install
- Manifest parsing and validation; resolved-vs-requested module recording
- Route reconstruction from state, including the `verna_*` ID scoping
- Service-name, module-spec, version, and derived-path input validation
- Sync classification for missing, unambiguous drift, ambiguous other-slot
  drift, and `ActiveSlot == ""`

Integration tests (real server, extend `integration_test/`), noting the suite
requires a **fresh Ubuntu 24.04** box and that Phase 3 changes step one of the
existing flow (`integration_test/integration_test.go:314`):
- Package install: apt path, `caddy` disabled, `caddy-api` enabled and
  serving, routes intact; repository signature and unattended-upgrade
  eligibility verified
- Package update: simulate a newer package while `caddy-api` is active; verify
  `caddy` stays disabled and the running digest becomes the selected digest
- **External preservation**: a hand-installed Caddy is detected as `external`,
  and no Verna command modifies its binary or units without `adopt`
- Upgrade: transactional path end to end, including the receipt written only
  on success
- **Upgrade rollback**: a candidate that fails config validation is rejected
  before restart; a candidate that starts but loses routes triggers automatic
  restore of the previous binary
- Custom module build: upload an xcaddy binary, verify resolved modules are
  recorded and a template depending on the module works
- Running-vs-disk drift: replace the binary without restarting, confirm
  `status` reports it and separately inspects the running version/modules
- `sync`: delete a route out of band, verify repair; verify unrelated config
  and non-`verna_*` routes are untouched; verify it refuses to bootstrap an
  externally-owned server; verify it refuses ambiguous live/state slot drift
- Route/state failure: force the state write after a deploy/rollback traffic
  switch to fail and verify the route is restored rather than leaving stale
  state
- Upgrade preservation: verify non-Verna routes survive; reject rollback when
  the retained binary cannot validate the current config
- Locking: interrupt the SSH lock-holder session and verify another lifecycle
  operation can immediately acquire the kernel-released lock
- Idempotency: reinstalling the same artifact is a no-op and does not restart
