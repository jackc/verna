package caddy

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/verna/internal/ssh"
)

// Keep the public path matcher and Caddy's permission URL unambiguous. In
// particular avoid placeholders, globbing, escapes and path normalization.
var askPathPattern = regexp.MustCompile(`^/[a-zA-Z0-9._~/-]+$`)

func ValidateAskPath(value string) error {
	if value != "" && (!askPathPattern.MatchString(value) || path.Clean(value) != value || value == "/") {
		return fmt.Errorf("invalid --on-demand-tls-ask: use a clean absolute path such as /internal/tls-ask without a query or fragment")
	}
	return nil
}

func CheckOnDemandSupport(client commandRunner) error {
	pid, _, err := discoverAdminProcess(client)
	if pid == 0 {
		return fmt.Errorf("identifying running Caddy: %w", err)
	}
	binary := fmt.Sprintf("/proc/%d/exe", pid)
	output, err := client.Run(binary + " version")
	if err != nil {
		return fmt.Errorf("reading running Caddy version: %w", err)
	}
	version := parseCaddyVersion(output)
	if cmp, ok := compareCaddyVersions(version, "v2.8.0"); !ok || cmp < 0 {
		return fmt.Errorf("on-demand TLS requires Caddy v2.8.0 or later (running %q)", version)
	}
	output, err = client.Run(binary + " list-modules")
	if err != nil {
		return fmt.Errorf("listing running Caddy modules: %w", err)
	}
	for module := range strings.FieldsSeq(output) {
		if module == "tls.permission.http" {
			return nil
		}
	}
	return fmt.Errorf("running Caddy lacks tls.permission.http")
}

func askURL(port int, ask string) string {
	return fmt.Sprintf("http://127.0.0.1:%d%s", port, ask)
}

func probeSlot(client *ssh.Client, cfg RouteConfig) error {
	transport := &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return client.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.Port))
		},
	}
	defer transport.CloseIdleConnections()
	return probeAsk(transport, cfg)
}

func probeAsk(transport http.RoundTripper, cfg RouteConfig) error {
	if err := ValidateAskPath(cfg.OnDemandTLSAsk); err != nil {
		return err
	}
	if cfg.OnDemandTLSAsk == "" || len(cfg.Domains) == 0 {
		return fmt.Errorf("on-demand TLS requires an ask path and at least one domain")
	}
	client := &http.Client{
		Transport:     transport,
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	check := func(name string, allow bool) error {
		resp, err := client.Get(askURL(cfg.Port, cfg.OnDemandTLSAsk) + "?domain=" + url.QueryEscape(name))
		if err != nil {
			return fmt.Errorf("TLS ask probe for %q: %w", name, err)
		}
		resp.Body.Close()
		if allow {
			if resp.StatusCode/100 != 2 {
				return fmt.Errorf("TLS ask must approve %q with 2xx, got HTTP %d", name, resp.StatusCode)
			}
		} else if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusNotFound {
			return fmt.Errorf("TLS ask must deny unknown name %q with 403 or 404, got HTTP %d", name, resp.StatusCode)
		}
		return nil
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	if err := check(fmt.Sprintf("verna-probe-%x.example.invalid", nonce), false); err != nil {
		return err
	}
	for _, domain := range cfg.Domains {
		if err := check(domain, true); err != nil {
			return err
		}
	}
	return nil
}
