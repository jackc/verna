package caddy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/jackc/verna/internal/server"
)

// Orphaned TLS objects can survive e.g. restoration of an older state file.
// Recognize only the exact IDs at their assigned paths. The policy and
// permission must be removed in one validated config change.
func orphanedTLS(state *server.ServerState, live liveSnapshot, prune bool) ([]StaleRoute, []byte, error) {
	if !bytes.Contains(live.rawApps, []byte("verna_on_demand_tls_")) {
		return nil, nil, nil
	}
	for _, app := range state.Apps {
		if app.OnDemandTLSAsk != "" {
			return nil, nil, nil
		}
	}
	apps, err := live.decodeApps()
	if err != nil {
		return nil, nil, err
	}
	var stale []StaleRoute
	removePolicy := func(parent object, key, id, location string) {
		policies, _ := parent[key].([]any)
		for i, policy := range policies {
			if objectID(policy) != id {
				continue
			}
			stale = append(stale, StaleRoute{RouteID: id, Server: location, TLS: true})
			if len(policies) == 1 {
				delete(parent, key)
			} else {
				parent[key] = slices.Delete(policies, i, i+1)
			}
			break
		}
	}
	tls, _ := apps["tls"].(object)
	automation, _ := tls["automation"].(object)
	onDemand, _ := automation["on_demand"].(object)
	if objectID(onDemand["permission"]) == askID {
		// Other on-demand policies also depend on the global permission.
		if prune {
			policies, _ := automation["policies"].([]any)
			for _, p := range policies {
				policy, _ := p.(object)
				if objectID(p) != policyID && policy["on_demand"] == true {
					return nil, nil, fmt.Errorf("cannot prune permission used by an administrator on-demand policy")
				}
			}
		}
		stale = append(stale, StaleRoute{RouteID: askID, Server: "apps.tls", TLS: true})
		delete(onDemand, "permission")
		trimEmpty(automation, "on_demand")
	}
	removePolicy(automation, "policies", policyID, "apps.tls")
	if len(stale) > 0 {
		trimEmpty(tls, "automation")
		trimEmpty(apps, "tls")
	}
	httpApp, _ := apps["http"].(object)
	servers, _ := httpApp["servers"].(object)
	for name, raw := range servers {
		srv, _ := raw.(object)
		removePolicy(srv, "tls_connection_policies", connectionID, name)
	}
	if len(stale) == 0 {
		return nil, nil, nil
	}
	body, err := json.Marshal(apps)
	return stale, body, err
}

func pruneTLS(api adminAPI, state *server.ServerState, confirmed []StaleRoute) error {
	for range maxSyncConflicts {
		etag, live, err := api.readSnapshot()
		if err != nil {
			return err
		}
		stale, body, err := orphanedTLS(state, live, true)
		if err != nil || len(stale) == 0 {
			return err
		}
		for _, item := range stale {
			if !slices.Contains(confirmed, item) {
				return fmt.Errorf("stale TLS configuration changed, review --prune again")
			}
		}
		ok, err := api.patchApps(etag, live, body)
		if err != nil {
			return fmt.Errorf("pruning stale on-demand TLS: %w", err)
		}
		if ok {
			return nil
		}
	}
	return fmt.Errorf("too many concurrent Caddy changes while pruning stale TLS")
}
