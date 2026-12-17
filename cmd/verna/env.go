package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/ssh"
	"github.com/spf13/cobra"
)

// validateEnvKey rejects env var names that verna manages itself. PORT is
// written to runtime.env, and VERNA_* is set via Environment= in the unit;
// EnvironmentFile= always overrides Environment= regardless of order, so a
// user-set VERNA_SLOT would silently clobber the real value.
func validateEnvKey(key string) error {
	if key == "PORT" {
		return fmt.Errorf("PORT is reserved and managed by verna")
	}
	if strings.HasPrefix(key, "VERNA_") {
		return fmt.Errorf("%s: the VERNA_ prefix is reserved and managed by verna", key)
	}
	return nil
}

// validateEnvName rejects names systemd's EnvironmentFile parser would not
// accept. It applies systemd's own rule (env_name_is_valid): a non-empty name
// of ASCII letters, digits and underscores that does not start with a digit.
// systemd drops an offending line silently, so without this check `env list`
// would report a variable the process never receives.
func validateEnvName(key string) error {
	if key == "" {
		return fmt.Errorf("env var name cannot be empty")
	}
	if key[0] >= '0' && key[0] <= '9' {
		return fmt.Errorf("%s: env var name cannot start with a digit", key)
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		ok := c == '_' ||
			(c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9')
		if !ok {
			return fmt.Errorf("%s: env var name may only contain letters, digits and underscores", key)
		}
	}
	return nil
}

// validateEnvValue rejects values that cannot be represented in a systemd
// EnvironmentFile, which is line-oriented — an embedded newline would either
// truncate the value or be read back as a separate assignment.
func validateEnvValue(key, val string) error {
	if strings.ContainsAny(val, "\n\r") {
		return fmt.Errorf("%s: value cannot contain a newline", key)
	}
	return nil
}

// envAssignment is one KEY=VAL pair to apply. Values given as a bare KEY on the
// command line are read from stdin instead (see resolveStdinValues).
type envAssignment struct {
	key       string
	val       string
	fromStdin bool
}

// parseEnvSetArgs parses `env set` arguments. `KEY=VAL` carries the value
// inline; a bare `KEY` defers the value to stdin so that secrets need not
// appear in the shell history or the process table.
func parseEnvSetArgs(args []string) ([]envAssignment, error) {
	assignments := make([]envAssignment, 0, len(args))
	for _, arg := range args {
		key, val, hasVal := strings.Cut(arg, "=")
		if key == "" {
			return nil, fmt.Errorf("invalid argument %q: key cannot be empty", arg)
		}
		if err := validateEnvName(key); err != nil {
			return nil, err
		}
		if err := validateEnvKey(key); err != nil {
			return nil, err
		}
		if hasVal {
			if err := validateEnvValue(key, val); err != nil {
				return nil, err
			}
		}
		assignments = append(assignments, envAssignment{key: key, val: val, fromStdin: !hasVal})
	}
	return assignments, nil
}

// resolveStdinValues fills in the values of assignments given as a bare KEY. On
// a terminal each one is prompted for with echo disabled; otherwise stdin is
// read to EOF, which makes the command pipeline-friendly:
//
//	pass show myapp/db-url | verna app env set DATABASE_URL
func resolveStdinValues(cmd *cobra.Command, assignments []envAssignment) error {
	stdinFd := int(os.Stdin.Fd())
	tty := isTerminal(stdinFd)

	pending := 0
	for _, a := range assignments {
		if a.fromStdin {
			pending++
		}
	}
	if pending == 0 {
		return nil
	}
	// A pipe or redirect is a single undelimited stream, so there is no way to
	// tell where one value ends and the next begins.
	if pending > 1 && !tty {
		return fmt.Errorf("cannot read %d values from stdin: pass at most one bare KEY unless stdin is a terminal", pending)
	}

	for i := range assignments {
		if !assignments[i].fromStdin {
			continue
		}

		var val string
		if tty {
			fmt.Fprintf(os.Stderr, "Value for %s: ", assignments[i].key)
			v, err := readPassword(stdinFd, func(os.Signal) {
				cancelAndFinishAudit(cmd)
			})
			fmt.Fprintln(os.Stderr)
			if err != nil {
				return fmt.Errorf("reading value for %s: %w", assignments[i].key, err)
			}
			val = v
		} else {
			data, err := io.ReadAll(os.Stdin)
			if err != nil {
				return fmt.Errorf("reading value for %s from stdin: %w", assignments[i].key, err)
			}
			// A closed or empty stdin — the common case in CI and in
			// `ssh host 'verna ...'` — must not read as "set it to the empty
			// string" and restart the live slot with the secret wiped.
			if len(data) == 0 {
				return fmt.Errorf("no value for %s on stdin: pass %s=VALUE to set it explicitly, or %s= for the empty string", assignments[i].key, assignments[i].key, assignments[i].key)
			}
			// Drop the trailing newline an echo or a text editor adds.
			val = strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
		}

		if err := validateEnvValue(assignments[i].key, val); err != nil {
			return err
		}
		assignments[i].val = val
	}

	return nil
}

func newEnvCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "env",
		Short: "Manage application environment variables",
	}
}

func newEnvListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List all environment variables",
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

			keys := make([]string, 0, len(app.Env))
			for k := range app.Env {
				keys = append(keys, k)
			}
			sort.Strings(keys)

			for _, k := range keys {
				fmt.Printf("%s=%s\n", k, app.Env[k])
			}
			return nil
		},
	}
}

func newEnvGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get <key>",
		Short: "Get the value of an environment variable",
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

			val, ok := app.Env[key]
			if !ok {
				return fmt.Errorf("env var %q not set for app %q", key, appName)
			}

			fmt.Println(val)
			return nil
		},
	}
}

func newEnvSetCmd() *cobra.Command {
	return markAudited(&cobra.Command{
		Use:   "set KEY=VAL|KEY [...]",
		Short: "Set one or more environment variables",
		Long: `Sets environment variables and, if deployed, restarts the active slot and checks its health.

A bare KEY (no "=") reads the value from stdin instead of the command line, so
that secrets stay out of the shell history and the process table. On a terminal
the value is prompted for without echoing it; otherwise stdin is read to EOF:

  verna app env set DATABASE_URL
  pass show myapp/db-url | verna app env set DATABASE_URL

Only one bare KEY may be given when stdin is not a terminal.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			appName, err := requireApp()
			if err != nil {
				return err
			}

			// Resolve values before borrowing the command transport or taking
			// the state lock. Root orchestration may already hold the audit
			// transport and have recorded the started event.
			assignments, err := parseEnvSetArgs(args)
			if err != nil {
				return err
			}
			if err := resolveStdinValues(cmd, assignments); err != nil {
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

			if app.Env == nil {
				app.Env = make(map[string]string)
			}
			for _, a := range assignments {
				app.Env[a.key] = a.val
				fmt.Printf("Set %s\n", a.key)
			}

			if err := stateLock.WriteState(defaultRootDir, state, newStateMetadata()); err != nil {
				return fmt.Errorf("writing server state: %w", err)
			}

			return syncEnvToActiveSlot(client, defaultRootDir, appName, app)
		},
	}, "app.env.set")
}

func newEnvUnsetCmd() *cobra.Command {
	return markAudited(&cobra.Command{
		Use:   "unset KEY [KEY2 ...]",
		Short: "Remove one or more environment variables",
		Long:  "Removes environment variables and, if deployed, restarts the active slot and checks its health.",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			appName, err := requireApp()
			if err != nil {
				return err
			}
			keys := args

			for _, key := range keys {
				if err := validateEnvKey(key); err != nil {
					return err
				}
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

			for _, key := range keys {
				if _, ok := app.Env[key]; !ok {
					fmt.Printf("Warning: %s is not set\n", key)
				} else {
					delete(app.Env, key)
					fmt.Printf("Unset %s\n", key)
				}
			}

			if err := stateLock.WriteState(defaultRootDir, state, newStateMetadata()); err != nil {
				return fmt.Errorf("writing server state: %w", err)
			}

			return syncEnvToActiveSlot(client, defaultRootDir, appName, app)
		},
	}, "app.env.unset")
}

func lookupApp(state *server.ServerState, appName string) (*server.AppState, error) {
	app, exists := state.Apps[appName]
	if !exists {
		return nil, fmt.Errorf("app %q not found (run `verna app init %s` first)", appName, appName)
	}
	return app, nil
}

func syncEnvToActiveSlot(client *ssh.Client, rootDir, appName string, app *server.AppState) error {
	if app.ActiveSlot == "" {
		fmt.Println("No active deployment yet; env vars saved to config only.")
		return nil
	}

	slot := app.Slots[app.ActiveSlot]
	slotDir := fmt.Sprintf("%s/apps/%s/slots/%s", rootDir, appName, app.ActiveSlot)

	// Only an undeployed app can succeed without applying the change.
	if _, err := client.Run(fmt.Sprintf("test -L %s && test -d %s", slotDir, slotDir)); err != nil {
		return fmt.Errorf("environment changes were saved, but the active slot link could not be verified: %w", err)
	}

	if err := server.WriteRuntimeEnv(client, rootDir, appName, app.ActiveSlot, slot.Port, app.Env); err != nil {
		return fmt.Errorf("environment changes were saved, but writing runtime.env failed: %w", err)
	}

	if err := restartActiveSlot(client, appName, app); err != nil {
		return fmt.Errorf("environment changes were saved, but the active slot (%s) is not healthy after the restart: %w\n"+
			"The app may be DOWN. Check `verna app logs` and correct the environment with `verna app env set` or `verna app env unset`.", app.ActiveSlot, err)
	}

	fmt.Println("Done.")
	return nil
}
