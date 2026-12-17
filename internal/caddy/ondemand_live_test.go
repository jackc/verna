package caddy

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Set VERNA_TEST_CADDY_BIN to test the generated route against a real Caddy.
// All listeners and the issuer are local. Never install a system trust root.
func TestLiveCaddyOnDemand(t *testing.T) {
	bin := os.Getenv("VERNA_TEST_CADDY_BIN")
	if bin == "" {
		t.Skip("set VERNA_TEST_CADDY_BIN to run the local Caddy test")
	}
	const host = "tenant.test"
	cfg := StateRoute("/root", "app", tlsState("blue").Apps["app"])
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == cfg.OnDemandTLSAsk {
			if r.URL.Query().Get("domain") == host {
				w.WriteHeader(204)
			} else {
				w.WriteHeader(403)
			}
			return
		}
		fmt.Fprint(w, "app")
	}))
	defer app.Close()
	cfg.Port = app.Listener.Addr().(*net.TCPAddr).Port
	config := tlsConfig(t, cfg)
	config["admin"] = object{"disabled": true}
	apps := config["apps"].(object)
	apps["pki"] = object{"certificate_authorities": object{"local": object{"install_trust": false}}}
	policy := tlsAutomation(config)["policies"].([]any)[0].(object)
	policy["issuers"] = []any{object{"module": "internal"}}

	port := func() *net.TCPListener {
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		return listener
	}
	plain, secure := port(), port()
	httpApp := apps["http"].(object)
	httpApp["http_port"] = plain.Addr().(*net.TCPAddr).Port
	httpApp["https_port"] = secure.Addr().(*net.TCPAddr).Port
	newFakeCaddyAPI(config).server("public")["listen"] = []string{plain.Addr().String(), secure.Addr().String()}
	plain.Close()
	secure.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "test.json")
	if err := os.WriteFile(path, mustJSON(t, config), 0600); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	cmd := exec.Command(bin, "run", "--config", path)
	cmd.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "XDG_DATA_HOME=" + dir}
	cmd.Stderr = &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			t.Log(log.String())
		}
	}()
	client := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var resp *http.Response
	var err error
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		req, _ := http.NewRequest("GET", "http://"+plain.Addr().String()+"/health", nil)
		req.Host = host
		resp, err = client.Do(req)
		if err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 308 || resp.Header.Get("Location") != "https://"+host+"/health" {
		t.Fatalf("HTTP: %s %v", resp.Status, resp.Header)
	}
	pem, err := os.ReadFile(filepath.Join(dir, "caddy", "pki", "authorities", "local", "root.crt"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("invalid test CA")
	}
	get := func(name, path string) (int, error) {
		client.Transport = &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{ServerName: name, RootCAs: roots}}
		req, _ := http.NewRequest("GET", "https://"+secure.Addr().String()+path, nil)
		req.Host = name
		response, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		if response.StatusCode == 200 && string(body) != "app" {
			t.Errorf("unexpected response %s", body)
		}
		return response.StatusCode, nil
	}
	if _, err := get("unknown.test", "/"); err == nil {
		t.Fatal("unexpected certificate for unknown host")
	}
	if status, err := get(host, "/"); err != nil || status != 200 {
		t.Fatalf("tenant request: %d %v", status, err)
	}
	if status, err := get(host, cfg.OnDemandTLSAsk+"?domain="+host); err != nil || status != 404 {
		t.Fatalf("public ask request: %d %v", status, err)
	}
}
