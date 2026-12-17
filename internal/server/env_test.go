package server

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestFormatRuntimeEnvPortOnly(t *testing.T) {
	result := FormatRuntimeEnv(18001, nil)
	if result != "PORT=18001\n" {
		t.Errorf("expected PORT=18001\\n, got %q", result)
	}
}

func TestFormatRuntimeEnvSimpleValues(t *testing.T) {
	env := map[string]string{
		"DATABASE_URL": "postgres://localhost/db",
		"APP_MODE":     "production",
	}
	result := FormatRuntimeEnv(18001, env)
	lines := strings.Split(strings.TrimSpace(result), "\n")

	if lines[0] != "PORT=18001" {
		t.Errorf("expected PORT=18001 as first line, got %q", lines[0])
	}
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d: %v", len(lines), lines)
	}
	// Keys should be sorted: APP_MODE before DATABASE_URL
	if lines[1] != "APP_MODE=production" {
		t.Errorf("expected APP_MODE=production, got %q", lines[1])
	}
	if lines[2] != "DATABASE_URL=postgres://localhost/db" {
		t.Errorf("expected DATABASE_URL=postgres://localhost/db, got %q", lines[2])
	}
}

func TestFormatRuntimeEnvQuotedValues(t *testing.T) {
	env := map[string]string{
		"WITH_SPACE":  "hello world",
		"WITH_DOLLAR": "price$100",
		"WITH_HASH":   "color#red",
		"EMPTY":       "",
	}
	result := FormatRuntimeEnv(18001, env)

	if !strings.Contains(result, `EMPTY=""`) {
		t.Errorf("expected EMPTY to be quoted, got %q", result)
	}
	if !strings.Contains(result, `WITH_SPACE="hello world"`) {
		t.Errorf("expected WITH_SPACE to be quoted, got %q", result)
	}
	if !strings.Contains(result, `WITH_DOLLAR="price\$100"`) {
		t.Errorf("expected WITH_DOLLAR to be quoted, got %q", result)
	}
	if !strings.Contains(result, `WITH_HASH="color#red"`) {
		t.Errorf("expected WITH_HASH to be quoted, got %q", result)
	}
}

// systemd's env file parser keeps the backslash of an escape it does not
// recognize, so only its own special characters may be backslash-escaped and
// everything else — tabs included — has to be written literally.
func TestFormatRuntimeEnvEscaping(t *testing.T) {
	env := map[string]string{
		"WITH_TAB":       "a\tb",
		"WITH_QUOTE":     `say "hi"`,
		"WITH_BACKSLASH": `C:\path`,
		"WITH_BACKTICK":  "a`b",
		"WITH_DOLLAR":    "$HOME",
		"WITH_BELL":      "a\x07b",
	}
	result := FormatRuntimeEnv(18001, env)

	want := []string{
		"WITH_TAB=\"a\tb\"",
		`WITH_QUOTE="say \"hi\""`,
		`WITH_BACKSLASH="C:\\path"`,
		"WITH_BACKTICK=\"a\\`b\"",
		`WITH_DOLLAR="\$HOME"`,
		"WITH_BELL=\"a\x07b\"",
	}
	for _, w := range want {
		if !strings.Contains(result, w) {
			t.Errorf("expected %q in output, got %q", w, result)
		}
	}
}

func TestFormatRuntimeEnvSortedKeys(t *testing.T) {
	env := map[string]string{
		"ZEBRA": "z",
		"ALPHA": "a",
		"MANGO": "m",
	}
	result := FormatRuntimeEnv(18001, env)
	lines := strings.Split(strings.TrimSpace(result), "\n")

	if len(lines) != 4 {
		t.Fatalf("expected 4 lines, got %d", len(lines))
	}
	if lines[1] != "ALPHA=a" {
		t.Errorf("expected ALPHA first, got %q", lines[1])
	}
	if lines[2] != "MANGO=m" {
		t.Errorf("expected MANGO second, got %q", lines[2])
	}
	if lines[3] != "ZEBRA=z" {
		t.Errorf("expected ZEBRA third, got %q", lines[3])
	}
}

func TestFormatRuntimeEnvEmptyMap(t *testing.T) {
	result := FormatRuntimeEnv(18002, map[string]string{})
	if result != "PORT=18002\n" {
		t.Errorf("expected PORT=18002\\n, got %q", result)
	}
}

func TestReleaseMetadataPermissions(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("remote script uses GNU utilities")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "apps", "demo", "slots", "blue", ".verna")
	remote := &localStateRemote{}
	app := &AppState{Group: strconv.Itoa(os.Getgid()), Env: map[string]string{"TOKEN": "private"}}
	check := func(name, want string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Errorf("%s: mode %o, want %o", name, info.Mode().Perm(), mode)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
	if err := WriteCaddyHandleTemplate(remote, root, "demo", "blue", "[]"); err != nil {
		t.Fatal(err)
	}
	check("caddy-handle-template.json", "[]\n", 0600)
	for _, port := range []int{18000, 18001} {
		if err := WriteRuntimeEnv(remote, root, "demo", "blue", port, app); err != nil {
			t.Fatal(err)
		}
		check("env/runtime.env", FormatRuntimeEnv(port, app.Env), 0640)
	}
}
