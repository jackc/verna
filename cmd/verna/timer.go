package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/systemd"
	"github.com/spf13/cobra"
)

func newTimerCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "timer", Short: "Schedule commands from the active release"}
	var name string
	var job server.Timer
	set := &cobra.Command{
		Use:   "set --name <name> --on-calendar <expr> [--randomized-delay <duration>] -- <exec-path> [args...]",
		Short: "Create or replace a systemd timer",
		Args: func(cmd *cobra.Command, args []string) error {
			if cmd.ArgsLenAtDash() != 0 || len(args) == 0 {
				return fmt.Errorf("expected -- followed by a release-relative executable and optional arguments")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			job.ExecPath, job.ExecArgs = args[0], args[1:]
			if err := systemd.ValidateTimer(job); err != nil {
				return err
			}
			return changeTimer(cmd, name, &job)
		},
	}
	set.Flags().StringVar(&name, "name", "", "timer name")
	set.Flags().StringVar(&job.OnCalendar, "on-calendar", "", "systemd OnCalendar expression")
	set.Flags().StringVar(&job.RandomizedDelay, "randomized-delay", "", "systemd RandomizedDelaySec duration (e.g. 5min)")
	set.MarkFlagRequired("name")
	set.MarkFlagRequired("on-calendar")
	cmd.AddCommand(markAudited(set, "app.timer.set"))
	for _, action := range []struct{ verb, help string }{
		{"run", "Start the job now and wait for completion"},
		{"unset", "Stop and remove a timer and its job"},
	} {
		cmd.AddCommand(markAudited(&cobra.Command{
			Use: action.verb + " <name>", Short: action.help, Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return changeTimer(cmd, args[0], nil)
			},
		}, "app.timer."+action.verb))
	}
	cmd.AddCommand(&cobra.Command{
		Use: "list", Short: "Show schedules and systemd trigger times", Args: cobra.NoArgs,
		RunE: listTimers,
	})
	return cmd
}

func changeTimer(cmd *cobra.Command, name string, job *server.Timer) error {
	appName, err := requireApp()
	if err != nil {
		return err
	}
	base, err := systemd.TimerBase(appName, name)
	if err != nil {
		return err
	}
	client, err := connectToServer(cmd)
	if err != nil {
		return err
	}
	defer client.Close()
	lock, err := server.AcquireStateLock(client)
	if err != nil {
		return err
	}
	defer lock.Close()
	state, err := lock.ReadState(defaultRootDir)
	if err != nil {
		return err
	}
	app, err := lookupApp(state, appName)
	if err != nil {
		return err
	}
	if _, exists := app.Timers[name]; job == nil && !exists {
		return fmt.Errorf("timer %q is not configured for %s", name, appName)
	}
	save := func() error {
		return lock.WriteState(defaultRootDir, state, newStateMetadata())
	}
	prepare := func(job server.Timer) error {
		if err := lock.EnsureActiveReleaseLink(defaultRootDir, appName, app); err != nil {
			return fmt.Errorf("preparing slots/active: %w", err)
		}
		return lock.CheckTimerCommand(defaultRootDir, appName, app, job)
	}
	switch cmd.Name() {
	case "unset":
		if _, err := systemd.RemoveTimer(client, appName, name); err != nil {
			return err
		}
		delete(app.Timers, name)
		if err := save(); err != nil {
			return fmt.Errorf("timer removed but state update failed, retry timer unset: %w", err)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Removed %s.timer\n", base)
	case "run":
		if app.ActiveSlot == "" {
			return fmt.Errorf("deploy %s before running a timer", appName)
		}
		if err := prepare(app.Timers[name]); err != nil {
			return err
		}
		if err := systemd.RunTimer(client, appName, name); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Completed %s.service\n", base)
	case "set":
		cfg := systemd.AppUnitConfig(defaultRootDir, appName, app)
		err := systemd.InstallTimer(client, cfg, name, *job, func() error {
			if err := prepare(*job); err != nil {
				return err
			}
			if app.Timers == nil {
				app.Timers = make(map[string]server.Timer)
			}
			app.Timers[name] = *job
			return save()
		})
		if err != nil {
			return err
		}
		if app.ActiveSlot == "" {
			fmt.Fprintln(cmd.ErrOrStderr(), "Warning: jobs will be skipped until the first successful deploy creates slots/active and runtime.env.")
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Enabled %s.timer\n", base)
	}
	return nil
}

func listTimers(cmd *cobra.Command, _ []string) error {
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
		return err
	}
	app, err := lookupApp(state, appName)
	if err != nil {
		return err
	}
	if len(app.Timers) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No timers configured.")
		return nil
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tON CALENDAR\tDELAY\tSTATE\tNEXT\tLAST")
	for _, name := range slices.Sorted(maps.Keys(app.Timers)) {
		job := app.Timers[name]
		base, err := systemd.TimerBase(appName, name)
		if err != nil {
			return err
		}
		output, err := client.Run("systemctl show --all -p ActiveState,NextElapseUSecRealtime,LastTriggerUSec " + base + ".timer")
		if err != nil {
			return err
		}
		props := make(map[string]string)
		for line := range strings.Lines(output) {
			k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
			if ok {
				props[k] = v
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", name, job.OnCalendar, displayValue(job.RandomizedDelay),
			props["ActiveState"], displayValue(props["NextElapseUSecRealtime"]), displayValue(props["LastTriggerUSec"]))
	}
	return w.Flush()
}
