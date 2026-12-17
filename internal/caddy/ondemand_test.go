package caddy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/verna/internal/server"
)

func TestValidateAskPath(t *testing.T) {
	for _, path := range []string{"", "/internal/tls-ask", "/.well-known/ask_v2"} {
		if err := ValidateAskPath(path); err != nil {
			t.Errorf("%q: %v", path, err)
		}
	}
	for _, path := range []string{"ask", "/", "//example.com", "/x#frag", "/ask?", "/ask?domain=x", "/a/../x", "/%2e", "/*", "/{env.KEY}", "/a\\b", "/a\nb"} {
		if ValidateAskPath(path) == nil {
			t.Errorf("accepted %q", path)
		}
	}
}

func TestOnDemandSupport(t *testing.T) {
	for _, tc := range []struct {
		version, modules string
		ok               bool
	}{
		{"v2.8.0", "http\ntls.permission.http\n", true},
		{"v2.10.2 h1:abc", "tls.permission.http", true},
		{"v2.7.6", "tls.permission.http", false},
		{"v2.11.0", "tls.permission.other", false},
		{"unknown", "tls.permission.http", false},
	} {
		runner := &fakeCommandRunner{outputs: map[string]string{
			"ss -H -ltnp 'sport = :2019'": "users:((caddy,pid=42,fd=3))",
			"/proc/42/exe version":        tc.version,
			"/proc/42/exe list-modules":   tc.modules,
		}}
		if err := CheckOnDemandSupport(runner); (err == nil) != tc.ok {
			t.Errorf("%v: %v", tc, err)
		}
	}
}

type askTransport func(*http.Request) (*http.Response, error)

func (fn askTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestAskProbes(t *testing.T) {
	cfg := RouteConfig{Port: 18002, OnDemandTLSAsk: "/internal/tls-ask", Domains: []string{"hub.example.com", "other.example.com"}}
	for _, tc := range []struct {
		deny, approve int
		ok            bool
	}{
		{404, 204, true}, {403, 200, true}, {404, 299, true}, {200, 200, false}, {400, 200, false}, {302, 200, false}, {500, 200, false}, {404, 404, false}, {404, 301, false}, {403, 503, false}, {0, 200, false},
	} {
		var names []string
		transport := askTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" || r.URL.Host != "127.0.0.1:18002" || r.URL.Path != cfg.OnDemandTLSAsk {
				t.Fatalf("unexpected probe %v", r)
			}
			domain := r.URL.Query().Get("domain")
			names = append(names, domain)
			code := tc.approve
			if len(names) == 1 {
				if !regexp.MustCompile(`^verna-probe-[0-9a-f]{32}\.example\.invalid$`).MatchString(domain) {
					t.Errorf("bad probe domain %q", domain)
				}
				code = tc.deny
			}
			if code == 0 {
				return nil, errors.New("unreachable")
			}
			return &http.Response{StatusCode: code, Header: http.Header{"Location": []string{"/redirected"}}, Body: http.NoBody}, nil
		})
		if err := probeAsk(transport, cfg); (err == nil) != tc.ok {
			t.Errorf("%v: %v", tc, err)
		}
		if tc.ok && !slices.Equal(names[1:], cfg.Domains) {
			t.Errorf("probed %v", names)
		}
		if tc.deny == 302 && len(names) != 1 {
			t.Error("followed redirect")
		}
	}
}

func tlsState(active string) *server.ServerState {
	state := syncTestState(active)
	state.Apps["app"].OnDemandTLSAsk = "/internal/tls-ask"
	state.CaddyServers["public"] = &server.CaddyServerState{CreatedByVerna: true, Bootstrap: &server.CaddyServerBootstrap{Listen: []string{":80", ":443"}}}
	return state
}

func tlsAPI(t *testing.T, config object) (adminAPI, *fakeCaddyAPI) {
	t.Helper()
	fake := newFakeCaddyAPI(config)
	srv := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	t.Cleanup(srv.Close)
	return adminAPI{client: srv.Client(), baseURL: srv.URL}, fake
}

func tlsConfig(t *testing.T, cfg RouteConfig) object {
	t.Helper()
	live, err := parseLiveSnapshot(mustJSON(t, configWithRoutes(nil)))
	if err != nil {
		t.Fatal(err)
	}
	target, err := dedicatedRoute(cfg)
	if err != nil {
		t.Fatal(err)
	}
	body, _, err := target.plan(tlsState("blue"), live)
	if err != nil {
		t.Fatal(err)
	}
	var apps object
	if err := json.Unmarshal(body, &apps); err != nil {
		t.Fatal(err)
	}
	return object{"apps": apps}
}

func tlsAutomation(config object) object {
	return config["apps"].(object)["tls"].(object)["automation"].(object)
}

func assertTarget(t *testing.T, config object, cfg RouteConfig) {
	t.Helper()
	want := tlsConfig(t, cfg)
	if !jsonSemanticallyEqual(mustJSON(t, config), mustJSON(t, want)) {
		t.Fatalf("wrong Caddy config: %s", mustJSON(t, config))
	}
}

func TestDedicatedSwitchAndCompensation(t *testing.T) {
	state := tlsState("blue")
	blue := StateRoute("/var/lib/verna", "app", state.Apps["app"])
	green := StateRoute("/var/lib/verna", "app", tlsState("green").Apps["app"])
	pending := StateRoute("/var/lib/verna", "app", tlsState("").Apps["app"])
	fixed := blue
	fixed.OnDemandTLSAsk = ""
	changed := blue
	changed.OnDemandTLSAsk = "/changed"
	for _, tc := range []struct {
		name     string
		from, to RouteConfig
	}{
		{"first", pending, blue}, {"deploy", blue, green}, {"rollback", green, blue}, {"enable", fixed, blue}, {"disable", blue, fixed}, {"path", blue, changed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, fail := range []bool{false, true} {
				initial := configWithRoutes(nil)
				if !tc.from.Pending {
					initial = tlsConfig(t, tc.from)
				}
				api, fake := tlsAPI(t, initial)
				fake.preconditionFailures = 1
				cleaned := false
				err := api.commitDedicated(state, tc.to, tc.from, func() error {
					assertTarget(t, fake.config, tc.to)
					if fake.mutationRequests != 2 || fake.ifMatches[0] == fake.ifMatches[1] {
						t.Fatal("expected one retry with fresh ETag")
					}
					if fail {
						return errors.New("disk full")
					}
					return nil
				}, func() error { cleaned = true; return nil })
				if fail {
					if err == nil || !cleaned || fake.mutationRequests != 3 {
						t.Fatalf("compensation failed: %v", err)
					}
					if !tc.from.Pending {
						assertTarget(t, fake.config, tc.from)
					} else if fake.hasRoute("verna_app") || fake.config["apps"].(object)["tls"] != nil {
						t.Fatal("first deploy left route or TLS enabled")
					}
				} else if err != nil || cleaned {
					t.Fatalf("unexpected switch result: %v", err)
				}
			}
		})
	}
}

func TestOnDemandSync(t *testing.T) {
	state := tlsState("blue")
	cfg := StateRoute("/var/lib/verna", "app", state.Apps["app"])
	for _, part := range []string{askID, policyID, connectionID, "route", "server", "apps"} {
		t.Run(part, func(t *testing.T) {
			config := tlsConfig(t, cfg)
			fake := newFakeCaddyAPI(config)
			switch part {
			case askID:
				tlsAutomation(config)["on_demand"].(object)["permission"].(object)["endpoint"] = "http://127.0.0.1:18002/old"
			case policyID:
				delete(tlsAutomation(config), "policies")
			case connectionID:
				delete(fake.server("public"), "tls_connection_policies")
			case "route":
				delete(fake.server("public"), "routes")
			case "server":
				delete(fake.servers(), "public")
			case "apps":
				delete(config, "apps")
			}
			api, fake := tlsAPI(t, config)
			opts := SyncOptions{RootDir: "/var/lib/verna", DryRun: true}
			healthy := func(string, *server.AppState) error { return nil }
			plan, err := syncRoutes(api, state, opts, healthy)
			if err != nil || !plan.HasChanges() || fake.mutationRequests != 0 {
				t.Fatalf("dry-run: %+v %v", plan, err)
			}
			if !strings.Contains(plan.Routes[0].Detail, part) {
				t.Fatalf("missing diagnostic for %s: %+v", part, plan.Routes)
			}
			opts.DryRun = false
			if _, err := syncRoutes(api, state, opts, func(string, *server.AppState) error { return errors.New("denial probe failed") }); err == nil || fake.mutationRequests != 0 {
				t.Fatal("repair without successful verification")
			}
			if _, err := syncRoutes(api, state, opts, healthy); err != nil {
				t.Fatal(err)
			}
			if fake.mutationRequests != 1 {
				t.Fatal("expected one atomic patch")
			}
			assertTarget(t, fake.config, cfg)
		})
	}
}

func TestDedicatedOwnershipAndPending(t *testing.T) {
	state := tlsState("")
	plan, err := PlanRouteSync(state, "/root", mustJSON(t, configWithRoutes(nil)), false)
	if err != nil || plan.HasChanges() || len(plan.Blockers) > 0 {
		t.Fatalf("pending: %+v %v", plan, err)
	}
	if CheckAppExclusivity(state, "other", false) == nil {
		t.Fatal("second app allowed")
	}
	for _, conflict := range []string{"server", "route", "policy", "permission", "legacy", "eager", "listener", "external", "app", "other slot"} {
		t.Run(conflict, func(t *testing.T) {
			state := tlsState("blue")
			config := tlsConfig(t, StateRoute("/root", "app", state.Apps["app"]))
			fake := newFakeCaddyAPI(config)
			switch conflict {
			case "server":
				fake.servers()["admin"] = object{}
			case "route":
				fake.server("public")["routes"] = []any{object{"@id": "admin"}}
			case "policy":
				tlsAutomation(config)["policies"] = []any{object{"@id": "verna_unowned"}}
			case "permission":
				tlsAutomation(config)["on_demand"] = object{"permission": object{}}
			case "legacy":
				tlsAutomation(config)["on_demand"] = object{"ask": "http://example.com"}
			case "eager":
				config["apps"].(object)["tls"].(object)["certificates"] = object{"automate": []any{"eager.example.com"}}
			case "listener":
				fake.server("public")["tls_connection_policies"] = []any{object{}}
			case "external":
				state.CaddyServers["public"].CreatedByVerna = false
			case "app":
				state.Apps["other"] = state.Apps["app"]
			case "other slot":
				config = tlsConfig(t, StateRoute("/root", "app", tlsState("green").Apps["app"]))
			}
			plan, err := PlanRouteSync(state, "/root", mustJSON(t, config), false)
			if err != nil || len(plan.Blockers) == 0 {
				t.Fatalf("expected blocker for %s: %v %v", conflict, plan, err)
			}
		})
	}
}

func TestOnDemandPrune(t *testing.T) {
	cfg := StateRoute("/root", "app", tlsState("blue").Apps["app"])
	config := tlsConfig(t, cfg)
	delete(newFakeCaddyAPI(config).server("public"), "routes")
	config["apps"].(object)["tls"].(object)["cache"] = object{"capacity": 42}
	api, fake := tlsAPI(t, config)
	opts := SyncOptions{RootDir: "/root", Prune: true, DryRun: true}
	state := server.NewServerState()
	plan, err := syncRoutes(api, state, opts, nil)
	if err != nil || len(plan.Stale) != 3 || fake.mutationRequests != 0 {
		t.Fatalf("prune plan: %v %v", plan, err)
	}
	opts.DryRun = false
	if _, err := syncRoutes(api, state, opts, nil); err != nil {
		t.Fatal(err)
	}
	if fake.mutationRequests != 1 || fmt.Sprint(fake.config["apps"].(object)["tls"]) != "map[cache:map[capacity:42]]" {
		t.Fatalf("unexpected prune result: %v", fake.config)
	}
}

func TestDedicatedChangeFailures(t *testing.T) {
	state := tlsState("blue")
	blue := StateRoute("/root", "app", state.Apps["app"])
	green := StateRoute("/root", "app", tlsState("green").Apps["app"])
	t.Run("rejected mutation", func(t *testing.T) {
		api, fake := tlsAPI(t, tlsConfig(t, blue))
		fake.rejectNonEmptyMutations = true
		err := api.commitDedicated(state, green, blue, func() error { t.Fatal("persisted rejected switch"); return nil }, nil)
		if err == nil {
			t.Fatal("missing rejection")
		}
		assertTarget(t, fake.config, blue)
	})
	t.Run("conflicting edit during compensation", func(t *testing.T) {
		api, fake := tlsAPI(t, tlsConfig(t, blue))
		err := api.commitDedicated(state, green, blue, func() error {
			permission := tlsAutomation(fake.config)["on_demand"].(object)["permission"].(object)
			if permission["endpoint"] != "http://127.0.0.1:18002/internal/tls-ask" {
				t.Fatal(permission)
			}
			permission["endpoint"] = "http://127.0.0.1:1234/changed"
			fake.version++
			return errors.New("disk full")
		}, func() error { t.Fatal("stopped target after concurrent edit"); return nil })
		if err == nil || !strings.Contains(err.Error(), "refusing to overwrite") || fake.mutationRequests != 1 {
			t.Fatalf("unexpected result %v", err)
		}
	})
	t.Run("deletion", func(t *testing.T) {
		api, fake := tlsAPI(t, tlsConfig(t, blue))
		fake.config["apps"].(object)["tls"].(object)["cache"] = object{"capacity": 42}
		if err := api.applyDedicated(state, dedicatedTarget{appName: "app", serverName: "public"}, nil); err != nil {
			t.Fatal(err)
		}
		if fake.hasRoute("verna_app") || fake.mutationRequests != 1 || fake.server("public")["tls_connection_policies"] != nil {
			t.Fatal(fake.config)
		}
		tls := fake.config["apps"].(object)["tls"].(object)
		if tls["automation"] != nil || tls["cache"] == nil {
			t.Fatal(tls)
		}
	})
}

func TestPrunePreservesSharedPermission(t *testing.T) {
	cfg := StateRoute("/root", "app", tlsState("blue").Apps["app"])
	config := tlsConfig(t, cfg)
	automation := tlsAutomation(config)
	automation["policies"] = append(automation["policies"].([]any), object{"subjects": []string{"*.example.com"}, "on_demand": true})
	api, fake := tlsAPI(t, config)
	_, err := syncRoutes(api, server.NewServerState(), SyncOptions{RootDir: "/root", Prune: true}, nil)
	if err == nil || fake.mutationRequests != 0 {
		t.Fatalf("expected to block unsafe prune: %v", err)
	}
}
