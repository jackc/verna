package main

import (
	"os"
	"strings"
	"testing"

	"github.com/jackc/verna/internal/server"
)

// withStdin replaces os.Stdin with a pipe carrying content. The read end is not
// a terminal, so this exercises the piped-value path of resolveStdinValues.
func withStdin(t *testing.T, content string) {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("creating pipe: %v", err)
	}
	go func() {
		w.WriteString(content)
		w.Close()
	}()

	orig := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = orig
		r.Close()
	})
}

func TestValidateEnvKey(t *testing.T) {
	valid := []string{"DATABASE_URL", "PORTAL_URL", "VERNAX", "verna_lower"}
	for _, k := range valid {
		if err := validateEnvKey(k); err != nil {
			t.Errorf("validateEnvKey(%q): unexpected error: %v", k, err)
		}
	}

	reserved := []string{"PORT", "VERNA_APP", "VERNA_SLOT", "VERNA_ANYTHING"}
	for _, k := range reserved {
		if err := validateEnvKey(k); err == nil {
			t.Errorf("validateEnvKey(%q): expected error, got nil", k)
		}
	}
}

func TestValidateEnvName(t *testing.T) {
	valid := []string{"DATABASE_URL", "_UNDERSCORE", "lower_case", "A1", "X"}
	for _, k := range valid {
		if err := validateEnvName(k); err != nil {
			t.Errorf("validateEnvName(%q): unexpected error: %v", k, err)
		}
	}

	// systemd's env_name_is_valid drops these lines silently.
	invalid := []string{"", "DATABASE-URL", "1ST", "WITH SPACE", "WITH.DOT", "UNICODÉ"}
	for _, k := range invalid {
		if err := validateEnvName(k); err == nil {
			t.Errorf("validateEnvName(%q): expected error, got nil", k)
		}
	}
}

func TestValidateEnvValue(t *testing.T) {
	valid := []string{"", "hunter2", "postgres://localhost/myapp", "a b c", "with=equals"}
	for _, v := range valid {
		if err := validateEnvValue("K", v); err != nil {
			t.Errorf("validateEnvValue(%q): unexpected error: %v", v, err)
		}
	}

	invalid := []string{"line1\nline2", "trailing\n", "carriage\rreturn"}
	for _, v := range invalid {
		if err := validateEnvValue("K", v); err == nil {
			t.Errorf("validateEnvValue(%q): expected error, got nil", v)
		}
	}
}

func TestParseEnvSetArgs(t *testing.T) {
	assignments, err := parseEnvSetArgs([]string{"A=1", "B=", "C", "D=x=y"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := []envAssignment{
		{key: "A", val: "1"},
		{key: "B", val: ""},
		{key: "C", val: "", fromStdin: true},
		{key: "D", val: "x=y"},
	}
	if len(assignments) != len(want) {
		t.Fatalf("got %d assignments, want %d", len(assignments), len(want))
	}
	for i, w := range want {
		if assignments[i] != w {
			t.Errorf("assignment %d: got %+v, want %+v", i, assignments[i], w)
		}
	}
}

func TestParseEnvSetArgsErrors(t *testing.T) {
	invalid := [][]string{
		{"=novalue"},       // empty key
		{""},               // empty arg
		{"PORT=8080"},      // reserved key
		{"VERNA_SLOT"},     // reserved key, bare form
		{"A=line1\nline2"}, // newline in value
		{"DATABASE-URL=x"}, // name systemd would reject
		{"1ST=x"},          // name starting with a digit
	}
	for _, args := range invalid {
		if _, err := parseEnvSetArgs(args); err == nil {
			t.Errorf("parseEnvSetArgs(%q): expected error, got nil", args)
		}
	}
}

func TestResolveStdinValues(t *testing.T) {
	// A piped value: one trailing newline is stripped, interior spaces kept.
	withStdin(t, "s3cr3t value\n")
	assignments := []envAssignment{
		{key: "A", val: "1"},
		{key: "SECRET_KEY", fromStdin: true},
	}
	if err := resolveStdinValues(nil, assignments); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if assignments[0].val != "1" {
		t.Errorf("inline value changed: got %q, want %q", assignments[0].val, "1")
	}
	if assignments[1].val != "s3cr3t value" {
		t.Errorf("piped value: got %q, want %q", assignments[1].val, "s3cr3t value")
	}
}

func TestResolveStdinValuesErrors(t *testing.T) {
	// Two bare keys cannot be split out of a single undelimited stream.
	withStdin(t, "one\ntwo\n")
	twoBare := []envAssignment{{key: "A", fromStdin: true}, {key: "B", fromStdin: true}}
	if err := resolveStdinValues(nil, twoBare); err == nil {
		t.Error("two bare keys with piped stdin: expected error, got nil")
	}

	// A multi-line value would corrupt runtime.env.
	withStdin(t, "line1\nline2\n")
	multiline := []envAssignment{{key: "A", fromStdin: true}}
	if err := resolveStdinValues(nil, multiline); err == nil {
		t.Error("multi-line piped value: expected error, got nil")
	}

	// Empty stdin must not silently wipe the variable; KEY= says that.
	withStdin(t, "")
	empty := []envAssignment{{key: "SECRET_KEY", fromStdin: true}}
	if err := resolveStdinValues(nil, empty); err == nil {
		t.Error("empty piped stdin: expected error, got nil")
	}
}

func TestEnvChangesRequireLiveSlotAfterDeployment(t *testing.T) {
	app := &server.AppState{}
	// A nil SSH client fails any attempt to touch the server.
	if err := syncEnvToActiveSlot(nil, "/var/lib/verna", "app", app); err != nil {
		t.Fatalf("before deployment: %v", err)
	}
	app.ActiveSlot = "blue"
	err := syncEnvToActiveSlot(nil, "/var/lib/verna", "app", app)
	if err == nil || !strings.Contains(err.Error(), "environment changes were saved") {
		t.Fatalf("could not verify active slot but got %v", err)
	}
}
