package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os/user"
	"sort"
	"strings"

	"github.com/jackc/verna/internal/audit"
	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/ssh"
	"github.com/jackc/verna/internal/systemd"
	"github.com/spf13/cobra"
)

const auditActionAnnotation = "verna.audit.action"

type auditConnection interface {
	Run(string) (string, error)
	RunWithInput(string, io.Reader) (string, error)
	Retain() (*ssh.Client, error)
	Close() error
}

var openAuditConnection = func() (auditConnection, error) {
	return connectFreshToServer()
}

type auditLifecycleContextKey struct{}

type commandAudit struct {
	connection auditConnection
	writer     *audit.Writer
	command    *cobra.Command
	args       []string
	action     string
	app        string
	operation  string
	actor      string
	username   string
	before     *server.ServerState
	canceled   bool
}

type auditLifecycle struct {
	current *commandAudit
}

func withAuditLifecycle(root *cobra.Command) *auditLifecycle {
	lifecycle := &auditLifecycle{}
	parent := root.Context()
	if parent == nil {
		parent = context.Background()
	}
	ctx := context.WithValue(parent, auditLifecycleContextKey{}, lifecycle)
	root.SetContext(ctx)
	return lifecycle
}

func commandAuditLifecycle(cmd *cobra.Command) *auditLifecycle {
	if cmd == nil {
		return nil
	}
	lifecycle, _ := cmd.Root().Context().Value(auditLifecycleContextKey{}).(*auditLifecycle)
	return lifecycle
}

func markAudited(cmd *cobra.Command, action string) *cobra.Command {
	if cmd.Annotations == nil {
		cmd.Annotations = make(map[string]string)
	}
	cmd.Annotations[auditActionAnnotation] = action
	return cmd
}

func auditAction(cmd *cobra.Command) string {
	if cmd == nil || cmd.Annotations == nil {
		return ""
	}
	return cmd.Annotations[auditActionAnnotation]
}

func shouldAuditCommand(cmd *cobra.Command) bool {
	action := auditAction(cmd)
	if action == "" {
		return false
	}
	if action == "server.caddy.sync" {
		dryRun, err := cmd.Flags().GetBool("dry-run")
		return err != nil || !dryRun
	}
	return true
}

func (lifecycle *auditLifecycle) start(cmd *cobra.Command, args []string) {
	if lifecycle == nil || !shouldAuditCommand(cmd) {
		return
	}

	operationID, err := audit.NewOperationID()
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "Warning: audit trail unavailable: %v\n", err)
		return
	}
	connection, err := openAuditConnection()
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "Warning: audit trail unavailable: %v\n", err)
		return
	}

	action := auditAction(cmd)
	before := readAuditState(connection)
	current := &commandAudit{
		connection: connection,
		writer:     audit.NewWriter(connection),
		command:    cmd,
		args:       append([]string(nil), args...),
		action:     action,
		app:        auditApp(action),
		operation:  operationID,
		actor:      flagActor,
		username:   localClientUsername(),
		before:     before,
	}
	lifecycle.current = current

	event := current.event(audit.PhaseStarted, "", before)
	if err := current.writer.Write(event); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "Warning: audit started event was not recorded: %v\n", err)
	}
}

func (lifecycle *auditLifecycle) finish(commandErr error) {
	if lifecycle == nil || lifecycle.current == nil {
		return
	}
	current := lifecycle.current
	lifecycle.current = nil
	defer current.connection.Close()

	outcome := audit.OutcomeSuccess
	if current.canceled {
		outcome = audit.OutcomeCanceled
	} else if commandErr != nil {
		outcome = audit.OutcomeFailure
	}

	after := readAuditState(current.connection)
	event := current.event(audit.PhaseFinished, outcome, after)
	if err := current.writer.Write(event); err != nil {
		fmt.Fprintf(current.command.ErrOrStderr(), "Warning: audit finished event was not recorded: %v\n", err)
	}
}

func (current *commandAudit) event(
	phase audit.Phase,
	outcome audit.Outcome,
	after *server.ServerState,
) audit.Event {
	event := audit.Event{
		OperationID:    current.operation,
		Action:         current.action,
		Phase:          phase,
		Outcome:        outcome,
		Actor:          current.actor,
		ClientUsername: current.username,
		Version:        version,
		App:            current.app,
		Details:        buildAuditDetails(current, phase, after),
	}
	if current.before != nil {
		revision := current.before.Revision
		event.StateRevisionBefore = &revision
	}
	if phase == audit.PhaseFinished && after != nil {
		revision := after.Revision
		event.StateRevisionAfter = &revision
	}
	return event
}

func markAuditCanceled(cmd *cobra.Command) {
	lifecycle := commandAuditLifecycle(cmd)
	if lifecycle != nil && lifecycle.current != nil {
		lifecycle.current.canceled = true
	}
}

func cancelAndFinishAudit(cmd *cobra.Command) {
	lifecycle := commandAuditLifecycle(cmd)
	if lifecycle == nil || lifecycle.current == nil {
		return
	}
	lifecycle.current.canceled = true
	lifecycle.finish(nil)
}

func (current *commandAudit) reconnect() (*ssh.Client, error) {
	replacement, err := openAuditConnection()
	if err != nil {
		return nil, err
	}
	retained, err := replacement.Retain()
	if err != nil {
		_ = replacement.Close()
		return nil, err
	}

	previous := current.connection
	current.connection = replacement
	current.writer = audit.NewWriter(replacement)
	if previous != nil {
		_ = previous.Close()
	}
	return retained, nil
}

func readAuditState(connection auditConnection) *server.ServerState {
	if connection == nil {
		return nil
	}
	output, err := connection.Run(fmt.Sprintf("cat %s/verna.json", defaultRootDir))
	if err != nil {
		return nil
	}
	state, err := server.Parse([]byte(output))
	if err != nil {
		return nil
	}
	return state
}

func auditApp(action string) string {
	if strings.HasPrefix(action, "app.") {
		return flagApp
	}
	return ""
}

func localClientUsername() string {
	if current, err := user.Current(); err == nil &&
		strings.TrimSpace(current.Username) != "" &&
		audit.ValidateActor(current.Username) == nil {
		return current.Username
	}
	return "unknown"
}

func buildAuditDetails(
	current *commandAudit,
	phase audit.Phase,
	after *server.ServerState,
) map[string]any {
	details := requestedAuditDetails(current.command, current.args, current.action)
	beforeApp := appFromState(current.before, current.app)
	afterApp := appFromState(after, current.app)

	switch current.action {
	case "server.init":
		details["initialized_before"] = current.before != nil
		if phase == audit.PhaseFinished {
			details["initialized_after"] = after != nil
		}
	case "server.caddy.install", "server.caddy.adopt",
		"server.caddy.upgrade", "server.caddy.rollback":
		if current.before != nil {
			details["before"] = caddyAuditView(current.before.Caddy)
		}
		if phase == audit.PhaseFinished && after != nil {
			details["after"] = caddyAuditView(after.Caddy)
		}
	case "app.init":
		if phase == audit.PhaseFinished && afterApp != nil {
			details["after"] = appAuditView(afterApp)
		}
	case "app.delete":
		if beforeApp != nil {
			details["before"] = appAuditView(beforeApp)
		}
		if phase == audit.PhaseFinished {
			details["deleted"] = afterApp == nil
		}
	case "app.config.set":
		if beforeApp != nil {
			details["before"] = appAuditView(beforeApp)
		}
		if phase == audit.PhaseFinished && afterApp != nil {
			details["after"] = appAuditView(afterApp)
		}
	case "app.env.set", "app.env.unset":
		if beforeApp != nil {
			details["env_keys_before"] = sortedMapKeys(beforeApp.Env)
		}
		if phase == audit.PhaseFinished && afterApp != nil {
			details["env_keys_after"] = sortedMapKeys(afterApp.Env)
		}
	case "app.setup.run":
		if beforeApp != nil {
			details["setup_script_before"] = contentFingerprint(beforeApp.SetupScript)
			details["run_hash_before"] = beforeApp.SetupScriptRunHash
		}
		if phase == audit.PhaseFinished && afterApp != nil {
			details["setup_script_after"] = contentFingerprint(afterApp.SetupScript)
			details["run_hash_after"] = afterApp.SetupScriptRunHash
		}
	case "app.deploy", "app.rollback":
		if beforeApp != nil {
			details["before"] = deploymentAuditView(beforeApp)
		}
		if phase == audit.PhaseFinished && afterApp != nil {
			details["after"] = deploymentAuditView(afterApp)
		}
	}
	if len(details) == 0 {
		return nil
	}
	return details
}

func requestedAuditDetails(cmd *cobra.Command, args []string, action string) map[string]any {
	details := make(map[string]any)
	switch action {
	case "server.caddy.install":
		addStringFlag(details, cmd, "source")
	case "server.caddy.adopt":
		addStringFlag(details, cmd, "management")
		addStringFlag(details, cmd, "service")
	case "server.caddy.rollback":
		addBoolFlag(details, cmd, "force")
	case "server.caddy.sync":
		addBoolFlag(details, cmd, "prune")
	case "app.init":
		addStringArrayFlag(details, cmd, "domain", "domains")
		addStringFlag(details, cmd, "exec-path")
		addStringFlag(details, cmd, "health-check-path")
		addIntFlag(details, cmd, "health-check-timeout")
		addIntFlag(details, cmd, "release-retention")
		addStringFlag(details, cmd, "memory-max")
		addStringFlag(details, cmd, "cpu-quota")
		addStringFlag(details, cmd, "caddy-server")
		if ask, err := cmd.Flags().GetString("on-demand-tls-ask"); err == nil && ask != "" {
			details["on_demand_tls_ask"] = contentFingerprint(ask)
		}
		if values, err := cmd.Flags().GetStringArray("exec-arg"); err == nil {
			details["exec_args"] = sliceFingerprint(values)
		}
	case "app.config.set":
		var changed []string
		for _, name := range []string{
			"domain", "on-demand-tls-ask", "exec-path", "health-check-path", "health-check-timeout",
			"release-retention", "exec-arg", "memory-max", "cpu-quota",
			"systemd-dropin-path", "setup-script-path",
		} {
			if flag := cmd.Flags().Lookup(name); flag != nil && flag.Changed {
				changed = append(changed, name)
			}
		}
		sort.Strings(changed)
		details["changed_fields"] = changed
	case "app.timer.set", "app.timer.run", "app.timer.unset":
		var name string
		if action == "app.timer.set" {
			name, _ = cmd.Flags().GetString("name")
			details["command"] = sliceFingerprint(args)
		} else if len(args) == 1 {
			name = args[0]
		}
		if _, err := systemd.TimerBase(flagApp, name); err == nil {
			details["timer"] = name
		}
	case "app.env.set":
		addRequestedEnvKeys(details, args, true)
	case "app.env.unset":
		addRequestedEnvKeys(details, args, false)
	}
	return details
}

func addRequestedEnvKeys(details map[string]any, args []string, assignments bool) {
	keys := make([]string, 0, len(args))
	invalidCount := 0
	for _, arg := range args {
		key := arg
		if assignments {
			key, _, _ = strings.Cut(arg, "=")
		}
		if validateEnvName(key) != nil {
			invalidCount++
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) > 0 {
		sort.Strings(keys)
		details["env_keys"] = keys
	}
	if invalidCount > 0 {
		details["invalid_env_key_count"] = invalidCount
	}
}

func addStringFlag(details map[string]any, cmd *cobra.Command, name string) {
	if value, err := cmd.Flags().GetString(name); err == nil && value != "" {
		details[strings.ReplaceAll(name, "-", "_")] = value
	}
}

func addStringArrayFlag(details map[string]any, cmd *cobra.Command, name, key string) {
	if value, err := cmd.Flags().GetStringArray(name); err == nil && len(value) > 0 {
		details[key] = value
	}
}

func addBoolFlag(details map[string]any, cmd *cobra.Command, name string) {
	if value, err := cmd.Flags().GetBool(name); err == nil {
		details[strings.ReplaceAll(name, "-", "_")] = value
	}
}

func addIntFlag(details map[string]any, cmd *cobra.Command, name string) {
	if value, err := cmd.Flags().GetInt(name); err == nil {
		details[strings.ReplaceAll(name, "-", "_")] = value
	}
}

func appFromState(state *server.ServerState, app string) *server.AppState {
	if state == nil || app == "" {
		return nil
	}
	return state.Apps[app]
}

func appAuditView(app *server.AppState) map[string]any {
	view := map[string]any{
		"domains":              append([]string(nil), app.Domains...),
		"exec_path":            app.ExecPath,
		"health_check_path":    app.HealthCheckPath,
		"health_check_timeout": app.HealthCheckTimeout,
		"release_retention":    app.ReleaseRetention,
		"exec_args":            sliceFingerprint(app.ExecArgs),
		"memory_max":           app.MemoryMax,
		"cpu_quota":            app.CPUQuota,
		"caddy_server":         app.CaddyServer,
		"env_keys":             sortedMapKeys(app.Env),
		"systemd_dropin":       contentFingerprint(app.SystemdDropIn),
		"setup_script":         contentFingerprint(app.SetupScript),
	}
	if app.OnDemandTLSAsk != "" {
		view["on_demand_tls_ask"] = contentFingerprint(app.OnDemandTLSAsk)
	}
	for key, value := range deploymentAuditView(app) {
		view[key] = value
	}
	return view
}

func deploymentAuditView(app *server.AppState) map[string]any {
	slots := make(map[string]any)
	for _, name := range []string{"blue", "green"} {
		slot, ok := app.Slots[name]
		if !ok {
			continue
		}
		slots[name] = map[string]any{
			"port":                  slot.Port,
			"release":               slot.Release,
			"deployed_at":           slot.DeployedAt,
			"caddy_template_sha256": hashString(slot.CaddyHandleTemplate),
		}
	}
	return map[string]any{
		"active_slot": app.ActiveSlot,
		"slots":       slots,
	}
}

func caddyAuditView(state *server.CaddyState) map[string]any {
	if state == nil {
		return map[string]any{"management": server.CaddyManagementExternal}
	}
	view := map[string]any{
		"management": state.Management,
		"service":    state.Service,
	}
	if state.Desired != nil {
		view["desired"] = map[string]any{
			"source":                    state.Desired.Source,
			"caddy_version":             state.Desired.CaddyVersion,
			"binary_sha256":             state.Desired.BinarySHA256,
			"module_count":              len(state.Desired.Modules),
			"modules_sha256":            sliceFingerprint(state.Desired.Modules)["sha256"],
			"package_automatic_updates": state.Desired.PackageAutomaticUpdates,
		}
	}
	if state.Installed != nil {
		view["installed"] = map[string]any{
			"caddy_version":   state.Installed.CaddyVersion,
			"package_version": state.Installed.PackageVersion,
			"binary_sha256":   state.Installed.BinarySHA256,
			"installed_at":    state.Installed.InstalledAt,
			"module_count":    len(state.Installed.ResolvedModules),
		}
	}
	return view
}

func sortedMapKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sliceFingerprint(values []string) map[string]any {
	data, _ := json.Marshal(values)
	return map[string]any{
		"count":  len(values),
		"sha256": hashBytes(data),
	}
}

func contentFingerprint(content string) map[string]any {
	return map[string]any{
		"bytes":  len(content),
		"sha256": hashString(content),
	}
}

func hashString(value string) string {
	return hashBytes([]byte(value))
}

func hashBytes(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}
