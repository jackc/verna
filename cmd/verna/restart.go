package main

import (
	"fmt"
	"time"

	"github.com/jackc/verna/internal/health"
	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/ssh"
)

// Configuration and environment changes restart the live slot in place.
// Keep it enabled even on failure so it can recover under systemd.
func restartActiveSlot(client *ssh.Client, appName string, app *server.AppState) error {
	unit := fmt.Sprintf("%s@%s.service", appName, app.ActiveSlot)
	fmt.Printf("Restarting %s...\n", unit)
	if _, err := client.Run("systemctl restart " + unit); err != nil {
		return fmt.Errorf("restarting %s: %w", unit, err)
	}
	port := app.Slots[app.ActiveSlot].Port
	timeout := time.Duration(app.HealthCheckTimeout) * time.Second
	fmt.Printf("Waiting for health check (http://127.0.0.1:%d%s)...\n", port, app.HealthCheckPath)
	return health.WaitForHealthy(client, port, app.HealthCheckPath, timeout)
}
