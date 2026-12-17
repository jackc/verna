package caddy

import (
	"errors"
	"strings"
	"testing"
)

func TestCommitRouteSwitchPersistsBeforeReturning(t *testing.T) {
	var events []string
	target := RouteConfig{Port: 18002}
	previous := RouteConfig{Port: 18001}

	err := CommitRouteSwitch(
		target,
		previous,
		func(cfg RouteConfig) error {
			events = append(events, "route")
			return nil
		},
		func() error {
			events = append(events, "state")
			return nil
		},
		func() error {
			events = append(events, "cleanup")
			return nil
		},
	)
	if err != nil {
		t.Fatalf("CommitRouteSwitch returned an error: %v", err)
	}

	if len(events) != 2 || events[0] != "route" || events[1] != "state" {
		t.Fatalf("unexpected event order: %v", events)
	}
}

func TestCommitRouteSwitchRestoresRouteAndCleansUpOnStateFailure(t *testing.T) {
	var events []string
	target := RouteConfig{Port: 18002}
	previous := RouteConfig{Port: 18001}

	err := CommitRouteSwitch(
		target,
		previous,
		func(cfg RouteConfig) error {
			switch cfg.Port {
			case target.Port:
				events = append(events, "route:target")
			case previous.Port:
				events = append(events, "route:previous")
			}
			return nil
		},
		func() error {
			events = append(events, "state")
			return errors.New("disk full")
		},
		func() error {
			events = append(events, "cleanup")
			return nil
		},
	)
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("expected state failure, got %v", err)
	}

	want := []string{"route:target", "state", "route:previous", "cleanup"}
	if strings.Join(events, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected event order: got %v, want %v", events, want)
	}
}

func TestCommitRouteSwitchReportsRecoveryFailures(t *testing.T) {
	call := 0
	cleanupCalled := false
	err := CommitRouteSwitch(
		RouteConfig{},
		RouteConfig{},
		func(RouteConfig) error {
			call++
			if call == 2 {
				return errors.New("route rollback failed")
			}
			return nil
		},
		func() error { return errors.New("state write failed") },
		func() error {
			cleanupCalled = true
			return errors.New("stop failed")
		},
	)
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, message := range []string{"state write failed", "route rollback failed"} {
		if !strings.Contains(err.Error(), message) {
			t.Errorf("error %q does not contain %q", err, message)
		}
	}
	if strings.Contains(err.Error(), "stop failed") {
		t.Errorf("error %q reports cleanup that must not run", err)
	}
	if cleanupCalled {
		t.Fatal("new target was stopped after route restoration failed")
	}
}

func TestCommitRouteSwitchReportsCleanupFailureAfterRouteRestoration(t *testing.T) {
	err := CommitRouteSwitch(
		RouteConfig{},
		RouteConfig{},
		func(RouteConfig) error { return nil },
		func() error { return errors.New("state write failed") },
		func() error { return errors.New("stop failed") },
	)
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, message := range []string{"state write failed", "stop failed"} {
		if !strings.Contains(err.Error(), message) {
			t.Errorf("error %q does not contain %q", err, message)
		}
	}
}

func TestCommitRouteSwitchSkipsHostChangesOnRouteFailure(t *testing.T) {
	rejected := errors.New("Caddy rejected the route")
	err := CommitRouteSwitch(RouteConfig{Domains: []string{"new.example.com"}}, RouteConfig{Domains: []string{"old.example.com"}},
		func(RouteConfig) error { return rejected },
		func() error { t.Fatal("ran host changes after Caddy failed"); return nil },
		func() error { t.Fatal("unexpected cleanup before switch"); return nil },
	)
	if !errors.Is(err, rejected) {
		t.Fatalf("expected Caddy failure, got %v", err)
	}
}
