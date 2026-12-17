package systemd

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/verna/internal/server"
)

func TestTimerInput(t *testing.T) {
	for _, name := range []string{"", ".", "../foo", "a.b", "x;id", "-arg", "a-", "A", "bad\n", strings.Repeat("a", 250)} {
		if _, err := TimerBase("app", name); err == nil {
			t.Errorf("accepted timer name %q", name)
		}
	}
	if _, err := TimerBase("bad/app", "foo"); err == nil {
		t.Fatal("accepted invalid app")
	}
	for _, job := range []server.Timer{
		{ExecPath: "bin/job"},
		{OnCalendar: "daily", ExecPath: "/bin/foo"},
		{OnCalendar: "daily", ExecPath: "../bin/foo"},
		{OnCalendar: "daily", ExecPath: "bin/."},
		{OnCalendar: "daily", ExecPath: "bin/job", ExecArgs: []string{"\x00"}},
		{OnCalendar: "daily", ExecPath: "bin/job", ExecArgs: []string{"\xff"}},
		{OnCalendar: "daily\nUnit=other.service", ExecPath: "foo"},
		{OnCalendar: "daily", RandomizedDelay: "1h\rPersistent=false", ExecPath: "foo"},
		{OnCalendar: "daily", RandomizedDelay: "1h\\", ExecPath: "foo"},
		{OnCalendar: "%i", ExecPath: "foo"},
	} {
		if err := ValidateTimer(job); err == nil {
			t.Errorf("accepted %+v", job)
		}
	}
}

func TestTimerUnits(t *testing.T) {
	cfg := UnitConfig{RootDir: "/var/lib/verna", AppName: "demo", User: "appuser", Group: "appgroup", MemoryMax: "512M", CPUQuota: "150%"}
	job := server.Timer{OnCalendar: "Mon..Fri *-*-* 02:00:00 UTC", RandomizedDelay: "10min", ExecPath: "bin/my job", ExecArgs: []string{"", "one two", `$PORT %i"\`, "\nUser=root"}}
	base, units, err := timerUnits(cfg, "process-mail", job)
	if err != nil {
		t.Fatal(err)
	}
	if base != "verna-demo.process-mail" {
		t.Fatal(base)
	}
	service := units[base+".service"]
	for _, want := range []string{
		"Type=oneshot", "User=appuser", "Group=appgroup", "Environment=VERNA_APP=demo",
		"WorkingDirectory=/var/lib/verna/apps/demo/slots/active",
		"EnvironmentFile=/var/lib/verna/apps/demo/slots/active/.verna/env/runtime.env",
		"ConditionPathExists=/var/lib/verna/apps/demo/slots/active/.verna/env/runtime.env",
		`ExecStart=:/bin/sh -ec`, `"./bin/my job" "" "one two" "$PORT %%i\"\\" "\nUser=root"`,
		"MemoryMax=512M", "CPUQuota=150%",
	} {
		if !strings.Contains(service, want) {
			t.Errorf("missing %q in service:\n%s", want, service)
		}
	}
	app, err := GenerateTemplateUnit(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, policy, _ := strings.Cut(app, "# Resources")
	policy, _, _ = strings.Cut(policy, "[Install]")
	if !strings.Contains(service, strings.TrimSpace(policy)) || strings.Contains(service, "Restart=") {
		t.Fatal("job must share app policy without automatically restarting")
	}
	for _, want := range []string{"OnCalendar=" + job.OnCalendar, "RandomizedDelaySec=10min", "Persistent=true", "Unit=" + base + ".service", "WantedBy=timers.target"} {
		if !strings.Contains(units[base+".timer"], want+"\n") {
			t.Errorf("missing %q in timer", want)
		}
	}
	job.RandomizedDelay = ""
	_, units, err = timerUnits(cfg, "process-mail", job)
	if err != nil || strings.Contains(units[base+".timer"], "RandomizedDelaySec=") {
		t.Fatalf("optional delay: %v, %v", units, err)
	}
}

func TestJobLauncherChecksSlotAndPassesLiteralArgs(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".verna/env"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".verna/env/runtime.env"), []byte(server.FormatRuntimeEnv(123, nil)), 0600); err != nil {
		t.Fatal(err)
	}
	for _, port := range []string{"123", "456"} {
		const arg = `$PORT $(false) * ;`
		cmd := exec.Command("/bin/sh", "-ec", jobLauncher, "sh", "/bin/echo", arg)
		cmd.Dir = dir
		cmd.Env = []string{"PORT=" + port}
		out, err := cmd.CombinedOutput()
		if port == "123" && (err != nil || string(out) != arg+"\n") {
			t.Fatalf("matching environment: %v, %q", err, out)
		}
		if port != "123" && (err == nil || len(out) != 0) {
			t.Fatalf("ran with mismatched environment: %v, %q", err, out)
		}
	}
}

type timerRemote struct {
	commands                      []string
	files                         map[string]string
	fail, diagnostic              string
	digests, loadState, hookState string
	unitHeader                    string
}

func (r *timerRemote) Run(cmd string) (string, error) {
	r.commands = append(r.commands, cmd)
	switch {
	case r.fail != "" && strings.Contains(cmd, r.fail):
		return "", errors.New("remote error")
	case strings.Contains(cmd, "systemctl show -p ActiveState"):
		return r.hookState, nil
	case strings.Contains(cmd, "head -n 1 /etc/systemd/system/"):
		return r.unitHeader, nil
	case strings.Contains(cmd, "sha256sum"):
		return r.digests, nil
	case strings.HasPrefix(cmd, "systemctl show -p LoadState"):
		return r.loadState, nil
	case strings.HasPrefix(cmd, "mktemp -d /tmp"):
		return "/tmp/check\n", nil
	case strings.HasPrefix(cmd, "mktemp"):
		return "/etc/systemd/system/.stage\n", nil
	case strings.HasPrefix(cmd, "systemd-analyze"):
		return r.diagnostic, nil
	}
	return "", nil
}

func (r *timerRemote) Upload(reader io.Reader, path string) error {
	if r.fail == "upload" && strings.HasPrefix(path, "/etc/") {
		return errors.New("upload failed")
	}
	content, err := io.ReadAll(reader)
	r.files[path] = string(content)
	return err
}

func TestTimerInstallOrdering(t *testing.T) {
	for _, failure := range []string{"systemd-analyze", "diagnostic", "upload", "save", "daemon-reload", "systemctl enable", ""} {
		t.Run("fail-"+failure, func(t *testing.T) {
			r := &timerRemote{files: make(map[string]string), fail: failure}
			if failure == "diagnostic" {
				r.diagnostic = "/tmp/check/verna-demo.job.timer:4: Invalid time, ignoring"
			}
			cfg := UnitConfig{AppName: "demo"}
			err := InstallTimer(r, cfg, "job", server.Timer{OnCalendar: "daily", ExecPath: "job"}, func() error {
				_, err := r.Run("save")
				return err
			})
			if (err != nil) != (failure != "") {
				t.Fatalf("error: %v", err)
			}
			log := strings.Join(r.commands, "\n")
			for _, ext := range []string{".service", ".timer"} {
				if !strings.Contains(log, "/tmp/check/verna-demo.job"+ext) {
					t.Fatal(log)
				}
			}
			verifyOK := failure != "systemd-analyze" && failure != "diagnostic"
			staged := verifyOK && failure != "upload"
			saved := staged && failure != "save"
			if strings.Contains(log, "/etc/systemd") != verifyOK || strings.Contains(log, "save") != staged ||
				strings.Contains(log, "mv -f") != saved ||
				strings.Contains(log, "systemctl restart verna-demo.job.timer") != (saved && failure != "daemon-reload") {
				t.Fatal(log)
			}
			if saved && !strings.Contains(r.files["/etc/systemd/system/.stage/verna-demo.job.service"], "ExecStart=:/bin/sh") {
				t.Fatal("installed the verification copy")
			}
		})
	}
}

func TestRemoveTimer(t *testing.T) {
	r := &timerRemote{fail: "systemctl stop"}
	if _, err := RemoveTimer(r, "app", "../bad"); err == nil || len(r.commands) != 0 {
		t.Fatal("unsafe timer name reached remote")
	}
	if _, err := RemoveTimer(r, "app", "work"); err == nil {
		t.Fatal("ignored cleanup failure")
	}
	for _, want := range []string{"systemctl disable verna-app.work.timer", "systemctl stop", `systemctl reset-failed "$unit"`, "verna-app.work.service", "stamp-verna-app.work.timer", "systemctl daemon-reload"} {
		if !strings.Contains(r.commands[0], want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestRefreshJobServices(t *testing.T) {
	cfg := UnitConfig{AppName: "demo", RootDir: "/var/lib/verna", User: "demo", Group: "demo"}
	timers := map[string]server.Timer{
		"a": {OnCalendar: "daily", ExecPath: "job", ExecArgs: []string{"private"}},
		"b": {OnCalendar: "hourly", ExecPath: "other"},
	}
	r := &timerRemote{files: make(map[string]string)}
	if err := RefreshJobServices(r, cfg, nil); err != nil || len(r.commands) != 0 {
		t.Fatalf("apps without jobs should be skipped: %v, %v", err, r.commands)
	}
	digestLine := func(name string) string {
		t.Helper()
		base, units, err := timerUnits(cfg, name, timers[name])
		if err != nil {
			t.Fatal(err)
		}
		file := base + ".service"
		return strings.TrimPrefix(UnitContentHash(units[file]), "sha256:") + "  " + file + "\n"
	}
	a, b := digestLine("a"), digestLine("b")
	r.digests = a + b
	if err := RefreshJobServices(r, cfg, timers); err != nil || len(r.commands) != 1 || len(r.files) != 0 || strings.Contains(r.commands[0], "private") {
		t.Fatalf("unchanged: %v, %v", err, r.commands)
	}
	r.digests = a
	names, err := OutdatedJobServiceNames(r, cfg, timers)
	if err != nil || len(names) != 1 || names[0] != "verna-demo.b.service" || len(r.files) != 0 {
		t.Fatalf("missing service: %q, %v", names, err)
	}
	r.digests = "outdated  verna-demo.a.service\n" + b
	if err := RefreshJobServices(r, cfg, timers); err != nil {
		t.Fatal(err)
	}
	if len(r.files) != 2 || !strings.Contains(r.files["/etc/systemd/system/.stage/verna-demo.a.service"], "ProtectSystem=strict") {
		t.Fatalf("expected only verification and installation of the stale service, got %v", r.files)
	}
	for _, cmd := range r.commands {
		if strings.Contains(cmd, ".timer") || strings.Contains(cmd, "restart") {
			t.Fatalf("touched schedule: %s", cmd)
		}
	}
	r.digests = a + b
	cfg.MemoryMax = "768M"
	names, err = OutdatedJobServiceNames(r, cfg, timers)
	if err != nil || len(names) != 2 {
		t.Fatalf("changed policy not detected: %q, %v", names, err)
	}
	for _, failure := range []string{"sha256sum", "systemd-analyze verify"} {
		r = &timerRemote{fail: failure, files: make(map[string]string)}
		if err := RefreshJobServices(r, cfg, timers); err == nil || strings.Contains(strings.Join(r.commands, "\n"), "mv -f") {
			t.Fatalf("published on %s failure: %v", failure, r.commands)
		}
	}
}

func TestRunTimerRecovery(t *testing.T) {
	for _, tc := range []struct{ state, fail, want string }{
		{"not-found\n", "", "timer set --name work"},
		{"loaded\n", "systemctl start", "journalctl -u verna-demo.work.service"},
		{"", "systemctl show", "checking verna-demo.work.service"},
		{"loaded\n", "", ""},
	} {
		r := &timerRemote{loadState: tc.state, fail: tc.fail}
		err := RunTimer(r, "demo", "work")
		if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Fatalf("state %q: error %v, want %q", tc.state, err, tc.want)
		}
		if (tc.state == "loaded\n") != (len(r.commands) == 2) {
			t.Fatalf("unexpected commands for %q: %v", tc.state, r.commands)
		}
	}
}
