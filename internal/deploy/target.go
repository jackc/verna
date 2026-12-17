package deploy

import (
	"errors"
	"fmt"
	"time"

	"github.com/jackc/verna/internal/health"
	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/ssh"
)

type serviceRemote interface {
	Run(string) (string, error)
}

// StartTarget starts an inactive slot. Until the traffic switch begins,
// startup failures can safely stop the target without touching live traffic.
func StartTarget(client *ssh.Client, unit string, port int, app *server.AppState, operation string) error {
	return startTarget(client, unit, operation, func() error {
		timeout := time.Duration(app.HealthCheckTimeout) * time.Second
		fmt.Printf("  Waiting for health check (http://127.0.0.1:%d%s)...\n", port, app.HealthCheckPath)
		return health.WaitForHealthy(client, port, app.HealthCheckPath, timeout)
	})
}

func startTarget(client serviceRemote, unit, operation string, check func() error) error {
	fmt.Printf("  Starting %s...\n", unit)
	if _, err := client.Run("systemctl enable " + unit); err != nil {
		return errors.Join(fmt.Errorf("enabling %s: %w", unit, err), StopAndDisable(client, unit))
	}
	if _, err := client.Run("systemctl restart " + unit); err != nil {
		return errors.Join(fmt.Errorf("restarting %s: %w", unit, err), StopAndDisable(client, unit))
	}
	if err := check(); err != nil {
		return errors.Join(fmt.Errorf("health check failed, %s aborted: %w", operation, err), StopAndDisable(client, unit))
	}
	fmt.Println("  Health check passed")
	return nil
}

// StopAndDisable cancels automatic restarts and prevents the slot from
// starting on reboot. Attempt both even if the first command fails.
func StopAndDisable(client serviceRemote, unit string) error {
	var failures []error
	for _, action := range []string{"stop", "disable"} {
		if _, err := client.Run("systemctl " + action + " " + unit); err != nil {
			failures = append(failures, fmt.Errorf("failed to %s %s: %w", action, unit, err))
		}
	}
	return errors.Join(failures...)
}
