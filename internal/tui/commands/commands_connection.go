package commands

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/bearded-giant/cellar/drivers"
	"github.com/bearded-giant/cellar/helpers"
	"github.com/bearded-giant/cellar/internal/tui/types"
	"github.com/bearded-giant/cellar/models"
)

const vaultResolveTimeout = 30 * time.Second

// resolveVaultURL runs conn.VaultCommand and returns its trimmed stdout as the
// URL to dial. Empty command returns conn.URL unchanged. The command's stderr
// rides along on failure so the user sees why the vault fetch broke.
func resolveVaultURL(ctx context.Context, conn models.Connection) (string, error) {
	cmdStr := strings.TrimSpace(conn.VaultCommand)
	if cmdStr == "" {
		return conn.URL, nil
	}

	parts := splitCommand(cmdStr)
	if len(parts) == 0 {
		return "", fmt.Errorf("vault: empty command")
	}

	ctx, cancel := context.WithTimeout(ctx, vaultResolveTimeout)
	defer cancel()

	out, err := exec.CommandContext(ctx, parts[0], parts[1:]...).Output() // #nosec G204
	if err != nil {
		detail := err.Error()
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			detail = strings.TrimSpace(string(ee.Stderr))
		}
		return "", fmt.Errorf("vault: %s", detail)
	}

	url := strings.TrimSpace(string(out))
	if url == "" {
		return "", fmt.Errorf("vault: command produced no output")
	}
	return url, nil
}

// quotes group arguments and are dropped; nothing else is interpreted
func splitCommand(line string) []string {
	var (
		parts   []string
		current []rune
		quote   rune
		open    bool
	)
	for _, r := range line {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				current = append(current, r)
			}
		case r == '\'' || r == '"':
			quote, open = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if open {
				parts = append(parts, string(current))
				current, open = nil, false
			}
		default:
			current = append(current, r)
			open = true
		}
	}
	if open {
		parts = append(parts, string(current))
	}
	return parts
}

// a vault-resolved url decides the provider: the saved one was chosen before the url was known
func (c *Commands) resolveTarget(ctx context.Context, conn models.Connection) (url, provider string, driver drivers.Driver, err error) {
	url, err = resolveVaultURL(ctx, conn)
	if err != nil {
		return "", "", nil, err
	}
	provider = conn.Provider
	if strings.TrimSpace(conn.VaultCommand) != "" {
		if parsed, perr := helpers.ParseConnectionString(url); perr == nil && parsed.Driver != "" {
			provider = parsed.Driver
		}
	}
	driver = c.DriverFor(provider)
	if driver == nil {
		return "", "", nil, unsupportedProvider(provider)
	}
	return url, provider, driver, nil
}

func sshConfigFromConnection(conn models.Connection) (*helpers.SSHConfig, error) {
	port := 0
	if conn.SSHPort != "" {
		p, err := strconv.Atoi(conn.SSHPort)
		if err != nil {
			return nil, fmt.Errorf("invalid SSH port %q: %w", conn.SSHPort, err)
		}
		port = p
	}
	return &helpers.SSHConfig{
		Host:           conn.SSHHost,
		Port:           port,
		User:           conn.SSHUser,
		Password:       conn.SSHPassword,
		PrivateKeyPath: conn.SSHKeyFile,
		Passphrase:     conn.SSHPassphrase,
		ProxyCommand:   conn.SSHProxyCommand,
	}, nil
}

func defaultDBPort(provider string) string {
	switch provider {
	case drivers.DriverPostgres:
		return "5432"
	default:
		return "3306"
	}
}

func (c *Commands) LoadConnections() tea.Cmd {
	return func() tea.Msg {
		c.cfgMu.Lock()
		defer c.cfgMu.Unlock()
		if c.cfg == nil {
			return types.ConnectionsLoadedMsg{}
		}
		return types.ConnectionsLoadedMsg{Connections: c.cfg.Connections}
	}
}

func (c *Commands) SaveConnection(conn models.Connection, existing []models.Connection, isEdit bool, originalName string) tea.Cmd {
	return func() tea.Msg {
		next := make([]models.Connection, 0, len(existing)+1)
		if isEdit {
			for _, e := range existing {
				if e.Name == originalName {
					next = append(next, conn)
				} else {
					next = append(next, e)
				}
			}
		} else {
			next = append(next, existing...)
			next = append(next, conn)
		}
		if err := c.saveConnections(next); err != nil {
			return types.ConnectionSavedMsg{Connection: conn, IsEdit: isEdit, Err: err}
		}
		return types.ConnectionSavedMsg{Connection: conn, IsEdit: isEdit}
	}
}

func (c *Commands) DeleteConnection(name string, existing []models.Connection) tea.Cmd {
	return func() tea.Msg {
		next := make([]models.Connection, 0, len(existing))
		for _, e := range existing {
			if e.Name != name {
				next = append(next, e)
			}
		}
		if err := c.saveConnections(next); err != nil {
			return types.ConnectionDeletedMsg{Name: name, Err: err}
		}
		return types.ConnectionDeletedMsg{Name: name}
	}
}

// ReorderConnections persists connections in the given order (the list is
// loaded and displayed in file order).
func (c *Commands) ReorderConnections(conns []models.Connection) tea.Cmd {
	return func() tea.Msg {
		return types.ConnectionsReorderedMsg{Err: c.saveConnections(conns)}
	}
}

func unsupportedProvider(provider string) error {
	return fmt.Errorf("unsupported database provider %q (valid: mysql, postgres, sqlite3)", provider)
}

func (c *Commands) Connect(conn models.Connection) tea.Cmd {
	gen := c.session.Load()
	return func() tea.Msg {
		url, provider, driver, err := c.resolveTarget(context.Background(), conn)
		if err != nil {
			// a canceled attempt must not report its failure into the next one
			if c.session.Load() != gen {
				return nil
			}
			return types.ConnectedMsg{Connection: conn, Err: err}
		}

		url, tunnel, err := c.openDial(context.Background(), conn, url, provider, driver)
		if err == nil {
			if ro, ok := driver.(drivers.ReadOnlySetter); ok {
				ro.SetReadOnly(conn.ReadOnly)
			}
			if st, ok := driver.(drivers.StatementTimeoutSetter); ok {
				st.SetStatementTimeout(c.statementTimeout())
			}
			err = driver.Connect(url)
		}

		// canceled or superseded while dialing: nobody is waiting, so it must not outlive the attempt
		stale := c.session.Load() != gen
		if err != nil || stale {
			_ = driver.Close()
			if tunnel != nil {
				_ = tunnel.Close()
			}
			if stale {
				return nil
			}
			return types.ConnectedMsg{Connection: conn, Err: err}
		}

		// keep the tunnel + driver open for the connection's lifetime; the UI closes
		// both on disconnect/quit. Closing the tunnel here would kill the live pool.
		return types.ConnectedMsg{Connection: conn, URL: url, Tunnel: tunnel, Driver: driver}
	}
}

func (c *Commands) TestConnection(conn models.Connection) tea.Cmd {
	return c.scoped(func() tea.Msg {
		start := time.Now()
		url, provider, driver, err := c.resolveTarget(context.Background(), conn)
		if err != nil {
			return types.TestResultMsg{Err: err}
		}

		url, tunnel, err := c.openDial(context.Background(), conn, url, provider, driver)
		if err != nil {
			return types.TestResultMsg{Err: err}
		}
		defer func() {
			if tunnel != nil {
				_ = tunnel.Close()
			}
		}()

		err = driver.TestConnection(url)
		_ = driver.Close()
		if err != nil {
			return types.TestResultMsg{Err: err}
		}
		return types.TestResultMsg{Success: true, Latency: time.Since(start)}
	})
}

func (c *Commands) TestSSH(conn models.Connection) tea.Cmd {
	return c.scoped(func() tea.Msg {
		sshCfg, err := sshConfigFromConnection(conn)
		if err != nil {
			return types.SSHTestMsg{Err: err}
		}
		remoteAddr := conn.SSHHost
		if remoteAddr == "" {
			return types.SSHTestMsg{Err: fmt.Errorf("SSH host is required")}
		}
		// Dial the bastion and forward to itself to prove reachability + auth,
		// then close immediately.
		tunnel, err := helpers.OpenSSHTunnel(context.Background(), sshCfg, sshCfg.Host+":"+defaultDBPort(conn.Provider))
		if err != nil {
			return types.SSHTestMsg{Err: err}
		}
		_ = tunnel.Close()
		return types.SSHTestMsg{}
	})
}

// a driver that can dial through the ssh client keeps its url; the others get one rewritten to a loopback forward
func (c *Commands) openDial(ctx context.Context, conn models.Connection, url, provider string, driver drivers.Driver) (string, *helpers.Tunnel, error) {
	if !conn.UseSSH || provider == drivers.DriverSqlite {
		return url, nil, nil
	}

	sshCfg, err := sshConfigFromConnection(conn)
	if err != nil {
		return "", nil, err
	}

	if dialer, ok := driver.(drivers.ContextDialer); ok {
		tunnel, err := helpers.OpenSSHDialer(ctx, sshCfg)
		if err != nil {
			return "", nil, err
		}
		dialer.SetDialFunc(tunnel.DialContext)
		return url, tunnel, nil
	}

	rewritten, tunnel, err := helpers.OpenTunnelForURL(ctx, sshCfg, url, defaultDBPort(provider))
	if err != nil {
		return "", nil, err
	}
	return rewritten, tunnel, nil
}
