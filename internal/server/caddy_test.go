package server

import "testing"

func TestValidateCaddyServiceName(t *testing.T) {
	valid := []string{
		"caddy.service",
		"caddy-api.service",
		"caddy@edge.service",
		"custom_caddy.v2.service",
	}
	for _, name := range valid {
		if err := ValidateCaddyServiceName(name); err != nil {
			t.Errorf("expected %q to be valid: %v", name, err)
		}
	}

	invalid := []string{
		"",
		"caddy",
		".service",
		"caddy.service; reboot",
		"../caddy.service",
		"caddy/edge.service",
		"caddy service",
		"caddy.service\nother.service",
	}
	for _, name := range invalid {
		if err := ValidateCaddyServiceName(name); err == nil {
			t.Errorf("expected %q to be invalid", name)
		}
	}
}
