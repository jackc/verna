package caddy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/ssh"
)

const (
	askID        = "verna_on_demand_tls_ask"
	policyID     = "verna_on_demand_tls_policy"
	connectionID = "verna_on_demand_tls_connection"
)

func CheckAppExclusivity(state *server.ServerState, name string, dedicated bool) error {
	for other, app := range state.Apps {
		if other != name && (dedicated || app == nil || app.OnDemandTLSAsk != "") {
			return fmt.Errorf("on-demand TLS requires a dedicated Caddy instance (other app %q)", other)
		}
	}
	return nil
}

// A nil route means the app is awaiting its first deployment or being
// removed. Pending apps must not trigger eager certificate issuance.
type dedicatedTarget struct {
	serverName string
	appName    string
	route      json.RawMessage
	endpoint   string
}

func dedicatedRoute(cfg RouteConfig) (dedicatedTarget, error) {
	t := dedicatedTarget{serverName: cfg.CaddyServer, appName: cfg.AppName}
	if cfg.Pending {
		return t, nil
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		return t, fmt.Errorf("invalid slot port %d", cfg.Port)
	}
	raw, err := buildRouteJSON(cfg)
	if err != nil {
		return t, err
	}
	t.route = raw
	if cfg.OnDemandTLSAsk != "" {
		t.endpoint = askURL(cfg.Port, cfg.OnDemandTLSAsk)
	}
	return t, nil
}

type object = map[string]any

// Decode numbers losslessly because this operation also carries unrelated
// Caddy apps through the common /config/apps ancestor.
func (s liveSnapshot) decodeApps() (object, error) {
	apps := object{}
	if s.appsPresent {
		dec := json.NewDecoder(bytes.NewReader(s.rawApps))
		dec.UseNumber()
		if err := dec.Decode(&apps); err != nil {
			return nil, err
		}
	}
	return apps, nil
}

func child(parent object, key string) (object, error) {
	if value, exists := parent[key]; exists {
		obj, ok := value.(object)
		if !ok {
			return nil, fmt.Errorf("Caddy %s is not an object", key)
		}
		return obj, nil
	}
	return object{}, nil
}

func objectID(v any) string {
	m, _ := v.(object)
	id, _ := m["@id"].(string)
	return id
}

// Work only on the dedicated server and the three reserved TLS objects.
// An ID prefix alone never authorizes replacing another policy or route.
func (t dedicatedTarget) plan(state *server.ServerState, live liveSnapshot) ([]byte, string, error) {
	if err := CheckAppExclusivity(state, t.appName, true); err != nil {
		return nil, "", err
	}
	record := state.CaddyServers[t.serverName]
	if record == nil || !record.CreatedByVerna || record.Bootstrap == nil || !slices.Equal(record.Bootstrap.Listen, DefaultServerBootstrap().Listen) {
		return nil, "", fmt.Errorf("on-demand TLS requires a Verna-created :80/:443 server")
	}
	apps, err := live.decodeApps()
	if err != nil {
		return nil, "", err
	}
	httpApp, err := child(apps, "http")
	if err != nil {
		return nil, "", err
	}
	servers, err := child(httpApp, "servers")
	if err != nil {
		return nil, "", err
	}
	for name := range servers {
		if name != t.serverName {
			return nil, "", fmt.Errorf("on-demand TLS requires a dedicated Caddy instance (other HTTP server %q)", name)
		}
	}
	srv, err := child(servers, t.serverName)
	if err != nil {
		return nil, "", err
	}
	var changes []string
	if !live.appsPresent {
		changes = append(changes, "apps")
	}
	current, exists := live.servers[t.serverName]
	if !exists {
		srv["listen"] = record.Bootstrap.Listen
		changes = append(changes, "HTTP server")
	} else if !reflect.DeepEqual(srv["listen"], []any{":80", ":443"}) {
		return nil, "", fmt.Errorf("on-demand TLS requires the original :80/:443 listeners")
	}
	if srv["automatic_https"] != nil || httpApp["http_port"] != nil || httpApp["https_port"] != nil {
		return nil, "", fmt.Errorf("on-demand TLS conflicts with custom automatic HTTPS or HTTP port settings")
	}
	for _, id := range []string{askID, policyID, connectionID} {
		if len(live.routesByID[id]) > 0 {
			return nil, "", fmt.Errorf("reserved TLS ID %s appears inside an HTTP route", id)
		}
	}
	refs := live.routesByID[RouteID(t.appName)]
	if len(current.routes) > 0 && (len(current.routes) != 1 || len(refs) != 1 || !refs[0].isTopLevel()) {
		return nil, "", fmt.Errorf("on-demand TLS requires an exclusive HTTP server without other routes")
	}
	if t.route == nil {
		if len(current.routes) != 0 {
			changes = append(changes, "remove route")
		}
		srv["routes"] = []any{}
	} else {
		if len(current.routes) == 0 || !jsonSemanticallyEqual(current.routes[0], t.route) {
			changes = append(changes, "route")
		}
		srv["routes"] = []json.RawMessage{t.route}
	}
	servers[t.serverName] = srv
	httpApp["servers"] = servers
	apps["http"] = httpApp

	tlsChanges, err := reconcileTLS(apps, srv, t.endpoint)
	if err != nil {
		return nil, "", err
	}
	changes = append(changes, tlsChanges...)
	if len(changes) == 0 {
		return nil, "", nil
	}
	body, err := json.Marshal(apps)
	return body, strings.Join(changes, ", "), err
}

func reconcileTLS(apps, srv object, endpoint string) ([]string, error) {
	var changes []string
	tls, err := child(apps, "tls")
	if err != nil {
		return nil, err
	}
	automation, err := child(tls, "automation")
	if err != nil {
		return nil, err
	}
	onDemand, err := child(automation, "on_demand")
	if err != nil {
		return nil, err
	}
	if certificates, _ := tls["certificates"].(object); certificates["automate"] != nil {
		return nil, fmt.Errorf("existing Caddy certificate automation conflicts with on-demand TLS")
	}
	if _, ok := onDemand["ask"]; ok {
		return nil, fmt.Errorf("existing Caddy on_demand.ask conflicts with Verna")
	}
	for _, field := range []struct {
		parent  object
		key, id string
		wanted  object
	}{
		{srv, "tls_connection_policies", connectionID, object{"@id": connectionID}},
		{automation, "policies", policyID, object{"@id": policyID, "on_demand": true}},
		{onDemand, "permission", askID, object{"@id": askID, "module": "http", "endpoint": endpoint}},
	} {
		value, present := field.parent[field.key]
		var want any = field.wanted
		if field.key != "permission" {
			want = []any{field.wanted}
			if present {
				array, ok := value.([]any)
				if !ok || len(array) > 1 || (len(array) == 1 && objectID(array[0]) != field.id) {
					return nil, fmt.Errorf("refusing to replace administrator Caddy %s", field.key)
				}
			}
		} else if present && objectID(value) != field.id {
			return nil, fmt.Errorf("refusing to replace administrator Caddy permission")
		}
		if endpoint == "" {
			if !present || reflect.DeepEqual(value, []any{}) {
				continue
			}
			delete(field.parent, field.key)
		} else {
			if reflect.DeepEqual(value, want) {
				continue
			}
			field.parent[field.key] = want
		}
		changes = append(changes, field.id)
	}
	if endpoint != "" {
		automation["on_demand"] = onDemand
		tls["automation"] = automation
		apps["tls"] = tls
	} else {
		trimEmpty(automation, "on_demand")
		trimEmpty(tls, "automation")
		trimEmpty(apps, "tls")
	}
	return changes, nil
}

func trimEmpty(parent object, key string) {
	if obj, ok := parent[key].(object); ok && len(obj) == 0 {
		delete(parent, key)
	}
}

func (api adminAPI) patchApps(etag string, live liveSnapshot, body []byte) (bool, error) {
	method := http.MethodPatch
	if !live.appsPresent {
		method = http.MethodPut
	}
	return api.mutate(method, "/config/apps", body, etag)
}

// The ETag covers /config/ including /config/apps. Rebuild from a fresh
// snapshot after a conflict, preserving concurrent unrelated edits. During
// compensation, never overwrite a second change to the just-switched target.
func (api adminAPI) applyDedicated(state *server.ServerState, target dedicatedTarget, guard *dedicatedTarget) error {
	for range maxSyncConflicts {
		etag, live, err := api.readSnapshot()
		if err != nil {
			return err
		}
		if guard != nil {
			if _, changes, err := guard.plan(state, live); err != nil {
				return err
			} else if changes != "" {
				return fmt.Errorf("Caddy changed after switch (%s), refusing to overwrite it", changes)
			}
		}
		body, _, err := target.plan(state, live)
		if err != nil || body == nil {
			return err
		}
		ok, err := api.patchApps(etag, live, body)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}
	return fmt.Errorf("too many concurrent Caddy changes during on-demand TLS update")
}

func adminClient(client *ssh.Client) adminAPI {
	return adminAPI{client: newHTTPClient(client), baseURL: caddyBaseURL}
}

// CheckDedicatedServer validates an init without installing a route.
func CheckDedicatedServer(client *ssh.Client, state *server.ServerState, name, serverName string) error {
	_, live, err := adminClient(client).readSnapshot()
	if err != nil {
		return err
	}
	target := dedicatedTarget{appName: name, serverName: serverName}
	_, changes, err := target.plan(state, live)
	if err != nil {
		return err
	}
	if changes != "" {
		return fmt.Errorf("on-demand TLS requires an empty server, found %s", changes)
	}
	return nil
}

func DeleteDedicatedRoute(client *ssh.Client, state *server.ServerState, name string) error {
	return adminClient(client).applyDedicated(state, dedicatedTarget{appName: name, serverName: state.Apps[name].CaddyServer}, nil)
}
