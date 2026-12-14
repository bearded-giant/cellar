package helpers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	defaultSSHPort        = 22
	defaultSSHTimeout     = 10 * time.Second
	defaultTunnelLoopback = "127.0.0.1"
)

// Keepalive pacing. Vars so tests can shorten them.
var (
	sshKeepAliveInterval = 30 * time.Second
	sshKeepAliveTimeout  = 10 * time.Second
)

// proxyHandshakeTimeout bounds the SSH handshake over a ProxyCommand (e.g. an
// SSM session that stalls on bad credentials). Seam for tests. Generous because
// spawning the proxy + negotiating the session is slower than a raw TCP dial.
var proxyHandshakeTimeout = 30 * time.Second

// SSHConfig describes a bastion to tunnel a DB connection through.
type SSHConfig struct {
	Host           string
	Port           int
	User           string
	Password       string
	PrivateKeyPath string
	Passphrase     string
	ProxyCommand   string
	LocalPort      int
}

// sshDialFunc is the seam for ssh.Dial, swapped in tests.
var sshDialFunc = ssh.Dial

// agentDialFunc returns an SSH agent client. Returns nil agent + nil error
// when SSH_AUTH_SOCK is unset (treated as "agent unavailable").
var agentDialFunc = func() (agent.ExtendedAgent, io.Closer, error) {
	sock := os.Getenv("SSH_AUTH_SOCK")
	if sock == "" {
		return nil, nil, nil
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return nil, nil, fmt.Errorf("ssh agent dial: %w", err)
	}
	return agent.NewClient(conn), conn, nil
}

var knownHostsPath = func() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("user home dir: %w", err)
	}
	return filepath.Join(home, ".ssh", "known_hosts"), nil
}

// expandHome resolves a leading "~/" or bare "~" to the user's home dir.
func expandHome(path string) (string, error) {
	if path == "" || path[0] != '~' {
		return path, nil
	}
	if path != "~" && path[1] != '/' {
		// Other-user expansion ("~alice/...") is not supported.
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("user home dir: %w", err)
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, path[2:]), nil
}

// dialSSH establishes an SSH connection using auth precedence:
// private key (with optional passphrase) -> password -> SSH agent.
func dialSSH(cfg *SSHConfig) (*ssh.Client, error) {
	if cfg == nil {
		return nil, errors.New("ssh config is nil")
	}
	if cfg.Host == "" {
		return nil, errors.New("ssh host is required")
	}
	if cfg.User == "" {
		return nil, errors.New("ssh user is required")
	}

	port := cfg.Port
	if port == 0 {
		port = defaultSSHPort
	}

	auth, agentCloser, err := buildAuthMethods(cfg)
	if err != nil {
		return nil, err
	}
	if agentCloser != nil {
		defer agentCloser.Close()
	}
	if len(auth) == 0 {
		return nil, errors.New("no SSH auth method available: provide private key, password, or run ssh-agent")
	}

	hostKeyCallback, err := buildHostKeyCallback()
	if err != nil {
		return nil, err
	}

	clientCfg := &ssh.ClientConfig{
		User:            cfg.User,
		Auth:            auth,
		HostKeyCallback: hostKeyCallback,
		Timeout:         defaultSSHTimeout,
	}

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(port))
	if cfg.ProxyCommand != "" {
		return dialSSHViaProxyCommand(cfg, addr, clientCfg)
	}
	client, err := sshDialFunc("tcp", addr, clientCfg)
	if err != nil {
		return nil, fmt.Errorf("ssh dial %s: %w", addr, err)
	}
	return client, nil
}

// expandProxyTokens substitutes the OpenSSH ProxyCommand placeholders:
// %h host, %p port, %r remote user, %% literal percent.
func expandProxyTokens(command, host string, port int, user string) string {
	return strings.NewReplacer(
		"%%", "%",
		"%h", host,
		"%p", strconv.Itoa(port),
		"%r", user,
	).Replace(command)
}

// proxyConn adapts a ProxyCommand subprocess's stdio to a net.Conn so SSH can
// run over it, mirroring OpenSSH's ProxyCommand (e.g. an SSM or jump-host
// bastion with no directly dialable TCP port). Host-key verification is
// unchanged — it still runs against known_hosts via the client config.
type proxyConn struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	local  net.Addr
	remote net.Addr
	once   sync.Once
}

func (p *proxyConn) Read(b []byte) (int, error)  { return p.stdout.Read(b) }
func (p *proxyConn) Write(b []byte) (int, error) { return p.stdin.Write(b) }

// Close is idempotent and concurrency-safe: ssh.NewClientConn closes the conn on
// handshake error while the timeout branch / tunnel teardown may also close it,
// so cmd.Wait must run exactly once.
func (p *proxyConn) Close() error {
	p.once.Do(func() {
		_ = p.stdin.Close()
		_ = p.stdout.Close()
		killProxyProcess(p.cmd)
		_ = p.cmd.Wait()
	})
	return nil
}

func (p *proxyConn) LocalAddr() net.Addr              { return p.local }
func (p *proxyConn) RemoteAddr() net.Addr             { return p.remote }
func (p *proxyConn) SetDeadline(time.Time) error      { return nil }
func (p *proxyConn) SetReadDeadline(time.Time) error  { return nil }
func (p *proxyConn) SetWriteDeadline(time.Time) error { return nil }

type stringAddr struct {
	network string
	addr    string
}

func (a stringAddr) Network() string { return a.network }
func (a stringAddr) String() string  { return a.addr }

// capWriter keeps only the first max bytes (enough to surface a proxy error)
// and never blocks the writer, so a long-lived proxy can't grow it unbounded.
type capWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (w *capWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if rem := w.max - w.buf.Len(); rem > 0 {
		if len(p) > rem {
			w.buf.Write(p[:rem])
		} else {
			w.buf.Write(p)
		}
	}
	return len(p), nil
}

func (w *capWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// dialSSHViaProxyCommand runs cfg.ProxyCommand and speaks SSH over its stdio.
func dialSSHViaProxyCommand(cfg *SSHConfig, addr string, clientCfg *ssh.ClientConfig) (*ssh.Client, error) {
	port := cfg.Port
	if port == 0 {
		port = defaultSSHPort
	}
	command := expandProxyTokens(cfg.ProxyCommand, cfg.Host, port, cfg.User)

	// Explicit pipes (not cmd.StdoutPipe) so Close can abort an in-flight read
	// without the "Wait before reads complete" hazard on the long-lived conn.
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("proxy command pipe: %w", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return nil, fmt.Errorf("proxy command pipe: %w", err)
	}

	cmd := exec.Command("sh", "-c", command)
	cmd.Stdin = inR
	cmd.Stdout = outW
	stderr := &capWriter{max: 8192}
	cmd.Stderr = stderr
	setProxyProcessGroup(cmd)

	if err := cmd.Start(); err != nil {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return nil, fmt.Errorf("start proxy command: %w", err)
	}
	// The child holds its own dups; drop the parent's copies of the child ends.
	_ = inR.Close()
	_ = outW.Close()

	pc := &proxyConn{
		cmd:    cmd,
		stdin:  inW,
		stdout: outR,
		local:  stringAddr{network: "pipe", addr: "127.0.0.1:0"},
		remote: stringAddr{network: "tcp", addr: addr},
	}

	type handshake struct {
		conn  ssh.Conn
		chans <-chan ssh.NewChannel
		reqs  <-chan *ssh.Request
		err   error
	}
	resultCh := make(chan handshake, 1)
	go func() {
		conn, chans, reqs, err := ssh.NewClientConn(pc, addr, clientCfg)
		resultCh <- handshake{conn, chans, reqs, err}
	}()

	select {
	case res := <-resultCh:
		if res.err != nil {
			_ = pc.Close()
			if msg := strings.TrimSpace(stderr.String()); msg != "" {
				return nil, fmt.Errorf("ssh handshake over proxy command failed: %w (proxy output: %s)", res.err, msg)
			}
			return nil, fmt.Errorf("ssh handshake over proxy command failed: %w", res.err)
		}
		return ssh.NewClient(res.conn, res.chans, res.reqs), nil
	case <-time.After(proxyHandshakeTimeout):
		_ = pc.Close()
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("ssh handshake over proxy command timed out after %s (proxy output: %s)", proxyHandshakeTimeout, msg)
		}
		return nil, fmt.Errorf("ssh handshake over proxy command timed out after %s", proxyHandshakeTimeout)
	}
}

func buildAuthMethods(cfg *SSHConfig) ([]ssh.AuthMethod, io.Closer, error) {
	var methods []ssh.AuthMethod

	if cfg.PrivateKeyPath != "" {
		signer, err := loadPrivateKey(cfg.PrivateKeyPath, cfg.Passphrase)
		if err != nil {
			return nil, nil, err
		}
		methods = append(methods, ssh.PublicKeys(signer))
		return methods, nil, nil
	}

	if cfg.Password != "" {
		methods = append(methods, ssh.Password(cfg.Password))
		return methods, nil, nil
	}

	ag, closer, err := agentDialFunc()
	if err != nil {
		return nil, nil, err
	}
	if ag == nil {
		return methods, nil, nil
	}
	signers, err := ag.Signers()
	if err != nil {
		_ = closer.Close()
		return nil, nil, fmt.Errorf("ssh agent signers: %w", err)
	}
	if len(signers) == 0 {
		_ = closer.Close()
		return methods, nil, nil
	}
	methods = append(methods, ssh.PublicKeys(signers...))
	return methods, closer, nil
}

func loadPrivateKey(path, passphrase string) (ssh.Signer, error) {
	expanded, err := expandHome(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(expanded) // #nosec G304 -- path is user-configured
	if err != nil {
		return nil, fmt.Errorf("read private key %s: %w", expanded, err)
	}
	if passphrase != "" {
		signer, err := ssh.ParsePrivateKeyWithPassphrase(data, []byte(passphrase))
		if err != nil {
			return nil, fmt.Errorf("parse private key with passphrase: %w", err)
		}
		return signer, nil
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	return signer, nil
}

func buildHostKeyCallback() (ssh.HostKeyCallback, error) {
	path, err := knownHostsPath()
	if err != nil {
		return nil, err
	}
	cb, err := knownhosts.New(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("known_hosts %s not found; add the bastion first (ssh-keyscan -H <host> >> %s, or connect once with plain ssh): %w", path, path, err)
		}
		return nil, fmt.Errorf("load known_hosts %s: %w", path, err)
	}
	return cb, nil
}

// Tunnel carries database connections through an SSH bastion. It either
// forwards a loopback listener to one remote address (drivers that can only
// dial a URL) or hands out connections directly through DialContext.
type Tunnel struct {
	listener   net.Listener // nil for an in-process dialer
	cfg        *SSHConfig   // kept to redial a dropped bastion session
	remoteAddr string
	cancel     context.CancelFunc
	wg         sync.WaitGroup

	mu        sync.Mutex
	sshClient *ssh.Client
	closed    bool
}

func (t *Tunnel) LocalAddr() string {
	if t.listener == nil {
		return ""
	}
	return t.listener.Addr().String()
}

func (t *Tunnel) LocalPort() int {
	if t.listener == nil {
		return 0
	}
	_, p, err := net.SplitHostPort(t.listener.Addr().String())
	if err != nil {
		return 0
	}
	port, _ := strconv.Atoi(p)
	return port
}

// Close stops the accept loop, closes the listener, and tears down the SSH
// client. Idempotent.
func (t *Tunnel) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	client := t.sshClient
	t.mu.Unlock()

	t.cancel()
	var errs []error
	if t.listener != nil {
		if err := t.listener.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	t.wg.Wait()
	if client != nil {
		if err := client.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (t *Tunnel) client() *ssh.Client {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	return t.sshClient
}

// sshAlive probes the session with a keepalive request, bounded so a
// half-dead TCP connection cannot stall the caller.
func sshAlive(client *ssh.Client) bool {
	done := make(chan error, 1)
	go func() {
		_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
		done <- err
	}()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(sshKeepAliveTimeout):
		return false
	}
}

// DialContext opens a connection to addr through the bastion. A session that
// died quietly (idle NAT timeout, laptop sleep) is redialed once.
func (t *Tunnel) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	client := t.client()
	if client == nil {
		return nil, errors.New("ssh tunnel is closed")
	}
	conn, err := client.DialContext(ctx, network, addr)
	if err == nil || ctx.Err() != nil || sshAlive(client) {
		return conn, err
	}
	client, redialErr := t.redial(client)
	if redialErr != nil {
		return nil, fmt.Errorf("%w (ssh reconnect failed: %v)", err, redialErr)
	}
	return client.DialContext(ctx, network, addr)
}

// redial replaces a dead SSH session. Concurrent callers share one redial.
func (t *Tunnel) redial(dead *ssh.Client) (*ssh.Client, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, errors.New("ssh tunnel is closed")
	}
	if t.sshClient != dead {
		return t.sshClient, nil
	}
	if t.cfg == nil {
		return nil, errors.New("no ssh config to redial with")
	}
	client, err := dialSSH(t.cfg)
	if err != nil {
		return nil, err
	}
	_ = dead.Close()
	t.sshClient = client
	return client, nil
}

// keepAlive closes a session that stops answering, so connections riding it
// fail fast instead of hanging; the next dial then redials.
func (t *Tunnel) keepAlive(ctx context.Context) {
	defer t.wg.Done()
	ticker := time.NewTicker(sshKeepAliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if client := t.client(); client != nil && !sshAlive(client) {
				_ = client.Close()
			}
		}
	}
}

func startTunnel(parentCtx context.Context, sshClient *ssh.Client, remoteAddr string, localPort int) (*Tunnel, error) {
	if sshClient == nil {
		return nil, errors.New("ssh client is nil")
	}
	bind := net.JoinHostPort(defaultTunnelLoopback, strconv.Itoa(localPort))
	listener, err := net.Listen("tcp", bind)
	if err != nil {
		return nil, fmt.Errorf("tunnel listen %s: %w", bind, err)
	}

	ctx, cancel := context.WithCancel(parentCtx)
	t := &Tunnel{
		listener:   listener,
		sshClient:  sshClient,
		remoteAddr: remoteAddr,
		cancel:     cancel,
	}

	t.wg.Add(2)
	go t.acceptLoop(ctx)
	go t.keepAlive(ctx)

	return t, nil
}

func (t *Tunnel) acceptLoop(ctx context.Context) {
	defer t.wg.Done()
	for {
		local, err := t.listener.Accept()
		if err != nil {
			return
		}
		t.wg.Add(1)
		go t.handleConn(ctx, local)
	}
}

func (t *Tunnel) handleConn(ctx context.Context, local net.Conn) {
	defer t.wg.Done()
	defer local.Close()

	remote, err := t.DialContext(ctx, "tcp", t.remoteAddr)
	if err != nil {
		return
	}
	defer remote.Close()

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(remote, local)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(local, remote)
		done <- struct{}{}
	}()

	select {
	case <-done:
	case <-ctx.Done():
	}
}

// OpenSSHDialer dials the bastion and returns a Tunnel whose DialContext
// reaches any address through it. No local port is opened, and callers keep
// the real hostname, so TLS verification and SNI work as on a direct dial.
func OpenSSHDialer(ctx context.Context, cfg *SSHConfig) (*Tunnel, error) {
	if cfg == nil {
		return nil, errors.New("SSH configuration is missing")
	}
	client, err := dialSSH(cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	t := &Tunnel{sshClient: client, cfg: cfg, cancel: cancel}
	t.wg.Add(1)
	go t.keepAlive(ctx)
	return t, nil
}

// OpenSSHTunnel dials the bastion and starts a local forward to remoteAddr.
// The caller owns the returned Tunnel and must Close it.
func OpenSSHTunnel(ctx context.Context, cfg *SSHConfig, remoteAddr string) (*Tunnel, error) {
	if cfg == nil {
		return nil, errors.New("SSH configuration is missing")
	}
	client, err := dialSSH(cfg)
	if err != nil {
		return nil, err
	}
	t, err := startTunnel(ctx, client, remoteAddr, cfg.LocalPort)
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	t.mu.Lock()
	t.cfg = cfg
	t.mu.Unlock()
	return t, nil
}

// rewriteURLHostPort returns dbURL with its host:port replaced by newHost:newPort.
func rewriteURLHostPort(dbURL, newHost, newPort string) (string, error) {
	u, err := url.Parse(dbURL)
	if err != nil {
		return "", fmt.Errorf("parse connection url: %w", err)
	}
	if u.Host == "" {
		return "", errors.New("connection url has no host to tunnel")
	}
	u.Host = net.JoinHostPort(newHost, newPort)
	return u.String(), nil
}

// remoteAddrFromURL extracts host:port from dbURL, falling back to defaultPort
// when the URL omits the port.
func remoteAddrFromURL(dbURL, defaultPort string) (string, error) {
	u, err := url.Parse(dbURL)
	if err != nil {
		return "", fmt.Errorf("parse connection url: %w", err)
	}
	host := u.Hostname()
	if host == "" {
		return "", errors.New("connection url has no host to tunnel")
	}
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	return net.JoinHostPort(host, port), nil
}

// OpenTunnelForURL opens an SSH tunnel to the DB host:port encoded in dbURL and
// returns a rewritten URL pointing at the local forward plus the live Tunnel.
// defaultPort is used when dbURL omits an explicit port.
func OpenTunnelForURL(ctx context.Context, cfg *SSHConfig, dbURL, defaultPort string) (string, *Tunnel, error) {
	remoteAddr, err := remoteAddrFromURL(dbURL, defaultPort)
	if err != nil {
		return "", nil, err
	}
	tunnel, err := OpenSSHTunnel(ctx, cfg, remoteAddr)
	if err != nil {
		return "", nil, err
	}
	rewritten, err := rewriteURLHostPort(dbURL, defaultTunnelLoopback, strconv.Itoa(tunnel.LocalPort()))
	if err != nil {
		_ = tunnel.Close()
		return "", nil, err
	}
	return rewritten, tunnel, nil
}
