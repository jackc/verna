package main

import "testing"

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
