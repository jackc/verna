package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/verna/internal/ssh"
)

const DefaultStartPort = 18001

type StateMetadata struct {
	Verna    string `json:"verna"`
	Username string `json:"username"`
	Actor    string `json:"actor,omitempty"`
}

type ServerState struct {
	LastModifiedBy *StateMetadata               `json:"last_modified_by,omitempty"`
	Revision       uint64                       `json:"revision"`
	NextPort       int                          `json:"next_port"`
	Apps           map[string]*AppState         `json:"apps"`
	Caddy          *CaddyState                  `json:"caddy,omitempty"`
	CaddyServers   map[string]*CaddyServerState `json:"caddy_servers,omitempty"`
}

const (
	CaddyManagementExternal = "external"
	CaddyManagementPackage  = "package"
	CaddyManagementCustom   = "custom"

	CaddySourcePackage     = "package"
	CaddySourceBinary      = "binary"
	CaddySourceDownloadAPI = "download-api"
)

// CaddyState records lifecycle ownership separately from the live route
// configuration Verna manages through Caddy's admin API.
type CaddyState struct {
	Management string          `json:"management"`
	Service    string          `json:"service,omitempty"`
	Desired    *CaddyDesired   `json:"desired,omitempty"`
	Installed  *CaddyInstalled `json:"installed,omitempty"`
}

type CaddyDesired struct {
	Source                  string   `json:"source"`
	CaddyVersion            string   `json:"caddy_version"`
	BinarySHA256            string   `json:"binary_sha256,omitempty"`
	Modules                 []string `json:"modules,omitempty"`
	PackageAutomaticUpdates bool     `json:"package_automatic_updates"`
}

type CaddyInstalled struct {
	CaddyVersion    string         `json:"caddy_version"`
	PackageVersion  string         `json:"package_version,omitempty"`
	ResolvedModules []CaddyModule  `json:"resolved_modules,omitempty"`
	BinarySHA256    string         `json:"binary_sha256"`
	InstalledAt     string         `json:"installed_at"`
	InstalledBy     *StateMetadata `json:"installed_by,omitempty"`
}

type CaddyModule struct {
	ModuleName string `json:"module_name"`
	Package    string `json:"package,omitempty"`
	Version    string `json:"version,omitempty"`
}

// CaddyServerState records whether Verna may recreate a missing HTTP server.
// Bootstrap is populated only for servers Verna created itself.
type CaddyServerState struct {
	CreatedByVerna bool                  `json:"created_by_verna"`
	Bootstrap      *CaddyServerBootstrap `json:"bootstrap,omitempty"`
}

type CaddyServerBootstrap struct {
	Listen []string `json:"listen"`
}

type Timer struct {
	OnCalendar      string   `json:"on_calendar"`
	RandomizedDelay string   `json:"randomized_delay,omitempty"`
	ExecPath        string   `json:"exec_path"`
	ExecArgs        []string `json:"exec_args,omitempty"`
}

type AppState struct {
	Timers             map[string]Timer     `json:"timers,omitempty"`
	OnDemandTLSAsk     string               `json:"on_demand_tls_ask,omitempty"`
	Domains            []string             `json:"domains"`
	ExecPath           string               `json:"exec_path"`
	DeployHook         string               `json:"-"` // encoded alongside ExecPath when configured
	DeployHookUser     string               `json:"-"`
	DeployHookArgs     []string             `json:"deploy_hook_args,omitempty"`
	HealthCheckPath    string               `json:"health_check_path"`
	HealthCheckTimeout int                  `json:"health_check_timeout"`
	ReleaseRetention   int                  `json:"release_retention"`
	User               string               `json:"user"`
	Group              string               `json:"group"`
	ExecArgs           []string             `json:"exec_args,omitempty"`
	MemoryMax          string               `json:"memory_max,omitempty"`
	CPUQuota           string               `json:"cpu_quota,omitempty"`
	CaddyServer        string               `json:"caddy_server"`
	Env                map[string]string    `json:"env,omitempty"`
	SystemdDropIn      string               `json:"systemd_dropin,omitempty"`
	UnitContentHash    string               `json:"unit_content_hash,omitempty"`
	SetupScript        string               `json:"setup_script,omitempty"`
	SetupScriptRunHash string               `json:"setup_script_run_hash,omitempty"`
	ActiveSlot         string               `json:"active_slot"`
	Slots              map[string]SlotState `json:"slots"`
}

type SlotState struct {
	Port                int    `json:"port"`
	Release             string `json:"release,omitempty"`
	DeployedAt          string `json:"deployed_at,omitempty"`
	CaddyHandleTemplate string `json:"caddy_handle_template,omitempty"`
}

// An on-demand app's domains list the names that must pass approval.
// Older clients ignore new keys but require domains to be an array.
// Use an object for this mode so they fail before mutating Caddy or state.
type requiredDomains struct {
	Required []string `json:"required"`
}

// appFields avoids calling the JSON methods recursively.
type appFields AppState

// Clients that expect a string would silently drop timers on their next
// write and could reuse a slot still referenced by a job. Require a
// timer-aware client until the last timer is removed.
type scheduledSlot struct {
	Name *string `json:"name"`
}

// Clients expecting a single path must fail before deploying without the
// hook or silently dropping it during an unrelated state write.
type releasePaths[T any] struct {
	Web        string `json:"web"`
	DeployHook T      `json:"deploy_hook"`
}

// An object in place of the old hook string makes clients that cannot
// honor the selected identity reject the state before deploying or writing.
type hookWithUser struct {
	Path string `json:"path"`
	User string `json:"user"`
}

func (a *AppState) EffectiveDeployHookUser() string {
	if a.DeployHook != "" && a.DeployHookUser == "" {
		return a.User
	}
	return a.DeployHookUser
}

func (a AppState) MarshalJSON() ([]byte, error) {
	if a.DeployHookUser != "" && a.DeployHook == "" {
		return nil, fmt.Errorf("deploy hook user requires an executable")
	}
	if a.DeployHook == "" && len(a.DeployHookArgs) != 0 {
		return nil, fmt.Errorf("deploy hook arguments require an executable")
	}
	if a.OnDemandTLSAsk == "" && len(a.Timers) == 0 && a.DeployHook == "" {
		return json.Marshal(appFields(a))
	}
	var paths any = a.ExecPath
	if a.DeployHook != "" {
		if a.ExecPath == "" {
			return nil, fmt.Errorf("deploy hook requires a web executable")
		}
		var hook any = a.DeployHook
		if a.DeployHookUser != "" {
			hook = hookWithUser{Path: a.DeployHook, User: a.DeployHookUser}
		}
		paths = releasePaths[any]{Web: a.ExecPath, DeployHook: hook}
	}
	var domains any = a.Domains
	if a.OnDemandTLSAsk != "" {
		if len(a.Domains) == 0 {
			return nil, fmt.Errorf("on-demand TLS requires at least one domain")
		}
		domains = requiredDomains{Required: a.Domains}
	}
	var slot any = a.ActiveSlot
	if len(a.Timers) != 0 {
		slot = scheduledSlot{Name: &a.ActiveSlot}
	}
	return json.Marshal(struct {
		appFields
		ExecPath   any `json:"exec_path"`
		Domains    any `json:"domains"`
		ActiveSlot any `json:"active_slot"`
	}{appFields(a), paths, domains, slot})
}

func (a *AppState) UnmarshalJSON(data []byte) error {
	var wire struct {
		appFields
		ExecPath   json.RawMessage `json:"exec_path"`
		Domains    json.RawMessage `json:"domains"`
		ActiveSlot json.RawMessage `json:"active_slot"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if len(wire.ExecPath) > 0 && wire.ExecPath[0] == '{' {
		var paths releasePaths[json.RawMessage]
		if err := json.Unmarshal(wire.ExecPath, &paths); err != nil {
			return err
		}
		if len(paths.DeployHook) > 0 && paths.DeployHook[0] == '{' {
			var hook hookWithUser
			if err := json.Unmarshal(paths.DeployHook, &hook); err != nil {
				return err
			}
			if hook.User == "" {
				return fmt.Errorf("deploy_hook object requires a user")
			}
			wire.DeployHook, wire.DeployHookUser = hook.Path, hook.User
		} else if err := json.Unmarshal(paths.DeployHook, &wire.DeployHook); err != nil {
			return fmt.Errorf("decoding deploy hook: %w", err)
		}
		if paths.Web == "" || wire.DeployHook == "" {
			return fmt.Errorf("exec_path object requires web and deploy_hook executables")
		}
		wire.appFields.ExecPath = paths.Web
	} else if len(wire.ExecPath) > 0 {
		if err := json.Unmarshal(wire.ExecPath, &wire.appFields.ExecPath); err != nil {
			return fmt.Errorf("decoding exec path: %w", err)
		}
	}
	if wire.DeployHook == "" && len(wire.DeployHookArgs) != 0 {
		return fmt.Errorf("deploy hook arguments require an executable")
	}
	if len(wire.Domains) > 0 && wire.Domains[0] == '{' {
		var names requiredDomains
		if err := json.Unmarshal(wire.Domains, &names); err != nil {
			return err
		}
		if wire.OnDemandTLSAsk == "" || len(names.Required) == 0 {
			return fmt.Errorf("on-demand domains require an ask path and at least one required domain")
		}
		wire.appFields.Domains = names.Required
	} else if len(wire.Domains) > 0 {
		// Also read the original array form written by pre-release clients.
		if err := json.Unmarshal(wire.Domains, &wire.appFields.Domains); err != nil {
			return fmt.Errorf("decoding domains: %w", err)
		}
	}
	if len(wire.ActiveSlot) > 0 && wire.ActiveSlot[0] == '{' {
		var slot scheduledSlot
		if err := json.Unmarshal(wire.ActiveSlot, &slot); err != nil {
			return err
		}
		if len(wire.Timers) == 0 || slot.Name == nil {
			return fmt.Errorf("scheduled active slot requires timers and a slot name")
		}
		wire.appFields.ActiveSlot = *slot.Name
	} else if len(wire.ActiveSlot) > 0 {
		if err := json.Unmarshal(wire.ActiveSlot, &wire.appFields.ActiveSlot); err != nil {
			return fmt.Errorf("decoding active slot: %w", err)
		}
	}
	*a = AppState(wire.appFields)
	return nil
}

// EffectiveCaddyHandleTemplate returns the Caddy handle template for the given slot.
// Returns the slot's template if set, otherwise empty string.
func (a *AppState) EffectiveCaddyHandleTemplate(slotName string) string {
	if slot, ok := a.Slots[slotName]; ok && slot.CaddyHandleTemplate != "" {
		return slot.CaddyHandleTemplate
	}
	return ""
}

func NewServerState() *ServerState {
	return &ServerState{
		NextPort:     DefaultStartPort,
		Apps:         make(map[string]*AppState),
		Caddy:        &CaddyState{Management: CaddyManagementExternal},
		CaddyServers: make(map[string]*CaddyServerState),
	}
}

func Parse(data []byte) (*ServerState, error) {
	var state ServerState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parsing server state: %w", err)
	}
	if state.Apps == nil {
		state.Apps = make(map[string]*AppState)
	}
	if state.Caddy == nil {
		// A state file which predates lifecycle ownership must never imply that
		// Verna owns an installation it did not record.
		state.Caddy = &CaddyState{Management: CaddyManagementExternal}
	}
	if state.Caddy.Management == "" {
		state.Caddy.Management = CaddyManagementExternal
	}
	if state.CaddyServers == nil {
		state.CaddyServers = make(map[string]*CaddyServerState)
	}
	// Before Caddy server provenance was recorded, selecting a server for an
	// app did not mean Verna had created it. Conservatively import every
	// referenced server as externally created.
	for _, app := range state.Apps {
		if app == nil || app.CaddyServer == "" {
			continue
		}
		if _, ok := state.CaddyServers[app.CaddyServer]; !ok {
			state.CaddyServers[app.CaddyServer] = &CaddyServerState{
				CreatedByVerna: false,
			}
		}
	}
	return &state, nil
}

func Marshal(state *ServerState) ([]byte, error) {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshaling server state: %w", err)
	}
	data = append(data, '\n')
	return data, nil
}

func ReadState(client *ssh.Client, rootDir string) (*ServerState, error) {
	path := rootDir + "/verna.json"
	output, err := client.Run(fmt.Sprintf("cat %q", path))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return Parse([]byte(output))
}

func WriteState(client *ssh.Client, rootDir string, state *ServerState, meta StateMetadata) error {
	return writeState(client, rootDir, state, meta)
}

const StateLockPath = "/run/lock/verna-state.lock"

// StateLock is a transaction-wide remote lease for commands that derive live
// side effects from server state. Callers must acquire it before ReadState and
// hold it until every related side effect and state write has completed.
type StateLock struct {
	client *ssh.Client
	lease  *ssh.Lock
}

// AcquireStateLock prevents another state-derived mutation from starting on
// the target server until the returned lease is closed.
func AcquireStateLock(client *ssh.Client) (*StateLock, error) {
	if client == nil {
		return nil, fmt.Errorf("SSH client is required for server state lock")
	}
	lease, err := client.AcquireLock(StateLockPath)
	if err != nil {
		return nil, fmt.Errorf("another server state mutation is in progress: %w", err)
	}
	return &StateLock{client: client, lease: lease}, nil
}

// ReadState reads the authoritative state while this transaction holds the
// state mutation lease.
func (lock *StateLock) ReadState(rootDir string) (*ServerState, error) {
	if lock == nil || lock.client == nil || lock.lease == nil {
		return nil, fmt.Errorf("server state lock is not held")
	}
	return ReadState(lock.client, rootDir)
}

// WriteState commits state while this transaction continues to hold the lease.
// The CAS remains as a defensive check, but deliberately does not reacquire
// the same remote flock.
func (lock *StateLock) WriteState(rootDir string, state *ServerState, meta StateMetadata) error {
	if lock == nil || lock.client == nil || lock.lease == nil {
		return fmt.Errorf("server state lock is not held")
	}
	return writeStateUnderLock(lock.client, rootDir, state, meta)
}

// Close releases the transaction-wide state mutation lease.
func (lock *StateLock) Close() error {
	if lock == nil || lock.lease == nil {
		return nil
	}
	err := lock.lease.Close()
	lock.lease = nil
	lock.client = nil
	return err
}

var stateConflictPattern = regexp.MustCompile(`VERNA_STATE_CONFLICT expected=([0-9]+) current=([0-9]+)`)

type StateConflictError struct {
	Expected uint64
	Current  uint64
}

func (err *StateConflictError) Error() string {
	return fmt.Sprintf(
		"server state changed concurrently (expected revision %d, found %d); retry the command",
		err.Expected,
		err.Current,
	)
}

type stateRemote interface {
	RunWithInput(string, io.Reader) (string, error)
}

func writeState(remote stateRemote, rootDir string, state *ServerState, meta StateMetadata) (retErr error) {
	return writeStateWithLockMode(remote, rootDir, state, meta, false)
}

func writeStateUnderLock(remote stateRemote, rootDir string, state *ServerState, meta StateMetadata) (retErr error) {
	return writeStateWithLockMode(remote, rootDir, state, meta, true)
}

func writeStateWithLockMode(
	remote stateRemote,
	rootDir string,
	state *ServerState,
	meta StateMetadata,
	lockHeld bool,
) (retErr error) {
	if state == nil {
		return fmt.Errorf("server state is required")
	}
	if rootDir == "" || rootDir == "/" || !path.IsAbs(rootDir) ||
		path.Clean(rootDir) != rootDir || strings.ContainsAny(rootDir, "\r\n\x00") {
		return fmt.Errorf("server state root directory must be a safe absolute path")
	}
	if state.Revision == ^uint64(0) {
		return fmt.Errorf("server state revision cannot be incremented")
	}

	previousRevision := state.Revision
	previousLastModifiedBy := state.LastModifiedBy
	state.Revision++
	state.LastModifiedBy = &meta
	defer func() {
		if retErr != nil {
			state.Revision = previousRevision
			state.LastModifiedBy = previousLastModifiedBy
		}
	}()

	data, err := Marshal(state)
	if err != nil {
		return err
	}

	path := rootDir + "/verna.json"
	command := stateCASCommand(path, previousRevision, lockHeld)
	if _, err := remote.RunWithInput(command, bytes.NewReader(data)); err != nil {
		if conflict := parseStateConflict(err); conflict != nil {
			return conflict
		}
		return fmt.Errorf("atomically writing server state revision %d: %w", state.Revision, err)
	}
	return nil
}

func stateCASCommand(path string, expected uint64, lockHeld bool) string {
	const script = `set -eu
path=$1
expected=$2
tmp=$(mktemp "$path.tmp.XXXXXX")
trap 'rm -f -- "$tmp"' EXIT HUP INT TERM
cat > "$tmp"
chmod 0600 "$tmp"
if test -f "$path"; then
	current=$(sed -n 's/^[[:space:]]*"revision"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\)[[:space:]]*,\{0,1\}[[:space:]]*$/\1/p' "$path" | head -n 1)
	if test -z "$current"; then current=0; fi
else
	current=0
fi
if test "$current" != "$expected"; then
	printf 'VERNA_STATE_CONFLICT expected=%s current=%s\n' "$expected" "$current" >&2
	exit 73
fi
if test -f "$path"; then
	cp -- "$path" "$path.bak.$(date +%s%N).$$"
fi
sync -f "$tmp"
mv -- "$tmp" "$path"
trap - EXIT HUP INT TERM
set +e
sync -f "$(dirname -- "$path")"
ls -1t "$path".bak.* 2>/dev/null | tail -n +11 | while IFS= read -r old; do
	rm -f -- "$old"
done
exit 0`
	command := "sh -c " + stateShellQuote(script) +
		" sh " + stateShellQuote(path) + " " + strconv.FormatUint(expected, 10)
	if lockHeld {
		return command
	}
	return "flock --exclusive " + stateShellQuote(StateLockPath) + " " + command
}

func parseStateConflict(err error) error {
	if err == nil {
		return nil
	}
	match := stateConflictPattern.FindStringSubmatch(err.Error())
	if len(match) != 3 {
		return nil
	}
	expected, expectedErr := strconv.ParseUint(match[1], 10, 64)
	current, currentErr := strconv.ParseUint(match[2], 10, 64)
	if expectedErr != nil || currentErr != nil {
		return nil
	}
	return &StateConflictError{Expected: expected, Current: current}
}

func stateShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}
