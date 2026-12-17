package deploy

import (
	"errors"
	"slices"
	"testing"
)

type targetRemote struct {
	events []string
	fail   map[string]error
}

func (r *targetRemote) Run(cmd string) (string, error) {
	r.events = append(r.events, cmd)
	return "", r.fail[cmd]
}

func TestStartTarget(t *testing.T) {
	const unit = "app@green.service"
	const enable, restart = "systemctl enable " + unit, "systemctl restart " + unit
	const stop, disable = "systemctl stop " + unit, "systemctl disable " + unit
	for _, tc := range []struct {
		name, failed string
		want         []string
	}{
		{"success", "", []string{enable, restart, "health"}},
		{"partial enable", enable, []string{enable, stop, disable}},
		{"startup timeout", restart, []string{enable, restart, stop, disable}},
		{"unhealthy", "health", []string{enable, restart, "health", stop, disable}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := &targetRemote{fail: map[string]error{}}
			if tc.failed != "" {
				remote.fail[tc.failed] = errors.New("startup error")
				remote.fail[stop] = errors.New("stop error")
				remote.fail[disable] = errors.New("disable error")
			}
			err := startTarget(remote, unit, "deploy", func() error {
				remote.events = append(remote.events, "health")
				return remote.fail["health"]
			})
			if !slices.Equal(remote.events, tc.want) {
				t.Fatalf("events = %v, want %v", remote.events, tc.want)
			}
			if tc.failed == "" && err != nil {
				t.Fatal(err)
			}
			for _, cause := range remote.fail {
				if !errors.Is(err, cause) {
					t.Errorf("missing %v from %v", cause, err)
				}
			}
		})
	}
}
