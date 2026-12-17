package audit

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Query struct {
	App         string
	Action      string
	Actor       string
	Phase       string
	Outcome     string
	OperationID string
	Since       string
	Until       string
	Lines       int
	Follow      bool
	JSON        bool
}

var (
	appPattern          = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)
	actionPattern       = regexp.MustCompile(`^(server|app)\.[a-z][a-z0-9]*(\.[a-z][a-z0-9]*)*$`)
	operationPattern    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	relativeTimePattern = regexp.MustCompile(`^[1-9][0-9]* (second|minute|hour|day|week|month|year)s? ago$`)
	knownActions        = map[string]struct{}{
		"server.init":           {},
		"server.caddy.install":  {},
		"server.caddy.adopt":    {},
		"server.caddy.upgrade":  {},
		"server.caddy.rollback": {},
		"server.caddy.sync":     {},
		"app.init":              {},
		"app.delete":            {},
		"app.config.set":        {},
		"app.env.set":           {},
		"app.env.unset":         {},
		"app.setup.run":         {},
		"app.timer.set":         {},
		"app.timer.run":         {},
		"app.timer.unset":       {},
		"app.deploy":            {},
		"app.rollback":          {},
	}
)

// BuildJournalctlCommand validates every supported selector, constructs each
// journalctl argument itself, and shell-quotes it. Callers cannot append
// arbitrary journalctl options.
func BuildJournalctlCommand(query Query) (string, error) {
	if query.Lines <= 0 {
		return "", fmt.Errorf("audit line count must be greater than zero")
	}
	if query.App != "" && !appPattern.MatchString(query.App) {
		return "", fmt.Errorf("invalid audit app %q", query.App)
	}
	if query.Action != "" {
		if !actionPattern.MatchString(query.Action) {
			return "", fmt.Errorf("invalid audit action %q", query.Action)
		}
		if _, ok := knownActions[query.Action]; !ok {
			return "", fmt.Errorf("unknown audit action %q", query.Action)
		}
	}
	if query.Actor != "" {
		if err := ValidateActor(query.Actor); err != nil {
			return "", fmt.Errorf("invalid audit actor: %w", err)
		}
	}
	switch query.Phase {
	case "", string(PhaseStarted), string(PhaseFinished):
	default:
		return "", fmt.Errorf("--phase must be started or finished")
	}
	switch query.Outcome {
	case "", string(OutcomeSuccess), string(OutcomeFailure), string(OutcomeCanceled):
	default:
		return "", fmt.Errorf("--outcome must be success, failure, or canceled")
	}
	if query.OperationID != "" && !operationPattern.MatchString(query.OperationID) {
		return "", fmt.Errorf("invalid audit operation ID %q", query.OperationID)
	}
	if query.Since != "" && !validTime(query.Since) {
		return "", fmt.Errorf("invalid --since time %q (use RFC3339, YYYY-MM-DD[ HH:MM:SS], or \"N units ago\")", query.Since)
	}
	if query.Until != "" && !validTime(query.Until) {
		return "", fmt.Errorf("invalid --until time %q (use RFC3339, YYYY-MM-DD[ HH:MM:SS], or \"N units ago\")", query.Until)
	}

	args := []string{
		"journalctl",
		"--no-pager",
		"-n", strconv.Itoa(query.Lines),
	}
	if query.Since != "" {
		args = append(args, "--since", query.Since)
	}
	if query.Until != "" {
		args = append(args, "--until", query.Until)
	}
	if query.Follow {
		args = append(args, "--follow")
	}
	if query.JSON {
		args = append(args, "--output", "json")
	}
	// Keep every option before field matches so parsing remains unambiguous
	// even in an environment that disables GNU argument permutation.
	args = append(args,
		"_UID=0",
		"SYSLOG_IDENTIFIER=verna",
		"MESSAGE_ID="+MessageID,
		"VERNA_EVENT_SCHEMA="+EventSchema,
	)
	if query.App != "" {
		args = append(args, "VERNA_APP="+query.App)
	}
	if query.Action != "" {
		args = append(args, "VERNA_ACTION="+query.Action)
	}
	if query.Actor != "" {
		args = append(args, "VERNA_ACTOR="+query.Actor)
	}
	if query.Phase != "" {
		args = append(args, "VERNA_PHASE="+query.Phase)
	}
	if query.Outcome != "" {
		args = append(args, "VERNA_OUTCOME="+query.Outcome)
	}
	if query.OperationID != "" {
		args = append(args, "VERNA_OPERATION_ID="+query.OperationID)
	}

	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = shellQuote(arg)
	}
	return strings.Join(quoted, " "), nil
}

func validTime(value string) bool {
	switch value {
	case "now", "today", "yesterday":
		return true
	}
	if relativeTimePattern.MatchString(value) {
		return true
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02",
		"2006-01-02 15:04:05",
	} {
		if _, err := time.Parse(layout, value); err == nil {
			return true
		}
	}
	return false
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
