package server

import (
	"strings"
	"testing"
)

func TestSetupScriptHash(t *testing.T) {
	h := SetupScriptHash("#!/bin/sh\necho hi\n")
	if !strings.HasPrefix(h, "sha256:") {
		t.Errorf("expected sha256: prefix, got %q", h)
	}
	if h != SetupScriptHash("#!/bin/sh\necho hi\n") {
		t.Error("hash is not deterministic")
	}
	if h == SetupScriptHash("#!/bin/sh\necho bye\n") {
		t.Error("different content produced the same hash")
	}
}

func TestSetupScriptPending(t *testing.T) {
	script := "#!/bin/sh\napt-get install -y imagemagick\n"

	app := &AppState{}
	if app.SetupScriptPending() {
		t.Error("no script stored: should not be pending")
	}

	app.SetupScript = script
	if !app.SetupScriptPending() {
		t.Error("script stored with no run hash: should be pending")
	}

	app.SetupScriptRunHash = SetupScriptHash(script)
	if app.SetupScriptPending() {
		t.Error("run hash matches content: should not be pending")
	}

	app.SetupScript = script + "echo more\n"
	if !app.SetupScriptPending() {
		t.Error("content changed since last run: should be pending")
	}
}
