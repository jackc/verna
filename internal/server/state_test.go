package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestNewServerState(t *testing.T) {
	state := NewServerState()
	if state.NextPort != DefaultStartPort {
		t.Errorf("expected NextPort %d, got %d", DefaultStartPort, state.NextPort)
	}
	if state.Apps == nil {
		t.Fatal("expected Apps to be initialized")
	}
	if len(state.Apps) != 0 {
		t.Errorf("expected empty Apps, got %d", len(state.Apps))
	}
	if state.Caddy == nil || state.Caddy.Management != CaddyManagementExternal {
		t.Fatalf("expected new state to conservatively use external Caddy management, got %#v", state.Caddy)
	}
	if state.CaddyServers == nil {
		t.Fatal("expected CaddyServers to be initialized")
	}
}

type fakeStateRemote struct {
	command string
	input   []byte
	err     error
}

type localStateRemote struct {
	lockPath string
	path     string
}

func (remote *localStateRemote) RunWithInput(command string, reader io.Reader) (string, error) {
	command = strings.Replace(command, StateLockPath, remote.lockPath, 1)
	cmd := exec.Command("sh", "-c", command)
	cmd.Stdin = reader
	if remote.path != "" {
		cmd.Env = append(os.Environ(), "PATH="+remote.path)
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("local state command: %w: %s", err, output)
	}
	return string(output), nil
}

func (remote *fakeStateRemote) RunWithInput(command string, reader io.Reader) (string, error) {
	remote.command = command
	data, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}
	remote.input = data
	return "", remote.err
}

func TestWriteStateIncrementsRevisionInsideCASPayload(t *testing.T) {
	state := NewServerState()
	state.Revision = 7
	previousMeta := &StateMetadata{Verna: "old", Username: "previous"}
	state.LastModifiedBy = previousMeta
	meta := StateMetadata{Verna: "new", Username: "operator"}
	remote := &fakeStateRemote{}

	if err := writeState(remote, "/var/lib/verna", state, meta); err != nil {
		t.Fatalf("writeState failed: %v", err)
	}
	if state.Revision != 8 || state.LastModifiedBy == nil ||
		*state.LastModifiedBy != meta {
		t.Fatalf("state was not advanced after successful CAS: %#v", state)
	}
	written, err := Parse(remote.input)
	if err != nil {
		t.Fatalf("written state is invalid: %v", err)
	}
	if written.Revision != 8 || written.LastModifiedBy == nil ||
		*written.LastModifiedBy != meta {
		t.Fatalf("unexpected CAS payload: %#v", written)
	}
	for _, fragment := range []string{
		"flock --exclusive",
		StateLockPath,
		"/var/lib/verna/verna.json",
		" 7",
		"VERNA_STATE_CONFLICT",
		`mv -- "$tmp" "$path"`,
	} {
		if !strings.Contains(remote.command, fragment) {
			t.Fatalf("CAS command missing %q: %s", fragment, remote.command)
		}
	}
}

func TestWriteStateUnderLockDoesNotReacquireRemoteLease(t *testing.T) {
	state := NewServerState()
	remote := &fakeStateRemote{}

	if err := writeStateUnderLock(remote, "/var/lib/verna", state, StateMetadata{}); err != nil {
		t.Fatalf("writeStateUnderLock failed: %v", err)
	}
	if strings.Contains(remote.command, "flock") {
		t.Fatalf("locked state write tried to reacquire its lease: %s", remote.command)
	}
	if !strings.Contains(remote.command, "VERNA_STATE_CONFLICT") {
		t.Fatalf("locked state write lost its defensive CAS: %s", remote.command)
	}
}

func TestWriteStateConflictRestoresInMemoryState(t *testing.T) {
	previousMeta := &StateMetadata{Verna: "old", Username: "previous"}
	state := NewServerState()
	state.Revision = 4
	state.LastModifiedBy = previousMeta
	remote := &fakeStateRemote{err: errors.New(
		"remote command failed: VERNA_STATE_CONFLICT expected=4 current=5",
	)}

	err := writeState(remote, "/var/lib/verna", state, StateMetadata{Verna: "new"})
	var conflict *StateConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected StateConflictError, got %v", err)
	}
	if conflict.Expected != 4 || conflict.Current != 5 {
		t.Fatalf("unexpected conflict: %#v", conflict)
	}
	if state.Revision != 4 || state.LastModifiedBy != previousMeta {
		t.Fatalf("failed CAS changed in-memory state: %#v", state)
	}
}

func TestWriteStateRemoteFailureRestoresInMemoryState(t *testing.T) {
	state := NewServerState()
	state.Revision = 2
	remote := &fakeStateRemote{err: errors.New("connection lost")}
	err := writeState(remote, "/var/lib/verna", state, StateMetadata{Verna: "new"})
	if err == nil || !strings.Contains(err.Error(), "atomically writing") {
		t.Fatalf("unexpected write error: %v", err)
	}
	if state.Revision != 2 || state.LastModifiedBy != nil {
		t.Fatalf("failed write changed in-memory state: %#v", state)
	}
}

func TestWriteStateIgnoresBackupPruneFailureAfterCommit(t *testing.T) {
	rootDir := t.TempDir()
	binDir := t.TempDir()
	remote := &localStateRemote{
		lockPath: filepath.Join(rootDir, "state.lock"),
		path:     binDir + ":" + os.Getenv("PATH"),
	}
	rmPath := filepath.Join(binDir, "rm")
	rmLogPath := filepath.Join(rootDir, "rm.log")
	rmScript := fmt.Sprintf(`#!/bin/sh
case "$*" in
	*.bak.*)
		printf '%%s\n' "$*" >> %q
		exit 1
		;;
esac
exec /bin/rm "$@"
`, rmLogPath)
	if err := os.WriteFile(rmPath, []byte(rmScript), 0o755); err != nil {
		t.Fatal(err)
	}

	initial := NewServerState()
	initialData, err := Marshal(initial)
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(rootDir, "verna.json")
	if err := os.WriteFile(statePath, initialData, 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 11; i++ {
		backupPath := fmt.Sprintf("%s.bak.%02d", statePath, i)
		if err := os.WriteFile(backupPath, initialData, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	state := NewServerState()
	if err := writeState(remote, rootDir, state, StateMetadata{Verna: "committed"}); err != nil {
		t.Fatalf("state write reported failure after commit: %v", err)
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.Revision != 1 || persisted.LastModifiedBy == nil ||
		persisted.LastModifiedBy.Verna != "committed" {
		t.Fatalf("new revision was not committed: %#v", persisted)
	}
	rmLog, err := os.ReadFile(rmLogPath)
	if err != nil {
		t.Fatalf("backup pruning did not exercise the failing rm: %v", err)
	}
	if !strings.Contains(string(rmLog), ".bak.") {
		t.Fatalf("unexpected backup prune log: %q", rmLog)
	}
}

func TestWriteStateRejectsUnsafeRoot(t *testing.T) {
	for _, root := range []string{"", "/", "relative", "/var/lib/../tmp", "/var/lib/verna\n/tmp"} {
		state := NewServerState()
		if err := writeState(&fakeStateRemote{}, root, state, StateMetadata{}); err == nil {
			t.Fatalf("expected root %q to be rejected", root)
		}
		if state.Revision != 0 {
			t.Fatalf("invalid root changed revision for %q", root)
		}
	}
}

func TestWriteStateCASRejectsAStaleConcurrentSnapshot(t *testing.T) {
	rootDir := t.TempDir()
	remote := &localStateRemote{lockPath: filepath.Join(rootDir, "state.lock")}
	first := NewServerState()
	second := NewServerState()

	if err := writeState(remote, rootDir, first, StateMetadata{Verna: "first"}); err != nil {
		t.Fatalf("first writeState failed: %v", err)
	}
	err := writeState(remote, rootDir, second, StateMetadata{Verna: "stale"})
	var conflict *StateConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected stale snapshot conflict, got %v", err)
	}
	if conflict.Expected != 0 || conflict.Current != 1 {
		t.Fatalf("unexpected stale conflict: %#v", conflict)
	}

	data, err := os.ReadFile(filepath.Join(rootDir, "verna.json"))
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.Revision != 1 || persisted.LastModifiedBy == nil ||
		persisted.LastModifiedBy.Verna != "first" {
		t.Fatalf("stale writer replaced state: %#v", persisted)
	}
	if second.Revision != 0 || second.LastModifiedBy != nil {
		t.Fatalf("stale in-memory snapshot was not restored: %#v", second)
	}
}

func TestMarshalParseRoundTrip(t *testing.T) {
	state := NewServerState()
	state.LastModifiedBy = &StateMetadata{
		Verna:    "v1.0.0",
		Username: "runner",
		Actor:    "production-release-pipeline",
	}
	state.Apps["testapp"] = &AppState{
		Domains:            []string{"test.example.com"},
		HealthCheckPath:    "/health",
		HealthCheckTimeout: 15,
		ReleaseRetention:   5,
		User:               "testapp",
		Group:              "testapp",
		Env:                map[string]string{"KEY": "value"},
		SetupScript:        "#!/bin/sh\necho hi\n",
		SetupScriptRunHash: "sha256:abc123",
		ActiveSlot:         "blue",
		Slots: map[string]SlotState{
			"blue": {
				Port:       18001,
				Release:    "20260307T120102Z-1f2e3d4",
				DeployedAt: "2026-03-07T12:01:15Z",
			},
			"green": {
				Port: 18002,
			},
		},
	}

	data, err := Marshal(state)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	parsed, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if parsed.NextPort != state.NextPort {
		t.Errorf("NextPort: expected %d, got %d", state.NextPort, parsed.NextPort)
	}
	if parsed.LastModifiedBy == nil || *parsed.LastModifiedBy != *state.LastModifiedBy {
		t.Errorf("LastModifiedBy: expected %#v, got %#v", state.LastModifiedBy, parsed.LastModifiedBy)
	}

	app, ok := parsed.Apps["testapp"]
	if !ok {
		t.Fatal("expected testapp in parsed state")
	}

	if app.ActiveSlot != "blue" {
		t.Errorf("ActiveSlot: expected blue, got %s", app.ActiveSlot)
	}
	if len(app.Domains) != 1 || app.Domains[0] != "test.example.com" {
		t.Errorf("Domains: expected [test.example.com], got %v", app.Domains)
	}
	if app.Env["KEY"] != "value" {
		t.Errorf("Env[KEY]: expected value, got %s", app.Env["KEY"])
	}
	if app.SetupScript != "#!/bin/sh\necho hi\n" {
		t.Errorf("SetupScript not preserved: %q", app.SetupScript)
	}
	if app.SetupScriptRunHash != "sha256:abc123" {
		t.Errorf("SetupScriptRunHash not preserved: %q", app.SetupScriptRunHash)
	}

	blue := app.Slots["blue"]
	if blue.Port != 18001 {
		t.Errorf("blue port: expected 18001, got %d", blue.Port)
	}
	if blue.Release != "20260307T120102Z-1f2e3d4" {
		t.Errorf("blue release: expected 20260307T120102Z-1f2e3d4, got %s", blue.Release)
	}

	green := app.Slots["green"]
	if green.Port != 18002 {
		t.Errorf("green port: expected 18002, got %d", green.Port)
	}
	if green.Release != "" {
		t.Errorf("green release: expected empty, got %s", green.Release)
	}
}

func TestParseStateMetadataWithoutActor(t *testing.T) {
	state, err := Parse([]byte(`{
		"revision": 1,
		"next_port": 18001,
		"apps": {},
		"last_modified_by": {"verna": "v0.7.0", "username": "operator"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if state.LastModifiedBy == nil ||
		state.LastModifiedBy.Username != "operator" ||
		state.LastModifiedBy.Actor != "" {
		t.Fatalf("legacy metadata did not parse backward-compatibly: %#v", state.LastModifiedBy)
	}
}

func TestParseEmptyState(t *testing.T) {
	data := []byte(`{"next_port": 18001, "apps": {}}`)
	state, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(state.Apps) != 0 {
		t.Errorf("expected empty Apps, got %d", len(state.Apps))
	}
	if state.NextPort != 18001 {
		t.Errorf("expected NextPort 18001, got %d", state.NextPort)
	}
}

func TestParseNullApps(t *testing.T) {
	data := []byte(`{"next_port": 18001}`)
	state, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if state.Apps == nil {
		t.Fatal("expected Apps to be initialized even when null in JSON")
	}
}

func TestParseMigratesMissingCaddyOwnership(t *testing.T) {
	data := []byte(`{
		"next_port": 18003,
		"apps": {
			"legacy": {
				"caddy_server": "public",
				"slots": {}
			}
		}
	}`)
	state, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if state.Caddy == nil || state.Caddy.Management != CaddyManagementExternal {
		t.Fatalf("expected missing Caddy lifecycle state to migrate to external, got %#v", state.Caddy)
	}
	serverState, ok := state.CaddyServers["public"]
	if !ok {
		t.Fatal("expected referenced legacy Caddy server to gain provenance")
	}
	if serverState.CreatedByVerna {
		t.Fatal("expected referenced legacy Caddy server to be treated as externally created")
	}
	if serverState.Bootstrap != nil {
		t.Fatalf("expected no guessed bootstrap for legacy server, got %#v", serverState.Bootstrap)
	}
}

func TestCaddyStateRoundTrip(t *testing.T) {
	state := NewServerState()
	state.Caddy = &CaddyState{
		Management: CaddyManagementCustom,
		Service:    "caddy-api.service",
		Desired: &CaddyDesired{
			Source:                  CaddySourceBinary,
			CaddyVersion:            "v2.10.2",
			Modules:                 []string{"github.com/caddy-dns/cloudflare@v0.2.2"},
			PackageAutomaticUpdates: true,
		},
		Installed: &CaddyInstalled{
			CaddyVersion:   "v2.10.2",
			PackageVersion: "2.10.2",
			ResolvedModules: []CaddyModule{{
				ModuleName: "dns.providers.cloudflare",
				Package:    "github.com/caddy-dns/cloudflare",
				Version:    "v0.2.2",
			}},
			BinarySHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			InstalledAt:  "2026-07-27T12:00:00Z",
			InstalledBy:  &StateMetadata{Verna: "v0.1.0", Username: "operator"},
		},
	}
	state.CaddyServers["verna"] = &CaddyServerState{
		CreatedByVerna: true,
		Bootstrap:      &CaddyServerBootstrap{Listen: []string{":80", ":443"}},
	}

	data, err := Marshal(state)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	parsed, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if parsed.Caddy.Management != CaddyManagementCustom {
		t.Fatalf("expected custom management, got %q", parsed.Caddy.Management)
	}
	if parsed.Caddy.Installed == nil || len(parsed.Caddy.Installed.ResolvedModules) != 1 {
		t.Fatalf("installed receipt was not preserved: %#v", parsed.Caddy.Installed)
	}
	if got := parsed.CaddyServers["verna"]; got == nil || !got.CreatedByVerna ||
		got.Bootstrap == nil || len(got.Bootstrap.Listen) != 2 {
		t.Fatalf("Caddy server provenance was not preserved: %#v", got)
	}
}

func TestMultipleAppsPreserved(t *testing.T) {
	state := NewServerState()
	state.Apps["app1"] = &AppState{
		Domains: []string{"app1.example.com"},
		User:    "app1",
		Group:   "app1",
		Slots:   map[string]SlotState{},
	}
	state.Apps["app2"] = &AppState{
		Domains: []string{"app2.example.com"},
		User:    "app2",
		Group:   "app2",
		Slots:   map[string]SlotState{},
	}

	data, err := Marshal(state)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	parsed, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if len(parsed.Apps) != 2 {
		t.Errorf("expected 2 apps, got %d", len(parsed.Apps))
	}
	if _, ok := parsed.Apps["app1"]; !ok {
		t.Error("app1 missing after round-trip")
	}
	if _, ok := parsed.Apps["app2"]; !ok {
		t.Error("app2 missing after round-trip")
	}
}

func TestOnDemandStateRejectsLegacyReaders(t *testing.T) {
	// Mirror the field that v0.8.0 decodes, ignoring all new fields.
	var legacy struct {
		Apps map[string]struct {
			Domains []string `json:"domains"`
		} `json:"apps"`
	}
	state := NewServerState()
	state.Apps["hub"] = &AppState{
		Domains:        []string{"hub.example.com", "other.example.com"},
		OnDemandTLSAsk: "/internal/tls-ask",
		ExecPath:       "bin/hub",
		ActiveSlot:     "blue",
		Slots:          map[string]SlotState{"blue": {Port: 18001}},
	}
	data, err := Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var typeErr *json.UnmarshalTypeError
	if err := json.Unmarshal(data, &legacy); !errors.As(err, &typeErr) || !strings.HasSuffix(typeErr.Field, "domains") {
		t.Fatalf("legacy reader should reject on-demand domains, got %v", err)
	}
	parsed, err := Parse(data)
	if err != nil || !reflect.DeepEqual(parsed.Apps["hub"], state.Apps["hub"]) {
		t.Fatalf("on-demand round trip: %v, %s", err, data)
	}
	parsed.Apps["hub"].OnDemandTLSAsk = ""
	data, err = Marshal(parsed)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &legacy); err != nil || !reflect.DeepEqual(legacy.Apps["hub"].Domains, state.Apps["hub"].Domains) {
		t.Fatalf("fixed-domain format was not restored: %v, %s", err, data)
	}
}

func TestOnDemandDomainFormatRequiresPermission(t *testing.T) {
	for _, input := range []string{
		`{"apps":{"hub":{"domains":{"required":["hub.example.com"]}}}}`,
		`{"apps":{"hub":{"domains":{"required":[]},"on_demand_tls_ask":"/ask"}}}`,
	} {
		if _, err := Parse([]byte(input)); err == nil {
			t.Fatalf("accepted %s", input)
		}
	}
}

func TestTimerStateCompatibility(t *testing.T) {
	for _, ask := range []string{"", "/ask"} {
		for _, slot := range []string{"", "blue"} {
			state := NewServerState()
			app := &AppState{
				ActiveSlot: slot, Domains: []string{"example.com"}, OnDemandTLSAsk: ask,
				Timers: map[string]Timer{
					"backup": {OnCalendar: "daily", RandomizedDelay: "30min", ExecPath: "bin/tool", ExecArgs: []string{"backup", "--all", ""}},
					"clean":  {OnCalendar: "hourly", ExecPath: "clean"},
				},
			}
			state.Apps["demo"] = app
			data, err := Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			got, err := Parse(data)
			if err != nil || !reflect.DeepEqual(got.Apps["demo"], app) {
				t.Fatalf("round trip %s: %#v, %v", data, got, err)
			}
			var legacy struct {
				Apps map[string]struct {
					ActiveSlot string `json:"active_slot"`
				} `json:"apps"`
			}
			if err := json.Unmarshal(data, &legacy); err == nil {
				t.Fatal("old client could silently lose timers")
			}
			app.Timers = nil
			data, err = Marshal(state)
			if err != nil || strings.Contains(string(data), `"timers"`) {
				t.Fatalf("empty timer state: %s, %v", data, err)
			}
			if err := json.Unmarshal(data, &legacy); err != nil || legacy.Apps["demo"].ActiveSlot != slot {
				t.Fatalf("old slot representation not restored: %s, %v", data, err)
			}
		}
	}
}

func TestInvalidScheduledSlot(t *testing.T) {
	for _, data := range []string{
		`{"active_slot":{"name":"blue"}}`,
		`{"active_slot":{},"timers":{"demo":{"on_calendar":"daily","exec_path":"run"}}}`,
	} {
		var app AppState
		if err := json.Unmarshal([]byte(data), &app); err == nil {
			t.Fatalf("accepted ambiguous active slot %s", data)
		}
	}
}

func TestDeployHookStateCompatibility(t *testing.T) {
	for _, combined := range []bool{false, true} {
		app := AppState{ExecPath: "bin/web", DeployHook: "bin/tool", DeployHookArgs: []string{"migrate", "", "$PORT %i"}}
		if combined {
			app.ActiveSlot = "green"
			app.Timers = map[string]Timer{"sync": {ExecPath: "bin/sync", OnCalendar: "daily"}}
			app.Domains, app.OnDemandTLSAsk = []string{"example.com"}, "/ask"
		}
		data, err := json.Marshal(app)
		if err != nil {
			t.Fatal(err)
		}
		var got AppState
		if err := json.Unmarshal(data, &got); err != nil || !reflect.DeepEqual(got, app) {
			t.Fatalf("round trip %s: %#v, %v", data, got, err)
		}
		var legacy struct {
			ExecPath string `json:"exec_path"`
		}
		if err := json.Unmarshal(data, &legacy); err == nil {
			t.Fatal("legacy client could deploy without running the hook")
		}
		app.DeployHook, app.DeployHookArgs = "", nil
		data, err = json.Marshal(app)
		if err != nil || strings.Contains(string(data), "deploy_hook") || json.Unmarshal(data, &legacy) != nil || legacy.ExecPath != app.ExecPath {
			t.Fatalf("clearing hook did not restore legacy path: %s, %v", data, err)
		}
	}
	for _, data := range []string{
		`{"exec_path":{"web":"app"}}`,
		`{"exec_path":{"deploy_hook":"migrate"}}`,
		`{"exec_path":"app","deploy_hook_args":["migrate"]}`,
	} {
		if err := json.Unmarshal([]byte(data), &AppState{}); err == nil {
			t.Fatalf("accepted incomplete command: %s", data)
		}
	}
}

func TestDeployHookUserCompatibility(t *testing.T) {
	app := AppState{User: "web", ExecPath: "web", DeployHook: "tool", DeployHookArgs: []string{"migrate"}, DeployHookUser: "postgres"}
	var old struct {
		ExecPath releasePaths[string] `json:"exec_path"`
	}
	data, err := json.Marshal(app)
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(data, &old) == nil {
		t.Fatal("old client could silently drop the hook user")
	}
	var got AppState
	if err := json.Unmarshal(data, &got); err != nil || !reflect.DeepEqual(app, got) || got.EffectiveDeployHookUser() != "postgres" {
		t.Fatalf("round trip: %s, %#v, %v", data, got, err)
	}
	got.DeployHookUser = ""
	data, err = json.Marshal(got)
	if err != nil || json.Unmarshal(data, &old) != nil || old.ExecPath.DeployHook != "tool" || got.EffectiveDeployHookUser() != "web" {
		t.Fatalf("clearing user: %s, %v", data, err)
	}
	for _, raw := range []string{
		`{"exec_path":{"web":"web","deploy_hook":{"path":"migrate"}}}`,
		`{"exec_path":{"web":"web","deploy_hook":{"user":"postgres"}}}`,
	} {
		if json.Unmarshal([]byte(raw), &got) == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	if _, err := json.Marshal(AppState{DeployHookUser: "root"}); err == nil {
		t.Fatal("accepted user without hook")
	}
}
