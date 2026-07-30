package main

import (
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/term"
)

// isTerminal reports whether fd refers to a terminal.
func isTerminal(fd int) bool {
	return term.IsTerminal(fd)
}

// readPassword reads a single line from fd with terminal echo disabled. The
// trailing newline is not included in the result. onSignal runs after terminal
// state is restored and before the process exits for a catchable termination
// signal.
func readPassword(fd int, onSignal func(os.Signal)) (string, error) {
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
		sig, ok := <-sigCh
		if !ok {
			return
		}
		_ = term.Restore(fd, oldState)
		_, _ = os.Stderr.WriteString("\n")
		if onSignal != nil {
			// Audit cleanup is best effort on termination; an unreachable
			// server must not prevent the local process from exiting.
			done := make(chan struct{})
			go func() {
				onSignal(sig)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
		}
		exitCode := 1
		if number, ok := sig.(syscall.Signal); ok {
			exitCode = 128 + int(number)
		}
		os.Exit(exitCode)
	}()

	line, err := term.ReadPassword(fd)
	if err != nil {
		return "", err
	}
	return string(line), nil
}
