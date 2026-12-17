package server

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func activeReleaseFixture(t *testing.T) (root, slots string, app *AppState) {
	t.Helper()
	root = filepath.Join(t.TempDir(), "verna's root")
	slots = filepath.Join(root, "apps", "demo", "slots")
	if err := os.MkdirAll(slots, 0755); err != nil {
		t.Fatal(err)
	}
	app = &AppState{Slots: map[string]SlotState{"blue": {Release: "r1"}, "green": {Release: "r2"}}}
	for slot, state := range app.Slots {
		dir := filepath.Join(slots, "..", "releases", state.Release)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dir, filepath.Join(slots, slot)); err != nil {
			t.Fatal(err)
		}
	}
	return root, slots, app
}

func TestActiveReleaseLinkDrift(t *testing.T) {
	for _, tc := range []struct {
		name, target, want string
	}{
		{"correct", "blue", ""},
		{"missing", "", "missing"},
		{"stale", "green", "points to green"},
		{"broken", "absent", "broken"},
		{"direct release", "../releases/r1", "unexpected target"},
		{"file", "", "not a symlink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, slots, app := activeReleaseFixture(t)
			app.ActiveSlot = "blue"
			active := filepath.Join(slots, "active")
			if tc.target != "" {
				if err := os.Symlink(tc.target, active); err != nil {
					t.Fatal(err)
				}
			} else if tc.name == "file" {
				if err := os.WriteFile(active, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.Lstat(active)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			got, err := ActiveReleaseLinkDrift(&localStateRemote{}, root, "demo", app)
			if err != nil || got != tc.want {
				t.Fatalf("drift = %q, %v, want %q", got, err, tc.want)
			}
			after, err := os.Lstat(active)
			if before == nil {
				if !os.IsNotExist(err) {
					t.Fatalf("status created slots/active: %v", err)
				}
			} else if err != nil || !os.SameFile(before, after) {
				t.Fatalf("status changed slots/active: %v", err)
			}
		})
	}
}

func TestActiveReleaseLinkDriftRemoteFailure(t *testing.T) {
	remote := &fakeStateRemote{err: errors.New("unavailable")}
	app := &AppState{}
	if got, err := ActiveReleaseLinkDrift(remote, "/root", "demo", app); err != nil || got != "" || remote.command != "" {
		t.Fatalf("unexpected check before first deployment: %q, %v", got, err)
	}
	app.ActiveSlot = "green"
	app.Slots = map[string]SlotState{"green": {Release: "r2"}}
	if _, err := ActiveReleaseLinkDrift(remote, "/root", "demo", app); !errors.Is(err, remote.err) {
		t.Fatalf("expected remote error, got %v", err)
	}
}

func TestActiveReleaseLink(t *testing.T) {
	root, slots, app := activeReleaseFixture(t)
	active := filepath.Join(slots, "active")
	ensure := func() {
		t.Helper()
		if err := ensureActiveReleaseLink(&localStateRemote{}, root, "demo", app); err != nil {
			t.Fatal(err)
		}
	}
	ensure()
	if _, err := os.Lstat(active); !os.IsNotExist(err) {
		t.Fatalf("expected no link before first deployment, got %v", err)
	}

	// First deploy, second deploy, rollback.
	for _, slot := range []string{"blue", "green", "blue"} {
		app.ActiveSlot = slot
		ensure()
		if got, err := os.Readlink(active); err != nil || got != slot {
			t.Fatalf("active = %q, %v, want %q", got, err, slot)
		}
		want := filepath.Join(root, "apps", "demo", "releases", app.Slots[slot].Release)
		if got, err := filepath.EvalSymlinks(active); err != nil || got != want {
			t.Fatalf("active resolves to %q, %v, want %q", got, err, want)
		}
	}

	// Repair from the same committed state without deploying.
	for _, stale := range []string{"", "green", "broken", "../releases/r1"} {
		if err := os.Remove(active); err != nil {
			t.Fatal(err)
		}
		if stale != "" {
			if err := os.Symlink(stale, active); err != nil {
				t.Fatal(err)
			}
		}
		ensure()
		if got, err := os.Readlink(active); err != nil || got != "blue" {
			t.Fatalf("repairing %q: active = %q, %v, want blue", stale, got, err)
		}
	}
	before, err := os.Lstat(active)
	if err != nil {
		t.Fatal(err)
	}
	ensure()
	if after, err := os.Lstat(active); err != nil || !os.SameFile(before, after) {
		t.Fatalf("repair replaced a correct link: %v, %v", after, err)
	}
}

func TestActiveReleaseLinkFailurePreservesPreviousLink(t *testing.T) {
	root, slots, app := activeReleaseFixture(t)
	active := filepath.Join(slots, "active")
	if err := os.Symlink("blue", active); err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(active)
	if err != nil {
		t.Fatal(err)
	}
	// Fail the final rename after the temporary symlink has been created.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "mv"), []byte("#!/bin/sh\necho rename-failed >&2\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	app.ActiveSlot = "green"
	remote := &localStateRemote{path: bin + ":" + os.Getenv("PATH")}
	if err := ensureActiveReleaseLink(remote, root, "demo", app); err == nil || !strings.Contains(err.Error(), "rename-failed") {
		t.Fatalf("expected rename failure, got %v", err)
	}
	if entries, err := os.ReadDir(slots); err != nil || len(entries) != 3 {
		t.Fatalf("unexpected slots after failed rename: %v, %v", entries, err)
	}
	if err := os.Remove(filepath.Join(slots, "green")); err != nil {
		t.Fatal(err)
	}
	for _, slot := range []string{"green", "invalid"} {
		app.ActiveSlot = slot
		if err := ensureActiveReleaseLink(&localStateRemote{}, root, "demo", app); err == nil {
			t.Fatalf("unexpected success with unavailable slot %q", slot)
		}
	}
	if after, err := os.Lstat(active); err != nil || !os.SameFile(before, after) {
		t.Fatalf("previous link changed: %v, %v", after, err)
	}
}

func TestActiveReleaseLinkProtectsRegularFile(t *testing.T) {
	root, slots, app := activeReleaseFixture(t)
	app.ActiveSlot = "blue"
	active := filepath.Join(slots, "active")
	if err := os.WriteFile(active, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ensureActiveReleaseLink(&localStateRemote{}, root, "demo", app); err == nil {
		t.Fatal("expected error replacing a regular file")
	}
	if data, err := os.ReadFile(active); err != nil || string(data) != "keep" {
		t.Fatalf("original file changed: %q, %v", data, err)
	}
}

func TestEnsureActiveBeforeSlotReuse(t *testing.T) {
	root, slots, app := activeReleaseFixture(t)
	active := filepath.Join(slots, "active")
	remote := &localStateRemote{}
	if err := os.Symlink("blue", active); err != nil {
		t.Fatal(err)
	}
	if err := ensureActiveReleaseLink(remote, root, "demo", app); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(active); !os.IsNotExist(err) {
		t.Fatal("stale link left before first deploy")
	}
	app.ActiveSlot = "blue"
	if err := os.Symlink("green", active); err != nil {
		t.Fatal(err)
	}
	if err := ensureActiveReleaseLink(remote, root, "demo", app); err != nil {
		t.Fatal(err)
	}
	green := filepath.Join(slots, "green")
	if err := os.Remove(green); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), green); err != nil {
		t.Fatal(err)
	}
	if got, err := filepath.EvalSymlinks(active); err != nil || got != filepath.Join(root, "apps/demo/releases/r1") {
		t.Fatalf("published uncommitted release: %s %v", got, err)
	}
	app.ActiveSlot = "green"
	if err := ensureActiveReleaseLink(remote, root, "demo", app); err == nil {
		t.Fatal("published slot despite release mismatch")
	}
}

func TestProtectActiveLinkBeforeSlotReuse(t *testing.T) {
	root, slots, app := activeReleaseFixture(t)
	active := filepath.Join(slots, "active")
	protect := func() {
		t.Helper()
		if err := protectActiveLink(&localStateRemote{}, root, "demo", app); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("blue", active); err != nil {
		t.Fatal(err)
	}
	protect()
	if _, err := os.Lstat(active); !os.IsNotExist(err) {
		t.Fatal("stale link left before first deploy")
	}
	app.ActiveSlot = "blue"
	protect()
	if _, err := os.Lstat(active); !os.IsNotExist(err) {
		t.Fatal("published a missing link before the switch")
	}
	if err := os.WriteFile(active, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	protect()
	if data, err := os.ReadFile(active); err != nil || string(data) != "keep" {
		t.Fatal("overwrote a regular file")
	}
}

func TestRollbackAfterFailedDeployment(t *testing.T) {
	root, slots, app := activeReleaseFixture(t)
	app.ActiveSlot = "blue"
	active := filepath.Join(slots, "active")
	if err := os.Symlink("green", active); err != nil {
		t.Fatal(err)
	}
	green := filepath.Join(slots, "green")
	if err := os.Remove(green); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), green); err != nil {
		t.Fatal(err)
	}
	remote := &localStateRemote{}
	if err := prepareRollbackSlot(remote, root, "demo", app, "blue"); err == nil {
		t.Fatal("accepted active slot")
	}
	if err := prepareRollbackSlot(remote, root, "demo", app, "green"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(green); err != nil || got != filepath.Join(root, "apps/demo/releases/r2") {
		t.Fatalf("rollback selected %q, %v", got, err)
	}
	if got, err := os.Readlink(active); err != nil || got != "blue" {
		t.Fatalf("rollback exposed uncommitted target: active = %q, %v", got, err)
	}
}

func TestCheckTimerCommand(t *testing.T) {
	root, slots, app := activeReleaseFixture(t)
	app.ActiveSlot = "blue"
	remote := &localStateRemote{}
	if err := ensureActiveReleaseLink(remote, root, "demo", app); err != nil {
		t.Fatal(err)
	}
	job := Timer{ExecPath: "job's executable $HOME"}
	check := func(wantOK bool) {
		t.Helper()
		if err := checkTimerCommand(remote, root, "demo", job); (err == nil) != wantOK {
			t.Fatalf("checkTimerCommand() error %v, want success %v", err, wantOK)
		}
	}
	exe := filepath.Join(slots, "active", job.ExecPath)
	if err := os.WriteFile(exe, nil, 0755); err != nil {
		t.Fatal(err)
	}
	check(false)
	env := filepath.Join(slots, "active", ".verna/env/runtime.env")
	if err := os.MkdirAll(filepath.Dir(env), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env, nil, 0644); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := os.Chmod(exe, 0644); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestCheckReleaseExecutables(t *testing.T) {
	root := t.TempDir()
	app := &AppState{
		ExecPath: "main's file",
		Timers: map[string]Timer{
			"first":  {ExecPath: "main's file"},
			"backup": {ExecPath: "backup $HOME; false", ExecArgs: []string{"secret-argument"}},
		},
	}
	remote := &localStateRemote{}
	for _, name := range []string{app.ExecPath, app.Timers["backup"].ExecPath} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := CheckReleaseExecutables(remote, root, app); err != nil {
		t.Fatal(err)
	}
	job := filepath.Join(root, app.Timers["backup"].ExecPath)
	for _, change := range []func() error{func() error { return os.Chmod(job, 0644) }, func() error { return os.Remove(job) }} {
		if err := change(); err != nil {
			t.Fatal(err)
		}
		err := CheckReleaseExecutables(remote, root, app)
		if err == nil || !strings.Contains(err.Error(), "timer backup executable") || strings.Contains(err.Error(), "secret-argument") {
			t.Fatalf("expected timer-specific error, got %v", err)
		}
	}
}

func TestDeployHookExecutablePreflight(t *testing.T) {
	root := t.TempDir()
	app := &AppState{
		ExecPath: "web", DeployHook: "tool's $PATH", DeployHookArgs: []string{"private"},
		Timers: map[string]Timer{"backup": {ExecPath: "web"}},
	}
	if err := os.WriteFile(filepath.Join(root, app.ExecPath), nil, 0755); err != nil {
		t.Fatal(err)
	}
	remote := &localStateRemote{}
	hook := filepath.Join(root, app.DeployHook)
	for _, mode := range []os.FileMode{0, 0644} {
		if mode != 0 {
			if err := os.WriteFile(hook, nil, mode); err != nil {
				t.Fatal(err)
			}
		}
		err := CheckReleaseExecutables(remote, root, app)
		if err == nil || !strings.Contains(err.Error(), "deploy hook executable") || strings.Contains(err.Error(), "private") {
			t.Fatalf("unexpected preflight result: %v", err)
		}
		if err := CheckRollbackExecutables(remote, root, app); err != nil {
			t.Fatalf("rollback checked the hook: %v", err)
		}
	}
	if err := os.Chmod(hook, 0755); err != nil {
		t.Fatal(err)
	}
	if err := CheckReleaseExecutables(remote, root, app); err != nil {
		t.Fatal(err)
	}
}
