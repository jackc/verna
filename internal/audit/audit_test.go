package audit

import (
	"io"
	"regexp"
	"strings"
	"testing"
)

type recordingRemote struct {
	command string
	input   string
	err     error
}

func (remote *recordingRemote) RunWithInput(command string, reader io.Reader) (string, error) {
	data, _ := io.ReadAll(reader)
	remote.command = command
	remote.input = string(data)
	return "", remote.err
}

func TestWriterUsesFixedCommandAndStructuredInput(t *testing.T) {
	remote := &recordingRemote{}
	writer := NewWriter(remote)
	event := validEvent()
	event.Actor = `ci actor; $(touch /tmp/nope)`
	event.Details = map[string]any{"z": 2, "a": "value"}

	if err := writer.Write(event); err != nil {
		t.Fatal(err)
	}
	if remote.command != "logger --journald" {
		t.Fatalf("unexpected remote command %q", remote.command)
	}
	if strings.Contains(remote.command, event.Actor) {
		t.Fatal("actor was interpolated into remote command")
	}
	if !strings.Contains(remote.input, "VERNA_ACTOR="+event.Actor+"\n") {
		t.Fatalf("actor missing from journal input:\n%s", remote.input)
	}
	if !strings.Contains(remote.input, `VERNA_DETAILS={"a":"value","z":2}`+"\n") {
		t.Fatalf("details are not deterministic JSON:\n%s", remote.input)
	}
}

func TestEncodeStableFieldsAndPriorities(t *testing.T) {
	started, err := Encode(validEvent())
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{
		"SYSLOG_IDENTIFIER=verna\n",
		"MESSAGE_ID=" + MessageID + "\n",
		"PRIORITY=6\n",
		"VERNA_EVENT_SCHEMA=1\n",
		"VERNA_ACTION=app.deploy\n",
		"VERNA_PHASE=started\n",
	} {
		if !strings.Contains(string(started), field) {
			t.Fatalf("started event missing %q:\n%s", field, started)
		}
	}
	if strings.Contains(string(started), "VERNA_OUTCOME=") {
		t.Fatal("started event unexpectedly has an outcome")
	}

	finished := validEvent()
	finished.Phase = PhaseFinished
	finished.Outcome = OutcomeFailure
	encoded, err := Encode(finished)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "PRIORITY=3\n") ||
		!strings.Contains(string(encoded), "VERNA_OUTCOME=failure\n") {
		t.Fatalf("failure priority/outcome missing:\n%s", encoded)
	}
}

func TestEncodeRejectsControlAndNewlineValues(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Event)
	}{
		{"actor newline", func(event *Event) { event.Actor = "ci\nrunner" }},
		{"username tab", func(event *Event) { event.ClientUsername = "ci\trunner" }},
		{"app NUL", func(event *Event) { event.App = "app\x00name" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := validEvent()
			tt.mutate(&event)
			if _, err := Encode(event); err == nil {
				t.Fatal("expected encoding error")
			}
		})
	}

	event := validEvent()
	event.Details = map[string]any{"escaped": "line one\nline two\tend"}
	encoded, err := Encode(event)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "line one\nline two") {
		t.Fatal("details emitted a literal newline")
	}
	if !strings.Contains(string(encoded), `line one\nline two\tend`) {
		t.Fatalf("JSON escaping missing:\n%s", encoded)
	}
}

func TestNewOperationID(t *testing.T) {
	id, err := NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	pattern := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if !pattern.MatchString(id) {
		t.Fatalf("operation ID %q is not a UUIDv4", id)
	}
}

func TestValidateActor(t *testing.T) {
	for _, actor := range []string{"", " \t ", "ci\nrunner", "ci\x00runner"} {
		if err := ValidateActor(actor); err == nil {
			t.Errorf("ValidateActor(%q) unexpectedly succeeded", actor)
		}
	}
	for _, actor := range []string{"runner", "release pipeline", "deploy@example.com"} {
		if err := ValidateActor(actor); err != nil {
			t.Errorf("ValidateActor(%q): %v", actor, err)
		}
	}
}

func validEvent() Event {
	return Event{
		OperationID:    "12345678-1234-4234-9234-123456789abc",
		Action:         "app.deploy",
		Phase:          PhaseStarted,
		Actor:          "ci",
		ClientUsername: "runner",
		Version:        "v1.0.0",
		App:            "example",
	}
}
