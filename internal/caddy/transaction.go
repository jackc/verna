package caddy

import (
	"errors"
	"fmt"

	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/ssh"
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

// StateRoute describes the public configuration before a switch. Until the
// first healthy deployment, fixed domains return 503 and on-demand apps
// have no public route. Restore the same behavior if persistence fails.
func StateRoute(rootDir, name string, app *server.AppState) RouteConfig {
	slot := app.ActiveSlot
	if slot == "" {
		slot = "blue"
	}
	cfg := RouteConfig{
		AppName:             name,
		CaddyServer:         app.CaddyServer,
		Domains:             app.Domains,
		Port:                app.Slots[slot].Port,
		SlotDir:             fmt.Sprintf("%s/apps/%s/slots/%s", rootDir, name, slot),
		CaddyHandleTemplate: app.EffectiveCaddyHandleTemplate(slot),
		OnDemandTLSAsk:      app.OnDemandTLSAsk,
	}
	if app.ActiveSlot == "" {
		cfg.CaddyHandleTemplate = pendingHandleTemplate
		cfg.Pending = app.OnDemandTLSAsk != ""
	}
	return cfg
}

// CommitAppSwitch verifies the new permission endpoint before publishing
// traffic. Compensation restores the previously committed configuration
// without depending on the availability of a new probe.
func CommitAppSwitch(client *ssh.Client, state *server.ServerState, target, previous RouteConfig, persist, cleanup func() error) error {
	if target.OnDemandTLSAsk == "" && previous.OnDemandTLSAsk == "" {
		return CommitRouteSwitch(target, previous, func(cfg RouteConfig) error {
			return UpdateAppRoute(client, cfg)
		}, persist, cleanup)
	}
	if target.OnDemandTLSAsk != "" && !target.Pending {
		if err := probeSlot(client, target); err != nil {
			return errors.Join(err, cleanup())
		}
	}
	return adminClient(client).commitDedicated(state, target, previous, persist, cleanup)
}

func (api adminAPI) commitDedicated(state *server.ServerState, target, previous RouteConfig, persist, cleanup func() error) error {
	var guard *dedicatedTarget
	return CommitRouteSwitch(target, previous, func(cfg RouteConfig) error {
		next, err := dedicatedRoute(cfg)
		if err != nil {
			return err
		}
		if err := api.applyDedicated(state, next, guard); err != nil {
			return err
		}
		guard = &next
		return nil
	}, persist, cleanup)
}
