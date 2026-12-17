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
