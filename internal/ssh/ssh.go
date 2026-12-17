package ssh

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

type ConnectConfig struct {
	Host    string
	User    string
	Port    int
	KeyFile string
}

type Client struct {
	mu     sync.Mutex
	shared *sharedClient
	closed bool
}

// sharedClient owns one authenticated SSH transport. Client values are
// reference-counted leases on it, allowing root command orchestration to keep
// the transport alive after command-local cleanup releases its own lease.
type sharedClient struct {
	mu     sync.Mutex
	client *ssh.Client
	refs   int
	close  func() error
}

var remoteLockPathPattern = regexp.MustCompile(`^/[A-Za-z0-9_./-]+$`)

// Lock is a remote flock lease held by a live SSH session. Closing the lease
// releases the kernel lock even when the client disconnects unexpectedly.
type Lock struct {
	session *ssh.Session
	stdin   io.WriteCloser
}

func Connect(cfg ConnectConfig) (*Client, error) {
	var authMethods []ssh.AuthMethod

	// Try SSH agent first.
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		conn, err := net.Dial("unix", sock)
		if err == nil {
			authMethods = append(authMethods, ssh.PublicKeysCallback(agent.NewClient(conn).Signers))
		}
	}

	// Try key file.
	if cfg.KeyFile != "" {
		path := cfg.KeyFile
		if path[:2] == "~/" {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, fmt.Errorf("expanding key file path: %w", err)
			}
			path = filepath.Join(home, path[2:])
		}
		key, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading key file %s: %w", path, err)
		}
		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			return nil, fmt.Errorf("parsing key file %s: %w", path, err)
		}
		authMethods = append(authMethods, ssh.PublicKeys(signer))
	}

	if len(authMethods) == 0 {
		return nil, fmt.Errorf("no SSH authentication methods available (set SSH_AUTH_SOCK or use --key-file)")
	}

	// Try to use known_hosts file for host key verification.
	var hostKeyCallback ssh.HostKeyCallback
	knownHostsPath := filepath.Join(os.Getenv("HOME"), ".ssh", "known_hosts")
	if _, err := os.Stat(knownHostsPath); err == nil {
		cb, err := knownhosts.New(knownHostsPath)
		if err == nil {
			hostKeyCallback = cb
		}
	}
	if hostKeyCallback == nil {
		hostKeyCallback = ssh.InsecureIgnoreHostKey()
	}

	sshConfig := &ssh.ClientConfig{
		User:            cfg.User,
		Auth:            authMethods,
		HostKeyCallback: hostKeyCallback,
	}

	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	client, err := ssh.Dial("tcp", addr, sshConfig)
	if err != nil {
		return nil, fmt.Errorf("connecting to %s: %w", addr, err)
	}

	return newClient(client), nil
}

const keepAliveInterval = 30 * time.Second

// Keep one loop per transport, including when a quiet systemctl start
// shares its connection with the state lock and the audit writer.
func newClient(client *ssh.Client) *Client {
	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(keepAliveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				// Even a negative reply means the connection is alive.
				if _, _, err := client.SendRequest("keepalive@openssh.com", true, nil); err != nil {
					return
				}
			}
		}
	}()
	return &Client{shared: &sharedClient{
		client: client,
		refs:   1,
		close: func() error {
			close(stop)
			return client.Close()
		},
	}}
}

// Retain returns another independently closable lease on the same underlying
// SSH transport. Closing one lease does not disconnect the transport while
// another lease remains.
func (c *Client) Retain() (*Client, error) {
	if c == nil {
		return nil, fmt.Errorf("SSH client is nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.shared == nil {
		return nil, fmt.Errorf("SSH client is closed")
	}

	c.shared.mu.Lock()
	defer c.shared.mu.Unlock()
	if c.shared.refs <= 0 || c.shared.client == nil {
		return nil, fmt.Errorf("SSH transport is closed")
	}
	c.shared.refs++
	return &Client{shared: c.shared}, nil
}

func (c *Client) rawClient() (*ssh.Client, error) {
	if c == nil {
		return nil, fmt.Errorf("SSH client is nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.shared == nil {
		return nil, fmt.Errorf("SSH client is closed")
	}

	c.shared.mu.Lock()
	defer c.shared.mu.Unlock()
	if c.shared.refs <= 0 || c.shared.client == nil {
		return nil, fmt.Errorf("SSH transport is closed")
	}
	return c.shared.client, nil
}

// Run executes a command on the remote server and returns its stdout.
// If the command fails, the error includes stderr.
func (c *Client) Run(cmd string) (string, error) {
	return c.run(cmd, nil)
}

// RunWithInput executes a command with reader connected to its standard
// input. It is used when content must be consumed inside one remote critical
// section rather than uploaded in a separate SSH session.
func (c *Client) RunWithInput(cmd string, reader io.Reader) (string, error) {
	if reader == nil {
		return "", fmt.Errorf("remote command input is required")
	}
	return c.run(cmd, reader)
}

func (c *Client) run(cmd string, stdin io.Reader) (string, error) {
	client, err := c.rawClient()
	if err != nil {
		return "", err
	}
	session, err := client.NewSession()
	if err != nil {
		return "", fmt.Errorf("creating SSH session: %w", err)
	}
	defer session.Close()

	var stdout, stderr bytes.Buffer
	session.Stdin = stdin
	session.Stdout = &stdout
	session.Stderr = &stderr

	if err := session.Run(cmd); err != nil {
		return "", fmt.Errorf("running %q: %w: %s", cmd, err, stderr.String())
	}

	return stdout.String(), nil
}

// Upload streams data from reader to a file at remotePath on the server.
func (c *Client) Upload(reader io.Reader, remotePath string) error {
	client, err := c.rawClient()
	if err != nil {
		return err
	}
	session, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("creating SSH session: %w", err)
	}
	defer session.Close()

	session.Stdin = reader

	var stderr bytes.Buffer
	session.Stderr = &stderr

	cmd := fmt.Sprintf("cat > %q", remotePath)
	if err := session.Run(cmd); err != nil {
		return fmt.Errorf("uploading to %s: %w: %s", remotePath, err, stderr.String())
	}

	return nil
}

// Dial opens a TCP connection to the given address through the SSH tunnel.
func (c *Client) Dial(network, addr string) (net.Conn, error) {
	client, err := c.rawClient()
	if err != nil {
		return nil, err
	}
	return client.Dial(network, addr)
}

// RunStreaming executes a command on the remote server, streaming stdout and stderr
// to the provided writers. It blocks until the command exits or the connection drops.
func (c *Client) RunStreaming(cmd string, stdout, stderr io.Writer) error {
	client, err := c.rawClient()
	if err != nil {
		return err
	}
	session, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("creating SSH session: %w", err)
	}
	defer session.Close()

	session.Stdout = stdout
	session.Stderr = stderr

	return session.Run(cmd)
}

// AcquireLock acquires an exclusive, non-blocking remote flock and keeps the
// lock-holder process alive until the returned lease is closed.
func (c *Client) AcquireLock(path string) (*Lock, error) {
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path ||
		!remoteLockPathPattern.MatchString(path) {
		return nil, fmt.Errorf("remote lock path must be a safe absolute path")
	}

	client, err := c.rawClient()
	if err != nil {
		return nil, err
	}
	session, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("creating SSH lock session: %w", err)
	}

	stdin, err := session.StdinPipe()
	if err != nil {
		session.Close()
		return nil, fmt.Errorf("opening SSH lock input: %w", err)
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		stdin.Close()
		session.Close()
		return nil, fmt.Errorf("opening SSH lock output: %w", err)
	}
	var stderr bytes.Buffer
	session.Stderr = &stderr

	command := fmt.Sprintf(
		"flock --exclusive --nonblock %q sh -c 'printf \"VERNA_LOCKED\\n\"; cat >/dev/null'",
		path,
	)
	if err := session.Start(command); err != nil {
		stdin.Close()
		session.Close()
		return nil, fmt.Errorf("starting remote lock holder: %w", err)
	}

	line, readErr := bufio.NewReader(stdout).ReadString('\n')
	if readErr != nil || line != "VERNA_LOCKED\n" {
		stdin.Close()
		waitErr := session.Wait()
		session.Close()
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = "another lifecycle operation may already be running"
		}
		if waitErr != nil {
			return nil, fmt.Errorf("acquiring remote lock %s: %w: %s", path, waitErr, detail)
		}
		if readErr != nil {
			return nil, fmt.Errorf("acquiring remote lock %s: %w: %s", path, readErr, detail)
		}
		return nil, fmt.Errorf("acquiring remote lock %s: unexpected lock-holder response", path)
	}

	return &Lock{session: session, stdin: stdin}, nil
}

// Close releases the remote lock. It is safe to call more than once.
func (l *Lock) Close() error {
	if l == nil || l.session == nil {
		return nil
	}
	_ = l.stdin.Close()
	err := l.session.Wait()
	_ = l.session.Close()
	l.session = nil
	l.stdin = nil
	if err != nil {
		return fmt.Errorf("releasing remote lock: %w", err)
	}
	return nil
}

func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	shared := c.shared
	c.shared = nil
	c.mu.Unlock()
	if shared == nil {
		return nil
	}

	shared.mu.Lock()
	if shared.refs <= 0 {
		shared.mu.Unlock()
		return nil
	}
	shared.refs--
	if shared.refs > 0 {
		shared.mu.Unlock()
		return nil
	}
	closeTransport := shared.close
	shared.client = nil
	shared.close = nil
	shared.mu.Unlock()

	if closeTransport != nil {
		return closeTransport()
	}
	return nil
}
