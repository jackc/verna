package audit

import (
	"strings"
	"testing"
)

func TestBuildJournalctlCommandAllFilters(t *testing.T) {
	query := Query{
		App:         "my-app",
		Action:      "app.deploy",
		Actor:       "release pipeline",
		Phase:       "finished",
		Outcome:     "failure",
		OperationID: "12345678-1234-4234-9234-123456789abc",
		Since:       "2026-07-29T10:00:00Z",
		Until:       "2 hours ago",
		Lines:       125,
		Follow:      true,
		JSON:        true,
	}
	command, err := BuildJournalctlCommand(query)
	if err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{
		"'journalctl'", "'--no-pager'", "'-n' '125'",
		"'_UID=0'",
		"'SYSLOG_IDENTIFIER=verna'",
		"'MESSAGE_ID=" + MessageID + "'",
		"'VERNA_APP=my-app'", "'VERNA_ACTION=app.deploy'",
		"'VERNA_ACTOR=release pipeline'", "'VERNA_PHASE=finished'",
		"'VERNA_OUTCOME=failure'",
		"'VERNA_OPERATION_ID=12345678-1234-4234-9234-123456789abc'",
		"'--since' '2026-07-29T10:00:00Z'",
		"'--until' '2 hours ago'", "'--follow'", "'--output' 'json'",
	} {
		if !strings.Contains(command, arg) {
			t.Fatalf("command missing %q:\n%s", arg, command)
		}
	}
}

func TestBuildJournalctlCommandRejectsInvalidValues(t *testing.T) {
	tests := []Query{
		{Lines: 0},
		{Lines: 50, App: "app;reboot"},
		{Lines: 50, Action: "app.nope"},
		{Lines: 50, Actor: "actor\nforgery"},
		{Lines: 50, Phase: "running"},
		{Lines: 50, Outcome: "maybe"},
		{Lines: 50, OperationID: "$(reboot)"},
		{Lines: 50, Since: "today; reboot"},
		{Lines: 50, Until: "not a time"},
	}
	for _, query := range tests {
		if command, err := BuildJournalctlCommand(query); err == nil {
			t.Fatalf("query %#v unexpectedly produced %q", query, command)
		}
	}
}

func TestBuildJournalctlCommandDefaults(t *testing.T) {
	command, err := BuildJournalctlCommand(Query{Lines: 50})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(command, "--follow") || strings.Contains(command, "'json'") {
		t.Fatalf("default query enabled optional output modes: %s", command)
	}
	if !strings.Contains(command, "'--no-pager' '-n' '50'") {
		t.Fatalf("default paging/line settings missing: %s", command)
	}
	if !strings.Contains(command, "'_UID=0'") {
		t.Fatalf("default query does not require root-owned records: %s", command)
	}
}
