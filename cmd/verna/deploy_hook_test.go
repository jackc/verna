package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/verna/internal/audit"
	"github.com/jackc/verna/internal/server"
)

func TestDeployHookSettings(t *testing.T) {
	for _, tc := range []struct {
		path string
		args []string
		ok   bool
	}{
		{"", nil, true},
		{"", []string{""}, false},
		{"/usr/bin/tool", nil, false},
		{"bin/../tool", nil, false},
		{"bin/.", nil, false},
		{"bin/", nil, false},
		{"bin/tool\nUser=root", nil, false},
		{"bin/tool", []string{"bad\x00arg"}, false},
		{"bin/tool", []string{"bad\xff"}, false},
		{"bin/my tool", []string{"", "--literal=$PORT %i", "a,b"}, true},
	} {
		if err := validateDeployHook(tc.path, tc.args); (err == nil) != tc.ok {
			t.Errorf("path %q args %q: %v", tc.path, tc.args, err)
		}
	}
	if got := formatHookArgs(nil); got != "[]" {
		t.Fatal(got)
	}
	if got := formatHookArgs([]string{"", "a,b", "a\nb"}); got != `["","a,b","a\nb"]` {
		t.Fatal(got)
	}
}

func TestDeployHookAudit(t *testing.T) {
	cmd := newConfigSetCmd()
	if err := cmd.ParseFlags([]string{"--deploy-hook", "private-path", "--deploy-hook-user", "private-account", "--deploy-hook-arg=private-arg", "--deploy-hook-arg="}); err != nil {
		t.Fatal(err)
	}
	path, _ := cmd.Flags().GetString("deploy-hook")
	args, _ := cmd.Flags().GetStringArray("deploy-hook-arg")
	if path != "private-path" || len(args) != 2 || args[0] != "private-arg" || args[1] != "" {
		t.Fatalf("parsed hook %q %q", path, args)
	}
	state := server.NewServerState()
	state.Apps["demo"] = &server.AppState{ExecPath: "web", DeployHook: path, DeployHookArgs: args, DeployHookUser: "private-account"}
	for _, action := range []string{"app.config.set", "app.deploy", "app.delete"} {
		current := &commandAudit{command: cmd, action: action, app: "demo", before: state}
		details := buildAuditDetails(current, audit.PhaseFinished, state)
		raw, err := json.Marshal(details)
		if err != nil || strings.Contains(string(raw), "private") || !strings.Contains(string(raw), `"deploy_hook":{"count":3,"sha256":`) {
			t.Fatalf("unexpected details: %s, %v", raw, err)
		}
		if action == "app.config.set" && !strings.Contains(string(raw), `"changed_fields":["deploy-hook","deploy-hook-arg","deploy-hook-user"]`) {
			t.Fatal(string(raw))
		}
	}
}
