package main

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/jackc/verna/internal/audit"
	"github.com/jackc/verna/internal/ssh"
	"github.com/spf13/cobra"
)

type fakeAuditConnection struct {
	stateJSON       string
	events          []string
	closed          bool
	failJournal     bool
	failHealthCheck bool
	onJournalRecord func(int)
	retained        *ssh.Client
	retainCalls     int
}

func (connection *fakeAuditConnection) Run(command string) (string, error) {
	if command == "true" {
		if connection.failHealthCheck {
			return "", errors.New("SSH transport is stale")
		}
		return "", nil
	}
	if command != "cat /var/lib/verna/verna.json" {
		return "", errors.New("unexpected command")
	}
	if connection.stateJSON == "" {
		return "", errors.New("state missing")
	}
	return connection.stateJSON, nil
}

func (connection *fakeAuditConnection) RunWithInput(command string, reader io.Reader) (string, error) {
	data, _ := io.ReadAll(reader)
	connection.events = append(connection.events, string(data))
	if connection.onJournalRecord != nil {
		connection.onJournalRecord(len(connection.events))
	}
	if connection.failJournal {
		return "", errors.New("logger unavailable")
	}
	return "", nil
}

func (connection *fakeAuditConnection) Close() error {
	connection.closed = true
	return nil
}

func (connection *fakeAuditConnection) Retain() (*ssh.Client, error) {
	connection.retainCalls++
	if connection.retained == nil {
		return nil, errors.New("no command lease configured")
	}
	return connection.retained, nil
}

func TestAuditLifecyclePairsEventsAndFinishesAfterCommandDefers(t *testing.T) {
	oldOpen := openAuditConnection
	oldActor := flagActor
	defer func() {
		openAuditConnection = oldOpen
		flagActor = oldActor
	}()

	connection := &fakeAuditConnection{
		stateJSON: `{"revision":4,"next_port":18001,"apps":{}}`,
	}
	primaryClosed := false
	connection.onJournalRecord = func(count int) {
		if count == 2 && !primaryClosed {
			t.Error("finished event was written before command-local cleanup")
		}
	}
	openAuditConnection = func() (auditConnection, error) { return connection, nil }
	flagActor = "ci-release"

	root, lifecycle := newAuditTestRoot(func(cmd *cobra.Command) error {
		defer func() { primaryClosed = true }()
		return nil
	})
	root.SetArgs([]string{"mutate"})

	if err := executeRootCommand(root); err != nil {
		t.Fatal(err)
	}
	if lifecycle.current != nil {
		t.Fatal("audit lifecycle retained a completed operation")
	}
	if !connection.closed {
		t.Fatal("audit connection was not closed")
	}
	if len(connection.events) != 2 {
		t.Fatalf("got %d events, want paired events", len(connection.events))
	}
	assertPairedEvents(t, connection.events, "success")
}

func TestAuditLifecycleFailureAndCancellation(t *testing.T) {
	tests := []struct {
		name    string
		run     func(*cobra.Command) error
		outcome string
		wantErr bool
	}{
		{
			name: "failure",
			run: func(*cobra.Command) error {
				return errors.New("secret raw failure")
			},
			outcome: "failure",
			wantErr: true,
		},
		{
			name: "canceled",
			run: func(cmd *cobra.Command) error {
				markAuditCanceled(cmd)
				return nil
			},
			outcome: "canceled",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldOpen := openAuditConnection
			oldActor := flagActor
			defer func() {
				openAuditConnection = oldOpen
				flagActor = oldActor
			}()

			connection := &fakeAuditConnection{
				stateJSON: `{"revision":1,"next_port":18001,"apps":{}}`,
			}
			openAuditConnection = func() (auditConnection, error) { return connection, nil }
			flagActor = "operator"
			root, _ := newAuditTestRoot(tt.run)
			root.SetArgs([]string{"mutate"})
			err := executeRootCommand(root)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			assertPairedEvents(t, connection.events, tt.outcome)
			for _, event := range connection.events {
				if strings.Contains(event, "secret raw failure") {
					t.Fatal("raw command error leaked into journal event")
				}
			}
		})
	}
}

func TestCancelAndFinishAuditWritesCanceledCompletionOnce(t *testing.T) {
	oldOpen := openAuditConnection
	oldActor := flagActor
	defer func() {
		openAuditConnection = oldOpen
		flagActor = oldActor
	}()

	connection := &fakeAuditConnection{
		stateJSON: `{"revision":1,"next_port":18001,"apps":{}}`,
	}
	openAuditConnection = func() (auditConnection, error) { return connection, nil }
	flagActor = "operator"

	root, lifecycle := newAuditTestRoot(func(*cobra.Command) error { return nil })
	command, _, err := root.Find([]string{"mutate"})
	if err != nil {
		t.Fatal(err)
	}
	lifecycle.start(command, nil)
	cancelAndFinishAudit(command)
	cancelAndFinishAudit(command)

	if lifecycle.current != nil {
		t.Fatal("canceled audit operation remained active")
	}
	if !connection.closed {
		t.Fatal("audit connection was not closed")
	}
	assertPairedEvents(t, connection.events, "canceled")
}

func TestAuditFailureWarnsButDoesNotChangeCommandResult(t *testing.T) {
	oldOpen := openAuditConnection
	oldActor := flagActor
	defer func() {
		openAuditConnection = oldOpen
		flagActor = oldActor
	}()

	flagActor = "operator"
	openAuditConnection = func() (auditConnection, error) {
		return nil, errors.New("SSH audit connection failed")
	}
	ran := false
	root, _ := newAuditTestRoot(func(cmd *cobra.Command) error {
		ran = true
		return nil
	})
	var stderr bytes.Buffer
	root.SetErr(&stderr)
	root.SetArgs([]string{"mutate"})

	if err := executeRootCommand(root); err != nil {
		t.Fatalf("audit failure changed successful command result: %v", err)
	}
	if !ran {
		t.Fatal("command did not run after audit failure")
	}
	if !strings.Contains(stderr.String(), "Warning: audit trail unavailable") {
		t.Fatalf("missing audit warning: %q", stderr.String())
	}
}

func TestReadOnlyCommandIgnoresInvalidActorEnvironment(t *testing.T) {
	oldActor := flagActor
	defer func() { flagActor = oldActor }()
	t.Setenv("VERNA_ACTOR", "\n")

	root := newRootCmd()
	root.SetArgs([]string{"version"})
	if err := executeRootCommand(root); err != nil {
		t.Fatalf("read-only version command rejected unused actor: %v", err)
	}

	root = newRootCmd()
	root.SetArgs([]string{"server", "init"})
	err := executeRootCommand(root)
	if err == nil || !strings.Contains(err.Error(), "invalid --actor") {
		t.Fatalf("mutating command error = %v, want invalid actor rejection", err)
	}
}

func TestAuditActorFilterDoesNotInheritGlobalActorEnvironment(t *testing.T) {
	oldActor := flagActor
	defer func() { flagActor = oldActor }()
	t.Setenv("VERNA_ACTOR", "deployment-pipeline")

	root := newRootCmd()
	command, _, err := root.Find([]string{"server", "audit"})
	if err != nil {
		t.Fatal(err)
	}
	applyEnvDefaults(command)

	filter, err := command.Flags().GetString("actor")
	if err != nil {
		t.Fatal(err)
	}
	if filter != "" {
		t.Fatalf("audit actor filter inherited VERNA_ACTOR as %q", filter)
	}
	if flagActor != "deployment-pipeline" {
		t.Fatalf("global actor = %q, want deployment-pipeline", flagActor)
	}
}

func TestAuditedCommandBorrowsAuditTransport(t *testing.T) {
	oldOpen := openAuditConnection
	oldActor := flagActor
	defer func() {
		openAuditConnection = oldOpen
		flagActor = oldActor
	}()

	retained := &ssh.Client{}
	connection := &fakeAuditConnection{
		stateJSON: `{"revision":1,"next_port":18001,"apps":{}}`,
		retained:  retained,
	}
	openAuditConnection = func() (auditConnection, error) { return connection, nil }
	flagActor = "operator"

	var commandClient *ssh.Client
	root, _ := newAuditTestRoot(func(cmd *cobra.Command) error {
		var err error
		commandClient, err = connectToServer(cmd)
		if commandClient != nil {
			defer commandClient.Close()
		}
		return err
	})
	root.SetArgs([]string{"mutate"})
	if err := executeRootCommand(root); err != nil {
		t.Fatal(err)
	}
	if commandClient != retained {
		t.Fatal("audited command did not receive the retained audit transport")
	}
	if connection.retainCalls != 1 {
		t.Fatalf("retain calls = %d, want 1", connection.retainCalls)
	}
}

func TestAuditedCommandReconnectsWhenAuditTransportIsStale(t *testing.T) {
	oldOpenAudit := openAuditConnection
	oldActor := flagActor
	defer func() {
		openAuditConnection = oldOpenAudit
		flagActor = oldActor
	}()

	stale := &fakeAuditConnection{
		stateJSON:       `{"revision":1,"next_port":18001,"apps":{}}`,
		failHealthCheck: true,
	}
	fresh := &ssh.Client{}
	replacement := &fakeAuditConnection{
		stateJSON: `{"revision":2,"next_port":18001,"apps":{}}`,
		retained:  fresh,
	}
	openCalls := 0
	openAuditConnection = func() (auditConnection, error) {
		openCalls++
		if openCalls == 1 {
			return stale, nil
		}
		return replacement, nil
	}
	flagActor = "operator"

	var commandClient *ssh.Client
	root, _ := newAuditTestRoot(func(cmd *cobra.Command) error {
		var err error
		commandClient, err = connectToServer(cmd)
		if commandClient != nil {
			defer commandClient.Close()
		}
		return err
	})
	root.SetArgs([]string{"mutate"})
	if err := executeRootCommand(root); err != nil {
		t.Fatal(err)
	}
	if commandClient != fresh {
		t.Fatal("audited command did not receive a fresh transport")
	}
	if stale.retainCalls != 0 {
		t.Fatalf("stale transport retain calls = %d, want 0", stale.retainCalls)
	}
	if replacement.retainCalls != 1 {
		t.Fatalf("replacement retain calls = %d, want 1", replacement.retainCalls)
	}
	if openCalls != 2 {
		t.Fatalf("audit connection opens = %d, want 2", openCalls)
	}
	if !stale.closed {
		t.Fatal("stale audit transport was not closed after reconnect")
	}
	if !replacement.closed {
		t.Fatal("replacement audit transport was not closed after finish")
	}
	if len(stale.events) != 1 || len(replacement.events) != 1 {
		t.Fatalf(
			"audit events before/after reconnect = %d/%d, want 1/1",
			len(stale.events),
			len(replacement.events),
		)
	}
}

func TestAuditEnvDetailsRedactMalformedArguments(t *testing.T) {
	secret := "DO-NOT-RECORD-DATABASE-PASSWORD"
	tests := []struct {
		action string
		args   []string
	}{
		{
			action: "app.env.set",
			args:   []string{"SAFE_KEY=value", secret, "LEGACY-NAME=value"},
		},
		{
			action: "app.env.unset",
			args:   []string{"SAFE_KEY", "DATABASE_URL=" + secret, "LEGACY-NAME"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.action, func(t *testing.T) {
			details := requestedAuditDetails(&cobra.Command{}, tt.args, tt.action)
			keys, ok := details["env_keys"].([]string)
			if !ok {
				t.Fatalf("env_keys = %#v, want string slice", details["env_keys"])
			}
			if len(keys) != 1 || keys[0] != "SAFE_KEY" {
				t.Fatalf("env_keys = %#v, want only SAFE_KEY", keys)
			}
			if count := details["invalid_env_key_count"]; count != 2 {
				t.Fatalf("invalid_env_key_count = %#v, want 2", count)
			}
			encoded, err := audit.Encode(audit.Event{
				OperationID: "12345678-1234-4234-9234-123456789abc",
				Action:      tt.action,
				Phase:       audit.PhaseStarted,
				Actor:       "operator",
				Details:     details,
			})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), secret) {
				t.Fatalf("malformed env argument leaked into audit event:\n%s", encoded)
			}
		})
	}
}

func TestAuditDetailsExcludeSecretsAndLocalPaths(t *testing.T) {
	cmd := &cobra.Command{Use: "set"}
	cmd.Flags().String("systemd-dropin-path", "", "")
	cmd.Flags().String("setup-script-path", "", "")
	cmd.Flags().StringArray("exec-arg", nil, "")
	if err := cmd.Flags().Set("systemd-dropin-path", "/tmp/private-dropin.conf"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("setup-script-path", "/home/ci/secret-setup.sh"); err != nil {
		t.Fatal(err)
	}

	cmd.Flags().String("on-demand-tls-ask", "", "")
	if err := cmd.Flags().Set("on-demand-tls-ask", "/internal/private-ask"); err != nil {
		t.Fatal(err)
	}
	secret := "DO_NOT_RECORD_DATABASE_PASSWORD"
	stateJSON := `{
		"revision": 8,
		"next_port": 18003,
		"apps": {
			"myapp": {
				"domains": ["example.com"],
				"on_demand_tls_ask": "/internal/private-ask",
				"exec_path": "bin/app",
				"exec_args": ["--password", "` + secret + `"],
				"health_check_path": "/health",
				"health_check_timeout": 15,
				"release_retention": 5,
				"caddy_server": "srv0",
				"env": {"DATABASE_URL": "` + secret + `"},
				"systemd_dropin": "[Service]\nEnvironment=TOKEN=` + secret + `",
				"setup_script": "#!/bin/sh\necho ` + secret + `",
				"active_slot": "blue",
				"slots": {"blue": {"port": 18001}, "green": {"port": 18002}}
			}
		}
	}`
	connection := &fakeAuditConnection{stateJSON: stateJSON}
	state := readAuditState(connection)
	current := &commandAudit{
		command:   cmd,
		action:    "app.config.set",
		app:       "myapp",
		args:      []string{},
		before:    state,
		operation: "12345678-1234-4234-9234-123456789abc",
		actor:     "ci",
		username:  "runner",
	}
	event := current.event(audit.PhaseFinished, audit.OutcomeSuccess, state)
	encoded, err := audit.Encode(event)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, forbidden := range []string{
		secret,
		"/internal/private-ask",
		"/tmp/private-dropin.conf",
		"/home/ci/secret-setup.sh",
		"--password",
		"Environment=TOKEN",
		"#!/bin/sh",
	} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("audit event leaked %q:\n%s", forbidden, text)
		}
	}
	if !strings.Contains(text, "on-demand-tls-ask") || !strings.Contains(text, hashString("/internal/private-ask")) {
		t.Fatal("missing changed field or ask fingerprint")
	}
	state.Apps["myapp"].OnDemandTLSAsk = ""
	if _, exists := appAuditView(state.Apps["myapp"])["on_demand_tls_ask"]; exists {
		t.Fatal("fixed-domain app has an empty ask fingerprint")
	}
	if !strings.Contains(text, "DATABASE_URL") {
		t.Fatalf("environment key name missing from safe details:\n%s", text)
	}
}

func TestMutatingCommandAuditCoverage(t *testing.T) {
	root := newRootCmd()
	expected := map[string]string{
		"verna server init":           "server.init",
		"verna server caddy install":  "server.caddy.install",
		"verna server caddy adopt":    "server.caddy.adopt",
		"verna server caddy upgrade":  "server.caddy.upgrade",
		"verna server caddy rollback": "server.caddy.rollback",
		"verna server caddy sync":     "server.caddy.sync",
		"verna app init":              "app.init",
		"verna app delete":            "app.delete",
		"verna app config set":        "app.config.set",
		"verna app env set":           "app.env.set",
		"verna app env unset":         "app.env.unset",
		"verna app setup run":         "app.setup.run",
		"verna app timer set":         "app.timer.set",
		"verna app timer run":         "app.timer.run",
		"verna app timer unset":       "app.timer.unset",
		"verna app deploy":            "app.deploy",
		"verna app rollback":          "app.rollback",
	}
	seen := make(map[string]string)
	var walk func(*cobra.Command)
	walk = func(command *cobra.Command) {
		if action := auditAction(command); action != "" {
			seen[command.CommandPath()] = action
		}
		for _, child := range command.Commands() {
			walk(child)
		}
	}
	walk(root)
	if len(seen) != len(expected) {
		t.Fatalf("audited command count = %d, want %d\nseen: %#v", len(seen), len(expected), seen)
	}
	for path, action := range expected {
		if seen[path] != action {
			t.Errorf("%s action = %q, want %q", path, seen[path], action)
		}
	}

	syncCmd, _, err := root.Find([]string{"server", "caddy", "sync"})
	if err != nil {
		t.Fatal(err)
	}
	if !shouldAuditCommand(syncCmd) {
		t.Fatal("mutating caddy sync should be audited")
	}
	if err := syncCmd.Flags().Set("dry-run", "true"); err != nil {
		t.Fatal(err)
	}
	if shouldAuditCommand(syncCmd) {
		t.Fatal("caddy sync --dry-run should not be audited")
	}
}

func newAuditTestRoot(run func(*cobra.Command) error) (*cobra.Command, *auditLifecycle) {
	root := &cobra.Command{Use: "verna", SilenceErrors: true, SilenceUsage: true}
	lifecycle := withAuditLifecycle(root)
	root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		lifecycle.start(cmd, args)
		return nil
	}
	root.AddCommand(markAudited(&cobra.Command{
		Use:  "mutate",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return run(cmd)
		},
	}, "server.init"))
	return root, lifecycle
}

func assertPairedEvents(t *testing.T, events []string, outcome string) {
	t.Helper()
	if len(events) != 2 {
		t.Fatalf("event count = %d, want 2", len(events))
	}
	if !strings.Contains(events[0], "VERNA_PHASE=started\n") {
		t.Fatalf("first event is not started:\n%s", events[0])
	}
	if !strings.Contains(events[1], "VERNA_PHASE=finished\n") ||
		!strings.Contains(events[1], "VERNA_OUTCOME="+outcome+"\n") {
		t.Fatalf("finished event has wrong outcome:\n%s", events[1])
	}
	firstID := journalField(events[0], "VERNA_OPERATION_ID")
	secondID := journalField(events[1], "VERNA_OPERATION_ID")
	if firstID == "" || firstID != secondID {
		t.Fatalf("operation IDs do not pair: %q != %q", firstID, secondID)
	}
}

func journalField(event, name string) string {
	prefix := name + "="
	for _, line := range strings.Split(event, "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix)
		}
	}
	return ""
}
