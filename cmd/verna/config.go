package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/verna/internal/server"
	"github.com/spf13/cobra"
)

func newConfigCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "config",
		Short: "Manage application configuration",
	}
}

func newConfigListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List all configuration settings",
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

			state, err := server.ReadState(client, defaultRootDir)
			if err != nil {
				return fmt.Errorf("reading server state: %w", err)
			}

			app, err := lookupApp(state, appName)
			if err != nil {
				return err
			}

			printSetting("on-demand-tls-ask", app.OnDemandTLSAsk)
			printSetting("domains", strings.Join(app.Domains, ", "))
			printSetting("exec-path", app.ExecPath)
			printSetting("health-check-path", app.HealthCheckPath)
			printSetting("health-check-timeout", fmt.Sprintf("%d", app.HealthCheckTimeout))
			printSetting("release-retention", fmt.Sprintf("%d", app.ReleaseRetention))
			printSetting("exec-args", strings.Join(app.ExecArgs, ", "))
			printSetting("deploy-hook", app.DeployHook)
			printSetting("deploy-hook-user", app.EffectiveDeployHookUser())
			printSetting("deploy-hook-args", formatHookArgs(app.DeployHookArgs))
			printSetting("memory-max", app.MemoryMax)
			printSetting("cpu-quota", app.CPUQuota)
			systemdDropIn := ""
			if app.SystemdDropIn != "" {
				systemdDropIn = "(set — use `config get systemd-dropin` to view)"
			}
			printSetting("systemd-dropin", systemdDropIn)
			setupScript := ""
			if app.SetupScript != "" {
				setupScript = "(set — use `config get setup-script` to view)"
			}
			printSetting("setup-script", setupScript)
			printSetting("caddy-server", app.CaddyServer)
			return nil
		},
	}
}

func newConfigGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get <key>",
		Short: "Get the value of a configuration setting",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			appName, err := requireApp()
			if err != nil {
				return err
			}

			key := args[0]

			client, err := connectToServer(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			state, err := server.ReadState(client, defaultRootDir)
			if err != nil {
				return fmt.Errorf("reading server state: %w", err)
			}

			app, err := lookupApp(state, appName)
			if err != nil {
				return err
			}

			switch key {
			case "on-demand-tls-ask":
				fmt.Println(app.OnDemandTLSAsk)
			case "domains":
				fmt.Println(strings.Join(app.Domains, ", "))
			case "exec-path":
				fmt.Println(app.ExecPath)
			case "health-check-path":
				fmt.Println(app.HealthCheckPath)
			case "health-check-timeout":
				fmt.Println(app.HealthCheckTimeout)
			case "release-retention":
				fmt.Println(app.ReleaseRetention)
			case "exec-args":
				fmt.Println(strings.Join(app.ExecArgs, ", "))
			case "deploy-hook":
				fmt.Println(app.DeployHook)
			case "deploy-hook-user":
				fmt.Println(app.EffectiveDeployHookUser())
			case "deploy-hook-args":
				fmt.Println(formatHookArgs(app.DeployHookArgs))
			case "memory-max":
				fmt.Println(app.MemoryMax)
			case "cpu-quota":
				fmt.Println(app.CPUQuota)
			case "systemd-dropin":
				fmt.Print(app.SystemdDropIn)
			case "setup-script":
				fmt.Print(app.SetupScript)
			case "caddy-server":
				fmt.Println(app.CaddyServer)
			default:
				return fmt.Errorf("unknown config key %q (valid keys: domains, on-demand-tls-ask, exec-path, health-check-path, health-check-timeout, release-retention, exec-args, deploy-hook, deploy-hook-user, deploy-hook-args, memory-max, cpu-quota, systemd-dropin, setup-script, caddy-server)", key)
			}

			return nil
		},
	}
}

func printSetting(label, value string) {
	fmt.Printf("%-22s %s\n", label+":", value)
}

// Preserve empty arguments, embedded commas and line breaks in CLI output.
func formatHookArgs(args []string) string {
	if len(args) == 0 {
		return "[]"
	}
	data, _ := json.Marshal(args)
	return string(data)
}
