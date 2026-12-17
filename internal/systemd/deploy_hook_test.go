package systemd

import (
	"strings"
	"testing"
)

func TestDeployHookUnit(t *testing.T) {
	cfg := UnitConfig{
		RootDir: "/var/lib/verna", AppName: "demo", User: "appuser", Group: "appgroup",
		ExecPath: "bin/web", ExecArgs: []string{"serve"}, MemoryMax: "512M", CPUQuota: "150%",
	}
	unit, err := renderDeployHook(cfg, "bin/migrate %i", []string{"", "a b", `$PORT %i"\`, "\nUser=root"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Type=oneshot", "User=appuser", "Group=appgroup",
		"WorkingDirectory=/var/lib/verna/apps/demo/slots/%i",
		"EnvironmentFile=/var/lib/verna/apps/demo/slots/%i/.verna/env/runtime.env",
		"Environment=VERNA_APP=demo", "Environment=VERNA_SLOT=%i",
		`ExecStart=:"/var/lib/verna/apps/demo/slots/%i/bin/migrate %%i" "" "a b" "$PORT %%i\"\\" "\nUser=root"`,
		"StandardOutput=journal", "StandardError=journal", "SyslogIdentifier=demo-deploy-hook-%i",
		"MemoryMax=512M", "CPUQuota=150%", "RemoveIPC=no",
	} {
		if !strings.Contains(unit, "\n"+want+"\n") {
			t.Errorf("missing %q in unit:\n%s", want, unit)
		}
	}
	web, err := GenerateTemplateUnit(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, policy, _ := strings.Cut(web, "# Resources")
	policy, _, _ = strings.Cut(policy, "[Install]")
	if !strings.Contains(policy, "RemoveIPC=yes") {
		t.Fatal("web service must retain IPC cleanup")
	}
	_, hookPolicy, _ := strings.Cut(unit, "# Resources")
	wantPolicy := strings.Replace(policy, "RemoveIPC=yes", "RemoveIPC=no", 1)
	if strings.TrimSpace(hookPolicy) != strings.TrimSpace(wantPolicy) {
		t.Fatal("deploy hook policy should differ only in IPC cleanup")
	}
	for _, unwanted := range []string{"Restart=", "RemainAfterExit=", "Condition", "[Install]", "slots/active", "bin/web", "\nUser=root"} {
		if strings.Contains(unit, unwanted) {
			t.Errorf("unexpected %q in unit", unwanted)
		}
	}
}

func TestDeployHookInstallation(t *testing.T) {
	cfg := UnitConfig{AppName: "demo", RootDir: "/var/lib/verna", User: "demo", Group: "demo"}
	for _, failure := range []string{"systemd-analyze", "upload", "daemon-reload", ""} {
		r := &timerRemote{files: make(map[string]string), fail: failure}
		err := InstallDeployHook(r, cfg, "bin/migrate", []string{"private"})
		if (err != nil) != (failure != "") {
			t.Fatalf("failure %q: %v", failure, err)
		}
		log := strings.Join(r.commands, "\n")
		if strings.Contains(log, "private") || strings.Contains(log, "systemctl start") || strings.Contains(log, "systemctl enable") {
			t.Fatal(log)
		}
		staged := failure != "systemd-analyze" && failure != "upload"
		if strings.Contains(log, "mv -f") != staged || !strings.Contains(r.files["/tmp/check/demo-deploy-hook@verify.service"], "ExecStart=-:") {
			t.Fatal(log)
		}
		if staged && !strings.Contains(r.files["/etc/systemd/system/.stage/demo-deploy-hook@.service"], "ExecStart=:") {
			t.Fatal("installed the verification copy")
		}
	}
}

func TestRunDeployHook(t *testing.T) {
	for _, slot := range []string{"blue", "green"} {
		r := &timerRemote{}
		unit := "demo-deploy-hook@" + slot + ".service"
		for _, fail := range []string{"systemctl start", "", ""} {
			r.fail = fail
			err := RunDeployHook(r, "demo", slot)
			if (err != nil) != (fail != "") || err != nil && !strings.Contains(err.Error(), "journalctl -u "+unit) {
				t.Fatalf("failure %q: %v", fail, err)
			}
		}
		if len(r.commands) != 3 {
			t.Fatal(r.commands)
		}
		for _, cmd := range r.commands {
			if cmd != "systemctl start "+unit {
				t.Fatal(cmd)
			}
		}
	}
	r := &timerRemote{}
	if RunDeployHook(r, "app", "active") == nil || RunDeployHook(r, "bad/app", "blue") == nil || len(r.commands) > 0 {
		t.Fatal("accepted invalid name or slot")
	}
}

func TestRemoveDeployHook(t *testing.T) {
	r := &timerRemote{hookState: "demo-deploy-hook@green.service is activating\n"}
	if err := RemoveDeployHook(r, "demo"); err == nil || !strings.Contains(err.Error(), "activating") || len(r.commands) != 1 {
		t.Fatalf("did not protect running hook: %v, %v", err, r.commands)
	}
	r.hookState = ""
	r.fail = "daemon-reload"
	if err := RemoveDeployHook(r, "demo"); err == nil {
		t.Fatal("ignored failed removal")
	}
	r.fail = ""
	if err := RemoveDeployHook(r, "demo"); err != nil {
		t.Fatal(err)
	}
	last := r.commands[len(r.commands)-1]
	for _, want := range []string{"demo-deploy-hook@blue.service", "demo-deploy-hook@green.service", "systemctl reset-failed", "rm -f -- /etc/systemd/system/demo-deploy-hook@.service", "systemctl daemon-reload"} {
		if !strings.Contains(last, want) {
			t.Fatal(last)
		}
	}
}

func TestDeployHookCleanupOwnership(t *testing.T) {
	unit, err := renderDeployHook(UnitConfig{AppName: "demo"}, "migrate", nil)
	if err != nil {
		t.Fatal(err)
	}
	header, _, _ := strings.Cut(unit, "\n")
	for _, tc := range []struct {
		header string
		want   bool
	}{
		{header + "\n", true},
		{"[Unit]\n", false},
		{"", false},
	} {
		r := &timerRemote{unitHeader: tc.header}
		if got, err := DeployHookInstalled(r, "demo"); err != nil || got != tc.want {
			t.Fatalf("header %q: got %v, %v", tc.header, got, err)
		}
		if len(r.commands) != 1 || !strings.Contains(r.commands[0], "demo-deploy-hook@.service") {
			t.Fatal(r.commands)
		}
	}
}

func TestDeployHookUser(t *testing.T) {
	base := UnitConfig{AppName: "demo", RootDir: "/var/lib/verna", User: "web", Group: "web-group", MemoryMax: "512M"}
	for _, name := range []string{"root", "postgres", "hub-migrate", "_migrate"} {
		r := &timerRemote{}
		if err := CheckDeployHookUser(r, name); err != nil || len(r.commands) != 1 {
			t.Fatalf("checking %q: %v, %v", name, err, r.commands)
		}
		cfg := DeployHookConfig(base, name)
		unit, err := renderDeployHook(cfg, "migrate", nil)
		if err != nil || !strings.Contains(unit, "\nUser="+name+"\n") || strings.Contains(unit, "\nGroup=") ||
			!strings.Contains(unit, "\nRemoveIPC=no\n") || !strings.Contains(unit, "ReadWritePaths=/var/lib/verna/apps/demo/shared") || !strings.Contains(unit, "MemoryMax=512M") {
			t.Fatalf("hook as %q: %v\n%s", name, err, unit)
		}
	}
	if cfg := DeployHookConfig(base, ""); cfg.User != "web" || cfg.Group != "web-group" {
		t.Fatalf("default identity changed: %#v", cfg)
	}
	r := &timerRemote{fail: "id -u"}
	for _, name := range []string{"-root", "0", "a;id", "foo bar", "%i", "foo\nUser=root", "user:group"} {
		if CheckDeployHookUser(r, name) == nil || len(r.commands) != 0 {
			t.Errorf("accepted unsafe account %q", name)
		}
	}
	if CheckDeployHookUser(r, "") != nil || len(r.commands) != 0 || CheckDeployHookUser(r, "missing") == nil {
		t.Fatal("expected lookup only for an explicit user and failure for a missing account")
	}
}
