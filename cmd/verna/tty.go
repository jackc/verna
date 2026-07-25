package main

import (
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/term"
)

// isTerminal reports whether fd refers to a terminal.
func isTerminal(fd int) bool {
	return term.IsTerminal(fd)
}

// readPassword reads a single line from fd with terminal echo disabled. The
// trailing newline is not included in the result.
func readPassword(fd int) (string, error) {
	// term.ReadPassword restores the terminal when it returns, but not when the
	// process is killed mid-read. Without this, Ctrl-C at the prompt would leave
	// the user's shell with echo turned off.
	oldState, err := term.GetState(fd)
	if err != nil {
		return "", err
	}
	sigCh := make(chan os.Signal, 1)
	// Catch the conventional catchable termination signals. In particular,
	// SIGQUIT's default action would otherwise terminate the process while
	// ReadPassword still has echo disabled.
	signal.Notify(
		sigCh,
		syscall.SIGHUP,
		os.Interrupt,
		syscall.SIGQUIT,
		syscall.SIGTERM,
	)
	defer func() {
		signal.Stop(sigCh)
		close(sigCh)
	}()
	go func() {
		for range sigCh {
			term.Restore(fd, oldState)
			os.Stderr.WriteString("\n")
			os.Exit(1)
		}
	}()

	line, err := term.ReadPassword(fd)
	if err != nil {
		return "", err
	}
	return string(line), nil
}
