package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/verna/internal/audit"
)

func TestTimerSetArgsAndAudit(t *testing.T) {
	prev := flagApp
	defer func() { flagApp = prev }()
	flagApp = "demo"
	cmd, _, err := newTimerCmd().Find([]string{"set"})
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"bin/tool"}, {"before", "--", "bin/tool"}, {"--"}} {
		if err := cmd.ParseFlags(args); err != nil {
			t.Fatal(err)
		}
		if err := cmd.ValidateArgs(cmd.Flags().Args()); err == nil {
			t.Fatalf("accepted arguments %q", args)
		}
	}
	if err := cmd.ParseFlags([]string{"--name", "backup", "--on-calendar", "daily", "--", "secret-path", "--key=secret-value"}); err != nil {
		t.Fatal(err)
	}
	args := cmd.Flags().Args()
	if err := cmd.ValidateArgs(args); err != nil {
		t.Fatal(err)
	}
	details := requestedAuditDetails(cmd, args, "app.timer.set")
	raw, err := json.Marshal(details)
	if err != nil || strings.Contains(string(raw), "secret") || details["timer"] != "backup" || !strings.Contains(string(raw), `"sha256"`) {
		t.Fatalf("unexpected details: %s, %v", raw, err)
	}
	for _, action := range []string{"app.timer.set", "app.timer.run", "app.timer.unset"} {
		if _, err := audit.BuildJournalctlCommand(audit.Query{Action: action, Lines: 1}); err != nil {
			t.Fatal(err)
		}
	}
}
