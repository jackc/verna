package caddy

import (
	"errors"
	"fmt"
)

// CommitRouteSwitch applies a route change and then durably persists the state
// which describes it. The caller must not stop the previous target until this
// function succeeds.
//
// persist should restore its in-memory state changes before returning an
// error. If persistence fails, CommitRouteSwitch restores the previous route
// and only then cleans up the newly started target. If route restoration fails,
// the target stays alive because Caddy may still be sending traffic to it.
func CommitRouteSwitch(
	target RouteConfig,
	previous RouteConfig,
	update func(RouteConfig) error,
	persist func() error,
	cleanupTarget func() error,
) error {
	if err := update(target); err != nil {
		return fmt.Errorf("updating Caddy route: %w", err)
	}

	if err := persist(); err != nil {
		failures := []error{fmt.Errorf("persisting traffic state: %w", err)}
		if rollbackErr := update(previous); rollbackErr != nil {
			failures = append(failures, fmt.Errorf("restoring previous Caddy route: %w", rollbackErr))
			return errors.Join(failures...)
		}
		if cleanupErr := cleanupTarget(); cleanupErr != nil {
			failures = append(failures, fmt.Errorf("stopping new target: %w", cleanupErr))
		}
		return errors.Join(failures...)
	}

	return nil
}
