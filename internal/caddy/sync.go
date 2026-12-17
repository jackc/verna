package caddy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/verna/internal/health"
	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/ssh"
)

const (
	RouteIDPrefix    = "verna_"
	maxSyncConflicts = 3
	maxSyncSteps     = 12
)

type SyncDisposition string

const (
	SyncInSync    SyncDisposition = "in-sync"
	SyncMissing   SyncDisposition = "missing"
	SyncDrifted   SyncDisposition = "drifted"
	SyncAmbiguous SyncDisposition = "ambiguous"
	SyncBlocked   SyncDisposition = "blocked"
)

type SyncOptions struct {
	RootDir       string
	DryRun        bool
	Prune         bool
	PruneRouteIDs []string
}

type ServerSyncItem struct {
	Name          string
	WillCreate    bool
	BlockedReason string
}

type RouteSyncItem struct {
	AppName     string
	RouteID     string
	Server      string
	LiveServer  string
	Disposition SyncDisposition
	Detail      string
	expected    json.RawMessage
	dedicated   *dedicatedTarget
}

type StaleRoute struct {
	TLS     bool
	RouteID string
	Server  string
}

type SyncPlan struct {
	Servers  []ServerSyncItem
	Routes   []RouteSyncItem
	Stale    []StaleRoute
	Blockers []string
	Prune    bool
	Applied  bool
}

func (p SyncPlan) HasChanges() bool {
	for _, item := range p.Servers {
		if item.WillCreate {
			return true
		}
	}
	for _, item := range p.Routes {
		if item.Disposition == SyncMissing || item.Disposition == SyncDrifted {
			return true
		}
	}
	return p.Prune && len(p.Stale) > 0
}

func RouteID(appName string) string {
	return RouteIDPrefix + appName
}

type liveServer struct {
	routes        []json.RawMessage
	routesPresent bool
	routesNull    bool
	raw           json.RawMessage
}

type routePathPart struct {
	key     string
	index   int
	isIndex bool
}

type routeReference struct {
	id     string
	server string
	raw    json.RawMessage
	path   []routePathPart
}

func (r routeReference) isTopLevel() bool {
	return len(r.path) == 1 && r.path[0].isIndex
}

type liveSnapshot struct {
	rawApps        json.RawMessage
	appsPresent    bool
	httpPresent    bool
	serversPresent bool
	servers        map[string]liveServer
	routesByID     map[string][]routeReference
}

type adminAPI struct {
	client  *http.Client
	baseURL string
}

// PlanRouteSync compares server state with a Caddy /config/ response without
// performing any mutation.
func PlanRouteSync(state *server.ServerState, rootDir string, liveConfig []byte, prune bool) (SyncPlan, error) {
	snapshot, err := parseLiveSnapshot(liveConfig)
	if err != nil {
		return SyncPlan{}, err
	}
	return buildSyncPlan(state, rootDir, snapshot, prune)
}

// SyncRoutes reconciles Verna's reserved route and TLS IDs with server state.
// Every mutation is conditional on an ETag obtained from a fresh /config/
// read, and conflicting changes are retried a bounded number of times.
func SyncRoutes(client *ssh.Client, state *server.ServerState, options SyncOptions) (SyncPlan, error) {
	api := adminAPI{
		client:  newHTTPClient(client),
		baseURL: caddyBaseURL,
	}
	verifyHealthy := func(appName string, app *server.AppState) error {
		if err := verifyActiveDeployment(client, appName, app); err != nil {
			return err
		}
		if app.OnDemandTLSAsk != "" && app.ActiveSlot != "" {
			return probeSlot(client, StateRoute(options.RootDir, appName, app))
		}
		return nil
	}
	return syncRoutes(api, state, options, verifyHealthy)
}

func syncRoutes(
	api adminAPI,
	state *server.ServerState,
	options SyncOptions,
	verifyHealthy func(string, *server.AppState) error,
) (SyncPlan, error) {
	if options.RootDir == "" {
		return SyncPlan{}, fmt.Errorf("route sync root directory is required")
	}

	_, initialSnapshot, err := api.readSnapshot()
	if err != nil {
		return SyncPlan{}, err
	}
	initial, err := buildSyncPlan(state, options.RootDir, initialSnapshot, options.Prune)
	if err != nil {
		return SyncPlan{}, err
	}
	if len(initial.Blockers) > 0 {
		return initial, syncBlockedError(initial.Blockers)
	}
	if err := verifyPlannedRepairs(initial, state, verifyHealthy); err != nil {
		initial.Blockers = append(initial.Blockers, err.Error())
		return initial, syncBlockedError(initial.Blockers)
	}
	if options.DryRun {
		return initial, nil
	}

	for _, item := range initial.Routes {
		if item.Disposition != SyncMissing && item.Disposition != SyncDrifted {
			continue
		}
		if err := applyExpectedRoute(api, state, options.RootDir, item.AppName, verifyHealthy); err != nil {
			return initial, err
		}
	}
	if options.Prune {
		initial.Stale = selectedStaleRoutes(initial.Stale, options.PruneRouteIDs)
		var tlsItems []StaleRoute
		for _, stale := range initial.Stale {
			if stale.TLS {
				tlsItems = append(tlsItems, stale)
				continue
			}
			if err := deleteStaleRoute(api, state, options.RootDir, stale.RouteID); err != nil {
				return initial, err
			}
		}
		if len(tlsItems) > 0 {
			if err := pruneTLS(api, state, tlsItems); err != nil {
				return initial, err
			}
		}
	}

	_, finalSnapshot, err := api.readSnapshot()
	if err != nil {
		return initial, fmt.Errorf("verifying route sync: %w", err)
	}
	// Stale routes outside an explicit prune allowlist are intentionally not a
	// convergence failure. This matters when a new reserved ID appears after
	// the command's dry-run preview and confirmation.
	finalPlan, err := buildSyncPlan(state, options.RootDir, finalSnapshot, false)
	if err != nil {
		return initial, fmt.Errorf("verifying route sync: %w", err)
	}
	if len(finalPlan.Blockers) > 0 {
		return initial, fmt.Errorf("verifying route sync: %w", syncBlockedError(finalPlan.Blockers))
	}
	if finalPlan.HasChanges() {
		return initial, fmt.Errorf("route sync did not converge after bounded retries")
	}
	if options.Prune {
		for _, stale := range initial.Stale {
			if slices.Contains(finalPlan.Stale, stale) || len(finalSnapshot.routesByID[stale.RouteID]) > 0 {
				return initial, fmt.Errorf("route sync did not prune confirmed stale route %s", stale.RouteID)
			}
		}
	}

	initial.Applied = true
	return initial, nil
}

// selectedStaleRoutes treats a nil allowlist as "all routes in this plan".
// A non-nil allowlist (including an empty one) restricts deletion to the exact
// IDs which were previously displayed and confirmed by the caller.
func selectedStaleRoutes(stale []StaleRoute, allowlist []string) []StaleRoute {
	if allowlist == nil {
		return stale
	}
	allowed := make(map[string]bool, len(allowlist))
	for _, id := range allowlist {
		allowed[id] = true
	}
	selected := make([]StaleRoute, 0, len(stale))
	for _, route := range stale {
		if allowed[route.RouteID] {
			selected = append(selected, route)
		}
	}
	return selected
}

func buildSyncPlan(state *server.ServerState, rootDir string, live liveSnapshot, prune bool) (SyncPlan, error) {
	plan := SyncPlan{Prune: prune}
	if state == nil {
		return plan, fmt.Errorf("server state is required")
	}

	appNames := make([]string, 0, len(state.Apps))
	for appName := range state.Apps {
		appNames = append(appNames, appName)
	}
	sort.Strings(appNames)

	expectedIDs := make(map[string]bool, len(appNames))
	missingServers := make(map[string]bool)
	for _, appName := range appNames {
		app := state.Apps[appName]
		if app == nil {
			return plan, fmt.Errorf("app %q has null state", appName)
		}
		if app.CaddyServer == "" {
			return plan, fmt.Errorf("app %q has no Caddy server", appName)
		}

		id := RouteID(appName)
		expectedIDs[id] = true
		expected, slotName, err := expectedRoute(rootDir, appName, app)
		if err != nil {
			return plan, err
		}
		item := RouteSyncItem{
			AppName:  appName,
			RouteID:  id,
			Server:   app.CaddyServer,
			expected: expected,
		}

		serverExists := true
		if _, exists := live.servers[app.CaddyServer]; !exists {
			serverExists = false
			if !missingServers[app.CaddyServer] {
				missingServers[app.CaddyServer] = true
				serverItem := serverSyncItem(state, app.CaddyServer)
				plan.Servers = append(plan.Servers, serverItem)
				if serverItem.BlockedReason != "" {
					plan.Blockers = append(plan.Blockers, serverItem.BlockedReason)
				}
			}
		}

		refs := live.routesByID[id]
		switch len(refs) {
		case 0:
			item.Disposition = SyncMissing
			if serverExists {
				item.Detail = "expected route is missing"
			} else {
				item.Detail = fmt.Sprintf("route and HTTP server %q are missing", app.CaddyServer)
			}
		case 1:
			item.LiveServer = refs[0].server
			if refs[0].server == app.CaddyServer &&
				refs[0].isTopLevel() &&
				jsonSemanticallyEqual(refs[0].raw, expected) {
				item.Disposition = SyncInSync
				if app.ActiveSlot == "" {
					item.Detail = "waiting for first deployment"
				} else {
					item.Detail = fmt.Sprintf("matches state slot %s", slotName)
				}
			} else {
				matchesOtherSlot, err := routeMatchesOtherSlot(refs[0].raw, rootDir, appName, app)
				if err != nil {
					return plan, err
				}
				if matchesOtherSlot {
					item.Disposition = SyncAmbiguous
					item.Detail = fmt.Sprintf("live route points to the other slot rather than state slot %s", slotName)
					plan.Blockers = append(plan.Blockers,
						fmt.Sprintf("route %s is ambiguous: %s", id, item.Detail))
				} else {
					item.Disposition = SyncDrifted
					switch {
					case refs[0].server != app.CaddyServer:
						item.Detail = fmt.Sprintf("route is on server %q instead of %q", refs[0].server, app.CaddyServer)
					case !refs[0].isTopLevel():
						item.Detail = "route ID is nested instead of identifying a top-level route"
					default:
						item.Detail = "live route differs from state"
					}
				}
			}
		default:
			item.Disposition = SyncBlocked
			item.Detail = "route ID appears more than once in live configuration"
			plan.Blockers = append(plan.Blockers,
				fmt.Sprintf("route %s appears more than once in live configuration", id))
		}
		if app.OnDemandTLSAsk != "" && item.Disposition != SyncAmbiguous && item.Disposition != SyncBlocked {
			target := dedicatedTarget{serverName: app.CaddyServer, appName: appName}
			if app.ActiveSlot != "" {
				target.route = expected
				target.endpoint = askURL(app.Slots[slotName].Port, app.OnDemandTLSAsk)
			}
			_, changes, err := target.plan(state, live)
			switch {
			case err != nil:
				item.Disposition = SyncBlocked
				item.Detail = err.Error()
				plan.Blockers = append(plan.Blockers, err.Error())
			case changes == "":
				item.Disposition = SyncInSync
				item.Detail = "on-demand TLS matches state"
			default:
				if item.Disposition == SyncInSync {
					item.Disposition = SyncDrifted
				}
				item.Detail = "on-demand TLS: " + changes
				item.dedicated = &target
			}
		}
		plan.Routes = append(plan.Routes, item)
	}

	staleIDs := make([]string, 0)
	for id, refs := range live.routesByID {
		if id == connectionID || id == policyID || id == askID {
			plan.Blockers = append(plan.Blockers, fmt.Sprintf("reserved TLS ID %s appears inside an HTTP route", id))
			continue
		}
		if !strings.HasPrefix(id, RouteIDPrefix) || expectedIDs[id] {
			continue
		}
		if len(refs) != 1 {
			plan.Blockers = append(plan.Blockers,
				fmt.Sprintf("stale route %s appears more than once in live configuration", id))
			continue
		}
		staleIDs = append(staleIDs, id)
	}
	sort.Strings(staleIDs)
	for _, id := range staleIDs {
		plan.Stale = append(plan.Stale, StaleRoute{
			RouteID: id,
			Server:  live.routesByID[id][0].server,
		})
	}
	tlsItems, _, err := orphanedTLS(state, live, prune)
	if err != nil {
		return plan, err
	}
	plan.Stale = append(plan.Stale, tlsItems...)
	sort.Slice(plan.Servers, func(i, j int) bool {
		return plan.Servers[i].Name < plan.Servers[j].Name
	})

	return plan, nil
}

func serverSyncItem(state *server.ServerState, name string) ServerSyncItem {
	item := ServerSyncItem{Name: name}
	record, ok := state.CaddyServers[name]
	if !ok || record == nil || !record.CreatedByVerna {
		item.BlockedReason = fmt.Sprintf(
			"Caddy server %q is missing and is not recorded as Verna-owned; refusing to recreate it",
			name,
		)
		return item
	}
	if record.Bootstrap == nil || len(record.Bootstrap.Listen) == 0 {
		item.BlockedReason = fmt.Sprintf(
			"Caddy server %q is missing and has no recorded bootstrap listeners; refusing to guess them",
			name,
		)
		return item
	}
	item.WillCreate = true
	return item
}

func expectedRoute(rootDir, appName string, app *server.AppState) (json.RawMessage, string, error) {
	slotName := app.ActiveSlot
	template := ""
	if slotName == "" {
		slotName = "blue"
		template = pendingHandleTemplate
	} else {
		template = app.EffectiveCaddyHandleTemplate(slotName)
	}
	route, err := routeForSlot(rootDir, appName, app, slotName, template, app.ActiveSlot != "")
	return route, slotName, err
}

func routeForSlot(
	rootDir, appName string,
	app *server.AppState,
	slotName, handleTemplate string,
	requireRelease bool,
) (json.RawMessage, error) {
	slot, ok := app.Slots[slotName]
	if !ok {
		return nil, fmt.Errorf("app %q state slot %q is missing", appName, slotName)
	}
	if slot.Port <= 0 {
		return nil, fmt.Errorf("app %q state slot %q has invalid port %d", appName, slotName, slot.Port)
	}
	if requireRelease && slot.Release == "" {
		return nil, fmt.Errorf("app %q active slot %q has no deployment release", appName, slotName)
	}

	route, err := buildRouteJSON(RouteConfig{
		AppName:             appName,
		OnDemandTLSAsk:      app.OnDemandTLSAsk,
		CaddyServer:         app.CaddyServer,
		Domains:             app.Domains,
		Port:                slot.Port,
		CaddyHandleTemplate: handleTemplate,
		SlotDir:             fmt.Sprintf("%s/apps/%s/slots/%s", rootDir, appName, slotName),
	})
	if err != nil {
		return nil, fmt.Errorf("building expected route for app %q slot %q: %w", appName, slotName, err)
	}
	return route, nil
}

func routeMatchesOtherSlot(
	raw json.RawMessage,
	rootDir, appName string,
	app *server.AppState,
) (bool, error) {
	if app.ActiveSlot == "" {
		return false, nil
	}
	otherSlot := "green"
	if app.ActiveSlot == "green" {
		otherSlot = "blue"
	}
	slot, ok := app.Slots[otherSlot]
	if !ok || slot.Port <= 0 {
		return false, nil
	}
	otherRoute, err := routeForSlot(
		rootDir,
		appName,
		app,
		otherSlot,
		app.EffectiveCaddyHandleTemplate(otherSlot),
		false,
	)
	if err != nil {
		return false, err
	}
	return jsonSemanticallyEqual(raw, otherRoute), nil
}

func jsonSemanticallyEqual(a, b []byte) bool {
	var left, right any
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return false
	}
	return reflect.DeepEqual(left, right)
}

func parseLiveSnapshot(data []byte) (liveSnapshot, error) {
	snapshot := liveSnapshot{
		servers:    make(map[string]liveServer),
		routesByID: make(map[string][]routeReference),
	}

	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		return snapshot, fmt.Errorf("parsing Caddy configuration: %w", err)
	}
	apps, present, err := objectField(root, "apps")
	if err != nil {
		return snapshot, err
	}
	snapshot.rawApps = root["apps"]
	snapshot.appsPresent = present
	if !present {
		return snapshot, nil
	}
	httpApp, present, err := objectField(apps, "http")
	if err != nil {
		return snapshot, err
	}
	snapshot.httpPresent = present
	if !present {
		return snapshot, nil
	}
	servers, present, err := objectField(httpApp, "servers")
	if err != nil {
		return snapshot, err
	}
	snapshot.serversPresent = present
	if !present {
		return snapshot, nil
	}

	for serverName, rawServer := range servers {
		if bytes.Equal(bytes.TrimSpace(rawServer), []byte("null")) {
			return snapshot, fmt.Errorf("Caddy HTTP server %q is null instead of an object", serverName)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(rawServer, &fields); err != nil {
			return snapshot, fmt.Errorf("parsing Caddy HTTP server %q: %w", serverName, err)
		}
		live := liveServer{raw: append(json.RawMessage(nil), rawServer...)}
		rawRoutes, routesPresent := fields["routes"]
		if routesPresent {
			live.routesPresent = true
			if bytes.Equal(bytes.TrimSpace(rawRoutes), []byte("null")) {
				live.routesNull = true
			} else if err := json.Unmarshal(rawRoutes, &live.routes); err != nil {
				return snapshot, fmt.Errorf("parsing routes for Caddy HTTP server %q: %w", serverName, err)
			}
		}
		snapshot.servers[serverName] = live

		for routeIndex, rawRoute := range live.routes {
			var routeValue any
			if err := json.Unmarshal(rawRoute, &routeValue); err != nil {
				return snapshot, fmt.Errorf(
					"parsing route %d for Caddy HTTP server %q: %w",
					routeIndex,
					serverName,
					err,
				)
			}
			indexRouteTree(
				&snapshot,
				serverName,
				routeValue,
				[]routePathPart{{index: routeIndex, isIndex: true}},
			)
		}
	}

	return snapshot, nil
}

func indexRouteTree(
	snapshot *liveSnapshot,
	serverName string,
	value any,
	path []routePathPart,
) {
	switch value := value.(type) {
	case map[string]any:
		if id, _ := value["@id"].(string); id != "" {
			raw, err := json.Marshal(value)
			if err == nil {
				snapshot.routesByID[id] = append(snapshot.routesByID[id], routeReference{
					id:     id,
					server: serverName,
					raw:    raw,
					path:   append([]routePathPart(nil), path...),
				})
			}
		}
		for key, child := range value {
			indexRouteTree(
				snapshot,
				serverName,
				child,
				append(path, routePathPart{key: key}),
			)
		}
	case []any:
		for index, child := range value {
			indexRouteTree(
				snapshot,
				serverName,
				child,
				append(path, routePathPart{index: index, isIndex: true}),
			)
		}
	}
}

func objectField(parent map[string]json.RawMessage, field string) (map[string]json.RawMessage, bool, error) {
	raw, ok := parent[field]
	if !ok {
		return nil, false, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, false, fmt.Errorf("Caddy configuration field %q is null instead of an object", field)
	}
	var value map[string]json.RawMessage
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, false, fmt.Errorf("Caddy configuration field %q is not an object: %w", field, err)
	}
	return value, true, nil
}

func verifyPlannedRepairs(
	plan SyncPlan,
	state *server.ServerState,
	verifyHealthy func(string, *server.AppState) error,
) error {
	verified := make(map[string]bool)
	for _, item := range plan.Routes {
		if item.Disposition != SyncMissing && item.Disposition != SyncDrifted {
			continue
		}
		if verified[item.AppName] {
			continue
		}
		app := state.Apps[item.AppName]
		if err := verifyHealthy(item.AppName, app); err != nil {
			return fmt.Errorf("app %s cannot be reconciled: %w", item.AppName, err)
		}
		verified[item.AppName] = true
	}
	return nil
}

func verifyActiveDeployment(client *ssh.Client, appName string, app *server.AppState) error {
	if app == nil {
		return fmt.Errorf("app state is missing")
	}
	if app.ActiveSlot == "" {
		// No upstream is needed for the initial 503 response.
		return nil
	}
	slot, ok := app.Slots[app.ActiveSlot]
	if !ok || slot.Release == "" {
		return fmt.Errorf("active slot %q has no state-declared deployment", app.ActiveSlot)
	}
	unit := fmt.Sprintf("%s@%s.service", appName, app.ActiveSlot)
	if _, err := client.Run(fmt.Sprintf("systemctl is-active --quiet %q", unit)); err != nil {
		return fmt.Errorf("service %s is not active: %w", unit, err)
	}
	timeout := time.Duration(app.HealthCheckTimeout) * time.Second
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if err := health.WaitForHealthy(client, slot.Port, app.HealthCheckPath, timeout); err != nil {
		return fmt.Errorf("health endpoint for %s did not pass: %w", unit, err)
	}
	return nil
}

func applyExpectedRoute(
	api adminAPI,
	state *server.ServerState,
	rootDir string,
	appName string,
	verifyHealthy func(string, *server.AppState) error,
) error {
	conflicts := 0
	for step := 1; step <= maxSyncSteps; step++ {
		etag, snapshot, err := api.readSnapshot()
		if err != nil {
			return err
		}
		plan, err := buildSyncPlan(state, rootDir, snapshot, false)
		if err != nil {
			return err
		}
		if len(plan.Blockers) > 0 {
			return syncBlockedError(plan.Blockers)
		}
		item, ok := findRoutePlan(plan, appName)
		if !ok {
			return fmt.Errorf("app %q disappeared from the route sync plan", appName)
		}
		if item.Disposition == SyncInSync {
			return nil
		}
		if item.Disposition != SyncMissing && item.Disposition != SyncDrifted {
			return fmt.Errorf("route %s cannot be reconciled from disposition %s", item.RouteID, item.Disposition)
		}
		if err := verifyHealthy(appName, state.Apps[appName]); err != nil {
			return fmt.Errorf("app %s cannot be reconciled: %w", appName, err)
		}

		if item.dedicated != nil {
			body, _, err := item.dedicated.plan(state, snapshot)
			if err != nil {
				return err
			}
			matched, err := api.patchApps(etag, snapshot, body)
			if err != nil {
				return fmt.Errorf("repairing on-demand TLS for %s: %w", appName, err)
			}
			if matched {
				return nil
			}
			conflicts++
			if conflicts >= maxSyncConflicts {
				break
			}
			continue
		}

		if _, exists := snapshot.servers[item.Server]; !exists {
			matched, err := api.createServer(state, snapshot, item.Server, etag)
			if err != nil {
				return err
			}
			if !matched {
				conflicts++
				if conflicts >= maxSyncConflicts {
					break
				}
				continue
			}
			continue
		}

		refs := snapshot.routesByID[item.RouteID]
		if len(refs) == 1 && refs[0].server != item.Server {
			// Replace the common servers ancestor so the source removal and
			// destination insertion either both validate and commit or neither does.
			body, err := serversWithRouteMoved(snapshot, refs[0], item.Server, item.expected)
			if err != nil {
				return fmt.Errorf("preparing atomic move for misplaced route %s: %w", item.RouteID, err)
			}
			matched, err := api.mutate(
				http.MethodPatch,
				"/config/apps/http/servers",
				body,
				etag,
			)
			if err != nil {
				return fmt.Errorf("atomically moving misplaced route %s: %w", item.RouteID, err)
			}
			if !matched {
				conflicts++
				if conflicts >= maxSyncConflicts {
					break
				}
				continue
			}
			return nil
		}

		liveServer := snapshot.servers[item.Server]
		routesPath := "/config/apps/http/servers/" + url.PathEscape(item.Server) + "/routes"
		if len(refs) == 1 && !refs[0].isTopLevel() {
			body, err := routesWithRouteMoved(liveServer.routes, refs[0], item.expected)
			if err != nil {
				return fmt.Errorf("preparing nested route relocation for %s: %w", item.RouteID, err)
			}
			matched, err := api.mutate(http.MethodPatch, routesPath, body, etag)
			if err != nil {
				return fmt.Errorf("relocating nested route %s: %w", item.RouteID, err)
			}
			if !matched {
				conflicts++
				if conflicts >= maxSyncConflicts {
					break
				}
				continue
			}
			return nil
		}

		if !liveServer.routesPresent || liveServer.routesNull {
			method := http.MethodPut
			if liveServer.routesNull {
				method = http.MethodPatch
			}
			body, err := json.Marshal([]json.RawMessage{item.expected})
			if err != nil {
				return fmt.Errorf("encoding route %s: %w", item.RouteID, err)
			}
			matched, err := api.mutate(method, routesPath, body, etag)
			if err != nil {
				return fmt.Errorf("creating route %s on Caddy server %q: %w", item.RouteID, item.Server, err)
			}
			if !matched {
				conflicts++
				if conflicts >= maxSyncConflicts {
					break
				}
				continue
			}
			return nil
		}

		var method, path string
		if item.Disposition == SyncMissing {
			method = http.MethodPatch
			path = routesPath
		} else {
			method = http.MethodPatch
			path = "/id/" + url.PathEscape(item.RouteID)
		}
		body := []byte(item.expected)
		if item.Disposition == SyncMissing {
			body, err = routesWithExpectedAtFront(liveServer.routes, item.expected)
			if err != nil {
				return fmt.Errorf("preparing insertion of route %s: %w", item.RouteID, err)
			}
		}
		matched, err := api.mutate(method, path, body, etag)
		if err != nil {
			return fmt.Errorf("reconciling route %s: %w", item.RouteID, err)
		}
		if !matched {
			conflicts++
			if conflicts >= maxSyncConflicts {
				break
			}
			continue
		}
		return nil
	}
	return fmt.Errorf("reconciling route %s did not converge after %d concurrent Caddy changes", RouteID(appName), conflicts)
}

func routesWithExpectedAtFront(
	rawRoutes []json.RawMessage,
	expected json.RawMessage,
) ([]byte, error) {
	// Verna routes have a defined precedence position at the front of the
	// server route list, ahead of administrator catch-all routes.
	routes, err := decodeRoutes(rawRoutes)
	if err != nil {
		return nil, err
	}
	expectedValue, err := decodeJSONValue(expected)
	if err != nil {
		return nil, err
	}
	routes = append([]any{expectedValue}, routes...)
	return json.Marshal(routes)
}

func routesWithRouteMoved(
	rawRoutes []json.RawMessage,
	ref routeReference,
	expected json.RawMessage,
) ([]byte, error) {
	routes, err := decodeRoutes(rawRoutes)
	if err != nil {
		return nil, err
	}
	routes, err = removeRouteReference(routes, ref)
	if err != nil {
		return nil, err
	}
	expectedValue, err := decodeJSONValue(expected)
	if err != nil {
		return nil, err
	}
	routes = append([]any{expectedValue}, routes...)
	return json.Marshal(routes)
}

func serversWithRouteMoved(
	snapshot liveSnapshot,
	ref routeReference,
	destination string,
	expected json.RawMessage,
) ([]byte, error) {
	servers := make(map[string]any, len(snapshot.servers))
	for name, live := range snapshot.servers {
		value, err := decodeJSONValue(live.raw)
		if err != nil {
			return nil, fmt.Errorf("decoding Caddy server %q: %w", name, err)
		}
		servers[name] = value
	}

	sourceServer, ok := servers[ref.server].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("source Caddy server %q is not an object", ref.server)
	}
	sourceRoutes, ok := sourceServer["routes"].([]any)
	if !ok {
		return nil, fmt.Errorf("source Caddy server %q routes are not an array", ref.server)
	}
	sourceRoutes, err := removeRouteReference(sourceRoutes, ref)
	if err != nil {
		return nil, err
	}
	sourceServer["routes"] = sourceRoutes

	destinationServer, ok := servers[destination].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("destination Caddy server %q is not an object", destination)
	}
	destinationRoutes := []any{}
	if value, exists := destinationServer["routes"]; exists && value != nil {
		var routesOK bool
		destinationRoutes, routesOK = value.([]any)
		if !routesOK {
			return nil, fmt.Errorf("destination Caddy server %q routes are not an array", destination)
		}
	}
	expectedValue, err := decodeJSONValue(expected)
	if err != nil {
		return nil, err
	}
	destinationServer["routes"] = append([]any{expectedValue}, destinationRoutes...)

	return json.Marshal(servers)
}

func decodeRoutes(rawRoutes []json.RawMessage) ([]any, error) {
	raw, err := json.Marshal(rawRoutes)
	if err != nil {
		return nil, err
	}
	var routes []any
	if err := json.Unmarshal(raw, &routes); err != nil {
		return nil, err
	}
	return routes, nil
}

func decodeJSONValue(raw []byte) (any, error) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	return value, nil
}

func removeRouteReference(routes []any, ref routeReference) ([]any, error) {
	updated, removed, err := removeJSONPath(routes, ref.path)
	if err != nil {
		return nil, err
	}
	if !removed {
		return nil, fmt.Errorf("route %s location no longer exists", ref.id)
	}
	result, ok := updated.([]any)
	if !ok {
		return nil, fmt.Errorf("route %s removal did not produce a routes array", ref.id)
	}
	return result, nil
}

func removeJSONPath(value any, path []routePathPart) (any, bool, error) {
	if len(path) == 0 {
		return nil, true, nil
	}
	part := path[0]
	if part.isIndex {
		array, ok := value.([]any)
		if !ok {
			return nil, false, fmt.Errorf("route location expected an array")
		}
		if part.index < 0 || part.index >= len(array) {
			return nil, false, fmt.Errorf("route location index %d is out of bounds", part.index)
		}
		if len(path) == 1 {
			return append(array[:part.index], array[part.index+1:]...), true, nil
		}
		child, removed, err := removeJSONPath(array[part.index], path[1:])
		if err != nil || !removed {
			return nil, removed, err
		}
		array[part.index] = child
		return array, true, nil
	}

	object, ok := value.(map[string]any)
	if !ok {
		return nil, false, fmt.Errorf("route location expected an object")
	}
	child, exists := object[part.key]
	if !exists {
		return nil, false, fmt.Errorf("route location field %q is missing", part.key)
	}
	if len(path) == 1 {
		delete(object, part.key)
		return object, true, nil
	}
	child, removed, err := removeJSONPath(child, path[1:])
	if err != nil || !removed {
		return nil, removed, err
	}
	object[part.key] = child
	return object, true, nil
}

func deleteStaleRoute(api adminAPI, state *server.ServerState, rootDir, routeID string) error {
	conflicts := 0
	for conflicts < maxSyncConflicts {
		etag, snapshot, err := api.readSnapshot()
		if err != nil {
			return err
		}
		plan, err := buildSyncPlan(state, rootDir, snapshot, true)
		if err != nil {
			return err
		}
		if len(plan.Blockers) > 0 {
			return syncBlockedError(plan.Blockers)
		}
		found := false
		for _, stale := range plan.Stale {
			if stale.RouteID == routeID {
				found = true
				break
			}
		}
		if !found {
			return nil
		}
		matched, err := api.mutate(http.MethodDelete, "/id/"+url.PathEscape(routeID), nil, etag)
		if err != nil {
			return fmt.Errorf("pruning stale route %s: %w", routeID, err)
		}
		if matched {
			return nil
		}
		conflicts++
	}
	return fmt.Errorf("pruning stale route %s did not converge after %d concurrent Caddy changes", routeID, conflicts)
}

func findRoutePlan(plan SyncPlan, appName string) (RouteSyncItem, bool) {
	for _, item := range plan.Routes {
		if item.AppName == appName {
			return item, true
		}
	}
	return RouteSyncItem{}, false
}

func (api adminAPI) readSnapshot() (string, liveSnapshot, error) {
	req, err := http.NewRequest(http.MethodGet, api.baseURL+"/config/", nil)
	if err != nil {
		return "", liveSnapshot{}, fmt.Errorf("building Caddy config request: %w", err)
	}
	resp, err := api.client.Do(req)
	if err != nil {
		return "", liveSnapshot{}, fmt.Errorf("reading Caddy configuration: %w", err)
	}
	defer resp.Body.Close()
	if err := checkResponse(resp, "GET /config/"); err != nil {
		return "", liveSnapshot{}, err
	}
	etag := resp.Header.Get("Etag")
	if etag == "" {
		return "", liveSnapshot{}, fmt.Errorf("Caddy GET /config/ response did not include an Etag")
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", liveSnapshot{}, fmt.Errorf("reading Caddy configuration response: %w", err)
	}
	snapshot, err := parseLiveSnapshot(body)
	if err != nil {
		return "", liveSnapshot{}, err
	}
	return etag, snapshot, nil
}

func (api adminAPI) createServer(
	state *server.ServerState,
	snapshot liveSnapshot,
	serverName string,
	etag string,
) (bool, error) {
	item := serverSyncItem(state, serverName)
	if item.BlockedReason != "" {
		return false, errors.New(item.BlockedReason)
	}
	record := state.CaddyServers[serverName]
	serverValue := map[string]any{
		"listen": record.Bootstrap.Listen,
		"routes": []any{},
	}

	path := "/config/apps/http/servers/" + url.PathEscape(serverName)
	var payload any = serverValue
	switch {
	case !snapshot.appsPresent:
		path = "/config/apps"
		payload = map[string]any{
			"http": map[string]any{
				"servers": map[string]any{serverName: serverValue},
			},
		}
	case !snapshot.httpPresent:
		path = "/config/apps/http"
		payload = map[string]any{
			"servers": map[string]any{serverName: serverValue},
		}
	case !snapshot.serversPresent:
		path = "/config/apps/http/servers"
		payload = map[string]any{serverName: serverValue}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return false, fmt.Errorf("encoding Caddy server %q bootstrap: %w", serverName, err)
	}
	matched, err := api.mutate(http.MethodPut, path, body, etag)
	if err != nil {
		return false, fmt.Errorf("creating Verna-owned Caddy server %q: %w", serverName, err)
	}
	return matched, nil
}

// mutate returns matched=false for HTTP 412 so the caller can restart from a
// fresh read. Any other non-2xx response is an error.
func (api adminAPI) mutate(method, path string, body []byte, etag string) (bool, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, api.baseURL+path, reader)
	if err != nil {
		return false, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("If-Match", etag)
	resp, err := api.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPreconditionFailed {
		return false, nil
	}
	if err := checkResponse(resp, method+" "+path); err != nil {
		return false, err
	}
	return true, nil
}

func syncBlockedError(blockers []string) error {
	return fmt.Errorf("route sync blocked: %s", strings.Join(blockers, "; "))
}
