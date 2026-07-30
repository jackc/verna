package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/jackc/verna/internal/caddy"
	"github.com/jackc/verna/internal/health"
	"github.com/jackc/verna/internal/server"
	"github.com/spf13/cobra"
)

func newRollbackCmd() *cobra.Command {
	return markAudited(&cobra.Command{
		Use:   "rollback",
		Short: "Roll back to the previous deployment slot",
		Long:  "Restarts the inactive slot, health checks it, switches Caddy traffic, and stops the old slot.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			appName, err := requireApp()
			if err != nil {
				return err
			}

			client, err := connectToServer(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			stateLock, err := server.AcquireStateLock(client)
			if err != nil {
				return err
			}
			defer stateLock.Close()

			state, err := stateLock.ReadState(defaultRootDir)
			if err != nil {
				return fmt.Errorf("reading server state: %w", err)
			}

			app, err := lookupApp(state, appName)
			if err != nil {
				return err
			}

			if app.ActiveSlot == "" {
				return fmt.Errorf("no active deployment to roll back from")
			}

			// Determine inactive (rollback target) slot.
			targetSlot := "green"
			if app.ActiveSlot == "green" {
				targetSlot = "blue"
			}
			target := app.Slots[targetSlot]

			if target.Release == "" {
				return fmt.Errorf("no previous release in %s slot to roll back to", targetSlot)
			}

			appDir := fmt.Sprintf("%s/apps/%s", defaultRootDir, appName)
			targetUnit := fmt.Sprintf("%s@%s.service", appName, targetSlot)

			fmt.Printf("Rolling back %s: %s -> %s (release %s)...\n", appName, app.ActiveSlot, targetSlot, target.Release)

			// Write runtime.env for the target slot.
			fmt.Println("  Writing runtime.env...")
			if err := server.WriteRuntimeEnv(client, defaultRootDir, appName, targetSlot, target.Port, app.Env); err != nil {
				return fmt.Errorf("writing runtime.env: %w", err)
			}

			// Enable and restart the target slot's systemd unit.
			fmt.Printf("  Starting %s...\n", targetUnit)
			if _, err := client.Run(fmt.Sprintf("systemctl enable %s", targetUnit)); err != nil {
				return fmt.Errorf("enabling %s: %w", targetUnit, err)
			}
			if _, err := client.Run(fmt.Sprintf("systemctl restart %s", targetUnit)); err != nil {
				return fmt.Errorf("restarting %s: %w", targetUnit, err)
			}

			// Health check.
			healthTimeout := time.Duration(app.HealthCheckTimeout) * time.Second
			fmt.Printf("  Waiting for health check (http://127.0.0.1:%d%s)...\n", target.Port, app.HealthCheckPath)
			if err := health.WaitForHealthy(client, target.Port, app.HealthCheckPath, healthTimeout); err != nil {
				// Stop the failed slot — active slot remains untouched.
				client.Run(fmt.Sprintf("systemctl stop %s", targetUnit))
				return fmt.Errorf("health check failed, rollback aborted: %w", err)
			}
			fmt.Println("  Health check passed")

			// Switch Caddy traffic and durably record the new active slot
			// before stopping the old one.
			fmt.Printf("  Switching traffic to %s (port %d)...\n", targetSlot, target.Port)
			routeCfg := caddy.RouteConfig{
				AppName:             appName,
				CaddyServer:         app.CaddyServer,
				Domains:             app.Domains,
				Port:                target.Port,
				CaddyHandleTemplate: app.EffectiveCaddyHandleTemplate(targetSlot),
				SlotDir:             fmt.Sprintf("%s/slots/%s", appDir, targetSlot),
			}
			previousActiveSlot := app.ActiveSlot
			previous := app.Slots[previousActiveSlot]
			previousRouteCfg := caddy.RouteConfig{
				AppName:             appName,
				CaddyServer:         app.CaddyServer,
				Domains:             app.Domains,
				Port:                previous.Port,
				CaddyHandleTemplate: app.EffectiveCaddyHandleTemplate(previousActiveSlot),
				SlotDir:             fmt.Sprintf("%s/slots/%s", appDir, previousActiveSlot),
			}
			previousLastModifiedBy := state.LastModifiedBy
			persist := func() error {
				app.ActiveSlot = targetSlot
				if err := stateLock.WriteState(defaultRootDir, state, newStateMetadata()); err != nil {
					app.ActiveSlot = previousActiveSlot
					state.LastModifiedBy = previousLastModifiedBy
					return err
				}
				return nil
			}
			cleanupTarget := func() error {
				var cleanupErrors []error
				if _, err := client.Run(fmt.Sprintf("systemctl stop %s", targetUnit)); err != nil {
					cleanupErrors = append(cleanupErrors, err)
				}
				if _, err := client.Run(fmt.Sprintf("systemctl disable %s", targetUnit)); err != nil {
					cleanupErrors = append(cleanupErrors, err)
				}
				return errors.Join(cleanupErrors...)
			}
			if err := caddy.CommitRouteSwitch(
				routeCfg,
				previousRouteCfg,
				func(route caddy.RouteConfig) error {
					return caddy.UpdateAppRoute(client, route)
				},
				persist,
				cleanupTarget,
			); err != nil {
				return fmt.Errorf("committing rollback traffic state: %w", err)
			}

			// Stop and disable the old (previously active) slot.
			oldUnit := fmt.Sprintf("%s@%s.service", appName, previousActiveSlot)
			fmt.Printf("  Stopping %s...\n", oldUnit)
			if _, err := client.Run(fmt.Sprintf("systemctl stop %s", oldUnit)); err != nil {
				fmt.Printf("  Warning: failed to stop old slot %s: %v\n", oldUnit, err)
			}
			if _, err := client.Run(fmt.Sprintf("systemctl disable %s", oldUnit)); err != nil {
				fmt.Printf("  Warning: failed to disable old slot %s: %v\n", oldUnit, err)
			}

			fmt.Printf("\nRollback complete:\n")
			fmt.Printf("  Active:   %s\n", targetSlot)
			fmt.Printf("  Release:  %s\n", target.Release)
			fmt.Printf("  Port:     %d\n", target.Port)
			return nil
		},
	}, "app.rollback")
}
