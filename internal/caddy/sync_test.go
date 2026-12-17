package caddy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/verna/internal/server"
)

func TestPlanRouteSyncClassifiesExpectedRouteStates(t *testing.T) {
	state := syncTestState("blue")
	expected := mustRouteValue(t, RouteConfig{
		AppName:             "app",
		CaddyServer:         "public",
		Domains:             []string{"app.example.com"},
		Port:                18001,
		CaddyHandleTemplate: DefaultHandleTemplate,
		SlotDir:             "/var/lib/verna/apps/app/slots/blue",
	})
	otherSlot := mustRouteValue(t, RouteConfig{
		AppName:             "app",
		CaddyServer:         "public",
		Domains:             []string{"app.example.com"},
		Port:                18002,
		CaddyHandleTemplate: DefaultHandleTemplate,
		SlotDir:             "/var/lib/verna/apps/app/slots/green",
	})
	drifted := mustRouteValue(t, RouteConfig{
		AppName:             "app",
		CaddyServer:         "public",
		Domains:             []string{"wrong.example.com"},
		Port:                18001,
		CaddyHandleTemplate: DefaultHandleTemplate,
		SlotDir:             "/var/lib/verna/apps/app/slots/blue",
	})

	tests := []struct {
		name        string
		routes      []any
		want        SyncDisposition
		wantBlocker bool
	}{
		{name: "in sync", routes: []any{expected}, want: SyncInSync},
		{name: "missing", routes: []any{}, want: SyncMissing},
		{name: "unambiguous drift", routes: []any{drifted}, want: SyncDrifted},
		{name: "other slot is ambiguous", routes: []any{otherSlot}, want: SyncAmbiguous, wantBlocker: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := configWithRoutes(tt.routes)
			plan, err := PlanRouteSync(state, "/var/lib/verna", mustJSON(t, config), false)
			if err != nil {
				t.Fatalf("PlanRouteSync returned an error: %v", err)
			}
			if len(plan.Routes) != 1 {
				t.Fatalf("got %d route items, want 1", len(plan.Routes))
			}
			if got := plan.Routes[0].Disposition; got != tt.want {
				t.Errorf("disposition = %q, want %q", got, tt.want)
			}
			if got := len(plan.Blockers) > 0; got != tt.wantBlocker {
				t.Errorf("has blocker = %v, want %v (%v)", got, tt.wantBlocker, plan.Blockers)
			}
		})
	}
}

func TestFixedDomainBeforeFirstDeployment(t *testing.T) {
	const root = "/var/lib/verna"
	state := syncTestState("")
	app := state.Apps["app"]
	// Init, domain updates and compensation must all agree with sync.
	pending := StateRoute(root, "app", app)
	want := []byte(`{"@id":"verna_app","match":[{"host":["app.example.com"]}],"handle":[{"handler":"static_response","status_code":503}]}`)
	if got := mustJSON(t, mustRouteValue(t, pending)); !jsonSemanticallyEqual(got, want) {
		t.Fatalf("unexpected initial route: %s", got)
	}
	legacy := pending
	legacy.CaddyHandleTemplate = DefaultHandleTemplate
	fake := newFakeCaddyAPI(configWithRoutes([]any{mustRouteValue(t, legacy)}))
	httpServer := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	defer httpServer.Close()
	api := adminAPI{client: httpServer.Client(), baseURL: httpServer.URL}
	opts := SyncOptions{RootDir: root}
	verify := func(name string, app *server.AppState) error {
		return verifyActiveDeployment(nil, name, app)
	}
	plan, err := syncRoutes(api, state, opts, verify)
	if err != nil || plan.Routes[0].Disposition != SyncDrifted || fake.mutationRequests != 1 {
		t.Fatalf("repairing legacy proxy: %+v, %v", plan, err)
	}
	got := mustJSON(t, fake.server("public")["routes"].([]any)[0])
	if !jsonSemanticallyEqual(got, want) {
		t.Fatalf("repaired route: %s", got)
	}
	plan, err = syncRoutes(api, state, opts, verify)
	if err != nil || plan.HasChanges() || fake.mutationRequests != 1 {
		t.Fatalf("unexpected second sync: %+v, %v", plan, err)
	}
}

func TestPlanRouteSyncReconstructsOtherSlotRouteForAmbiguity(t *testing.T) {
	state := syncTestState("blue")
	blueTemplate := `[{"handler":"static_response","body":"blue"}]`
	greenTemplate := `[{"handler":"static_response","body":"green"}]`
	blue := state.Apps["app"].Slots["blue"]
	blue.CaddyHandleTemplate = blueTemplate
	state.Apps["app"].Slots["blue"] = blue
	green := state.Apps["app"].Slots["green"]
	green.CaddyHandleTemplate = greenTemplate
	state.Apps["app"].Slots["green"] = green

	otherSlot := mustRouteValue(t, RouteConfig{
		AppName:             "app",
		CaddyServer:         "public",
		Domains:             []string{"app.example.com"},
		Port:                18002,
		CaddyHandleTemplate: greenTemplate,
		SlotDir:             "/var/lib/verna/apps/app/slots/green",
	})
	plan, err := PlanRouteSync(
		state,
		"/var/lib/verna",
		mustJSON(t, configWithRoutes([]any{otherSlot})),
		false,
	)
	if err != nil {
		t.Fatalf("PlanRouteSync returned an error: %v", err)
	}
	if got := plan.Routes[0].Disposition; got != SyncAmbiguous {
		t.Fatalf("disposition = %q, want %q", got, SyncAmbiguous)
	}
	if len(plan.Blockers) != 1 {
		t.Fatalf("blockers = %v, want one ambiguity blocker", plan.Blockers)
	}
}

func TestPlanRouteSyncOnlyBootstrapsRecordedVernaServer(t *testing.T) {
	tests := []struct {
		name        string
		serverState *server.CaddyServerState
		wantCreate  bool
		wantBlocker bool
	}{
		{
			name:        "unrecorded",
			wantBlocker: true,
		},
		{
			name: "external",
			serverState: &server.CaddyServerState{
				CreatedByVerna: false,
			},
			wantBlocker: true,
		},
		{
			name: "owned without bootstrap",
			serverState: &server.CaddyServerState{
				CreatedByVerna: true,
			},
			wantBlocker: true,
		},
		{
			name: "owned with recorded listeners",
			serverState: &server.CaddyServerState{
				CreatedByVerna: true,
				Bootstrap: &server.CaddyServerBootstrap{
					Listen: []string{":80", ":443"},
				},
			},
			wantCreate: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := syncTestState("blue")
			state.CaddyServers = make(map[string]*server.CaddyServerState)
			if tt.serverState != nil {
				state.CaddyServers["public"] = tt.serverState
			}
			plan, err := PlanRouteSync(state, "/var/lib/verna", []byte(`{}`), false)
			if err != nil {
				t.Fatalf("PlanRouteSync returned an error: %v", err)
			}
			if len(plan.Servers) != 1 {
				t.Fatalf("got %d server items, want 1", len(plan.Servers))
			}
			if got := plan.Servers[0].WillCreate; got != tt.wantCreate {
				t.Errorf("WillCreate = %v, want %v", got, tt.wantCreate)
			}
			if got := len(plan.Blockers) > 0; got != tt.wantBlocker {
				t.Errorf("has blocker = %v, want %v (%v)", got, tt.wantBlocker, plan.Blockers)
			}
		})
	}
}

func TestPlanRouteSyncScopesAndClassifiesStaleRoutes(t *testing.T) {
	state := syncTestState("blue")
	expected := mustRouteValue(t, RouteConfig{
		AppName:             "app",
		CaddyServer:         "public",
		Domains:             []string{"app.example.com"},
		Port:                18001,
		CaddyHandleTemplate: DefaultHandleTemplate,
		SlotDir:             "/var/lib/verna/apps/app/slots/blue",
	})
	config := configWithRoutes([]any{
		expected,
		map[string]any{"@id": "verna_removed", "handle": []any{}},
		map[string]any{"@id": "administrator_route", "handle": []any{}},
	})

	normal, err := PlanRouteSync(state, "/var/lib/verna", mustJSON(t, config), false)
	if err != nil {
		t.Fatalf("normal PlanRouteSync returned an error: %v", err)
	}
	if normal.HasChanges() {
		t.Fatal("normal sync should preserve stale routes unless --prune is set")
	}
	if len(normal.Stale) != 1 || normal.Stale[0].RouteID != "verna_removed" {
		t.Fatalf("unexpected stale routes: %+v", normal.Stale)
	}

	prune, err := PlanRouteSync(state, "/var/lib/verna", mustJSON(t, config), true)
	if err != nil {
		t.Fatalf("pruning PlanRouteSync returned an error: %v", err)
	}
	if !prune.HasChanges() {
		t.Fatal("pruning plan should include the stale reserved route")
	}
}

func TestSyncRoutesRetriesETagConflictAndPreservesUnrelatedRoutes(t *testing.T) {
	state := syncTestState("blue")
	fake := newFakeCaddyAPI(configWithRoutes([]any{
		map[string]any{"@id": "administrator_route", "handle": []any{}},
	}))
	fake.preconditionFailures = 1
	httpServer := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	defer httpServer.Close()

	healthChecks := 0
	plan, err := syncRoutes(
		adminAPI{client: httpServer.Client(), baseURL: httpServer.URL},
		state,
		SyncOptions{RootDir: "/var/lib/verna"},
		func(string, *server.AppState) error {
			healthChecks++
			return nil
		},
	)
	if err != nil {
		t.Fatalf("syncRoutes returned an error: %v", err)
	}
	if !plan.Applied {
		t.Fatal("expected applied plan")
	}
	if fake.mutationRequests < 2 {
		t.Fatalf("got %d mutations, want an ETag retry", fake.mutationRequests)
	}
	if healthChecks == 0 {
		t.Fatal("expected active deployment health verification")
	}
	if !fake.hasRoute("verna_app") {
		t.Fatal("expected missing Verna route to be created")
	}
	if !fake.hasRoute("administrator_route") {
		t.Fatal("unrelated administrator route was not preserved")
	}
	for _, request := range fake.ifMatches {
		if request == "" {
			t.Fatal("mutation was sent without If-Match")
		}
	}
}

func TestSyncRoutesPrependsMissingRouteBeforeTerminatingRoutes(t *testing.T) {
	state := syncTestState("blue")
	catchAll := map[string]any{
		"@id": "administrator_catch_all",
		"handle": []any{
			map[string]any{"handler": "static_response", "body": "not found"},
		},
		"terminal": true,
	}
	fake := newFakeCaddyAPI(configWithRoutes([]any{catchAll}))
	httpServer := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	defer httpServer.Close()

	_, err := syncRoutes(
		adminAPI{client: httpServer.Client(), baseURL: httpServer.URL},
		state,
		SyncOptions{RootDir: "/var/lib/verna"},
		func(string, *server.AppState) error { return nil },
	)
	if err != nil {
		t.Fatalf("syncRoutes returned an error: %v", err)
	}
	routes := fake.server("public")["routes"].([]any)
	if got := routes[0].(map[string]any)["@id"]; got != "verna_app" {
		t.Fatalf("first route ID = %v, want verna_app", got)
	}
	if got := routes[1].(map[string]any)["@id"]; got != "administrator_catch_all" {
		t.Fatalf("second route ID = %v, want administrator_catch_all", got)
	}
}

func TestSyncRoutesMovesMisplacedRouteAtomically(t *testing.T) {
	state := syncTestState("blue")
	expected := mustRouteValue(t, RouteConfig{
		AppName:             "app",
		CaddyServer:         "public",
		Domains:             []string{"app.example.com"},
		Port:                18001,
		CaddyHandleTemplate: DefaultHandleTemplate,
		SlotDir:             "/var/lib/verna/apps/app/slots/blue",
	})
	config := configWithRoutes([]any{
		map[string]any{"@id": "administrator_route", "handle": []any{}},
	})
	config["apps"].(map[string]any)["http"].(map[string]any)["servers"].(map[string]any)["old"] = map[string]any{
		"listen": []any{":8080"},
		"routes": []any{expected},
	}

	t.Run("success uses one mutation", func(t *testing.T) {
		fake := newFakeCaddyAPI(mustCloneMap(t, config))
		httpServer := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
		defer httpServer.Close()

		_, err := syncRoutes(
			adminAPI{client: httpServer.Client(), baseURL: httpServer.URL},
			state,
			SyncOptions{RootDir: "/var/lib/verna"},
			func(string, *server.AppState) error { return nil },
		)
		if err != nil {
			t.Fatalf("syncRoutes returned an error: %v", err)
		}
		if fake.mutationRequests != 1 {
			t.Fatalf("mutation requests = %d, want one atomic mutation", fake.mutationRequests)
		}
		serverName, _, ok := fake.findRoute("verna_app")
		if !ok || serverName != "public" {
			t.Fatalf("verna_app location = %q, %v; want public", serverName, ok)
		}
		if !fake.hasRoute("administrator_route") {
			t.Fatal("atomic move did not preserve destination administrator route")
		}
	})

	t.Run("validation failure keeps source route", func(t *testing.T) {
		fake := newFakeCaddyAPI(mustCloneMap(t, config))
		fake.rejectNonEmptyMutations = true
		httpServer := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
		defer httpServer.Close()

		_, err := syncRoutes(
			adminAPI{client: httpServer.Client(), baseURL: httpServer.URL},
			state,
			SyncOptions{RootDir: "/var/lib/verna"},
			func(string, *server.AppState) error { return nil },
		)
		if err == nil {
			t.Fatal("expected Caddy validation failure")
		}
		serverName, _, ok := fake.findRoute("verna_app")
		if !ok || serverName != "old" {
			t.Fatalf("verna_app location after failure = %q, %v; want old", serverName, ok)
		}
	})
}

func TestSyncRoutesBoundsETagConflictRetries(t *testing.T) {
	state := syncTestState("blue")
	fake := newFakeCaddyAPI(configWithRoutes(nil))
	fake.preconditionFailures = maxSyncConflicts + 2
	httpServer := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	defer httpServer.Close()

	_, err := syncRoutes(
		adminAPI{client: httpServer.Client(), baseURL: httpServer.URL},
		state,
		SyncOptions{RootDir: "/var/lib/verna"},
		func(string, *server.AppState) error { return nil },
	)
	if err == nil || !strings.Contains(err.Error(), "concurrent Caddy changes") {
		t.Fatalf("expected bounded concurrency error, got %v", err)
	}
	if fake.mutationRequests != maxSyncConflicts {
		t.Fatalf("mutation requests = %d, want %d", fake.mutationRequests, maxSyncConflicts)
	}
}

func TestSyncRoutesDryRunAndHealthFailureDoNotMutate(t *testing.T) {
	state := syncTestState("blue")

	t.Run("dry run", func(t *testing.T) {
		fake := newFakeCaddyAPI(configWithRoutes(nil))
		httpServer := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
		defer httpServer.Close()

		plan, err := syncRoutes(
			adminAPI{client: httpServer.Client(), baseURL: httpServer.URL},
			state,
			SyncOptions{RootDir: "/var/lib/verna", DryRun: true},
			func(string, *server.AppState) error { return nil },
		)
		if err != nil {
			t.Fatalf("syncRoutes returned an error: %v", err)
		}
		if !plan.HasChanges() {
			t.Fatal("dry run did not classify the missing route")
		}
		if fake.mutationRequests != 0 {
			t.Fatalf("dry run sent %d mutations", fake.mutationRequests)
		}
	})

	t.Run("unhealthy active deployment", func(t *testing.T) {
		fake := newFakeCaddyAPI(configWithRoutes(nil))
		httpServer := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
		defer httpServer.Close()

		plan, err := syncRoutes(
			adminAPI{client: httpServer.Client(), baseURL: httpServer.URL},
			state,
			SyncOptions{RootDir: "/var/lib/verna"},
			func(string, *server.AppState) error { return errors.New("service is down") },
		)
		if err == nil || !strings.Contains(err.Error(), "service is down") {
			t.Fatalf("expected health failure, got %v", err)
		}
		if len(plan.Blockers) == 0 {
			t.Fatal("health failure was not reported as a blocker")
		}
		if fake.mutationRequests != 0 {
			t.Fatalf("health failure allowed %d mutations", fake.mutationRequests)
		}
	})
}

func TestSyncRoutesPrunesOnlyStaleReservedRoutes(t *testing.T) {
	state := syncTestState("blue")
	expected := mustRouteValue(t, RouteConfig{
		AppName:             "app",
		CaddyServer:         "public",
		Domains:             []string{"app.example.com"},
		Port:                18001,
		CaddyHandleTemplate: DefaultHandleTemplate,
		SlotDir:             "/var/lib/verna/apps/app/slots/blue",
	})
	fake := newFakeCaddyAPI(configWithRoutes([]any{
		expected,
		map[string]any{"@id": "verna_removed", "handle": []any{}},
		map[string]any{"@id": "administrator_route", "handle": []any{}},
	}))
	httpServer := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	defer httpServer.Close()

	_, err := syncRoutes(
		adminAPI{client: httpServer.Client(), baseURL: httpServer.URL},
		state,
		SyncOptions{RootDir: "/var/lib/verna", Prune: true},
		func(string, *server.AppState) error { return nil },
	)
	if err != nil {
		t.Fatalf("syncRoutes returned an error: %v", err)
	}
	if fake.hasRoute("verna_removed") {
		t.Fatal("stale reserved route was not pruned")
	}
	if !fake.hasRoute("verna_app") || !fake.hasRoute("administrator_route") {
		t.Fatal("pruning removed an expected or unrelated route")
	}
}

func TestSyncRoutesIndexesAndPrunesNestedReservedIDs(t *testing.T) {
	state := syncTestState("blue")
	expected := mustRouteValue(t, RouteConfig{
		AppName:             "app",
		CaddyServer:         "public",
		Domains:             []string{"app.example.com"},
		Port:                18001,
		CaddyHandleTemplate: DefaultHandleTemplate,
		SlotDir:             "/var/lib/verna/apps/app/slots/blue",
	})
	administratorRoute := map[string]any{
		"@id": "administrator_route",
		"handle": []any{
			map[string]any{
				"handler": "subroute",
				"routes": []any{
					map[string]any{
						"handle": []any{
							map[string]any{
								"@id":     "verna_removed",
								"handler": "static_response",
								"body":    "stale",
							},
						},
					},
				},
			},
		},
	}
	config := configWithRoutes([]any{expected, administratorRoute})

	plan, err := PlanRouteSync(state, "/var/lib/verna", mustJSON(t, config), true)
	if err != nil {
		t.Fatalf("PlanRouteSync returned an error: %v", err)
	}
	if len(plan.Stale) != 1 || plan.Stale[0].RouteID != "verna_removed" {
		t.Fatalf("stale routes = %+v, want nested verna_removed", plan.Stale)
	}

	fake := newFakeCaddyAPI(config)
	httpServer := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	defer httpServer.Close()
	_, err = syncRoutes(
		adminAPI{client: httpServer.Client(), baseURL: httpServer.URL},
		state,
		SyncOptions{RootDir: "/var/lib/verna", Prune: true},
		func(string, *server.AppState) error { return nil },
	)
	if err != nil {
		t.Fatalf("syncRoutes returned an error: %v", err)
	}
	if fake.hasRoute("verna_removed") {
		t.Fatal("nested stale reserved ID was not pruned")
	}
	if !fake.hasRoute("administrator_route") {
		t.Fatal("pruning nested ID removed its top-level administrator route")
	}
}

func TestSyncRoutesRelocatesNestedExpectedIDWithoutDuplicateInsertion(t *testing.T) {
	state := syncTestState("blue")
	expected := mustRouteValue(t, RouteConfig{
		AppName:             "app",
		CaddyServer:         "public",
		Domains:             []string{"app.example.com"},
		Port:                18001,
		CaddyHandleTemplate: DefaultHandleTemplate,
		SlotDir:             "/var/lib/verna/apps/app/slots/blue",
	})
	administratorRoute := map[string]any{
		"@id": "administrator_route",
		"handle": []any{
			map[string]any{
				"handler": "subroute",
				"routes":  []any{expected},
			},
		},
	}
	config := configWithRoutes([]any{administratorRoute})
	plan, err := PlanRouteSync(state, "/var/lib/verna", mustJSON(t, config), false)
	if err != nil {
		t.Fatalf("PlanRouteSync returned an error: %v", err)
	}
	if got := plan.Routes[0].Disposition; got != SyncDrifted {
		t.Fatalf("nested expected ID disposition = %q, want %q", got, SyncDrifted)
	}
	if !strings.Contains(plan.Routes[0].Detail, "nested") {
		t.Fatalf("nested expected ID detail = %q", plan.Routes[0].Detail)
	}

	fake := newFakeCaddyAPI(config)
	httpServer := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	defer httpServer.Close()
	_, err = syncRoutes(
		adminAPI{client: httpServer.Client(), baseURL: httpServer.URL},
		state,
		SyncOptions{RootDir: "/var/lib/verna"},
		func(string, *server.AppState) error { return nil },
	)
	if err != nil {
		t.Fatalf("syncRoutes returned an error: %v", err)
	}
	if fake.mutationRequests != 1 {
		t.Fatalf("mutation requests = %d, want one route-tree relocation", fake.mutationRequests)
	}
	routes := fake.server("public")["routes"].([]any)
	if got := routes[0].(map[string]any)["@id"]; got != "verna_app" {
		t.Fatalf("first route ID = %v, want relocated verna_app", got)
	}
}

func TestSyncRoutesPrunesOnlyExplicitlyConfirmedIDs(t *testing.T) {
	state := syncTestState("blue")
	expected := mustRouteValue(t, RouteConfig{
		AppName:             "app",
		CaddyServer:         "public",
		Domains:             []string{"app.example.com"},
		Port:                18001,
		CaddyHandleTemplate: DefaultHandleTemplate,
		SlotDir:             "/var/lib/verna/apps/app/slots/blue",
	})
	fake := newFakeCaddyAPI(configWithRoutes([]any{
		expected,
		map[string]any{"@id": "verna_confirmed", "handle": []any{}},
		map[string]any{"@id": "verna_appeared_later", "handle": []any{}},
	}))
	httpServer := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	defer httpServer.Close()

	_, err := syncRoutes(
		adminAPI{client: httpServer.Client(), baseURL: httpServer.URL},
		state,
		SyncOptions{
			RootDir:       "/var/lib/verna",
			Prune:         true,
			PruneRouteIDs: []string{"verna_confirmed"},
		},
		func(string, *server.AppState) error { return nil },
	)
	if err != nil {
		t.Fatalf("syncRoutes returned an error: %v", err)
	}
	if fake.hasRoute("verna_confirmed") {
		t.Fatal("confirmed stale route was not pruned")
	}
	if !fake.hasRoute("verna_appeared_later") {
		t.Fatal("unconfirmed stale route was pruned")
	}
}

func TestSyncRoutesRecreatesOwnedServerFromRecordedBootstrap(t *testing.T) {
	state := syncTestState("")
	state.CaddyServers["public"] = &server.CaddyServerState{
		CreatedByVerna: true,
		Bootstrap: &server.CaddyServerBootstrap{
			Listen: []string{":8080"},
		},
	}
	fake := newFakeCaddyAPI(map[string]any{
		"apps": map[string]any{
			"http": map[string]any{
				"servers": map[string]any{},
			},
		},
	})
	httpServer := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	defer httpServer.Close()

	_, err := syncRoutes(
		adminAPI{client: httpServer.Client(), baseURL: httpServer.URL},
		state,
		SyncOptions{RootDir: "/var/lib/verna"},
		func(string, *server.AppState) error { return nil },
	)
	if err != nil {
		t.Fatalf("syncRoutes returned an error: %v", err)
	}
	public := fake.server("public")
	listen, ok := public["listen"].([]any)
	if !ok || len(listen) != 1 || listen[0] != ":8080" {
		t.Fatalf("server listeners = %#v, want recorded [:8080]", public["listen"])
	}
	if !fake.hasRoute("verna_app") {
		t.Fatal("expected initial route on recreated server")
	}
}

func syncTestState(activeSlot string) *server.ServerState {
	state := server.NewServerState()
	state.CaddyServers["public"] = &server.CaddyServerState{CreatedByVerna: false}
	state.Apps["app"] = &server.AppState{
		Domains:            []string{"app.example.com"},
		HealthCheckPath:    "/health",
		HealthCheckTimeout: 1,
		CaddyServer:        "public",
		ActiveSlot:         activeSlot,
		Slots: map[string]server.SlotState{
			"blue": {
				Port:                18001,
				Release:             "blue-release",
				CaddyHandleTemplate: DefaultHandleTemplate,
			},
			"green": {
				Port:                18002,
				Release:             "green-release",
				CaddyHandleTemplate: DefaultHandleTemplate,
			},
		},
	}
	return state
}

func configWithRoutes(routes []any) map[string]any {
	if routes == nil {
		routes = []any{}
	}
	return map[string]any{
		"apps": map[string]any{
			"http": map[string]any{
				"servers": map[string]any{
					"public": map[string]any{
						"listen": []any{":80", ":443"},
						"routes": routes,
					},
				},
			},
		},
	}
}

func mustRouteValue(t *testing.T, cfg RouteConfig) any {
	t.Helper()
	raw, err := buildRouteJSON(cfg)
	if err != nil {
		t.Fatalf("buildRouteJSON: %v", err)
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decoding route: %v", err)
	}
	return value
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return data
}

func mustCloneMap(t *testing.T, value map[string]any) map[string]any {
	t.Helper()
	var clone map[string]any
	if err := json.Unmarshal(mustJSON(t, value), &clone); err != nil {
		t.Fatalf("cloning JSON object: %v", err)
	}
	return clone
}

type fakeCaddyAPI struct {
	config                  map[string]any
	version                 int
	preconditionFailures    int
	mutationRequests        int
	ifMatches               []string
	rejectNonEmptyMutations bool
}

func newFakeCaddyAPI(config map[string]any) *fakeCaddyAPI {
	return &fakeCaddyAPI{config: config, version: 1}
}

func (f *fakeCaddyAPI) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/config/" {
		w.Header().Set("Etag", f.etag())
		_ = json.NewEncoder(w).Encode(f.config)
		return
	}

	f.mutationRequests++
	f.ifMatches = append(f.ifMatches, r.Header.Get("If-Match"))
	if r.Header.Get("If-Match") != f.etag() {
		http.Error(w, "etag mismatch", http.StatusPreconditionFailed)
		return
	}
	if f.preconditionFailures > 0 {
		f.preconditionFailures--
		f.version++
		http.Error(w, "concurrent update", http.StatusPreconditionFailed)
		return
	}
	if f.rejectNonEmptyMutations && r.Body != nil && r.ContentLength != 0 {
		http.Error(w, "configuration rejected", http.StatusBadRequest)
		return
	}

	var body any
	if r.Body != nil && r.ContentLength != 0 {
		decoder := json.NewDecoder(r.Body)
		if err := decoder.Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	var err error
	switch {
	case strings.HasPrefix(r.URL.Path, "/id/"):
		id, unescapeErr := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/id/"))
		if unescapeErr != nil {
			err = unescapeErr
			break
		}
		switch r.Method {
		case http.MethodPatch:
			err = f.replaceRoute(id, body)
		case http.MethodDelete:
			err = f.deleteRoute(id)
		default:
			err = fmt.Errorf("unsupported ID method %s", r.Method)
		}
	case strings.HasPrefix(r.URL.Path, "/config/"):
		path := strings.TrimPrefix(r.URL.Path, "/config/")
		switch r.Method {
		case http.MethodPut, http.MethodPatch:
			err = setConfigPath(f.config, path, body)
		case http.MethodPost:
			err = appendConfigPath(f.config, path, body)
		default:
			err = fmt.Errorf("unsupported config method %s", r.Method)
		}
	default:
		err = fmt.Errorf("unsupported path %s", r.URL.Path)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.version++
	w.WriteHeader(http.StatusOK)
}

func (f *fakeCaddyAPI) etag() string {
	return fmt.Sprintf(`"v%d"`, f.version)
}

func (f *fakeCaddyAPI) hasRoute(id string) bool {
	for _, rawServer := range f.servers() {
		serverValue, ok := rawServer.(map[string]any)
		if !ok {
			continue
		}
		if jsonValueHasID(serverValue["routes"], id) {
			return true
		}
	}
	return false
}

func (f *fakeCaddyAPI) findRoute(id string) (string, int, bool) {
	servers := f.servers()
	for serverName, rawServer := range servers {
		serverValue, ok := rawServer.(map[string]any)
		if !ok {
			continue
		}
		routes, _ := serverValue["routes"].([]any)
		for i, rawRoute := range routes {
			route, _ := rawRoute.(map[string]any)
			if route["@id"] == id {
				return serverName, i, true
			}
		}
	}
	return "", 0, false
}

func (f *fakeCaddyAPI) replaceRoute(id string, value any) error {
	for _, rawServer := range f.servers() {
		serverValue, ok := rawServer.(map[string]any)
		if !ok {
			continue
		}
		updated, found := replaceJSONID(serverValue["routes"], id, value, false)
		if found {
			serverValue["routes"] = updated
			return nil
		}
	}
	return fmt.Errorf("route %s not found", id)
}

func (f *fakeCaddyAPI) deleteRoute(id string) error {
	for _, rawServer := range f.servers() {
		serverValue, ok := rawServer.(map[string]any)
		if !ok {
			continue
		}
		updated, found := replaceJSONID(serverValue["routes"], id, nil, true)
		if found {
			serverValue["routes"] = updated
			return nil
		}
	}
	return fmt.Errorf("route %s not found", id)
}

func jsonValueHasID(value any, id string) bool {
	switch value := value.(type) {
	case map[string]any:
		if value["@id"] == id {
			return true
		}
		for _, child := range value {
			if jsonValueHasID(child, id) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if jsonValueHasID(child, id) {
				return true
			}
		}
	}
	return false
}

func replaceJSONID(value any, id string, replacement any, remove bool) (any, bool) {
	switch value := value.(type) {
	case map[string]any:
		if value["@id"] == id {
			return replacement, true
		}
		for key, child := range value {
			updated, found := replaceJSONID(child, id, replacement, remove)
			if !found {
				continue
			}
			if remove && updated == nil {
				delete(value, key)
			} else {
				value[key] = updated
			}
			return value, true
		}
	case []any:
		for index, child := range value {
			updated, found := replaceJSONID(child, id, replacement, remove)
			if !found {
				continue
			}
			if remove && updated == nil {
				return append(value[:index], value[index+1:]...), true
			}
			value[index] = updated
			return value, true
		}
	}
	return value, false
}

func (f *fakeCaddyAPI) servers() map[string]any {
	apps, _ := f.config["apps"].(map[string]any)
	httpApp, _ := apps["http"].(map[string]any)
	servers, _ := httpApp["servers"].(map[string]any)
	return servers
}

func (f *fakeCaddyAPI) server(name string) map[string]any {
	value, _ := f.servers()[name].(map[string]any)
	return value
}

func setConfigPath(root map[string]any, path string, value any) error {
	parts := splitConfigPath(path)
	if len(parts) == 0 {
		return errors.New("empty config path")
	}
	current := root
	for _, part := range parts[:len(parts)-1] {
		next, ok := current[part].(map[string]any)
		if !ok {
			return fmt.Errorf("config path component %s is missing", part)
		}
		current = next
	}
	current[parts[len(parts)-1]] = value
	return nil
}

func appendConfigPath(root map[string]any, path string, value any) error {
	parts := splitConfigPath(path)
	if len(parts) == 0 {
		return errors.New("empty config path")
	}
	current := root
	for _, part := range parts[:len(parts)-1] {
		next, ok := current[part].(map[string]any)
		if !ok {
			return fmt.Errorf("config path component %s is missing", part)
		}
		current = next
	}
	last := parts[len(parts)-1]
	array, ok := current[last].([]any)
	if !ok {
		return fmt.Errorf("config path %s is not an array", path)
	}
	current[last] = append(array, value)
	return nil
}

func splitConfigPath(path string) []string {
	raw := strings.Split(strings.Trim(path, "/"), "/")
	parts := make([]string, 0, len(raw))
	for _, part := range raw {
		unescaped, err := url.PathUnescape(part)
		if err != nil {
			unescaped = part
		}
		parts = append(parts, unescaped)
	}
	return parts
}
