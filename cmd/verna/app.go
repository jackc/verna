package main

import (
	"bufio"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/verna/internal/caddy"
	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/systemd"
	"github.com/spf13/cobra"
)

var (
	validAppName = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)
	flagApp      string

	// reservedNames contains system usernames and common service accounts that cannot be used as app names.
	reservedNames = map[string]struct{}{
		// Ubuntu built-in system users
		"root": {}, "daemon": {}, "bin": {}, "sys": {}, "sync": {}, "games": {}, "man": {}, "lp": {},
		"mail": {}, "news": {}, "uucp": {}, "proxy": {}, "www-data": {}, "backup": {}, "list": {},
		"irc": {}, "gnats": {}, "nobody": {}, "systemd-network": {}, "systemd-resolve": {},
		"systemd-timesync": {}, "systemd-oom": {}, "messagebus": {}, "syslog": {}, "uuidd": {},
		"tcpdump": {}, "tss": {},

		// Ubuntu desktop/server services
		"avahi": {}, "avahi-autoipd": {}, "usbmux": {}, "dnsmasq": {}, "kernoops": {},
		"cups-pk-helper": {}, "rtkit": {}, "whoopsie": {}, "sssd": {}, "speech-dispatcher": {},
		"fwupd-refresh": {}, "nm-openvpn": {}, "saned": {}, "colord": {}, "geoclue": {},
		"pulse": {}, "gnome-initial-setup": {}, "hplip": {}, "gdm": {}, "pollinate": {},
		"landscape": {}, "ubuntu": {}, "snap-daemon": {},

		// Core network services
		"sshd": {}, "ntp": {}, "chrony": {}, "ftp": {}, "telnet": {}, "dhcpd": {},
		"named": {}, "bind": {}, "postfix": {}, "dovecot": {}, "openvpn": {}, "wireguard": {},

		// Web servers and proxies
		"nginx": {}, "apache": {}, "caddy": {}, "haproxy": {}, "squid": {}, "varnish": {}, "tomcat": {},

		// Databases
		"postgres": {}, "mysql": {}, "redis": {}, "mongodb": {}, "elasticsearch": {},
		"couchdb": {}, "neo4j": {}, "cassandra": {}, "influxdb": {}, "pgbouncer": {},

		// Message queues and caches
		"rabbitmq": {}, "kafka": {}, "zookeeper": {}, "mosquitto": {}, "memcached": {},

		// Container and infrastructure
		"docker": {}, "lxd": {}, "consul": {}, "vault": {}, "nomad": {}, "etcd": {}, "minio": {},

		// CI/CD and SCM
		"git": {}, "jenkins": {}, "gitlab-runner": {},

		// Monitoring
		"grafana": {}, "prometheus": {}, "nagios": {}, "zabbix": {}, "icinga": {},
		"collectd": {}, "telegraf": {}, "node-exporter": {}, "statsd": {},

		// Logging
		"logstash": {}, "kibana": {}, "fluentd": {}, "td-agent": {},

		// Configuration management
		"puppet": {}, "ansible": {}, "chef": {}, "salt": {},

		// Security
		"clamav": {}, "fail2ban": {}, "unbound": {}, "knot": {}, "certbot": {}, "letsencrypt": {},

		// Generic sensitive names
		"admin": {}, "operator": {}, "supervisor": {},

		// Solr
		"solr": {},
	}
)

func newAppCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "app",
		Short: "Application management commands",
	}
	cmd.PersistentFlags().StringVar(&flagApp, "app", "", "application name (env: VERNA_APP)")
	return cmd
}

func requireApp() (string, error) {
	if flagApp == "" {
		return "", fmt.Errorf("--app is required (or set VERNA_APP)")
	}
	return flagApp, nil
}

const defaultCaddyHandleTemplatePath = "deploy/caddy-handle-template.json"

func newAppInitCmd() *cobra.Command {
	var (
		domains            []string
		askPath            string
		execPath           string
		healthCheckPath    string
		healthCheckTimeout int
		releaseRetention   int
		execArgs           []string
		memoryMax          string
		cpuQuota           string
		caddyServer        string
	)

	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize an application on the server",
		Long:  "Creates directories, system user, systemd unit, Caddy route, and registers the app in verna.json.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			appName, err := requireApp()
			if err != nil {
				return err
			}

			// Validate app name.
			if !validAppName.MatchString(appName) {
				return fmt.Errorf("invalid app name %q: must match %s (lowercase letters, digits, hyphens; must start with a letter and not end with a hyphen)", appName, validAppName.String())
			}
			if _, reserved := reservedNames[appName]; reserved {
				return fmt.Errorf("app name %q is a reserved system username and cannot be used", appName)
			}

			// Validate domains.
			if len(domains) == 0 {
				return fmt.Errorf("at least one --domain is required")
			}

			if err := caddy.ValidateAskPath(askPath); err != nil {
				return err
			}

			// Validate exec path.
			if err := systemd.ValidateExecPath(execPath); err != nil {
				return fmt.Errorf("invalid --exec-path: %w", err)
			}

			// Validate resource limits. Values are passed through to systemd
			// verbatim; semantic validation happens via systemd-analyze verify
			// when the unit is installed.
			if err := systemd.ValidateResourceValue(memoryMax); err != nil {
				return fmt.Errorf("invalid --memory-max: %w", err)
			}
			if err := systemd.ValidateResourceValue(cpuQuota); err != nil {
				return fmt.Errorf("invalid --cpu-quota: %w", err)
			}

			// Connect to server.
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

			// Read server state.
			state, err := stateLock.ReadState(defaultRootDir)
			if err != nil {
				return fmt.Errorf("server not initialized (run `verna server init` first): %w", err)
			}

			// Check for duplicate app.
			if _, exists := state.Apps[appName]; exists {
				return fmt.Errorf("app %q already exists", appName)
			}

			if owner, ok := strings.CutSuffix(appName, systemd.DeployHookSuffix); ok {
				if app := state.Apps[owner]; app != nil && app.DeployHook != "" {
					return fmt.Errorf("app unit conflicts with the deploy hook for %q", owner)
				}
			}

			if err := caddy.CheckAppExclusivity(state, appName, askPath != ""); err != nil {
				return err
			}
			if askPath != "" {
				if err := caddy.CheckOnDemandSupport(client); err != nil {
					return err
				}
			}

			// Resolve ownership and reject incompatible dedicated servers
			// before creating directories, a user, or a systemd unit.
			fmt.Println("Resolving Caddy server...")
			serverName, serverCreated, err := caddy.ResolveCaddyServer(client, caddyServer)
			if err != nil {
				return fmt.Errorf("resolving Caddy server: %w", err)
			}
			if state.CaddyServers == nil {
				state.CaddyServers = make(map[string]*server.CaddyServerState)
			}
			if serverCreated {
				bootstrap := caddy.DefaultServerBootstrap()
				state.CaddyServers[serverName] = &server.CaddyServerState{
					CreatedByVerna: true,
					Bootstrap: &server.CaddyServerBootstrap{
						Listen: bootstrap.Listen,
					},
				}
				// Persist ownership while the new server is still empty. If the
				// write fails, remove it so a later migration cannot mistake it
				// for administrator-owned configuration.
				if err := stateLock.WriteState(defaultRootDir, state, newStateMetadata()); err != nil {
					if cleanupErr := caddy.DeleteServer(client, serverName); cleanupErr != nil {
						return fmt.Errorf("recording newly created Caddy server: %w (also failed to remove it: %v)", err, cleanupErr)
					}
					return fmt.Errorf("recording newly created Caddy server: %w", err)
				}
			} else if _, recorded := state.CaddyServers[serverName]; !recorded {
				state.CaddyServers[serverName] = &server.CaddyServerState{
					CreatedByVerna: false,
				}
			}
			if askPath != "" {
				if err := caddy.CheckDedicatedServer(client, state, appName, serverName); err != nil {
					return err
				}
			}

			// Allocate ports.
			bluePort := state.NextPort
			greenPort := state.NextPort + 1

			systemUser := appName

			// Create directory structure.
			fmt.Printf("Creating directories for %s...\n", appName)
			appDir := fmt.Sprintf("%s/apps/%s", defaultRootDir, appName)
			if _, err := client.Run(fmt.Sprintf("mkdir -p %s/releases %s/slots %s/shared", appDir, appDir, appDir)); err != nil {
				return fmt.Errorf("creating app directories: %w", err)
			}

			// Create or verify system user.
			_, userErr := client.Run(fmt.Sprintf("id %s >/dev/null 2>&1", systemUser))
			if userErr == nil {
				// User exists — verify matching group exists.
				if _, err := client.Run(fmt.Sprintf("getent group %s >/dev/null 2>&1", systemUser)); err != nil {
					return fmt.Errorf("system user %q exists but has no matching group %q", systemUser, systemUser)
				}
				fmt.Printf("Using existing system user %s.\n", systemUser)
			} else {
				// User does not exist — create with matching group.
				fmt.Printf("Creating system user %s...\n", systemUser)
				if _, err := client.Run(fmt.Sprintf("useradd --system --user-group --home %s --shell /usr/sbin/nologin %s", appDir, systemUser)); err != nil {
					return fmt.Errorf("creating system user: %w", err)
				}
			}

			// Set ownership of shared directory.
			if _, err := client.Run(fmt.Sprintf("chown %s:%s %s/shared", systemUser, systemUser, appDir)); err != nil {
				return fmt.Errorf("setting shared directory ownership: %w", err)
			}

			// Generate and install systemd template unit. A new app has no user
			// drop-in yet.
			fmt.Println("Installing systemd unit...")
			unitHash, err := systemd.InstallTemplateUnit(client, systemd.UnitConfig{
				AppName:   appName,
				User:      systemUser,
				Group:     systemUser,
				RootDir:   defaultRootDir,
				ExecPath:  execPath,
				ExecArgs:  execArgs,
				MemoryMax: memoryMax,
				CPUQuota:  cpuQuota,
			}, "")
			if err != nil {
				return err
			}

			if askPath == "" {
				fmt.Println("Configuring Caddy route...")
				if err := caddy.EnsureServerRoutes(client, serverName); err != nil {
					return fmt.Errorf("ensuring Caddy routes: %w", err)
				}
				if err := caddy.AddAppRoute(client, caddy.RouteConfig{
					AppName:             appName,
					CaddyServer:         serverName,
					Domains:             domains,
					Port:                bluePort,
					CaddyHandleTemplate: caddy.DefaultHandleTemplate,
				}); err != nil {
					return fmt.Errorf("adding Caddy route: %w", err)
				}
			}

			// Register app in state.
			state.NextPort += 2
			state.Apps[appName] = &server.AppState{
				OnDemandTLSAsk:     askPath,
				Domains:            domains,
				ExecPath:           execPath,
				HealthCheckPath:    healthCheckPath,
				HealthCheckTimeout: healthCheckTimeout,
				ReleaseRetention:   releaseRetention,
				User:               systemUser,
				Group:              systemUser,
				ExecArgs:           execArgs,
				MemoryMax:          memoryMax,
				CPUQuota:           cpuQuota,
				CaddyServer:        serverName,
				UnitContentHash:    unitHash,
				ActiveSlot:         "",
				Slots: map[string]server.SlotState{
					"blue":  {Port: bluePort},
					"green": {Port: greenPort},
				},
			}

			// Write updated state.
			if err := stateLock.WriteState(defaultRootDir, state, newStateMetadata()); err != nil {
				if askPath == "" {
					if cleanupErr := caddy.DeleteAppRoute(client, appName); cleanupErr != nil {
						return fmt.Errorf("writing server state: %w (also failed to remove the unrecorded Caddy route: %v)", err, cleanupErr)
					}
				}
				return fmt.Errorf("writing server state: %w", err)
			}

			fmt.Printf("\nApp %s initialized:\n", appName)
			fmt.Printf("  Domains:    %v\n", domains)
			fmt.Printf("  Blue port:  %d\n", bluePort)
			fmt.Printf("  Green port: %d\n", greenPort)
			fmt.Printf("  User:       %s\n", systemUser)
			return nil
		},
	}

	cmd.Flags().StringVar(&askPath, "on-demand-tls-ask", "", "private permission path for on-demand TLS on a dedicated Caddy instance")
	cmd.Flags().StringArrayVar(&domains, "domain", nil, "domain name for the app (repeatable, at least one required)")
	cmd.Flags().StringVar(&execPath, "exec-path", "", "relative path to executable in artifact directory (e.g. bin/myapp)")
	cmd.MarkFlagRequired("exec-path")
	cmd.Flags().StringVar(&healthCheckPath, "health-check-path", "/health", "health check endpoint path")
	cmd.Flags().IntVar(&healthCheckTimeout, "health-check-timeout", 15, "health check timeout in seconds")
	cmd.Flags().IntVar(&releaseRetention, "release-retention", 5, "number of releases to retain")
	cmd.Flags().StringArrayVar(&execArgs, "exec-arg", nil, "argument to append to the executable in ExecStart (repeatable)")
	cmd.Flags().StringVar(&memoryMax, "memory-max", "", "systemd MemoryMax= value (e.g. 512M, 80%)")
	cmd.Flags().StringVar(&cpuQuota, "cpu-quota", "", "systemd CPUQuota= value (e.g. 150%)")
	cmd.Flags().StringVar(&caddyServer, "caddy-server", "", "name of existing Caddy HTTP server to add routes to (auto-detected if only one exists)")

	return markAudited(cmd, "app.init")
}

func newAppDeleteCmd() *cobra.Command {
	var yes bool

	cmd := &cobra.Command{
		Use:   "delete",
		Short: "Delete an application from the server",
		Long:  "Stops services, removes systemd unit, Caddy route, app directory, and state entry. Does not remove the OS user, and does not undo host provisioning performed by the app's setup script.",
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

			if _, exists := state.Apps[appName]; !exists {
				return fmt.Errorf("app %q does not exist", appName)
			}

			if !yes {
				fmt.Printf("This will permanently delete app %q:\n", appName)
				fmt.Printf("  - Stop systemd services (%s@blue, %s@green)\n", appName, appName)
				if state.Apps[appName].DeployHook != "" {
					fmt.Println("  - Remove the deploy hook unit")
				}
				if n := len(state.Apps[appName].Timers); n > 0 {
					fmt.Printf("  - Stop and remove %d scheduled job(s) and their timers\n", n)
				}
				fmt.Printf("  - Remove systemd unit file and drop-in directory\n")
				fmt.Printf("  - Remove Caddy route\n")
				fmt.Printf("  - Delete app directory (%s/apps/%s/)\n", defaultRootDir, appName)
				fmt.Printf("  - Remove app from verna.json\n")
				if state.Apps[appName].SetupScript != "" {
					fmt.Printf("\nNote: host provisioning done by the app's setup script (installed\npackages, files outside the app directory) is not undone.\n")
				}
				fmt.Print("\nAre you sure? [y/N] ")

				reader := bufio.NewReader(os.Stdin)
				answer, _ := reader.ReadString('\n')
				if strings.TrimSpace(strings.ToLower(answer)) != "y" {
					markAuditCanceled(cmd)
					fmt.Println("Aborted.")
					return nil
				}
			}

			// A failed timer cleanup must leave the public route serving.
			// If deletion stops before web teardown, restore active schedules
			// from the still-committed state, including after a Caddy failure.
			app := state.Apps[appName]
			if app.DeployHook != "" {
				if err := systemd.RemoveDeployHook(client, appName); err != nil {
					return err
				}
			}
			var removed []string
			restoreTimers := func(cause error) error {
				if len(removed) == 0 {
					return cause
				}
				if err := stateLock.EnsureActiveReleaseLink(defaultRootDir, appName, app); err != nil {
					return errors.Join(cause, fmt.Errorf("cannot restore timers %v: %w", removed, err))
				}
				cfg := systemd.AppUnitConfig(defaultRootDir, appName, app)
				for _, name := range removed {
					if err := systemd.InstallTimer(client, cfg, name, app.Timers[name], nil); err != nil {
						cause = errors.Join(cause, fmt.Errorf("restoring timer %s: %w", name, err))
					}
				}
				return cause
			}
			for _, name := range slices.Sorted(maps.Keys(app.Timers)) {
				active, err := systemd.RemoveTimer(client, appName, name)
				if err != nil {
					return restoreTimers(err)
				}
				if active {
					removed = append(removed, name)
				}
			}
			dedicated := app.OnDemandTLSAsk != ""
			if dedicated {
				if err := caddy.DeleteDedicatedRoute(client, state, appName); err != nil {
					return restoreTimers(fmt.Errorf("removing on-demand TLS and route: %w", err))
				}
			}

			// Stop systemd services (ignore errors — may not be running).
			fmt.Println("Stopping services...")
			client.Run(fmt.Sprintf("systemctl stop %s@blue.service %s@green.service", appName, appName))

			// Remove systemd unit file and drop-in directory.
			fmt.Println("Removing systemd unit...")
			unitPath := fmt.Sprintf("/etc/systemd/system/%s@.service", appName)
			if _, err := client.Run(fmt.Sprintf("rm -f %s", unitPath)); err != nil {
				return fmt.Errorf("removing systemd unit: %w", err)
			}
			if _, err := client.Run(fmt.Sprintf("rm -rf %q", systemd.UserDropInDir(appName))); err != nil {
				return fmt.Errorf("removing systemd drop-in directory: %w", err)
			}
			if _, err := client.Run("systemctl daemon-reload"); err != nil {
				return fmt.Errorf("reloading systemd: %w", err)
			}

			// Remove Caddy route (ignore errors — route may not exist).
			if !dedicated {
				fmt.Println("Removing Caddy route...")
				if err := caddy.DeleteAppRoute(client, appName); err != nil {
					fmt.Printf("  Warning: could not remove Caddy route: %v\n", err)
				}
			}

			// Remove app directory.
			fmt.Println("Removing app directory...")
			appDir := fmt.Sprintf("%s/apps/%s", defaultRootDir, appName)
			if _, err := client.Run(fmt.Sprintf("rm -rf %s", appDir)); err != nil {
				return fmt.Errorf("removing app directory: %w", err)
			}

			// Remove app from state.
			delete(state.Apps, appName)
			if err := stateLock.WriteState(defaultRootDir, state, newStateMetadata()); err != nil {
				return fmt.Errorf("writing server state: %w", err)
			}

			fmt.Printf("\nApp %s deleted.\n", appName)
			return nil
		},
	}

	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip confirmation prompt")

	return markAudited(cmd, "app.delete")
}
