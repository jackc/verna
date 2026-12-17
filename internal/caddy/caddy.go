package caddy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/jackc/verna/internal/ssh"
)

const caddyAdminAddr = "127.0.0.1:2019"
const caddyBaseURL = "http://localhost:2019"

type RouteConfig struct {
	OnDemandTLSAsk      string
	Pending             bool // No public route until the first healthy on-demand deployment.
	AppName             string
	CaddyServer         string
	Domains             []string
	Port                int
	CaddyHandleTemplate string // Go text/template producing the JSON "handle" array; empty = default reverse_proxy
	SlotDir             string // e.g. "/var/lib/verna/apps/myapp/slots/blue"
}

type ServerBootstrap struct {
	Listen []string `json:"listen"`
}

func DefaultServerBootstrap() ServerBootstrap {
	return ServerBootstrap{Listen: []string{":80", ":443"}}
}

// HandleTemplateData is the data passed to the caddy handle template.
type HandleTemplateData struct {
	Dial    string // e.g. "127.0.0.1:18001"
	SlotDir string // e.g. "/var/lib/verna/apps/myapp/slots/blue"
}

const defaultHandleTemplate = `[{"handler": "reverse_proxy", "upstreams": [{"dial": "{{.Dial}}"}]}]`

func newHTTPClient(sshClient *ssh.Client) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return sshClient.Dial("tcp", caddyAdminAddr)
			},
		},
		Timeout: 10 * time.Second,
	}
}

func checkResponse(resp *http.Response, action string) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("%s: HTTP %d: %s", action, resp.StatusCode, string(body))
}

// caddyPathExists checks if a Caddy admin API path returns a 2xx status.
func caddyPathExists(httpClient *http.Client, path string) bool {
	resp, err := httpClient.Get(caddyBaseURL + path)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

// caddyPut sends a PUT request with JSON body to the Caddy admin API.
func caddyPut(httpClient *http.Client, path string, body []byte) error {
	req, err := http.NewRequest(http.MethodPut, caddyBaseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return checkResponse(resp, "PUT "+path)
}

// PingAdminAPI checks if the Caddy admin API is responding.
func PingAdminAPI(client *ssh.Client) error {
	httpClient := newHTTPClient(client)
	resp, err := httpClient.Get(caddyBaseURL + "/config/")
	if err != nil {
		return fmt.Errorf("caddy admin API not responding: %w", err)
	}
	resp.Body.Close()
	return checkResponse(resp, "caddy admin API ping")
}

// ListServers returns the names of all HTTP servers configured in Caddy.
func ListServers(client *ssh.Client) ([]string, error) {
	httpClient := newHTTPClient(client)
	resp, err := httpClient.Get(caddyBaseURL + "/config/apps/http/servers")
	if err != nil {
		return nil, nil // Caddy not reachable or no HTTP app configured
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil // No servers configured
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading servers response: %w", err)
	}

	var servers map[string]json.RawMessage
	if err := json.Unmarshal(body, &servers); err != nil {
		return nil, nil // Unexpected format, treat as no servers
	}

	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// CreateServer creates a new Caddy HTTP server with the given name, listening
// on :80 and :443 with an empty routes array. It builds intermediate config
// paths if they don't exist (e.g., on a fresh Caddy instance).
func CreateServer(client *ssh.Client, name string) error {
	httpClient := newHTTPClient(client)
	serverJSON, err := json.Marshal(struct {
		Listen []string          `json:"listen"`
		Routes []json.RawMessage `json:"routes"`
	}{
		Listen: DefaultServerBootstrap().Listen,
		Routes: []json.RawMessage{},
	})
	if err != nil {
		return fmt.Errorf("encoding Caddy server bootstrap: %w", err)
	}
	namePath := url.PathEscape(name)

	// Fast path: try creating the server directly (works if /config/apps/http/servers exists).
	if err := caddyPut(httpClient, "/config/apps/http/servers/"+namePath, serverJSON); err == nil {
		return nil
	}

	// Build intermediate paths. Each level is only created if missing.
	if !caddyPathExists(httpClient, "/config/apps") {
		if err := caddyPut(httpClient, "/config/apps", []byte(`{}`)); err != nil {
			return fmt.Errorf("creating Caddy apps config: %w", err)
		}
	}
	if !caddyPathExists(httpClient, "/config/apps/http") {
		if err := caddyPut(httpClient, "/config/apps/http", []byte(`{"servers":{}}`)); err != nil {
			return fmt.Errorf("creating Caddy HTTP app: %w", err)
		}
	}
	if !caddyPathExists(httpClient, "/config/apps/http/servers") {
		if err := caddyPut(httpClient, "/config/apps/http/servers", []byte(`{}`)); err != nil {
			return fmt.Errorf("creating Caddy servers config: %w", err)
		}
	}

	if err := caddyPut(httpClient, "/config/apps/http/servers/"+namePath, serverJSON); err != nil {
		return fmt.Errorf("creating Caddy server %q: %w", name, err)
	}
	return nil
}

// DeleteServer removes an HTTP server by name.
func DeleteServer(client *ssh.Client, name string) error {
	req, err := http.NewRequest(http.MethodDelete, caddyBaseURL+"/config/apps/http/servers/"+url.PathEscape(name), nil)
	if err != nil {
		return fmt.Errorf("deleting Caddy server %q: %w", name, err)
	}
	resp, err := newHTTPClient(client).Do(req)
	if err != nil {
		return fmt.Errorf("deleting Caddy server %q: %w", name, err)
	}
	defer resp.Body.Close()
	return checkResponse(resp, fmt.Sprintf("deleting Caddy server %q", name))
}

// EnsureServerRoutes ensures the routes array exists for the given Caddy server.
// If the server exists but routes is null/missing (e.g., after Caddy restart drops
// empty arrays), this recreates it.
func EnsureServerRoutes(client *ssh.Client, serverName string) error {
	httpClient := newHTTPClient(client)

	if caddyPathExists(httpClient, "/config/apps/http/servers/"+serverName+"/routes") {
		return nil
	}

	if err := caddyPut(httpClient, "/config/apps/http/servers/"+serverName+"/routes", []byte(`[]`)); err != nil {
		return fmt.Errorf("ensuring routes for Caddy server %q: %w", serverName, err)
	}
	return nil
}

// ResolveCaddyServer determines which Caddy server to use for an app.
// If caddyServerFlag is set, it verifies the server exists.
// Otherwise: 0 servers → creates "verna", 1 server → uses it, multiple → error.
func ResolveCaddyServer(client *ssh.Client, caddyServerFlag string) (string, bool, error) {
	servers, err := ListServers(client)
	if err != nil {
		return "", false, fmt.Errorf("listing Caddy servers: %w", err)
	}

	if caddyServerFlag != "" {
		if slices.Contains(servers, caddyServerFlag) {
			return caddyServerFlag, false, nil
		}
		return "", false, fmt.Errorf("Caddy server %q not found (available: %s)", caddyServerFlag, strings.Join(servers, ", "))
	}

	switch len(servers) {
	case 0:
		fmt.Println("No Caddy HTTP servers found, creating \"verna\" server...")
		if err := CreateServer(client, "verna"); err != nil {
			return "", false, err
		}
		return "verna", true, nil
	case 1:
		fmt.Printf("Using Caddy server %q\n", servers[0])
		return servers[0], false, nil
	default:
		return "", false, fmt.Errorf("multiple Caddy servers found (%s), specify --caddy-server", strings.Join(servers, ", "))
	}
}

// AddAppRoute adds a reverse proxy route for the app to the specified Caddy server.
// It removes any existing route with the same @id first to prevent duplicates
// (e.g., from a previous failed app init that added the route but didn't complete).
func AddAppRoute(client *ssh.Client, cfg RouteConfig) error {
	routeJSON, err := buildRouteJSON(cfg)
	if err != nil {
		return fmt.Errorf("building route JSON: %w", err)
	}

	// Remove any stale route with this ID (ignore errors — may not exist).
	_ = DeleteAppRoute(client, cfg.AppName)

	httpClient := newHTTPClient(client)
	url := fmt.Sprintf("%s/config/apps/http/servers/%s/routes", caddyBaseURL, cfg.CaddyServer)
	resp, err := httpClient.Post(url, "application/json", bytes.NewReader(routeJSON))
	if err != nil {
		return fmt.Errorf("adding Caddy route for %s: %w", cfg.AppName, err)
	}
	defer resp.Body.Close()

	return checkResponse(resp, fmt.Sprintf("adding Caddy route for %s", cfg.AppName))
}

// UpdateAppRoute atomically replaces the existing Caddy route for the app
// using PATCH on its @id. If the route doesn't exist (e.g., someone manually
// altered the Caddy config), it falls back to creating the route.
func UpdateAppRoute(client *ssh.Client, cfg RouteConfig) error {
	routeJSON, err := buildRouteJSON(cfg)
	if err != nil {
		return fmt.Errorf("building route JSON: %w", err)
	}

	id := RouteID(cfg.AppName)
	req, err := http.NewRequest(http.MethodPatch, fmt.Sprintf("%s/id/%s", caddyBaseURL, id), bytes.NewReader(routeJSON))
	if err != nil {
		return fmt.Errorf("updating Caddy route for %s: %w", cfg.AppName, err)
	}
	req.Header.Set("Content-Type", "application/json")

	httpClient := newHTTPClient(client)
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("updating Caddy route for %s: %w", cfg.AppName, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		// Route was deleted from Caddy (e.g., manual config change). Recreate it.
		fmt.Printf("  Caddy route for %s not found, recreating...\n", cfg.AppName)
		if err := EnsureServerRoutes(client, cfg.CaddyServer); err != nil {
			return fmt.Errorf("ensuring server routes: %w", err)
		}
		return AddAppRoute(client, cfg)
	}

	return checkResponse(resp, fmt.Sprintf("updating Caddy route for %s", cfg.AppName))
}

// DeleteAppRoute removes the Caddy route for the app via the admin API.
func DeleteAppRoute(client *ssh.Client, appName string) error {
	id := RouteID(appName)
	req, err := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/id/%s", caddyBaseURL, id), nil)
	if err != nil {
		return fmt.Errorf("deleting Caddy route for %s: %w", appName, err)
	}

	httpClient := newHTTPClient(client)
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("deleting Caddy route for %s: %w", appName, err)
	}
	defer resp.Body.Close()

	return checkResponse(resp, fmt.Sprintf("deleting Caddy route for %s", appName))
}

func buildRouteJSON(cfg RouteConfig) ([]byte, error) {
	handleJSON, err := renderHandleTemplate(cfg.CaddyHandleTemplate, HandleTemplateData{
		Dial:    fmt.Sprintf("127.0.0.1:%d", cfg.Port),
		SlotDir: cfg.SlotDir,
	})
	if err != nil {
		return nil, fmt.Errorf("rendering handle template: %w", err)
	}

	route := map[string]any{
		"@id": RouteID(cfg.AppName),
		"match": []map[string]any{
			{"host": cfg.Domains},
		},
		"handle": json.RawMessage(handleJSON),
	}

	if cfg.OnDemandTLSAsk != "" {
		if err := ValidateAskPath(cfg.OnDemandTLSAsk); err != nil {
			return nil, err
		}
		// Caddy appends its automatic redirect after the catch-all. Leave
		// plaintext requests for that redirect, and keep the permission
		// endpoint private even with the default proxy template.
		route["match"] = []map[string]any{{"protocol": "https"}}
		route["handle"] = []any{map[string]any{
			"handler": "subroute",
			"routes": []any{
				map[string]any{
					"match":    []any{map[string]any{"path": []string{cfg.OnDemandTLSAsk, cfg.OnDemandTLSAsk + "/*"}}},
					"handle":   []any{map[string]any{"handler": "static_response", "status_code": 404}},
					"terminal": true,
				},
				map[string]any{"handle": json.RawMessage(handleJSON)},
			},
		}}
	}
	return json.Marshal(route)
}

// renderHandleTemplate executes the handle template with the given data and
// validates that the result is a JSON array.
func renderHandleTemplate(tmpl string, data HandleTemplateData) ([]byte, error) {
	if tmpl == "" {
		tmpl = defaultHandleTemplate
	}

	t, err := template.New("handle").Parse(tmpl)
	if err != nil {
		return nil, fmt.Errorf("parsing template: %w", err)
	}

	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("executing template: %w", err)
	}

	// Validate the rendered output is a JSON array.
	var arr []json.RawMessage
	if err := json.Unmarshal(buf.Bytes(), &arr); err != nil {
		return nil, fmt.Errorf("template output is not a valid JSON array: %w", err)
	}
	for _, raw := range arr {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, fmt.Errorf("decoding template handler: %w", err)
		}
		if id, found := findReservedRouteID(value); found {
			return nil, fmt.Errorf("template assigns reserved Caddy ID %q (%s* IDs are managed by Verna)", id, RouteIDPrefix)
		}
	}

	return buf.Bytes(), nil
}

func findReservedRouteID(value any) (string, bool) {
	switch value := value.(type) {
	case []any:
		for _, child := range value {
			if id, found := findReservedRouteID(child); found {
				return id, true
			}
		}
	case map[string]any:
		if id, ok := value["@id"].(string); ok && strings.HasPrefix(id, RouteIDPrefix) {
			return id, true
		}
		for _, child := range value {
			if id, found := findReservedRouteID(child); found {
				return id, true
			}
		}
	}
	return "", false
}

// ValidateHandleTemplate checks that the given template string is a valid Go
// text/template that produces a JSON array when rendered with sample data.
func ValidateHandleTemplate(tmpl string) error {
	_, err := renderHandleTemplate(tmpl, HandleTemplateData{
		Dial:    "127.0.0.1:9999",
		SlotDir: "/tmp/test",
	})
	return err
}
